package gateway

import (
	"context"
	"testing"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
)

// accessCall is one recorded EnsureAccessApp invocation.
type accessCall struct {
	Hostname string
	Spec     cfgwv1.AccessPolicySpec
}

// recordingProvisioner satisfies CloudflareProvisioner with nothing on the wire.
// The Access calls are recorded so a test asserts what the reconciler asked for,
// and may be made to fail so teardown-failure paths are exercised without Cloudflare.
type recordingProvisioner struct {
	NoopProvisioner

	EnsureCalls []accessCall
	DeleteCalls []string

	EnsureErr error
	DeleteErr error
}

func (p *recordingProvisioner) EnsureAccessApp(_ context.Context, hostname string, spec cfgwv1.AccessPolicySpec) error {
	if p.EnsureErr != nil {
		return p.EnsureErr
	}
	p.EnsureCalls = append(p.EnsureCalls, accessCall{Hostname: hostname, Spec: spec})
	return nil
}

func (p *recordingProvisioner) DeleteAccessApp(_ context.Context, hostname string) error {
	if p.DeleteErr != nil {
		return p.DeleteErr
	}
	p.DeleteCalls = append(p.DeleteCalls, hostname)
	return nil
}

func (p *recordingProvisioner) ensuredHostnames() []string {
	names := make([]string, 0, len(p.EnsureCalls))
	for _, call := range p.EnsureCalls {
		names = append(names, call.Hostname)
	}
	return names
}

func accessScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, cfgwv1.AddToScheme(scheme))
	return scheme
}

func accessReconciler(t *testing.T, provisioner CloudflareProvisioner, objs ...client.Object) *AccessPolicyReconciler {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(accessScheme(t)).
		WithStatusSubresource(&cfgwv1.AccessPolicy{}).
		WithObjects(objs...).
		Build()
	return &AccessPolicyReconciler{Client: c, Provisioner: provisioner}
}

// failingReader returns a read error from a chosen method, so the reconcilers can
// be driven through the paths where a read fails rather than returns NotFound.
type failingReader struct {
	client.Client
	GetError  error
	ListError error
}

func (f *failingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if f.GetError != nil {
		if _, isRoute := obj.(*gatewayv1.HTTPRoute); isRoute {
			return f.GetError
		}
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

func (f *failingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if f.ListError != nil {
		return f.ListError
	}
	return f.Client.List(ctx, list, opts...)
}

func accessPolicy(namespace, name string, refs []string, rules []cfgwv1.AccessRule, opts ...func(*cfgwv1.AccessPolicy)) *cfgwv1.AccessPolicy {
	policy := &cfgwv1.AccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       cfgwv1.AccessPolicySpec{Rules: rules},
	}
	for _, ref := range refs {
		policy.Spec.TargetRefs = append(policy.Spec.TargetRefs, gatewayv1alpha2.LocalPolicyTargetReference{
			Group: gatewayv1alpha2.Group(gatewayv1.GroupVersion.Group),
			Kind:  "HTTPRoute",
			Name:  gatewayv1alpha2.ObjectName(ref),
		})
	}
	for _, opt := range opts {
		opt(policy)
	}
	return policy
}

func allowRule() []cfgwv1.AccessRule {
	return []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}}}
}

// servingGateway is a Gateway with one HTTP listener that accepts routes from
// its own namespace only, and reports itself accepted and programmed.
func servingGateway(namespace, name string, hostname *gatewayv1.Hostname) *gatewayv1.Gateway {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "cfgw",
			Listeners: []gatewayv1.Listener{{
				Name:     "http",
				Protocol: gatewayv1.HTTPProtocolType,
				Port:     80,
				Hostname: hostname,
			}},
		},
	}
	return gw
}

