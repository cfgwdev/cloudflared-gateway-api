package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TestGatewayGetsFinalizerWhenClaimed proves the claim path: a Gateway on a
// GatewayClass this controller owns is adopted by adding the teardown finalizer,
// while the Gateway itself is left running.
func TestGatewayGetsFinalizerWhenClaimed(t *testing.T) {
	createGatewayClass(t, "test-gw-finalizer", gateway.ControllerName, nil)
	createGateway(t, "test-gw-finalizer", "gw-finalizer")

	reconcileGateway(t, "gw-finalizer")

	gw := getGateway(t, "gw-finalizer")
	assert.Contains(t, gw.Finalizers, gateway.Finalizer)
	assert.Nil(t, gw.DeletionTimestamp, "adding the finalizer must not start deletion")
}

// TestForeignGatewayUntouched proves we never touch a Gateway whose class
// belongs to another implementation. The Gateway CRD defaults status.conditions
// to Accepted/Programmed = Unknown/Pending, so "untouched" is asserted as "no
// write happened": every write bumps resourceVersion.
func TestForeignGatewayUntouched(t *testing.T) {
	createGatewayClass(t, "test-gw-foreign", "example.com/other", nil)
	createGateway(t, "test-gw-foreign", "gw-foreign")

	before := getGateway(t, "gw-foreign")

	reconcileGateway(t, "gw-foreign")

	after := getGateway(t, "gw-foreign")
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion,
		"a Gateway owned by another controller must not be written")
	assert.NotContains(t, after.Finalizers, gateway.Finalizer)
}

// TestGatewayOnMissingClassIgnored covers a Gateway whose GatewayClass does not
// exist yet: it is unclaimable, so it is left alone rather than erroring, and a
// reconcile must not fail, which would hot-loop the workqueue.
func TestGatewayOnMissingClassIgnored(t *testing.T) {
	createGateway(t, "test-gw-missing-class", "gw-missing-class")

	before := getGateway(t, "gw-missing-class")
	reconcileGateway(t, "gw-missing-class")

	after := getGateway(t, "gw-missing-class")
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion)
	assert.NotContains(t, after.Finalizers, gateway.Finalizer)
}

// TestGatewayThroughManager proves the reconciler is wired to the manager and
// that running it next to the GatewayClass controller works.
func TestGatewayThroughManager(t *testing.T) {
	startTestManager(t,
		func(mgr manager.Manager) error {
			return (&gateway.GatewayClassReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
		},
		func(mgr manager.Manager) error {
			return (&gateway.GatewayReconciler{
				Client:      mgr.GetClient(),
				Provisioner: gateway.NoopProvisioner{},
			}).SetupWithManager(mgr)
		},
	)

	createGatewayClass(t, "test-gw-manager", gateway.ControllerName, nil)
	createGateway(t, "test-gw-manager", "gw-manager")

	assert.Eventually(t, func() bool {
		gw := &gatewayv1.Gateway{}
		if err := k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: "gw-manager"}, gw); err != nil {
			return false
		}
		for _, f := range gw.Finalizers {
			if f == gateway.Finalizer {
				return true
			}
		}
		return false
	}, waitTimeout, waitInterval, "the manager never added the finalizer to Gateway %q", "gw-manager")
}

func createGateway(t *testing.T, gatewayClassName string, name string) *gatewayv1.Gateway {
	t.Helper()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gatewayClassName),
			Listeners: []gatewayv1.Listener{{
				Name:     "http",
				Protocol: gatewayv1.HTTPProtocolType,
				Port:     80,
			}},
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, gw), "create Gateway %q", name)
	requireGatewayCleanup(t, gw)
	return gw
}

func getGateway(t *testing.T, name string) *gatewayv1.Gateway {
	t.Helper()
	gw := &gatewayv1.Gateway{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: name}, gw), "get Gateway %q", name)
	return gw
}

func reconcileGateway(t *testing.T, name string) {
	t.Helper()
	reconcileWith(t, newGatewayReconciler(newRecordingProvisioner()), name)
}

