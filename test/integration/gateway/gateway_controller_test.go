package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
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
	requireCleanup(t, gw)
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
	reconciler := &gateway.GatewayReconciler{Client: k8sClient, Provisioner: gateway.NoopProvisioner{}}
	_, err := reconciler.Reconcile(testCtx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
	require.NoError(t, err, "reconcile Gateway %q", name)
}