// attachedRoute is an HTTPRoute whose own status reports Accepted=True on every
// parentRef for our controller, which is what routeAcceptedOn reads.
func attachedRoute(namespace, name string, hostnames []string, gateway *gatewayv1.Gateway) *gatewayv1.HTTPRoute {
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(gateway.Name)}},
			},
		},
	}
	for _, hostname := range hostnames {
		route.Spec.Hostnames = append(route.Spec.Hostnames, gatewayv1.Hostname(hostname))
	}
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      route.Spec.ParentRefs[0],
		ControllerName: ControllerName,
		Conditions: []metav1.Condition{{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.RouteReasonAccepted),
			LastTransitionTime: metav1.Now(),
		}},
	}}
	return route
}

func reconcilePolicy(t *testing.T, r *AccessPolicyReconciler, policy *cfgwv1.AccessPolicy) {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name},
	})
	require.NoError(t, err)
}

func getPolicy(t *testing.T, r *AccessPolicyReconciler, policy *cfgwv1.AccessPolicy) *cfgwv1.AccessPolicy {
	t.Helper()
	got := &cfgwv1.AccessPolicy{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(policy), got))
	return got
}

func requireCondition(t *testing.T, conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason string) metav1.Condition {
	t.Helper()
	for _, condition := range conditions {
		if condition.Type != conditionType {
			continue
		}
		require.Equal(t, status, condition.Status, "condition %s", conditionType)
		require.Equal(t, reason, condition.Reason, "condition %s reason", conditionType)
		return condition
	}
	t.Fatalf("condition %q not found in %v", conditionType, conditions)
	return metav1.Condition{}
}

// A policy whose target route serves a hostname must program an Access
// application for exactly that hostname, then report itself accepted.
func TestReconcileProvisionsAccessAppForTargetRouteHostnames(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	// First pass claims the policy; the second provisions it.
	reconcilePolicy(t, r, policy)
	require.Empty(t, provisioner.EnsureCalls, "the claim pass must not provision")
	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames())
	require.Equal(t, policy.Spec, provisioner.EnsureCalls[0].Spec)

	updated := getPolicy(t, r, policy)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)
}

// claimedPolicy is the same policy with the finalizer already in place, so a
// reconcile reaches provisioning without the claim pass.
func claimedPolicy(policy *cfgwv1.AccessPolicy) *cfgwv1.AccessPolicy {
	clone := policy.DeepCopy()
	controllerutil.AddFinalizer(clone, Finalizer)
	return clone
}

// A spec whose every rule selects nobody would create an Access application that
// admits no one; the policy is rejected instead, and nothing is claimed.
func TestReconcileRejectsEmptyRules(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionAllow},
		{Decision: cfgwv1.AccessDecisionAllow, Everyone: ptr.To(false)},
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	require.False(t, controllerutil.ContainsFinalizer(updated, Finalizer), "an invalid policy must not be claimed")
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonInvalidRules)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonInvalidRules)
}

// A targetRef that names no HTTPRoute leaves the policy accepted but unprovisioned,
// so a route created later programs it rather than an incomplete policy closing a
// hostname.
func TestReconcileTargetMissingIsNotProgrammed(t *testing.T) {
	policy := accessPolicy("apps", "protect", []string{"missing"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonTargetNotFound)
}

// A non-HTTPRoute targetRef is ignored rather than guessed at: v1 targets
// HTTPRoute only.
func TestReconcileNonHTTPRouteTargetIsNotFound(t *testing.T) {
	policy := accessPolicy("apps", "protect", []string{"edge"}, allowRule())
	policy.Spec.TargetRefs[0].Kind = "Gateway"

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonTargetNotFound)
}

// A route that attaches to no listener serves nothing here, so there is nothing to
// protect; the policy must say so rather than program an application for a name it
// does not own.
func TestReconcileRouteNotServedIsNoHostnames(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("other.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonNoServedHostnames)
}

// Deleting a policy tears down every Access application it may have caused and
// releases the finalizer. An over-broad list is safe: DeleteAccessApp only removes
// applications this installation tagged.
func TestReconcileDeletionTearsDownAndReleases(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.DeleteCalls)

	// The fake client removes the object once the finalizer is released, so a
	// NotFound is the success signal here; any other error is a real failure.
	updated := &cfgwv1.AccessPolicy{}
	err := r.Get(context.Background(), client.ObjectKeyFromObject(policy), updated)
	require.True(t, apierrors.IsNotFound(err), "the policy must be gone after release, got err=%v", err)
}

