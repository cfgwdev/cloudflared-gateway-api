package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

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

func createBackendService(t *testing.T, namespace string, name string) *corev1.Service {
	t.Helper()
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Port: 80}},
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, service), "create Service %s/%s", namespace, name)
	requireCleanup(t, service)
	return service
}

func createReferenceGrant(t *testing.T, namespace string, name string, fromNamespace string, toName *string) *gatewayv1beta1.ReferenceGrant {
	t.Helper()
	to := gatewayv1beta1.ReferenceGrantTo{Group: "", Kind: "Service"}
	if toName != nil {
		to.Name = ptr.To(gatewayv1beta1.ObjectName(*toName))
	}
	grant := &gatewayv1beta1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{{
				Group:     gatewayv1beta1.Group(gatewayv1.GroupVersion.Group),
				Kind:      gatewayv1beta1.Kind("HTTPRoute"),
				Namespace: gatewayv1beta1.Namespace(fromNamespace),
			}},
			To: []gatewayv1beta1.ReferenceGrantTo{to},
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, grant), "create ReferenceGrant %s/%s", namespace, name)
	requireCleanup(t, grant)
	return grant
}

// pointBackendAt moves the route's single backend to namespace before updating it.
func pointBackendAt(t *testing.T, route *gatewayv1.HTTPRoute, namespace string, name string) *gatewayv1.HTTPRoute {
	t.Helper()
	route.Spec.Rules[0].BackendRefs[0].Namespace = ptr.To(gatewayv1.Namespace(namespace))
	route.Spec.Rules[0].BackendRefs[0].Name = gatewayv1.ObjectName(name)
	require.NoError(t, k8sClient.Update(testCtx, route), "point backend at %s/%s", namespace, name)
	return route
}

func resolvedRefsCondition(t *testing.T, route *gatewayv1.HTTPRoute) *metav1.Condition {
	t.Helper()
	return routeCondition(t, ourParentStatus(t, route), gatewayv1.RouteConditionResolvedRefs)
}

// A backend that does not exist resolves nothing, so the route must not report
// itself as ready to serve.
func TestBackendNotFound(t *testing.T) {
	createGatewayClass(t, "test-backend-missing", gateway.ControllerName, nil)
	createGateway(t, "test-backend-missing", "missing-gw")
	createRoute(t, "default", "missing", types.NamespacedName{Name: "missing-gw"}, "missing.example.com")

	reconcileRoute(t, "default", "missing")

	resolved := resolvedRefsCondition(t, getRoute(t, "default", "missing"))
	assert.Equal(t, metav1.ConditionFalse, resolved.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonBackendNotFound), resolved.Reason)
}

// Only a core Service may be a backend; anything else is an invalid kind, not a
// missing object.
func TestBackendInvalidKind(t *testing.T) {
	createGatewayClass(t, "test-backend-kind", gateway.ControllerName, nil)
	createGateway(t, "test-backend-kind", "kind-gw")
	route := createRoute(t, "default", "wrongkind", types.NamespacedName{Name: "kind-gw"})
	route.Spec.Rules[0].BackendRefs[0].Kind = ptr.To(gatewayv1.Kind("Secret"))
	require.NoError(t, k8sClient.Update(testCtx, route))

	reconcileRoute(t, "default", "wrongkind")

	resolved := resolvedRefsCondition(t, getRoute(t, "default", "wrongkind"))
	assert.Equal(t, metav1.ConditionFalse, resolved.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonInvalidKind), resolved.Reason)
}

