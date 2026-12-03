package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