// Teardown computes the declared hostname of the target even when the route no
// longer reports Accepted: a route whose status has gone is still one this policy
// may have provisioned.
func TestReconcileDeletionCoversDeclaredHostnamesOfUnacceptedRoute(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", nil)
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	route.Status.Parents = nil
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.DeleteCalls)
}

// A route that declares nothing inherits its listener's hostname, so teardown
// must clear that name too — even when the route no longer reports Accepted. The
// sweep's live set and teardown's candidate set are the same set, so a hostname
// the reconciler provisioned can never be left behind by one side while the other
// still protects it.
func TestReconcileDeletionCoversInheritedListenerHostname(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", nil, gw)
	route.Status.Parents = nil
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.DeleteCalls)
}

// A failed teardown keeps the finalizer so Kubernetes does not collect the
// policy while its Access application still exists.
func TestReconcileDeletionKeepsFinalizerWhenTeardownFails(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	provisioner := &recordingProvisioner{DeleteErr: errors.New("cloudflare unavailable")}
	r := accessReconciler(t, provisioner, gw, route, policy)

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name},
	})
	require.Error(t, err)

	updated := getPolicy(t, r, policy)
	require.True(t, controllerutil.ContainsFinalizer(updated, Finalizer))
}

// Two policies claiming the same hostname: the older one owns it, the newer one
// must not clobber that application, but still provisions the hostnames it alone
// owns, and reports the conflict.
func TestReconcileConflictingHostnameDoesNotClobber(t *testing.T) {
	// The listener serves every name, so each route's own hostname is what it
	// serves.
	gw := servingGateway("apps", "edge", nil)
	shared := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	own := attachedRoute("apps", "api", []string{"api.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web", "api"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, shared, own, claimedPolicy(older), claimedPolicy(newer))

	reconcilePolicy(t, r, newer)

	require.Equal(t, []string{"api.example.com"}, provisioner.ensuredHostnames(),
		"only the hostname no other policy owns is provisioned")
	updated := getPolicy(t, r, newer)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonConflicted)
	conflict := requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonConflicted)
	require.Contains(t, conflict.Message, "app.example.com")
}

// A policy whose every hostname is claimed by an older one must not report
// itself programmed: it provisioned nothing, so the hostnames stay protected by
// the actual owner and the status tells the user their policy had no effect.
func TestReconcileAllHostnamesConflictedIsNotProgrammed(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now())
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), claimedPolicy(newer))

	reconcilePolicy(t, r, newer)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, newer)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonConflicted)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonConflicted)
}

// The older policy owns the shared hostname and programs it; the ownership order
// is creationTimestamp, then namespace, then name.
func TestReconcileOwnershipFollowsCreationThenNamespaceThenName(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	created := metav1.NewTime(time.Now())
	second := accessPolicy("apps", "bravo", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = created
	})
	first := accessPolicy("apps", "alpha", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = created
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(first), claimedPolicy(second))

	reconcilePolicy(t, r, second)
	require.Empty(t, provisioner.EnsureCalls, "the name-later policy must not own the hostname")
	updated := getPolicy(t, r, second)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonConflicted)

	reconcilePolicy(t, r, first)
	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames())
}

// RouteServedHostnames must intersect the listener hostname with the route's,
// honour Accepted status per parent, dedupe and sort.
func TestRouteServedHostnamesIntersectsListenerAndRoute(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("*.example.com")))
	route := attachedRoute("apps", "web", []string{"b.example.com", "a.example.com", "elsewhere.test"}, gw)

	hostnames, err := RouteServedHostnames(context.Background(), accessReconciler(t, NoopProvisioner{}, gw).Client, route)
	require.NoError(t, err)
	require.Equal(t, []string{"a.example.com", "b.example.com"}, hostnames)
}