// A cross-namespace backend needs a grant in the target namespace, and creating
// that grant later must flip the status without touching the route.
func TestCrossNamespaceNeedsGrant(t *testing.T) {
	createGatewayClass(t, "test-backend-grant", gateway.ControllerName, nil)
	createGateway(t, "test-backend-grant", "grant-gw")
	createNamespace(t, "backend", nil)
	createBackendService(t, "backend", "app")

	route := createRoute(t, "default", "crossns", types.NamespacedName{Name: "grant-gw"})
	pointBackendAt(t, route, "backend", "app")

	reconcileRoute(t, "default", "crossns")

	resolved := resolvedRefsCondition(t, getRoute(t, "default", "crossns"))
	assert.Equal(t, metav1.ConditionFalse, resolved.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonRefNotPermitted), resolved.Reason)

	createReferenceGrant(t, "backend", "allow-default", "default", nil)
	reconcileRoute(t, "default", "crossns")

	resolved = resolvedRefsCondition(t, getRoute(t, "default", "crossns"))
	assert.Equal(t, metav1.ConditionTrue, resolved.Status, "a matching grant must resolve the reference")
	assert.Equal(t, string(gatewayv1.RouteReasonResolvedRefs), resolved.Reason)
}

// Without a grant the reason must not depend on whether the Service exists, or a
// route could probe another namespace's contents.
func TestCrossNamespaceWithoutGrantHidesExistence(t *testing.T) {
	createGatewayClass(t, "test-backend-probe", gateway.ControllerName, nil)
	createGateway(t, "test-backend-probe", "probe-gw")
	createNamespace(t, "secret-ns", nil)

	route := createRoute(t, "default", "probe", types.NamespacedName{Name: "probe-gw"})
	pointBackendAt(t, route, "secret-ns", "does-not-exist")

	reconcileRoute(t, "default", "probe")

	resolved := resolvedRefsCondition(t, getRoute(t, "default", "probe"))
	assert.Equal(t, string(gatewayv1.RouteReasonRefNotPermitted), resolved.Reason,
		"the refusal must come before the existence check")
}

// A grant that exists but names a different target Service must not permit.
func TestGrantForAnotherServiceDoesNotResolve(t *testing.T) {
	createGatewayClass(t, "test-backend-scoped", gateway.ControllerName, nil)
	createGateway(t, "test-backend-scoped", "scoped-gw")
	createNamespace(t, "scoped-ns", nil)
	createBackendService(t, "scoped-ns", "app")

	route := createRoute(t, "default", "scoped", types.NamespacedName{Name: "scoped-gw"})
	pointBackendAt(t, route, "scoped-ns", "app")
	createReferenceGrant(t, "scoped-ns", "allow-other", "default", ptr.To("other-svc"))

	reconcileRoute(t, "default", "scoped")

	resolved := resolvedRefsCondition(t, getRoute(t, "default", "scoped"))
	assert.Equal(t, string(gatewayv1.RouteReasonRefNotPermitted), resolved.Reason)
}

// The grant watch, not a manual reconcile, is what makes cross-namespace access
// work in a real cluster: the route is never edited, so nothing else would
// re-trigger it.
func TestReferenceGrantWatchResolvesRoute(t *testing.T) {
	startTestManager(t, (&gateway.HTTPRouteReconciler{Client: k8sClient}).SetupWithManager)

	createGatewayClass(t, "test-grant-watch", gateway.ControllerName, nil)
	createGateway(t, "test-grant-watch", "watch-gw")
	createNamespace(t, "watch-backend", nil)
	createBackendService(t, "watch-backend", "app")

	route := createRoute(t, "default", "watched", types.NamespacedName{Name: "watch-gw"})
	pointBackendAt(t, route, "watch-backend", "app")

	require.Eventually(t, func() bool {
		reason, _ := ourResolvedRefs(t, "default", "watched")
		return reason == string(gatewayv1.RouteReasonRefNotPermitted)
	}, waitTimeout, waitInterval, "the route never reported the refused reference")

	createReferenceGrant(t, "watch-backend", "allow-default", "default", nil)

	require.Eventually(t, func() bool {
		_, resolved := ourResolvedRefs(t, "default", "watched")
		return resolved
	}, waitTimeout, waitInterval, "creating a ReferenceGrant never re-reconciled the route")
}

