package gateway_test

import (
	"errors"
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The core lifecycle: a claimed Gateway gets a tunnel, a connector Deployment and
// a token Secret, all in its own namespace and owned by it, plus a catch-all
// pointing at its proxy.
func TestProvisionCreatesTunnelAndConnector(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-provision", gateway.ControllerName, nil)
	createGateway(t, "test-provision", "provision")

	reconcileWith(t, reconciler, "provision")
	reconcileWith(t, reconciler, "provision")

	gw := getGateway(t, "provision")
	require.Equal(t, []string{gateway.TunnelName(gw)}, provisioner.ensuredTunnels())

	assert.Equal(t, "tunnel-id-"+gateway.TunnelName(gw), gw.Annotations[gateway.TunnelIDAnnotation],
		"the tunnel id is recorded so teardown never re-lists by name")

	deployment := getDeployment(t, gw.Namespace, gateway.ConnectorName(gw))
	assertOwnedByGateway(t, deployment, gw)

	secret := getSecret(t, gw.Namespace, gateway.TokenSecretName(gw))
	assertOwnedByGateway(t, secret, gw)
	assert.Equal(t, "token-of-"+gateway.TunnelName(gw), string(secret.Data["tunnel-token"]))
	assert.Equal(t, gateway.TokenSecretName(gw), deployment.Spec.Template.Spec.Containers[0].Env[0].ValueFrom.SecretKeyRef.Name)

	require.NotEmpty(t, provisioner.catchAllTargets())
	assert.Equal(t, gateway.ProxyServiceFQDN(gw, "cluster.local"), provisioner.catchAllTargets()[0])
}

// Reconcile must be idempotent: a second pass over an unchanged Gateway creates
// no second connector and does not rewrite the existing one.
func TestProvisionIsIdempotent(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-provision-idempotent", gateway.ControllerName, nil)
	createGateway(t, "test-provision-idempotent", "provision-idempotent")

	reconcileWith(t, reconciler, "provision-idempotent")
	reconcileWith(t, reconciler, "provision-idempotent")

	gw := getGateway(t, "provision-idempotent")
	assert.Len(t, listConnectorDeployments(t, gw), 1, "a second reconcile must not create a second connector")

	settled := getDeployment(t, gw.Namespace, gateway.ConnectorName(gw))
	reconcileWith(t, reconciler, "provision-idempotent")

	assert.Equal(t, settled.ResourceVersion, getDeployment(t, gw.Namespace, gateway.ConnectorName(gw)).ResourceVersion,
		"an unchanged connector must not be rewritten")
}

// Two Gateways in one namespace must not fight over one Deployment, Secret or
// tunnel.
func TestProvisionTwoGatewaysDoNotCollide(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-provision-pair", gateway.ControllerName, nil)
	createGateway(t, "test-provision-pair", "pair-a")
	createGateway(t, "test-provision-pair", "pair-b")

	reconcileWith(t, reconciler, "pair-a")
	reconcileWith(t, reconciler, "pair-a")
	reconcileWith(t, reconciler, "pair-b")
	reconcileWith(t, reconciler, "pair-b")

	a := getGateway(t, "pair-a")
	b := getGateway(t, "pair-b")

	assert.NotEqual(t, gateway.ConnectorName(a), gateway.ConnectorName(b))
	assert.NotEqual(t, gateway.TunnelName(a), gateway.TunnelName(b))
	assert.NotEqual(t, gateway.TokenSecretName(a), gateway.TokenSecretName(b))

	assertOwnedByGateway(t, getDeployment(t, a.Namespace, gateway.ConnectorName(a)), a)
	assertOwnedByGateway(t, getDeployment(t, b.Namespace, gateway.ConnectorName(b)), b)
	assert.NotEqual(t,
		getDeployment(t, a.Namespace, gateway.ConnectorName(a)).Spec.Selector.MatchLabels,
		getDeployment(t, b.Namespace, gateway.ConnectorName(b)).Spec.Selector.MatchLabels,
		"two connectors must not share a selector")
}

// Teardown removes the remote state before the finalizer is released, which is
// the only thing stopping Kubernetes from garbage collecting the in-cluster
// objects while the tunnel still exists.
func TestTeardownDeletesRemoteStateBeforeFinalizer(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-teardown", gateway.ControllerName, nil)
	createGateway(t, "test-teardown", "teardown")

	reconcileWith(t, reconciler, "teardown")
	reconcileWith(t, reconciler, "teardown")

	gw := getGateway(t, "teardown")
	require.NoError(t, k8sClient.Delete(testCtx, gw), "delete Gateway %q", gw.Name)

	reconcileWith(t, reconciler, "teardown")

	assert.Equal(t, []string{gateway.TunnelName(gw)}, provisioner.deletedTunnels())
	assert.Empty(t, getGatewayOrNil(t, "teardown").Finalizers, "the finalizer must be released once the tunnel is gone")
}

// A Cloudflare outage during teardown must keep the finalizer and retry: dropping
// it would leak the tunnel with no record of its existence.
func TestTeardownKeepsFinalizerWhenCloudflareFails(t *testing.T) {
	provisioner := newRecordingProvisioner()
	provisioner.failDeleteTunnel = errTestCloudflareUnavailable
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-teardown-fail", gateway.ControllerName, nil)
	createGateway(t, "test-teardown-fail", "teardown-fail")

	reconcileWith(t, reconciler, "teardown-fail")
	reconcileWith(t, reconciler, "teardown-fail")

	gw := getGateway(t, "teardown-fail")
	require.Contains(t, gw.Finalizers, gateway.Finalizer)
	require.NoError(t, k8sClient.Delete(testCtx, gw), "delete Gateway %q", gw.Name)

	_, err := reconciler.Reconcile(testCtx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}})
	require.Error(t, err, "a failed teardown must be reported so the request is retried")

	assert.Contains(t, getGateway(t, "teardown-fail").Finalizers, gateway.Finalizer,
		"the finalizer must survive a failed teardown")
	assert.Empty(t, provisioner.deletedTunnels(), "a failed delete must not be recorded as done")
}