// An unaccepted route serves nothing through that parent, so it contributes no
// hostname.
func TestRouteServedHostnamesIgnoresUnacceptedParent(t *testing.T) {
	gw := servingGateway("apps", "edge", nil)
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	route.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse

	r := accessReconciler(t, NoopProvisioner{}, gw, route)
	hostnames, err := RouteServedHostnames(context.Background(), r.Client, route)
	require.NoError(t, err)
	require.Empty(t, hostnames)
}

// A missing parent Gateway is skipped, not an error: a route referencing a
// Gateway that does not exist yet serves nothing here.
func TestRouteServedHostnamesSkipsMissingGateway(t *testing.T) {
	gw := servingGateway("apps", "edge", nil)
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	r := accessReconciler(t, NoopProvisioner{})
	hostnames, err := RouteServedHostnames(context.Background(), r.Client, route)
	require.NoError(t, err)
	require.Empty(t, hostnames)
}

// Deleting a policy that lost the claim must not delete the owner's Access
// application: teardown is scoped to the hostnames this policy actually owns.
func TestReconcileDeletingConflictedPolicyDoesNotDeleteOwnerApp(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	// The newer policy is being deleted; it was the conflicted one, so its app
	// for app.example.com belongs to "older".
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), newer)

	reconcilePolicy(t, r, newer)

	require.Empty(t, provisioner.DeleteCalls, "a conflicted policy must not delete the owner's app")
}

// Deleting the sole owner deletes its own app; when a live valid successor
// claims the hostname instead, the owner leaves the app in place so the
// successor's EnsureAccessApp takes it over without a zero-app window.
func TestReconcileDeletingOwnerDeletesItsApp(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	solo := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})
	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, solo)
	reconcilePolicy(t, r, solo)
	require.Equal(t, []string{"app.example.com"}, provisioner.DeleteCalls,
		"the sole owner deletes its own app on deletion")

	// A live successor claims the hostname: the leaving owner must not delete, so
	// the app hands over in place instead of vanishing.
	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})
	handover := &recordingProvisioner{}
	r2 := accessReconciler(t, handover, gw, route, newer, older)
	reconcilePolicy(t, r2, older)
	require.Empty(t, handover.DeleteCalls,
		"a live successor claims the hostname, so the owner leaves it in place")

	// With the owner gone, the survivor provisions the hostname itself.
	provisioner3 := &recordingProvisioner{}
	r3 := accessReconciler(t, provisioner3, gw, route, claimedPolicy(newer))
	reconcilePolicy(t, r3, newer)
	require.Equal(t, []string{"app.example.com"}, provisioner3.ensuredHostnames(),
		"the survivor provisions once the owner is gone")
}

// A second targetRef naming no route must not remove the policy from the
// claimant set: the hostnames its resolvable targets serve are still owned by it,
// so a newer policy cannot provision over a live app.
func TestReconcileClaimantSurvivesOneMissingTarget(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	// The older policy resolves "web" but is missing "gone". Its claim on
	// app.example.com must hold.
	older := accessPolicy("apps", "older", []string{"web", "gone"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), claimedPolicy(newer))

	reconcilePolicy(t, r, newer)

	require.Empty(t, provisioner.EnsureCalls,
		"the newer policy must not provision over the older policy's live app")
	updated := getPolicy(t, r, newer)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonConflicted)
}