// ourResolvedRefs reads the reported ResolvedRefs condition without failing the
// test: it is polled from a goroutine, where a fatal assertion would hide the
// real diagnosis.
func ourResolvedRefs(t *testing.T, namespace string, name string) (string, bool) {
	t.Helper()

	route := &gatewayv1.HTTPRoute{}
	if err := k8sClient.Get(testCtx, types.NamespacedName{Namespace: namespace, Name: name}, route); err != nil {
		return "", false
	}
	for i := range route.Status.Parents {
		if route.Status.Parents[i].ControllerName != gateway.ControllerName {
			continue
		}
		condition := apimeta.FindStatusCondition(route.Status.Parents[i].Conditions, string(gatewayv1.RouteConditionResolvedRefs))
		if condition == nil {
			return "", false
		}
		return condition.Reason, condition.Status == metav1.ConditionTrue
	}
	return "", false
}

// DNS is Gateway-driven and declarative: the Gateway publishes its own address
// plus every hostname an accepted, resolved route serves through it.
func TestAcceptedRouteAddsHostnameToDNS(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-accepted", "test-dns-accepted-config", "example.com")
	createBackendService(t, "default", "app")
	createGateway(t, "test-dns-accepted", "dns-gw")
	createRoute(t, "default", "dns-route", types.NamespacedName{Name: "dns-gw"}, "shop.example.com")

	reconcileRoute(t, "default", "dns-route")
	reconcileWith(t, reconciler, "dns-gw")
	reconcileWith(t, reconciler, "dns-gw")

	assert.Contains(t, provisioner.lastWrite(), "shop.example.com", "the route hostname must be published")
	assert.Contains(t, provisioner.lastWrite(), "dns-gw-default.example.com", "the Gateway address stays published")
}

// Removing the route must remove the hostname: the set is recomputed, not
// accumulated.
func TestDeletedRouteRemovesHostname(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-deleted", "test-dns-deleted-config", "example.com")
	createBackendService(t, "default", "app")
	createGateway(t, "test-dns-deleted", "gone-gw")
	route := createRoute(t, "default", "gone-route", types.NamespacedName{Name: "gone-gw"}, "gone.example.com")

	reconcileRoute(t, "default", "gone-route")
	reconcileWith(t, reconciler, "gone-gw")
	reconcileWith(t, reconciler, "gone-gw")
	require.Contains(t, provisioner.lastWrite(), "gone.example.com")

	require.NoError(t, k8sClient.Delete(testCtx, route))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(testCtx, types.NamespacedName{Namespace: "default", Name: "gone-route"}, &gatewayv1.HTTPRoute{}))
	}, waitTimeout, waitInterval, "the route was never deleted")

	reconcileWith(t, reconciler, "gone-gw")

	assert.NotContains(t, provisioner.lastWrite(), "gone.example.com", "a deleted route must not keep its DNS record")
	assert.Contains(t, provisioner.lastWrite(), "gone-gw-default.example.com")
}

// A route that attaches but cannot resolve its backend must not advertise DNS:
// publishing the name would send traffic to a Gateway that cannot serve it.
func TestUnresolvedRouteGetsNoDNS(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-unresolved", "test-dns-unresolved-config", "example.com")
	createGateway(t, "test-dns-unresolved", "broken-gw")
	route := createRoute(t, "default", "broken-route", types.NamespacedName{Name: "broken-gw"}, "broken.example.com")
	route.Spec.Rules[0].BackendRefs[0].Name = "absent"
	require.NoError(t, k8sClient.Update(testCtx, route))

	reconcileRoute(t, "default", "broken-route")
	reconcileWith(t, reconciler, "broken-gw")
	reconcileWith(t, reconciler, "broken-gw")

	assert.Equal(t, string(gatewayv1.RouteReasonBackendNotFound), resolvedRefsCondition(t, getRoute(t, "default", "broken-route")).Reason)
	assert.NotContains(t, provisioner.lastWrite(), "broken.example.com")
}