var errTestCloudflareUnavailable = errors.New("cloudflare is unavailable")

func newGatewayReconciler(provisioner gateway.CloudflareProvisioner) *gateway.GatewayReconciler {
	return &gateway.GatewayReconciler{
		Client:                     k8sClient,
		Provisioner:                provisioner,
		ClusterDomain:              "cluster.local",
		CloudflaredImage:           "ghcr.io/cfgwdev/cloudflared:test",
		CloudflaredImagePullPolicy: "IfNotPresent",
		CloudflaredProtocol:        "auto",
		CloudflaredReplicas:        1,
	}
}

func reconcileWith(t *testing.T, reconciler *gateway.GatewayReconciler, name string) {
	t.Helper()
	_, err := reconciler.Reconcile(testCtx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
	require.NoError(t, err, "reconcile Gateway %q", name)
}

func getDeployment(t *testing.T, namespace string, name string) *appsv1.Deployment {
	t.Helper()
	deployment := &appsv1.Deployment{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Namespace: namespace, Name: name}, deployment), "get Deployment %q", name)
	return deployment
}

func getSecret(t *testing.T, namespace string, name string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Namespace: namespace, Name: name}, secret), "get Secret %q", name)
	return secret
}

func listConnectorDeployments(t *testing.T, gw *gatewayv1.Gateway) []appsv1.Deployment {
	t.Helper()
	deployments := &appsv1.DeploymentList{}
	require.NoError(t, k8sClient.List(testCtx, deployments,
		client.InNamespace(gw.Namespace),
		client.MatchingLabels(gateway.GatewayLabels(gw))), "list connector Deployments for %q", gw.Name)
	return deployments.Items
}

func assertOwnedByGateway(t *testing.T, obj client.Object, gw *gatewayv1.Gateway) {
	t.Helper()
	controller := metav1.GetControllerOf(obj)
	require.NotNil(t, controller, "%T %s has no controller owner reference", obj, obj.GetName())
	assert.Equal(t, gw.UID, controller.UID, "%T %s is not owned by Gateway %s", obj, obj.GetName(), gw.Name)
	assert.Equal(t, "Gateway", controller.Kind)
}

// requireGatewayCleanup deletes a Gateway at the end of a test even when it still
// carries the teardown finalizer, which would otherwise keep it Terminating
// forever with no controller left to release it.
func requireGatewayCleanup(t *testing.T, gw *gatewayv1.Gateway) {
	t.Helper()
	t.Cleanup(func() {
		current := &gatewayv1.Gateway{}
		err := k8sClient.Get(testCtx, types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}, current)
		if err != nil {
			return
		}
		current.Finalizers = nil
		_ = k8sClient.Update(testCtx, current)
		_ = client.IgnoreNotFound(k8sClient.Delete(testCtx, current))
	})
}