// Editing a valid policy down to selector-less rules must not turn a protected
// hostname public: the application it already provisioned keeps protecting the
// hostname, the policy reports InvalidRules, and only deleting the policy removes
// the application. Tearing it down on an edit is the fail-open this pins against.
func TestReconcileRuleEditToSelectorlessKeepsProtection(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)
	reconcilePolicy(t, r, policy)
	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames())

	// Edit the rules so no rule selects anyone.
	live := getPolicy(t, r, policy)
	live.Spec.Rules = []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}}
	require.NoError(t, r.Update(context.Background(), live))

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.DeleteCalls,
		"an invalid edit must not turn a protected hostname public")
	updated := getPolicy(t, r, policy)
	require.True(t, controllerutil.ContainsFinalizer(updated, Finalizer),
		"InvalidRules must not add or drop the finalizer")
	accepted := requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonInvalidRules)
	require.Contains(t, accepted.Message, "left in place")
	require.Contains(t, accepted.Message, "deleting the policy")
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonInvalidRules)
}

// Deleting the invalid policy is what removes the application it kept: teardown
// stays on the deletion path only.
func TestReconcileDeletingInvalidPolicyRemovesTheKeptApp(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"},
		[]cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}},
		func(p *cfgwv1.AccessPolicy) {
			p.DeletionTimestamp = &deletedAt
			p.Finalizers = []string{Finalizer}
		})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.DeleteCalls)
}

// A deny-only spec admits nobody, so it must not provision an application that
// reports Programmed: the status names the reason and the decision the operator
// has to use instead.
func TestReconcileRejectsDenyOnlyRules(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionDeny, Everyone: ptr.To(true)},
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, policy)

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	require.False(t, controllerutil.ContainsFinalizer(updated, Finalizer), "an invalid policy must not be claimed")
	accepted := requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonInvalidRules)
	require.Contains(t, accepted.Message, "Allow")
	require.Contains(t, accepted.Message, "Bypass")
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonInvalidRules)
}

// An invalid policy keeps the application it provisioned but stops owning the
// hostname, so a valid policy targeting the same route takes the application over
// in place: protection moves to the new rules instead of being dropped, and the
// stale rules do not outlive the claim.
func TestReconcileInvalidPolicyKeepsAppButGivesUpTheClaim(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"},
		[]cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}}, func(p *cfgwv1.AccessPolicy) {
			p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
		})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), claimedPolicy(newer))

	reconcilePolicy(t, r, older)
	require.Empty(t, provisioner.DeleteCalls, "the invalid policy keeps the app it provisioned")
	invalid := getPolicy(t, r, older)
	requireCondition(t, invalid.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonInvalidRules)

	reconcilePolicy(t, r, newer)
	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames(),
		"the valid policy takes the same app over and rewrites its rules")
	successor := getPolicy(t, r, newer)
	requireCondition(t, successor.Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)
}

// A target-read error during teardown must keep the finalizer and fail the
// reconcile: releasing it with zero deletions would orphan the live app.
func TestReconcileDeletionKeepsFinalizerOnReadError(t *testing.T) {
	deletedAt := metav1.Now()
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})

	base := accessReconciler(t, &recordingProvisioner{}, gw, route, policy)
	r := &AccessPolicyReconciler{
		Client:      &failingReader{Client: base.Client, GetError: errors.New("api unavailable")},
		Provisioner: base.Provisioner,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name},
	})
	require.Error(t, err)

	updated := getPolicy(t, base, policy)
	require.True(t, controllerutil.ContainsFinalizer(updated, Finalizer))
	require.Empty(t, base.Provisioner.(*recordingProvisioner).DeleteCalls)
}