// The orphan sweep reads live hostnames cluster-wide. If it only knew about the
// Gateway address, it would delete every route hostname the Gateway published —
// every ten minutes.
func TestOrphanSweepKeepsRouteHostnames(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-sweep", "test-dns-sweep-config", "example.com")
	createBackendService(t, "default", "app")
	createGateway(t, "test-dns-sweep", "swept-gw")
	createRoute(t, "default", "swept-route", types.NamespacedName{Name: "swept-gw"}, "kept.example.com")

	reconcileRoute(t, "default", "swept-route")
	reconcileWith(t, reconciler, "swept-gw")
	reconcileWith(t, reconciler, "swept-gw")

	sweeper := &gateway.OrphanSweeper{Client: k8sClient, Provisioner: provisioner}
	require.NoError(t, sweeper.Sweep(testCtx))

	assert.Contains(t, provisioner.swept(), "kept.example.com", "a served route hostname is live, not an orphan")
	assert.Contains(t, provisioner.swept(), "swept-gw-default.example.com")
}

// Deleting a Gateway must remove the DNS records of the routes it served, not
// only its own address.
func TestTeardownRemovesRouteHostnames(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-teardown", "test-dns-teardown-config", "example.com")
	createBackendService(t, "default", "app")
	gw := createGateway(t, "test-dns-teardown", "teardown-dns-gw")
	createRoute(t, "default", "teardown-route", types.NamespacedName{Name: "teardown-dns-gw"}, "helped.example.com")

	reconcileRoute(t, "default", "teardown-route")
	reconcileWith(t, reconciler, "teardown-dns-gw")
	reconcileWith(t, reconciler, "teardown-dns-gw")

	require.NoError(t, k8sClient.Delete(testCtx, gw))
	reconcileWith(t, reconciler, "teardown-dns-gw")

	assert.Contains(t, provisioner.removedHostnames(), "helped.example.com",
		"a route hostname the Gateway published must be removed with it")
}

// One route may attach to two listeners of the same Gateway through two
// parentRefs. Both are counted and both hostnames are published; keying the
// decision off the first matching parentRef would serve one and report neither.
func TestRouteWithTwoParentRefsServesBothListeners(t *testing.T) {
	provisioner := newRecordingProvisioner()
	createGatewayClassWithDomain(t, "test-multi-ref", "test-multi-ref-config", "example.com")

	gw := createGateway(t, "test-multi-ref", "multi-gw")
	gw.Spec.Listeners[0].Hostname = ptr.To(gatewayv1.Hostname("alpha.example.com"))
	gw.Spec.Listeners = append(gw.Spec.Listeners, gatewayv1.Listener{
		Name:     gatewayv1.SectionName("beta"),
		Protocol: gatewayv1.HTTPProtocolType,
		Port:     81,
		Hostname: ptr.To(gatewayv1.Hostname("beta.example.com")),
	})
	require.NoError(t, k8sClient.Update(testCtx, gw), "add the second listener")

	createBackendService(t, "default", "app")
	route := createRoute(t, "default", "multi", types.NamespacedName{Namespace: "default", Name: "multi-gw"})
	route.Spec.ParentRefs = []gatewayv1.ParentReference{
		{Name: "multi-gw", SectionName: ptr.To(gatewayv1.SectionName("http"))},
		{Name: "multi-gw", SectionName: ptr.To(gatewayv1.SectionName("beta"))},
	}
	require.NoError(t, k8sClient.Update(testCtx, route), "attach the route to both listeners")

	reconcileRoute(t, "default", "multi")

	reconciler := newGatewayReconciler(provisioner)
	reconcileWith(t, reconciler, "multi-gw")
	reconcileWith(t, reconciler, "multi-gw")

	updated := getGateway(t, "multi-gw")
	assert.EqualValues(t, 1, listenerStatusOf(t, updated, "http").AttachedRoutes)
	assert.EqualValues(t, 1, listenerStatusOf(t, updated, "beta").AttachedRoutes)
	assert.Contains(t, provisioner.lastWrite(), "alpha.example.com")
	assert.Contains(t, provisioner.lastWrite(), "beta.example.com")
}

