package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestProxyDeploymentOwnedAndNamed(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")
	gw.UID = "gateway-uid"

	deployment := gateway.ProxyDeployment(gw, "ghcr.io/cfgwdev/cfgw-proxy:1", 2)

	assert.Equal(t, gateway.ProxyName(gw), deployment.Name)
	assert.Equal(t, "team-a", deployment.Namespace)
	assert.Equal(t, gateway.ProxyLabels(gw), deployment.Spec.Selector.MatchLabels)
	assert.Equal(t, gateway.ProxyLabels(gw), deployment.Spec.Template.Labels)
	require.Len(t, deployment.OwnerReferences, 1)
	assert.Equal(t, gw.UID, deployment.OwnerReferences[0].UID)

	require.NotNil(t, deployment.Spec.Replicas)
	assert.Equal(t, int32(2), *deployment.Spec.Replicas)

	require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
	container := deployment.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "ghcr.io/cfgwdev/cfgw-proxy:1", container.Image)
	require.NotEmpty(t, container.Ports)
	assert.Equal(t, int32(8080), container.Ports[0].ContainerPort)
	assert.NotNil(t, container.ReadinessProbe, "a data plane pod without a readiness probe reports ready before it can serve")
}

func TestProxyServiceOwnedAndNamed(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")
	gw.UID = "gateway-uid"

	service := gateway.ProxyService(gw)

	assert.Equal(t, gateway.ProxyName(gw), service.Name)
	assert.Equal(t, gateway.ProxyLabels(gw), service.Spec.Selector)
	require.NotEmpty(t, service.Spec.Ports)
	assert.Equal(t, int32(8080), service.Spec.Ports[0].Port)
	require.Len(t, service.OwnerReferences, 1)
	assert.Equal(t, gw.UID, service.OwnerReferences[0].UID)
}

// The tunnel target must be the proxy Service in the Gateway's own namespace, on
// the port the proxy listens on.
func TestProxyServiceFQDN(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")

	assert.Equal(t, "http://cfgw-proxy-edge.team-a.svc.cluster.local:8080", gateway.ProxyServiceFQDN(gw, "cluster.local"))
}

// Connector and proxy live in the same namespace and share the Gateway's
// identity, so their selectors must still be distinguishable.
func TestConnectorAndProxyLabelsDiffer(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")

	assert.NotEqual(t, gateway.ConnectorLabels(gw), gateway.ProxyLabels(gw))
	assert.Equal(t, "edge", gateway.ProxyLabels(gw)[gateway.LabelGatewayName])
	assert.Equal(t, "team-a", gateway.ProxyLabels(gw)[gateway.LabelGatewayNamespace])
	assert.Equal(t, gateway.ProxyLabels(gw), gateway.ProxyService(gw).Spec.Selector)
}

func TestGatewayAddressHostname(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")

	assert.Equal(t, "edge-team-a.example.com", gateway.GatewayAddressHostname(gw, "example.com"))
}

func TestGatewayAddressHostnameIsLowercase(t *testing.T) {
	gw := gatewayFixture("Team-A", "Edge")

	assert.Equal(t, "edge-team-a.example.com", gateway.GatewayAddressHostname(gw, "example.com"))
}

func gatewayFixture(namespace string, name string) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "class",
			Listeners: []gatewayv1.Listener{{
				Name:     "http",
				Protocol: gatewayv1.HTTPProtocolType,
				Port:     80,
			}},
		},
	}
}

// The proxy is a real binary that needs to know which table to watch, and it runs
// under its own identity so the chart's controller permissions are not handed to
// a pod serving traffic.
func TestProxyDeploymentUsesRealImageAndArgs(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")
	gw.UID = "gateway-uid"

	deployment := gateway.ProxyDeployment(gw, "ghcr.io/cfgwdev/cfgw-proxy:v0", 1)

	require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
	container := deployment.Spec.Template.Spec.Containers[0]

	assert.Contains(t, container.Args, "--route-table-namespace=team-a")
	assert.Contains(t, container.Args, "--route-table-name="+gateway.RouteTableName(gw))
	assert.Equal(t, gateway.ProxyName(gw), deployment.Spec.Template.Spec.ServiceAccountName,
		"the proxy reads a namespaced object, so it gets its own ServiceAccount")
}

// Readiness must mean "there is something to serve": the process being up is not
// enough, because a proxy without a table answers 404 for every request.
func TestProxyReadinessReflectsTheLoadedTable(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")

	container := gateway.ProxyDeployment(gw, "ghcr.io/cfgwdev/cfgw-proxy:v0", 1).Spec.Template.Spec.Containers[0]

	require.NotNil(t, container.ReadinessProbe)
	require.NotNil(t, container.ReadinessProbe.HTTPGet, "readiness must be the proxy's /readyz, not a bare TCP connect")
	assert.Equal(t, "/readyz", container.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromString("admin"), container.ReadinessProbe.HTTPGet.Port)

	require.NotNil(t, container.LivenessProbe)
	require.NotNil(t, container.LivenessProbe.HTTPGet)
	assert.Equal(t, "/healthz", container.LivenessProbe.HTTPGet.Path)

	var adminExposed bool
	for _, port := range container.Ports {
		if port.Name == "admin" && port.ContainerPort == 8081 {
			adminExposed = true
		}
	}
	assert.True(t, adminExposed, "the probe port has to be exposed by the container")
}

func TestProxyServiceAccountOwnedAndNamed(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")
	gw.UID = "gateway-uid"

	account := gateway.ProxyServiceAccount(gw)

	assert.Equal(t, gateway.ProxyName(gw), account.Name)
	assert.Equal(t, "team-a", account.Namespace)
	require.Len(t, account.OwnerReferences, 1)
	assert.Equal(t, gw.UID, account.OwnerReferences[0].UID)
}

func TestProxyRoleBindingGrantsRouteTableReads(t *testing.T) {
	gw := gatewayFixture("team-a", "edge")
	gw.UID = "gateway-uid"

	binding := gateway.ProxyRoleBinding(gw)

	assert.Equal(t, gateway.ProxyName(gw), binding.Name)
	assert.Equal(t, gateway.ProxyClusterRoleName, binding.RoleRef.Name)
	assert.Equal(t, "ClusterRole", binding.RoleRef.Kind)
	require.Len(t, binding.Subjects, 1)
	assert.Equal(t, gateway.ProxyName(gw), binding.Subjects[0].Name)
	assert.Equal(t, "team-a", binding.Subjects[0].Namespace)
	assert.Equal(t, "ServiceAccount", binding.Subjects[0].Kind)
	require.Len(t, binding.OwnerReferences, 1)
	assert.Equal(t, gw.UID, binding.OwnerReferences[0].UID)
}
