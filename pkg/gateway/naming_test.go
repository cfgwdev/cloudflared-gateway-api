package gateway_test

import (
	"strings"
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestTunnelName(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "edge"}}
	assert.Regexp(t, `^cfgw-gw-[0-9a-f]{6}-team-a-edge-[0-9a-f]{8}$`, gateway.TunnelName(gw))
	assert.Equal(t, gateway.TunnelName(gw), gateway.TunnelName(gw.DeepCopy()))
}

// Two Gateways in one namespace must never share a composed name, or they would
// fight over one Deployment, one Secret and one tunnel.
func TestResourceNamesAreUniquePerGateway(t *testing.T) {
	a := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}
	b := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "b"}}

	assert.NotEqual(t, gateway.ConnectorName(a), gateway.ConnectorName(b))
	assert.NotEqual(t, gateway.ProxyName(a), gateway.ProxyName(b))
	assert.NotEqual(t, gateway.TokenSecretName(a), gateway.TokenSecretName(b))
	assert.NotEqual(t, gateway.TunnelName(a), gateway.TunnelName(b))
}

// A long Gateway name must be truncated deterministically, never produce an
// invalid DNS-1123 label.
func TestNamesStayWithinDNS1123(t *testing.T) {
	long := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Namespace: "a-very-long-namespace-name",
		Name:      strings.Repeat("x", 60),
	}}

	for _, n := range []string{gateway.ConnectorName(long), gateway.ProxyName(long), gateway.TokenSecretName(long), gateway.TunnelName(long)} {
		assert.LessOrEqual(t, len(n), 63, "name %q exceeds the DNS-1123 label limit", n)
		assert.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, n)
	}
}

// Truncation must be stable: the same Gateway always yields the same names, or
// every reconcile would orphan the objects the previous one created.
func TestTruncatedNamesAreStableAndDistinct(t *testing.T) {
	long := func(name string) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
			Namespace: "a-very-long-namespace-name",
			Name:      name,
		}}
	}

	one, two := long(strings.Repeat("x", 60)), long(strings.Repeat("x", 59)+"y")

	assert.Equal(t, gateway.ConnectorName(one), gateway.ConnectorName(one.DeepCopy()))
	assert.NotEqual(t, gateway.ConnectorName(one), gateway.ConnectorName(two),
		"two Gateways whose names differ only past the truncation point must not collide")
}

// Objects that live in the Gateway's namespace carry its labels, so a later
// task can select exactly this Gateway's resources.
func TestGatewayLabelsIdentifyTheGateway(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "edge"}}
	labels := gateway.GatewayLabels(gw)

	assert.Equal(t, "edge", labels[gateway.LabelGatewayName])
	assert.Equal(t, "team-a", labels[gateway.LabelGatewayNamespace])
	assert.Contains(t, labels, gateway.LabelManagedBy)
}

// A namespace and a name are joined by '-', which is legal inside both, so the
// same composed string can come from two different Gateways. Tunnels live in the
// Cloudflare account, not in a namespace, so such a pair must not share one.
func TestTunnelNamesDoNotCollideAcrossNamespaces(t *testing.T) {
	a := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "edge"}}
	b := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "a-edge"}}

	assert.NotEqual(t, gateway.TunnelName(a), gateway.TunnelName(b))
}

// A Gateway name is a DNS-1123 subdomain, so a dot is legal in it while being
// illegal in a Service name. The derived objects must stay valid, and must not
// collide with the dotless spelling of the same name.
func TestDottedGatewayNamesProduceValidNames(t *testing.T) {
	dotted := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "my.gw"}}
	plain := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "my-gw"}}

	for _, n := range []string{
		gateway.ConnectorName(dotted),
		gateway.ProxyName(dotted),
		gateway.TokenSecretName(dotted),
		gateway.TunnelName(dotted),
		strings.SplitN(gateway.GatewayAddressHostname(dotted, "example.com"), ".", 2)[0],
	} {
		assert.NotContains(t, n, ".", "only the base domain may contain a dot")
	}

	assert.NotEqual(t, gateway.ProxyName(dotted), gateway.ProxyName(plain))
	assert.NotEqual(t, gateway.GatewayAddressHostname(dotted, "example.com"), gateway.GatewayAddressHostname(plain, "example.com"))
}

// 253 characters is the longest legal Gateway name; the address label has no
// equivalent budget, so it must be bounded too.
func TestLongGatewayNamesStayValidEverywhere(t *testing.T) {
	long := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Namespace: strings.Repeat("n", 63),
		Name:      strings.Repeat("x", 253),
	}}

	for _, n := range []string{gateway.ConnectorName(long), gateway.ProxyName(long), gateway.TokenSecretName(long), gateway.TunnelName(long)} {
		assert.LessOrEqual(t, len(n), 63)
		assert.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, n)
	}

	label := strings.SplitN(gateway.GatewayAddressHostname(long, "example.com"), ".", 2)[0]
	assert.LessOrEqual(t, len(label), 63, "the address label must be a valid DNS-1123 label")

	labels := gateway.GatewayLabels(long)
	assert.LessOrEqual(t, len(labels[gateway.LabelGatewayName]), 63, "a label value is capped at 63 characters")
	assert.LessOrEqual(t, len(labels[gateway.LabelGatewayNamespace]), 63)
}