// The namespace tie-break must compare namespace then name explicitly. Joining
// with "/" would put "a-x" before "a" ("-" < "/"), inverting the order: here
// namespace "a" precedes "a-x", so policy a/z is the claimant.
func TestReconcileNamespaceTieBreakIsNotJoined(t *testing.T) {
	// One Gateway listener serves every namespace, so the two routes in "a" and
	// "a-x" both serve app.example.com and genuinely compete for the hostname.
	gw := servingGateway("a", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	gw.Spec.Listeners[0].AllowedRoutes = &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromAll)},
	}
	shorterRoute := attachedRoute("a", "web", []string{"app.example.com"}, gw)
	prefixRoute := attachedRoute("a-x", "web", []string{"app.example.com"}, gw)
	// The cross-namespace route reaches the Gateway in "a" only through an
	// explicit namespace on its parentRef; otherwise the ref names "a-x/edge".
	prefixRoute.Spec.ParentRefs[0].Namespace = ptr.To(gatewayv1.Namespace("a"))
	prefixRoute.Status.Parents[0].ParentRef = prefixRoute.Spec.ParentRefs[0]

	created := metav1.NewTime(time.Now())
	prefix := accessPolicy("a-x", "y", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = created
	})
	shorter := accessPolicy("a", "z", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = created
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, shorterRoute, prefixRoute, claimedPolicy(prefix), claimedPolicy(shorter))

	reconcilePolicy(t, r, prefix)
	require.Empty(t, provisioner.EnsureCalls, "'a-x/y' must lose to 'a/z'")

	updated := getPolicy(t, r, prefix)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonConflicted)

	reconcilePolicy(t, r, shorter)
	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames())
}

// A wildcard served hostname must reach the provisioner verbatim. Nothing may
// expand "*.example.com" into concrete names on the way.
func TestReconcileProvisionsWildcardVerbatim(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("*.example.com")))
	route := attachedRoute("apps", "web", []string{"*.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"*.example.com"}, provisioner.ensuredHostnames())
}

// A route that is not Accepted serves nothing here, so through the full
// Reconcile it must report Accepted=True / Programmed=False / NoServedHostnames.
func TestReconcileUnacceptedRouteIsNotServed(t *testing.T) {
	gw := servingGateway("apps", "edge", nil)
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	route.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Empty(t, provisioner.EnsureCalls)
	updated := getPolicy(t, r, policy)
	requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonNoServedHostnames)
}

// The ownership-transfer watch fans out to every other AccessPolicy, so a
// deletion of the owner re-runs the policies that were Conflicted on its
// hostnames. It must not try to resolve the changing object's hostnames.
func TestPoliciesAnyChangeFansOutToTheOthers(t *testing.T) {
	changed := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	other := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})
	elsewhere := accessPolicy("other", "unrelated", nil, allowRule())

	r := accessReconciler(t, NoopProvisioner{}, changed, other, elsewhere)

	requests := r.policiesForTransfer(context.Background(), changed)

	keys := make([]string, 0, len(requests))
	for _, request := range requests {
		keys = append(keys, request.String())
	}
	require.ElementsMatch(t, []string{"apps/newer", "other/unrelated"}, keys,
		"every other policy is re-run, the changed one excluded")
}

// A hostname another installation already protects is a permanent condition, not a
// transient failure: the status names it so an operator does not read it as a
// missing token scope, and the reconcile still fails so it keeps retrying and stays
// in the log. A previously Programmed policy must stop reporting Programmed.
func TestReconcileForeignApplicationIsReportedAndRetried(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)
	requireCondition(t, getPolicy(t, r, policy).Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)

	provisioner.EnsureErr = &ForeignAccessApplicationError{Hostname: "app.example.com"}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name},
	})
	require.Error(t, err, "the provisioner call still fails so the policy keeps retrying")

	updated := getPolicy(t, r, policy)
	accepted := requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonForeignApplication)
	require.Contains(t, accepted.Message, "another installation")
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionFalse, AccessReasonForeignApplication)
}

// The Conflicted branch only ever resolves through the ownership-transfer watch,
// so the requeue is a slow backstop for an event lost while a policy was
// disappearing. At 30s a partially conflicted policy rewrote its Cloudflare
// policies thousands of times a day, each with a brief zero-policy window on the
// hostnames it legitimately serves.
func TestAccessConflictRequeueIsOnlyABackstop(t *testing.T) {
	require.Equal(t, 10*time.Minute, accessConflictRequeueAfter)
}

