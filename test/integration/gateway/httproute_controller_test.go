package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
)

// createRoute creates an HTTPRoute in ns with refs pointing at name (assumed to
// be a Gateway in gatewayNs), and registers its cleanup.
func createRoute(t *testing.T, namespace string, name string, gatewayRef types.NamespacedName, hostnames ...string) *gatewayv1.HTTPRoute {
	t.Helper()

	ref := gatewayv1.ParentReference{Name: gatewayv1.ObjectName(gatewayRef.Name)}
	if gatewayRef.Namespace != "" {
		ref.Namespace = ptr.To(gatewayv1.Namespace(gatewayRef.Namespace))
	}

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Name: "app",
							Port: ptr.To(gatewayv1.PortNumber(80)),
						},
					},
				}},
			}},
		},
	}
	for _, hostname := range hostnames {
		route.Spec.Hostnames = append(route.Spec.Hostnames, gatewayv1.Hostname(hostname))
	}

	require.NoError(t, k8sClient.Create(testCtx, route), "create HTTPRoute %s/%s", namespace, name)
	requireCleanup(t, route)
	return route
}

func getRoute(t *testing.T, namespace string, name string) *gatewayv1.HTTPRoute {
	t.Helper()
	route := &gatewayv1.HTTPRoute{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Namespace: namespace, Name: name}, route), "get HTTPRoute %s/%s", namespace, name)
	return route
}

func reconcileRoute(t *testing.T, namespace string, name string) {
	t.Helper()
	reconciler := &gateway.HTTPRouteReconciler{Client: k8sClient}
	_, err := reconciler.Reconcile(testCtx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}})
	require.NoError(t, err, "reconcile HTTPRoute %s/%s", namespace, name)
}

// ourParentStatus returns the status entry this controller owns, which is the
// only one it may ever write.
func ourParentStatus(t *testing.T, route *gatewayv1.HTTPRoute) gatewayv1.RouteParentStatus {
	t.Helper()
	for _, parent := range route.Status.Parents {
		if parent.ControllerName == gateway.ControllerName {
			return parent
		}
	}
	require.FailNow(t, "no RouteParentStatus for this controller", "parents: %v", route.Status.Parents)
	return gatewayv1.RouteParentStatus{}
}

func routeCondition(t *testing.T, parent gatewayv1.RouteParentStatus, conditionType gatewayv1.RouteConditionType) *metav1.Condition {
	t.Helper()
	return findCondition(t, parent.Conditions, string(conditionType))
}

func createNamespace(t *testing.T, name string, labels map[string]string) *corev1.Namespace {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	require.NoError(t, k8sClient.Create(testCtx, ns), "create Namespace %q", name)
	requireCleanup(t, ns)
	return ns
}

// A route whose parentRef points at a Gateway of our class attaches to its
// listener and is accepted.
func TestRouteAcceptedOnMatchingGateway(t *testing.T) {
	createGatewayClass(t, "test-route-accepted", gateway.ControllerName, nil)
	createGateway(t, "test-route-accepted", "route-gw")
	createRoute(t, "default", "shop", types.NamespacedName{Name: "route-gw"})

	reconcileRoute(t, "default", "shop")

	accepted := routeCondition(t, ourParentStatus(t, getRoute(t, "default", "shop")), gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonAccepted), accepted.Reason)
	assert.Equal(t, getRoute(t, "default", "shop").Generation, accepted.ObservedGeneration)
}

// A listener that only allows routes from its own namespaces rejects a route
// that lives in another one, with the documented reason.
func TestRouteNotAllowedByListeners(t *testing.T) {
	createGatewayClass(t, "test-route-ns", gateway.ControllerName, nil)
	gw := createGateway(t, "test-route-ns", "ns-gw")
	gw.Spec.Listeners[0].AllowedRoutes = &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromSame)},
	}
	require.NoError(t, k8sClient.Update(testCtx, gw))

	createNamespace(t, "tenant-a", nil)
	createRoute(t, "tenant-a", "tenant-shop", types.NamespacedName{Name: "ns-gw", Namespace: "default"})

	reconcileRoute(t, "tenant-a", "tenant-shop")

	accepted := routeCondition(t, ourParentStatus(t, getRoute(t, "tenant-a", "tenant-shop")), gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonNotAllowedByListeners), accepted.Reason)
}