// `kubectl apply -f dir/` applies httproute.yaml before service.yaml, and
// deleting a Service must also be noticed. Both directions need the Service
// itself to enqueue the routes that point at it.
func TestServiceWatchResolvesAndInvertsRoute(t *testing.T) {
	startTestManager(t, (&gateway.HTTPRouteReconciler{Client: k8sClient}).SetupWithManager)

	createGatewayClass(t, "test-service-watch", gateway.ControllerName, nil)
	createGateway(t, "test-service-watch", "svc-gw")

	route := createRoute(t, "default", "awaiting-service", types.NamespacedName{Name: "svc-gw"})
	pointBackendAt(t, route, "default", "late")

	require.Eventually(t, func() bool {
		reason, _ := ourResolvedRefs(t, "default", "awaiting-service")
		return reason == string(gatewayv1.RouteReasonBackendNotFound)
	}, waitTimeout, waitInterval, "the route never reported its missing backend")

	createBackendService(t, "default", "late")

	require.Eventually(t, func() bool {
		_, resolved := ourResolvedRefs(t, "default", "awaiting-service")
		return resolved
	}, waitTimeout, waitInterval, "creating the Service never re-reconciled the route")

	require.NoError(t, k8sClient.Delete(testCtx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "late"},
	}))

	require.Eventually(t, func() bool {
		reason, _ := ourResolvedRefs(t, "default", "awaiting-service")
		return reason == string(gatewayv1.RouteReasonBackendNotFound)
	}, waitTimeout, waitInterval, "deleting the Service never re-reconciled the route")
}

// A route the listener refuses must not reach DNS, even though it resolves its
// backends: publishing its hostname would point traffic at a Gateway that never
// accepted it.
func TestNotAllowedRouteGetsNoDNS(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-gated", "test-dns-gated-config", "example.com")
	createGateway(t, "test-dns-gated", "gated-gw")
	createNamespace(t, "dns-gated-tenant", nil)
	createBackendService(t, "dns-gated-tenant", "app")

	createRoute(t, "dns-gated-tenant", "foreign", types.NamespacedName{Namespace: "default", Name: "gated-gw"}, "shop.example.com")
	reconcileRoute(t, "dns-gated-tenant", "foreign")

	reconcileWith(t, reconciler, "gated-gw")
	reconcileWith(t, reconciler, "gated-gw")

	assert.Contains(t, provisioner.lastWrite(), "gated-gw-default.example.com")
	assert.NotContains(t, provisioner.lastWrite(), "shop.example.com")
}

// DNS never runs ahead of the status the operator reads: a route whose parent
// status has not been written yet is not served, so a Gateway reconcile in that
// window must not publish its hostname.
func TestUnreconciledRouteGetsNoDNS(t *testing.T) {
	provisioner := newRecordingProvisioner()
	reconciler := newGatewayReconciler(provisioner)

	createGatewayClassWithDomain(t, "test-dns-unreconciled", "test-dns-unreconciled-config", "example.com")
	createGateway(t, "test-dns-unreconciled", "eager-gw")
	createBackendService(t, "default", "app")
	createRoute(t, "default", "no-status-yet", types.NamespacedName{Name: "eager-gw"}, "shop.example.com")

	reconcileWith(t, reconciler, "eager-gw")
	reconcileWith(t, reconciler, "eager-gw")

	assert.Contains(t, provisioner.lastWrite(), "eager-gw-default.example.com")
	assert.NotContains(t, provisioner.lastWrite(), "shop.example.com")
}
