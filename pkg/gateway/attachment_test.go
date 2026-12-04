package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
)

func testGateway(listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "infra"},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "cfgw", Listeners: listeners},
	}
}

func httpListener(name string, hostname *string, allowed *gatewayv1.AllowedRoutes) gatewayv1.Listener {
	listener := gatewayv1.Listener{
		Name:          gatewayv1.SectionName(name),
		Protocol:      gatewayv1.HTTPProtocolType,
		Port:          80,
		AllowedRoutes: allowed,
	}
	if hostname != nil {
		listener.Hostname = ptr.To(gatewayv1.Hostname(*hostname))
	}
	return listener
}

func testRoute(namespace string, hostnames ...string) *gatewayv1.HTTPRoute {
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: namespace},
	}
	for _, hostname := range hostnames {
		route.Spec.Hostnames = append(route.Spec.Hostnames, gatewayv1.Hostname(hostname))
	}
	return route
}

func namespaceWithLabels(name string, labels map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func sameNamespaceOnly() *gatewayv1.AllowedRoutes {
	return &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromSame)},
	}
}

// A listener that allows routes from its own namespace only must reject a route
// in another namespace, or a tenant could attach to a listener that never opted
// into serving them.
func TestNamespaceFromSameRejectsOtherNamespace(t *testing.T) {
	gw := testGateway(httpListener("http", nil, sameNamespaceOnly()))

	assert.False(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], testRoute("tenant-a"), namespaceWithLabels("tenant-a", nil)))
	assert.True(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], testRoute("infra"), namespaceWithLabels("infra", nil)))
}

func TestNamespaceFromSelectorMatchesLabels(t *testing.T) {
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "edge"}}
	gw := testGateway(httpListener("http", nil, &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{
			From:     ptr.To(gatewayv1.NamespacesFromSelector),
			Selector: selector,
		},
	}))

	matching := testRoute("team-edge")
	assert.True(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], matching, namespaceWithLabels("team-edge", map[string]string{"team": "edge"})))
	assert.False(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], matching, namespaceWithLabels("team-edge", map[string]string{"team": "data"})))
	assert.False(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], matching, nil),
		"a namespace that cannot be read is not allowed, never assumed to match")
}

// The listener hostname bounds what a route may serve. A wildcard listener
// accepts a specific route hostname inside it and rejects anything outside.
func TestHostnameIntersectionWildcard(t *testing.T) {
	listener := httpListener("wildcard", ptr.To("*.example.com"), nil)

	matched, ok := gateway.IntersectingHostnames(listener, testRoute("infra", "a.example.com"))
	assert.True(t, ok)
	assert.Equal(t, []string{"a.example.com"}, matched, "the narrower of the two names is what gets served")

	matched, ok = gateway.IntersectingHostnames(listener, testRoute("infra", "b.other.com"))
	assert.False(t, ok)
	assert.Empty(t, matched)

	// A wildcard does not match its own parent domain.
	_, ok = gateway.IntersectingHostnames(listener, testRoute("infra", "example.com"))
	assert.False(t, ok)
}

func TestHostnameIntersectionExact(t *testing.T) {
	listener := httpListener("exact", ptr.To("a.example.com"), nil)

	matched, ok := gateway.IntersectingHostnames(listener, testRoute("infra", "a.example.com", "b.example.com"))
	assert.True(t, ok)
	assert.Equal(t, []string{"a.example.com"}, matched)

	// A route wildcard narrower than an exact listener hostname still serves the
	// listener's name, not the wildcard, because the listener is the boundary.
	matched, ok = gateway.IntersectingHostnames(listener, testRoute("infra", "*.example.com"))
	assert.True(t, ok)
	assert.Equal(t, []string{"a.example.com"}, matched)
}

// A route that names no hostname serves whatever the listener serves.
func TestNoRouteHostnamesInheritsListener(t *testing.T) {
	listener := httpListener("exact", ptr.To("edge.example.com"), nil)

	matched, ok := gateway.IntersectingHostnames(listener, testRoute("infra"))
	assert.True(t, ok)
	assert.Equal(t, []string{"edge.example.com"}, matched)

	// A listener with no hostname serves every name the route declares.
	matched, ok = gateway.IntersectingHostnames(httpListener("open", nil, nil), testRoute("infra", "shop.example.com"))
	assert.True(t, ok)
	assert.Equal(t, []string{"shop.example.com"}, matched)

	matched, ok = gateway.IntersectingHostnames(httpListener("open", nil, nil), testRoute("infra"))
	assert.True(t, ok)
	assert.Empty(t, matched, "nothing specific to serve, but not a mismatch")
}

