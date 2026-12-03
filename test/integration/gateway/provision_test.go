package gateway_test

import (
	"errors"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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

	createGatewayClassWithDomain(t, "test-provision", "test-provision-config", "example.com")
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

	createGatewayClassWithDomain(t, "test-provision-idempotent", "test-provision-idempotent-config", "example.com")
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

	createGatewayClassWithDomain(t, "test-provision-pair", "test-provision-pair-config", "example.com")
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

	createGatewayClassWithDomain(t, "test-teardown", "test-teardown-config", "example.com")
	createGateway(t, "test-teardown", "teardown")

	reconcileWith(t, reconciler, "teardown")
	reconcileWith(t, reconciler, "teardown")

	gw := getGateway(t, "teardown")
	require.NoError(t, k8sClient.Delete(testCtx, gw), "delete Gateway %q", gw.Name)

	reconcileWith(t, reconciler, "teardown")

	assert.Equal(t, []string{gateway.TunnelName(gw)}, provisioner.deletedTunnels())
	assert.Equal(t, []string{"teardown-default.example.com"}, provisioner.removedHostnames(),
		"teardown must remove the address it published")
	assert.Empty(t, getGatewayOrNil(t, "teardown").Finalizers, "the finalizer must be released once the tunnel is gone")
}

// A Cloudflare outage during teardown must keep the finalizer and retry: dropping
// it would leak the tunnel with no record of its existence.
func TestTeardownKeepsFinalizerWhenCloudflareFails(t *testing.T) {
	provisioner := newRecordingProvisioner()
	provisioner.failDeleteTunnel = errTestCloudflareUnavailable
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-teardown-fail", "test-teardown-fail-config", "example.com")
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
		DefaultProxyImage:          "ghcr.io/cfgwdev/cfgw-proxy:test",
		DefaultProxyReplicas:       1,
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
		client.MatchingLabels(gateway.ConnectorLabels(gw))), "list connector Deployments for %q", gw.Name)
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

// A configured Gateway ends up programmed, with exactly one routable address that
// is also what was written to DNS.
func TestGatewayProgrammedWithAddress(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-address", "test-address-config", "example.com")
	createGateway(t, "test-address", "address")

	reconcileWith(t, reconciler, "address")
	reconcileWith(t, reconciler, "address")

	gw := getGateway(t, "address")

	programmed := findCondition(t, gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
	assert.Equal(t, metav1.ConditionTrue, programmed.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonProgrammed), programmed.Reason)
	assert.Equal(t, gw.Generation, programmed.ObservedGeneration)

	require.Len(t, gw.Status.Addresses, 1)
	assert.Equal(t, "address-default.example.com", gw.Status.Addresses[0].Value)
	require.NotNil(t, gw.Status.Addresses[0].Type)
	assert.Equal(t, gatewayv1.HostnameAddressType, *gw.Status.Addresses[0].Type)

	assert.Equal(t, []string{"address-default.example.com"}, provisioner.writtenHostnames())

	assertOwnedByGateway(t, getDeployment(t, "default", gateway.ProxyName(gw)), gw)
	assertOwnedByGateway(t, getService(t, "default", gateway.ProxyName(gw)), gw)

	for _, listener := range gw.Status.Listeners {
		condition := findCondition(t, listener.Conditions, string(gatewayv1.ListenerConditionProgrammed))
		assert.Equal(t, metav1.ConditionTrue, condition.Status, "listener %q should be programmed", listener.Name)
	}
}

// Without a usable zone nothing may reach DNS or Cloudflare at all, and the
// reason must say why.
func TestGatewayWithoutBaseDomainNotProgrammed(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClass(t, "test-no-domain", gateway.ControllerName, nil)
	createGateway(t, "test-no-domain", "no-domain")

	reconcileWith(t, reconciler, "no-domain")
	reconcileWith(t, reconciler, "no-domain")

	gw := getGateway(t, "no-domain")

	programmed := findCondition(t, gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonAddressNotAssigned), programmed.Reason)
	assert.Contains(t, programmed.Message, "parametersRef")

	assert.Empty(t, gw.Status.Addresses)
	assert.Empty(t, provisioner.writtenHostnames(), "nothing may be published into DNS without a zone")
	assert.Empty(t, provisioner.ensuredTunnels(), "a Gateway that cannot be addressed provisions nothing")
}

// The accepted condition stays true while the Gateway is not programmed: the
// listeners are valid, the infrastructure is what is missing.
func TestGatewayNotProgrammedStillAccepted(t *testing.T) {
	reconciler := newGatewayReconciler(newRecordingProvisioner())

	createGatewayClass(t, "test-accepted-not-programmed", gateway.ControllerName, nil)
	createGateway(t, "test-accepted-not-programmed", "accepted-not-programmed")

	reconcileWith(t, reconciler, "accepted-not-programmed")
	reconcileWith(t, reconciler, "accepted-not-programmed")

	gw := getGateway(t, "accepted-not-programmed")
	assert.Equal(t, metav1.ConditionTrue, findCondition(t, gw.Status.Conditions, string(gatewayv1.GatewayConditionAccepted)).Status)
	assert.Equal(t, metav1.ConditionFalse, findCondition(t, gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)).Status)
}