// TestGatewayListenerStatus proves listener validation reaches the API server:
// one unsupported listener is rejected individually while the Gateway as a whole
// stays accepted, and the condition records the generation it came from.
func TestGatewayListenerStatus(t *testing.T) {
	createGatewayClass(t, "test-gw-listeners", gateway.ControllerName, nil)
	gw := createGateway(t, "test-gw-listeners", "gw-listeners")

	gw.Spec.Listeners = append(gw.Spec.Listeners, gatewayv1.Listener{
		Name:     "tls",
		Protocol: gatewayv1.TLSProtocolType,
		Port:     443,
		TLS:      &gatewayv1.GatewayTLSConfig{Mode: ptr.To(gatewayv1.TLSModePassthrough)},
	})
	require.NoError(t, k8sClient.Update(testCtx, gw), "add a passthrough listener")

	reconcileGateway(t, "gw-listeners")
	reconcileGateway(t, "gw-listeners")

	got := getGateway(t, "gw-listeners")
	require.Len(t, got.Status.Listeners, 2, "one status per listener")

	http := got.Status.Listeners[0]
	assert.Equal(t, gatewayv1.SectionName("http"), http.Name)
	assert.Equal(t, metav1.ConditionTrue, findCondition(t, http.Conditions, string(gatewayv1.ListenerConditionAccepted)).Status)

	passthrough := got.Status.Listeners[1]
	assert.Equal(t, gatewayv1.SectionName("tls"), passthrough.Name)
	rejected := findCondition(t, passthrough.Conditions, string(gatewayv1.ListenerConditionAccepted))
	assert.Equal(t, metav1.ConditionFalse, rejected.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedProtocol), rejected.Reason)

	accepted := findCondition(t, got.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, got.Generation, accepted.ObservedGeneration)
}

// TestGatewayObservedGenerationBump mirrors the Gateway API conformance
// requirement that the accepted condition is recomputed when the spec changes.
func TestGatewayObservedGenerationBump(t *testing.T) {
	createGatewayClass(t, "test-gw-generation", gateway.ControllerName, nil)
	createGateway(t, "test-gw-generation", "gw-generation")

	reconcileGateway(t, "gw-generation")
	reconcileGateway(t, "gw-generation")

	first := getGateway(t, "gw-generation")
	original := first.Generation
	assert.Equal(t, original, findCondition(t, first.Status.Conditions, string(gatewayv1.GatewayConditionAccepted)).ObservedGeneration)

	first.Spec.Listeners = append(first.Spec.Listeners, gatewayv1.Listener{
		Name:     "extra",
		Protocol: gatewayv1.HTTPProtocolType,
		Port:     8080,
	})
	require.NoError(t, k8sClient.Update(testCtx, first), "add a listener")

	reconcileGateway(t, "gw-generation")

	updated := getGateway(t, "gw-generation")
	require.Greater(t, updated.Generation, original, "the spec change should bump the generation")
	assert.Equal(t, updated.Generation, findCondition(t, updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted)).ObservedGeneration)
}

// TestGatewayStatusWriteIsIdempotent guards the churn the conformance suite
// creates: reconciling an unchanged Gateway must not write status again, or each
// write would re-trigger the reconciler.
func TestGatewayStatusWriteIsIdempotent(t *testing.T) {
	createGatewayClass(t, "test-gw-idempotent", gateway.ControllerName, nil)
	createGateway(t, "test-gw-idempotent", "gw-idempotent")

	reconcileGateway(t, "gw-idempotent")
	reconcileGateway(t, "gw-idempotent")

	settled := getGateway(t, "gw-idempotent")
	reconcileGateway(t, "gw-idempotent")

	assert.Equal(t, settled.ResourceVersion, getGateway(t, "gw-idempotent").ResourceVersion,
		"reconciling an unchanged Gateway must not rewrite it")
}

func findCondition(t *testing.T, conditions []metav1.Condition, conditionType string) *metav1.Condition {
	t.Helper()
	condition := apimeta.FindStatusCondition(conditions, conditionType)
	require.NotNil(t, condition, "no %s condition in %s", conditionType, formatConditions(conditions))
	return condition
}

// getGatewayOrNil returns the Gateway, or an empty one when it is already gone:
// after a successful teardown the object no longer exists.
func getGatewayOrNil(t *testing.T, name string) *gatewayv1.Gateway {
	t.Helper()
	gw := &gatewayv1.Gateway{}
	if err := k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: name}, gw); err != nil {
		return &gatewayv1.Gateway{}
	}
	return gw
}
