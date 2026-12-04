package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// reconcileGatewayFully reconciles twice: the first pass claims the Gateway by
// adding the finalizer and returns, the second writes status.
func reconcileGatewayFully(t *testing.T, name string) {
	t.Helper()
	reconcileGateway(t, name)
	reconcileGateway(t, name)
}

// listenerStatusOf returns the reported status of one listener, or fails.
func listenerStatusOf(t *testing.T, gw *gatewayv1.Gateway, name string) gatewayv1.ListenerStatus {
	t.Helper()
	for i := range gw.Status.Listeners {
		if gw.Status.Listeners[i].Name == gatewayv1.SectionName(name) {
			return gw.Status.Listeners[i]
		}
	}
	require.FailNow(t, "no listener status reported", "listener %q, status %v", name, gw.Status.Listeners)
	return gatewayv1.ListenerStatus{}
}

// The Gateway reports how many routes actually attach to each listener — the
// number operators and the conformance suite read to know a route landed.
func TestListenerAttachedRoutesCount(t *testing.T) {
	createGatewayClass(t, "test-attached", gateway.ControllerName, nil)
	createGateway(t, "test-attached", "attached-gw")

	createRoute(t, "default", "attached-one", types.NamespacedName{Name: "attached-gw"})
	createRoute(t, "default", "attached-two", types.NamespacedName{Name: "attached-gw"})

	// A route in another namespace cannot attach to this listener, so it must
	// not be counted.
	createNamespace(t, "other-tenant", nil)
	createRoute(t, "other-tenant", "attached-foreign", types.NamespacedName{Name: "attached-gw", Namespace: "default"})

	reconcileRoute(t, "default", "attached-one")
	reconcileRoute(t, "default", "attached-two")
	reconcileRoute(t, "other-tenant", "attached-foreign")

	reconcileGatewayFully(t, "attached-gw")

	assert.EqualValues(t, 2, listenerStatusOf(t, getGateway(t, "attached-gw"), "http").AttachedRoutes)
}

// A route whose parentRef names one listener counts only for that listener, and a
// rejected route is never counted.
func TestAttachedRoutesCountPerListener(t *testing.T) {
	createGatewayClass(t, "test-attached-per", gateway.ControllerName, nil)
	gw := createGateway(t, "test-attached-per", "per-gw")
	gw.Spec.Listeners = append(gw.Spec.Listeners, gatewayv1.Listener{
		Name:     "second",
		Protocol: gatewayv1.HTTPProtocolType,
		Port:     8080,
	})
	require.NoError(t, k8sClient.Update(testCtx, gw))

	route := createRoute(t, "default", "pinned", types.NamespacedName{Name: "per-gw"})
	route.Spec.ParentRefs[0].SectionName = ptr.To(gatewayv1.SectionName("second"))
	require.NoError(t, k8sClient.Update(testCtx, route))

	rejected := createRoute(t, "default", "rejected", types.NamespacedName{Name: "per-gw"})
	rejected.Spec.ParentRefs[0].SectionName = ptr.To(gatewayv1.SectionName("absent"))
	require.NoError(t, k8sClient.Update(testCtx, rejected))

	reconcileRoute(t, "default", "pinned")
	reconcileRoute(t, "default", "rejected")
	reconcileGatewayFully(t, "per-gw")

	settled := getGateway(t, "per-gw")
	assert.EqualValues(t, 0, listenerStatusOf(t, settled, "http").AttachedRoutes)
	assert.EqualValues(t, 1, listenerStatusOf(t, settled, "second").AttachedRoutes)
}

// Counting must not thrash: with the same routes, a second reconcile leaves the
// Gateway untouched.
func TestAttachedRoutesCountIsIdempotent(t *testing.T) {
	createGatewayClass(t, "test-attached-idem", gateway.ControllerName, nil)
	createGateway(t, "test-attached-idem", "idem-count-gw")
	createRoute(t, "default", "idem-count-route", types.NamespacedName{Name: "idem-count-gw"})
	reconcileRoute(t, "default", "idem-count-route")

	reconcileGatewayFully(t, "idem-count-gw")
	settled := getGateway(t, "idem-count-gw")

	reconcileGateway(t, "idem-count-gw")

	assert.Equal(t, settled.ResourceVersion, getGateway(t, "idem-count-gw").ResourceVersion,
		"an unchanged count must not rewrite the Gateway")
}

// In a real cluster nothing calls the reconciler by hand: creating a route has to
// re-count the Gateway through the watch, or attachedRoutes reports zero forever.
func TestAttachedRoutesUpdateOnRouteChangeThroughManager(t *testing.T) {
	startTestManager(t,
		newGatewayReconciler(newRecordingProvisioner()).SetupWithManager,
		(&gateway.HTTPRouteReconciler{Client: k8sClient}).SetupWithManager,
	)

	createGatewayClassWithDomain(t, "test-attached-manager", "test-attached-manager-config", "example.com")
	createGateway(t, "test-attached-manager", "manager-gw")
	createRoute(t, "default", "manager-route", types.NamespacedName{Name: "manager-gw"})

	require.Eventually(t, func() bool {
		gw := &gatewayv1.Gateway{}
		if err := k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: "manager-gw"}, gw); err != nil {
			return false
		}
		for i := range gw.Status.Listeners {
			if gw.Status.Listeners[i].Name == "http" {
				return gw.Status.Listeners[i].AttachedRoutes == 1
			}
		}
		return false
	}, waitTimeout, waitInterval, "the Gateway never counted the route")

	// Delete while the manager is still running: once it stops, the finalizer can
	// no longer be released and this Gateway would leak into the cluster-wide
	// assertions of every later test.
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "manager-gw"}}
	require.NoError(t, k8sClient.Delete(testCtx, gw))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: "manager-gw"}, &gatewayv1.Gateway{}))
	}, waitTimeout, waitInterval, "the Gateway was never released by its finalizer")
}