func TestKindNotAllowedByListener(t *testing.T) {
	gw := testGateway(httpListener("http", nil, &gatewayv1.AllowedRoutes{
		Kinds: []gatewayv1.RouteGroupKind{{Kind: "GRPCRoute"}},
	}))

	assert.False(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], testRoute("infra"), namespaceWithLabels("infra", nil)))

	gw = testGateway(httpListener("http", nil, &gatewayv1.AllowedRoutes{
		Kinds: []gatewayv1.RouteGroupKind{{Kind: "HTTPRoute"}},
	}))
	assert.True(t, gateway.RouteAllowedByListener(gw, gw.Spec.Listeners[0], testRoute("infra"), namespaceWithLabels("infra", nil)))
}

// A parentRef may select one listener by name; the others must not attach.
func TestAttachedListenersHonoursSectionName(t *testing.T) {
	gw := testGateway(
		httpListener("public", ptr.To("edge.example.com"), nil),
		httpListener("internal", ptr.To("internal.example.com"), nil),
	)
	route := testRoute("infra", "edge.example.com")

	all := gateway.AttachedListeners(gw, route, namespaceWithLabels("infra", nil), nil)
	assert.Len(t, all, 1, "only the listener whose hostname matches serves the route")

	selected := gateway.AttachedListeners(gw, route, namespaceWithLabels("infra", nil), &gatewayv1.ParentReference{
		SectionName: ptr.To(gatewayv1.SectionName("internal")),
	})
	assert.Empty(t, selected, "the selected listener does not serve this hostname")
}

// A route in a disallowed namespace attaches nowhere, even where its hostname
// would otherwise match.
func TestAttachedListenersRequiresNamespacePermission(t *testing.T) {
	gw := testGateway(httpListener("public", ptr.To("edge.example.com"), sameNamespaceOnly()))

	assert.Empty(t, gateway.AttachedListeners(gw, testRoute("tenant-a", "edge.example.com"), namespaceWithLabels("tenant-a", nil), nil))
	assert.Len(t, gateway.AttachedListeners(gw, testRoute("infra", "edge.example.com"), namespaceWithLabels("infra", nil), nil), 1)
}

// A wildcard listener and a route that declares the same wildcard cover exactly
// the same names. Translating an Ingress `host: "*.example.com"` to an HTTPRoute
// produces this pair, so rejecting it would break the migration path.
func TestIdenticalWildcardsIntersect(t *testing.T) {
	gw := testGateway(httpListener("http", ptr.To("*.example.com"), nil))
	route := testRoute("infra", "*.example.com")

	names, ok := gateway.IntersectingHostnames(gw.Spec.Listeners[0], route)
	assert.True(t, ok)
	assert.Equal(t, []string{"*.example.com"}, names)
	assert.Len(t, gateway.AttachedListeners(gw, route, namespaceWithLabels("infra", nil), nil), 1)
}

// A route wildcard nested under the listener wildcard still narrows.
func TestNestedWildcardsIntersectOnTheNarrower(t *testing.T) {
	gw := testGateway(httpListener("http", ptr.To("*.example.com"), nil))
	route := testRoute("infra", "*.shop.example.com")

	names, ok := gateway.IntersectingHostnames(gw.Spec.Listeners[0], route)
	assert.True(t, ok)
	assert.Equal(t, []string{"*.shop.example.com"}, names)
}

// A listener this controller cannot serve must not accept routes: otherwise the
// Gateway reports the listener unsupported while its route reports Accepted, its
// attachedRoutes count is non-zero and its hostname reaches DNS.
func TestRouteDoesNotAttachToRejectedListener(t *testing.T) {
	passthrough := gatewayv1.Listener{
		Name:     gatewayv1.SectionName("tls"),
		Protocol: gatewayv1.TLSProtocolType,
		Port:     443,
		TLS:      &gatewayv1.GatewayTLSConfig{Mode: ptr.To(gatewayv1.TLSModePassthrough)},
	}
	gw := testGateway(passthrough)
	route := testRoute("infra")

	assert.Empty(t, gateway.AttachedListeners(gw, route, namespaceWithLabels("infra", nil), nil))
}