// A route hostname that no listener hostname covers attaches nowhere, and the
// reason says so rather than pretending the parent is missing.
func TestRouteNoMatchingListenerHostname(t *testing.T) {
	createGatewayClass(t, "test-route-host", gateway.ControllerName, nil)
	gw := createGateway(t, "test-route-host", "host-gw")
	gw.Spec.Listeners[0].Hostname = ptr.To(gatewayv1.Hostname("edge.example.com"))
	require.NoError(t, k8sClient.Update(testCtx, gw))

	createRoute(t, "default", "elsewhere", types.NamespacedName{Name: "host-gw"}, "other.example.com")

	reconcileRoute(t, "default", "elsewhere")

	accepted := routeCondition(t, ourParentStatus(t, getRoute(t, "default", "elsewhere")), gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonNoMatchingListenerHostname), accepted.Reason)
}

// A parentRef that names a section no listener has is a parent mismatch, not a
// hostname mismatch: the route never even reaches the listener.
func TestRouteNoMatchingParent(t *testing.T) {
	createGatewayClass(t, "test-route-section", gateway.ControllerName, nil)
	createGateway(t, "test-route-section", "section-gw")
	route := createRoute(t, "default", "wrong-section", types.NamespacedName{Name: "section-gw"})
	route.Spec.ParentRefs[0].SectionName = ptr.To(gatewayv1.SectionName("https"))
	require.NoError(t, k8sClient.Update(testCtx, route))

	reconcileRoute(t, "default", "wrong-section")

	accepted := routeCondition(t, ourParentStatus(t, getRoute(t, "default", "wrong-section")), gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonNoMatchingParent), accepted.Reason)
}

// Status is shared: another controller's entry must survive our write
// byte-for-byte, or two controllers would erase each other's report.
func TestForeignParentStatusUntouched(t *testing.T) {
	createGatewayClass(t, "test-route-foreign", gateway.ControllerName, nil)
	createGateway(t, "test-route-foreign", "foreign-gw")
	route := createRoute(t, "default", "shared", types.NamespacedName{Name: "foreign-gw"})

	foreign := gatewayv1.RouteParentStatus{
		ParentRef:      gatewayv1.ParentReference{Name: "foreign-gw", SectionName: ptr.To(gatewayv1.SectionName("http"))},
		ControllerName: "other.io/controller",
		Conditions: []metav1.Condition{{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionFalse,
			Reason:             "TheirReason",
			Message:            "reported by someone else",
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: route.Generation,
		}},
	}
	route.Status.Parents = []gatewayv1.RouteParentStatus{foreign}
	require.NoError(t, k8sClient.Status().Update(testCtx, route), "seed the foreign parent status")

	// The API server defaults group/kind on the entry and truncates the
	// timestamp, so the baseline is what it stored, not what we sent.
	seeded := getRoute(t, "default", "shared")
	require.Len(t, seeded.Status.Parents, 1)
	stored := seeded.Status.Parents[0]

	reconcileRoute(t, "default", "shared")

	updated := getRoute(t, "default", "shared")
	require.Len(t, updated.Status.Parents, 2, "ours is added, theirs is preserved: %v", updated.Status.Parents)

	var kept *gatewayv1.RouteParentStatus
	for i := range updated.Status.Parents {
		if updated.Status.Parents[i].ControllerName == "other.io/controller" {
			kept = &updated.Status.Parents[i]
		}
	}
	require.NotNil(t, kept, "the foreign parent entry disappeared")
	assert.Equal(t, stored, *kept, "the foreign entry must be byte-for-byte unchanged")

	accepted := routeCondition(t, ourParentStatus(t, updated), gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
}

// Reconciling an unchanged route must not rewrite its status: the resource
// version stays the same, so a hot loop cannot thrash the API server.
func TestRouteStatusWriteIsIdempotent(t *testing.T) {
	createGatewayClass(t, "test-route-idempotent", gateway.ControllerName, nil)
	createGateway(t, "test-route-idempotent", "idem-gw")
	createRoute(t, "default", "idem", types.NamespacedName{Name: "idem-gw"})

	reconcileRoute(t, "default", "idem")
	settled := getRoute(t, "default", "idem")

	reconcileRoute(t, "default", "idem")

	assert.Equal(t, settled.ResourceVersion, getRoute(t, "default", "idem").ResourceVersion,
		"reconciling an unchanged route must not rewrite its status")
}