// Proxy image and replicas come from the GatewayClassConfig when it sets them.
func TestProxySettingsComeFromGatewayClassConfig(t *testing.T) {
	reconciler := newGatewayReconciler(newRecordingProvisioner())

	config := &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "test-proxy-settings-config"},
		Spec: cfgwv1.GatewayClassConfigSpec{
			BaseDomain:    "example.com",
			ProxyImage:    "ghcr.io/cfgwdev/cfgw-proxy:from-config",
			ProxyReplicas: ptr.To(int32(3)),
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, config), "create GatewayClassConfig %q", config.Name)
	requireCleanup(t, config)

	createGatewayClass(t, "test-proxy-settings", gateway.ControllerName, &gatewayv1.ParametersReference{
		Group: controllerGroup,
		Kind:  "GatewayClassConfig",
		Name:  config.Name,
	})
	createGateway(t, "test-proxy-settings", "proxy-settings")

	reconcileWith(t, reconciler, "proxy-settings")
	reconcileWith(t, reconciler, "proxy-settings")

	gw := getGateway(t, "proxy-settings")
	deployment := getDeployment(t, "default", gateway.ProxyName(gw))
	assert.Equal(t, "ghcr.io/cfgwdev/cfgw-proxy:from-config", deployment.Spec.Template.Spec.Containers[0].Image)
	require.NotNil(t, deployment.Spec.Replicas)
	assert.Equal(t, int32(3), *deployment.Spec.Replicas)
}

func createGatewayClassWithDomain(t *testing.T, className string, configName string, baseDomain string) *gatewayv1.GatewayClass {
	t.Helper()
	config := &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: configName},
		Spec:       cfgwv1.GatewayClassConfigSpec{BaseDomain: baseDomain},
	}
	require.NoError(t, k8sClient.Create(testCtx, config), "create GatewayClassConfig %q", configName)
	requireCleanup(t, config)

	return createGatewayClass(t, className, gateway.ControllerName, &gatewayv1.ParametersReference{
		Group: controllerGroup,
		Kind:  "GatewayClassConfig",
		Name:  configName,
	})
}

func getService(t *testing.T, namespace string, name string) *corev1.Service {
	t.Helper()
	service := &corev1.Service{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Namespace: namespace, Name: name}, service), "get Service %q", name)
	return service
}

// The sweep is the safety net for a crash between "Gateway gone" and "finalizer
// ran": it removes tunnels nothing claims, and never touches a name outside this
// controller's prefix.
func TestOrphanSweepDeletesOnlyUnownedTunnels(t *testing.T) {
	provisioner := newRecordingProvisioner()
	provisioner.tunnelList = []gateway.TunnelRef{
		{ID: "1", Name: "cfgw-gw-default-live"},
		{ID: "2", Name: "cfgw-gw-default-gone"},
		{ID: "3", Name: "someone-elses-tunnel"},
	}
	sweeper := &gateway.OrphanSweeper{Client: k8sClient, Provisioner: provisioner}

	createGatewayClassWithDomain(t, "test-sweep", "test-sweep-config", "example.com")
	createGateway(t, "test-sweep", "live")

	require.NoError(t, sweeper.Sweep(testCtx))

	assert.Equal(t, []string{"cfgw-gw-default-gone"}, provisioner.deletedTunnels())
}

// A Gateway on another implementation's GatewayClass is not ours, so its tunnel
// is not live for us.
func TestOrphanSweepIgnoresForeignGatewayTunnels(t *testing.T) {
	provisioner := newRecordingProvisioner()
	provisioner.tunnelList = []gateway.TunnelRef{{ID: "1", Name: "cfgw-gw-default-foreign"}}
	sweeper := &gateway.OrphanSweeper{Client: k8sClient, Provisioner: provisioner}

	createGatewayClass(t, "test-sweep-foreign", "example.com/other", nil)
	createGateway(t, "test-sweep-foreign", "foreign")

	require.NoError(t, sweeper.Sweep(testCtx))

	assert.Equal(t, []string{"cfgw-gw-default-foreign"}, provisioner.deletedTunnels())
}

// A programmed Gateway's published hostname must be reported live, or the sweep
// would delete the DNS record of a Gateway that is serving traffic.
func TestOrphanSweepKeepsLiveHostnames(t *testing.T) {
	provisioner := newRecordingProvisioner()
	sweeper := &gateway.OrphanSweeper{Client: k8sClient, Provisioner: provisioner}

	createGatewayClassWithDomain(t, "test-sweep-dns", "test-sweep-dns-config", "example.com")
	createGateway(t, "test-sweep-dns", "swept")

	reconciler := newGatewayReconciler(provisioner)
	reconcileWith(t, reconciler, "swept")
	reconcileWith(t, reconciler, "swept")

	require.NoError(t, sweeper.Sweep(testCtx))

	assert.Equal(t, []string{"swept-default.example.com"}, provisioner.swept())
}