// The Conflicted branch requeues after a fixed backstop so a strand left by a
// deletion the watch could not resolve heals itself.
func TestReconcileConflictedRequeues(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	r := accessReconciler(t, &recordingProvisioner{}, gw, route, claimedPolicy(older), claimedPolicy(newer))

	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: newer.Namespace, Name: newer.Name},
	})
	require.NoError(t, err)
	require.Equal(t, accessConflictRequeueAfter, result.RequeueAfter)
}

// Editing the owner to selector-less rules while a newer valid policy claims the
// same hostname must not delete that policy's app. The invalid policy no longer
// provisions, so the newer policy is now the sole live owner; deleting would
// leave the hostname with no app while the newer policy reports Programmed.
func TestReconcileInvalidOwnerDoesNotDeleteSuccessorApp(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), claimedPolicy(newer))

	// The owner is edited down to selector-less rules while it still holds the
	// finalizer; the newer policy has already taken over the app.
	updated := getPolicy(t, r, older)
	updated.Spec.Rules = []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}}
	require.NoError(t, r.Update(context.Background(), updated))

	reconcilePolicy(t, r, newer)
	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames(),
		"the surviving valid policy provisions the hostname")

	reconcilePolicy(t, r, older)

	require.Empty(t, provisioner.DeleteCalls,
		"an invalid policy must not delete an app a live valid policy now owns")
	successor := getPolicy(t, r, newer)
	requireCondition(t, successor.Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)
	invalid := getPolicy(t, r, older)
	requireCondition(t, invalid.Status.Conditions, "Accepted", metav1.ConditionFalse, AccessReasonInvalidRules)
}

// A policy being deleted does not count as a claimant for another policy's
// conflict decision: the survivor owns the hostname outright.
func TestReconcileTerminatingPolicyIsNotAClaimant(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	deletedAt := metav1.Now()

	// The older policy is terminating, so it no longer competes for the claim.
	older := accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
		p.DeletionTimestamp = &deletedAt
		p.Finalizers = []string{Finalizer}
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, older, claimedPolicy(newer))

	reconcilePolicy(t, r, newer)

	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames(),
		"a terminating policy must not block the survivor")
	updated := getPolicy(t, r, newer)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)
}

// An invalid policy does not count as a claimant, so an older invalid policy must
// not keep a stale app alive against a valid one that now owns the hostname.
func TestReconcileInvalidPolicyIsNotAClaimant(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)

	older := accessPolicy("apps", "older", []string{"web"}, []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}}, func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	})
	newer := accessPolicy("apps", "newer", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	})

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(older), claimedPolicy(newer))

	reconcilePolicy(t, r, newer)

	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames(),
		"an earlier invalid policy must not hold the claim")
	updated := getPolicy(t, r, newer)
	requireCondition(t, updated.Status.Conditions, "Programmed", metav1.ConditionTrue, AccessReasonProgrammed)
}

// When some targetRefs resolve and others do not, the policy still programs, but
// the accepted message must name the refs that did not resolve so a dangling
// target is visible.
func TestReconcileAcceptedMessageNamesUnresolvedTarget(t *testing.T) {
	gw := servingGateway("apps", "edge", ptr.To(gatewayv1.Hostname("app.example.com")))
	route := attachedRoute("apps", "web", []string{"app.example.com"}, gw)
	policy := accessPolicy("apps", "protect", []string{"web", "gone"}, allowRule())

	provisioner := &recordingProvisioner{}
	r := accessReconciler(t, provisioner, gw, route, claimedPolicy(policy))

	reconcilePolicy(t, r, policy)

	require.Equal(t, []string{"app.example.com"}, provisioner.ensuredHostnames())
	updated := getPolicy(t, r, policy)
	accepted := requireCondition(t, updated.Status.Conditions, "Accepted", metav1.ConditionTrue, AccessReasonProgrammed)
	require.Contains(t, accepted.Message, "gone")
}
