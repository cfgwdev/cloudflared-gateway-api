package gateway

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Condition types of an AccessPolicy. Accepted mirrors the Gateway API Route
// condition of the same name; Programmed is this API's own, and is one constant so
// the six writers can never disagree on its spelling.
const (
	accessConditionAccepted   = string(gatewayv1.RouteConditionAccepted)
	accessConditionProgrammed = "Programmed"
)

// Reason strings for the Accepted and Programmed conditions of an AccessPolicy.
// They follow the Gateway API convention of a CamelCase summary a user can match
// on, and they are the only vocabulary this reconciler reports.
const (
	// AccessReasonInvalidRules means no rule selects anyone, so the resulting
	// Access application would admit no one. The policy is not claimed.
	AccessReasonInvalidRules = "InvalidRules"
	// AccessReasonTargetNotFound means a targetRef names no HTTPRoute in the
	// policy's namespace.
	AccessReasonTargetNotFound = "TargetNotFound"
	// AccessReasonNoServedHostnames means the targets exist but serve nothing
	// through a Gateway listener this controller serves.
	AccessReasonNoServedHostnames = "NoServedHostnames"
	// AccessReasonConflicted means another, older AccessPolicy claims a hostname
	// this policy also targets; that hostname is left to its owner.
	AccessReasonConflicted = "Conflicted"
	// AccessReasonForeignApplication means the Access application of a hostname
	// was created by another installation or another tool on the same account, so
	// this controller will not change or delete it.
	AccessReasonForeignApplication = "ForeignApplication"
	// AccessReasonProgrammed means every hostname this policy owns was handed to
	// the provisioner.
	AccessReasonProgrammed = "Programmed"
)

// accessConflictRequeueAfter is a slow backstop for a Conflicted policy. The
// transfer itself is event-driven: deleting or editing the owner fans out to every
// other AccessPolicy through the ownership-transfer watch, which re-runs the
// conflicted one immediately. Nothing here waits for this timer, so it only heals a
// claim left stranded by an event the watch could not deliver, for example when a
// policy's targets were already gone by the time it was deleted. It stays slow so a
// partially conflicted policy — one that owns some hostnames and lost another —
// does not re-run its whole tag/app/policy write sequence on a short cycle, each
// pass opening a brief zero-policy window on the hostnames it does serve.
const accessConflictRequeueAfter = 10 * time.Minute

// AccessPolicyReconciler turns an AccessPolicy into Cloudflare Access
// applications for the hostnames its target routes serve.
type AccessPolicyReconciler struct {
	client.Client

	Provisioner CloudflareProvisioner
}

// Reconcile decides deletion first, then validates, claims, resolves the targets
// and provisions the hostnames this policy owns.
func (r *AccessPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)

	policy := &cfgwv1.AccessPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !policy.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(policy, Finalizer) {
			return ctrl.Result{}, nil
		}
		if err := r.teardown(ctx, policy); err != nil {
			// Keeping the finalizer is what stops Kubernetes collecting the
			// policy while its Access applications still exist.
			return ctrl.Result{}, errors.Wrap(err, "teardown access policy")
		}
		controllerutil.RemoveFinalizer(policy, Finalizer)
		if err := r.Update(ctx, policy); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		logger.V(1).Info("access policy released", "namespace", policy.Namespace, "name", policy.Name)
		return ctrl.Result{}, nil
	}

	if !cfgwv1.HasRule(policy.Spec) {
		// An invalid edit must not turn a protected hostname public: the
		// application this policy already provisioned keeps protecting it, and only
		// deleting the policy removes it. Teardown therefore stays on the deletion
		// path, and the finalizer is neither added nor dropped here.
		return ctrl.Result{}, r.setStatus(ctx, policy,
			accessCondition(policy, accessConditionAccepted, metav1.ConditionFalse, AccessReasonInvalidRules,
				"no rule admits anyone; add an Allow, Bypass or ServiceAuth rule that selects someone — the previously provisioned Access applications are left in place, and deleting the policy removes them"),
			accessCondition(policy, accessConditionProgrammed, metav1.ConditionFalse, AccessReasonInvalidRules,
				"no rule admits anyone"),
		)
	}

	if !controllerutil.ContainsFinalizer(policy, Finalizer) {
		controllerutil.AddFinalizer(policy, Finalizer)
		if err := r.Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
		logger.V(1).Info("access policy claimed", "namespace", policy.Namespace, "name", policy.Name)
		return ctrl.Result{}, nil
	}

	hostnames, found, err := policyServedHostnames(ctx, r.Client, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return ctrl.Result{}, r.setStatus(ctx, policy,
			accessCondition(policy, accessConditionAccepted, metav1.ConditionTrue, AccessReasonProgrammed, "policy accepted"),
			accessCondition(policy, accessConditionProgrammed, metav1.ConditionFalse, AccessReasonTargetNotFound,
				"a targetRef names no HTTPRoute in this namespace"),
		)
	}
	if len(hostnames) == 0 {
		return ctrl.Result{}, r.setStatus(ctx, policy,
			accessCondition(policy, accessConditionAccepted, metav1.ConditionTrue, AccessReasonProgrammed, "policy accepted"),
			accessCondition(policy, accessConditionProgrammed, metav1.ConditionFalse, AccessReasonNoServedHostnames,
				"the target routes serve no hostname through a Gateway listener this controller serves"),
		)
	}

	owned, conflicted, err := claimedHostnames(ctx, r.Client, policy, hostnames)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The hostnames this policy owns are still provisioned when another is
	// conflicted: one conflict must not disable the rest of the policy.
	for _, hostname := range owned {
		if err := r.Provisioner.EnsureAccessApp(ctx, hostname, policy.Spec); err != nil {
			var foreign *ForeignAccessApplicationError
			if errors.As(err, &foreign) {
				// Another installation protects this hostname. Nothing will change
				// on the next attempt, so name it in the status instead of leaving
				// the object looking like a token-scope problem; the reconcile still
				// fails so it keeps retrying and the error stays in the log.
				message := fmt.Sprintf("another installation's Access application owns %s", foreign.Hostname)
				if statusErr := r.setStatus(ctx, policy,
					accessCondition(policy, accessConditionAccepted, metav1.ConditionFalse, AccessReasonForeignApplication, message),
					accessCondition(policy, accessConditionProgrammed, metav1.ConditionFalse, AccessReasonForeignApplication, message),
				); statusErr != nil {
					return ctrl.Result{}, statusErr
				}
			}
			return ctrl.Result{}, errors.Wrapf(err, "ensure access application %s", hostname)
		}
	}

	// Whatever was provisioned, a conflict rejects the whole policy, so the
	// status is Conflicted and never Programmed. The requeue is a backstop for a
	// transfer the ownership watch could not deliver.
	if len(conflicted) > 0 {
		message := fmt.Sprintf("hostnames already claimed by another AccessPolicy: %s", strings.Join(sortedUnique(conflicted), ", "))
		if err := r.setStatus(ctx, policy,
			accessCondition(policy, accessConditionAccepted, metav1.ConditionFalse, AccessReasonConflicted, message),
			accessCondition(policy, accessConditionProgrammed, metav1.ConditionFalse, AccessReasonConflicted, message),
		); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: accessConflictRequeueAfter}, nil
	}

	logger.V(1).Info("access policy programmed", "namespace", policy.Namespace, "name", policy.Name, "hostnames", owned)
	return ctrl.Result{}, r.setStatus(ctx, policy,
		accessCondition(policy, accessConditionAccepted, metav1.ConditionTrue, AccessReasonProgrammed, acceptedMessage(ctx, r.Client, policy)),
		accessCondition(policy, accessConditionProgrammed, metav1.ConditionTrue, AccessReasonProgrammed, "access applications programmed"),
	)
}

// teardown removes the Access applications this policy owned and may have
// provisioned. The candidate set is the union of the hostnames its targets
// currently serve and the hostnames they declare, because a route whose status has
// gone is still one this policy may have provisioned. A candidate another live,
// valid AccessPolicy claims is skipped regardless of ownership order: the app is
// never assumed to belong to the leaver, and the survivor's EnsureAccessApp
// updates it in place, so there is no delete-then-recreate gap. Both callers
// reach teardown only for a policy claimantIndex already excludes — terminating or
// failing HasRule — so any claimant entry is that other policy.
func (r *AccessPolicyReconciler) teardown(ctx context.Context, policy *cfgwv1.AccessPolicy) error {
	candidates, err := deletionHostnames(ctx, r.Client, policy)
	if err != nil {
		// A failed read is not proof there is nothing to delete; releasing the
		// finalizer here would orphan the live app.
		return err
	}

	claimants, err := claimantIndex(ctx, r.Client)
	if err != nil {
		return err
	}

	for _, hostname := range candidates {
		if _, claimed := claimants[hostname]; claimed {
			continue
		}
		if err := r.Provisioner.DeleteAccessApp(ctx, hostname); err != nil {
			return errors.Wrapf(err, "delete access application %s", hostname)
		}
	}
	return nil
}

// setStatus writes the two condition types, and only when they changed, so a
// reconcile that found nothing to do does not churn the object.
func (r *AccessPolicyReconciler) setStatus(ctx context.Context, policy *cfgwv1.AccessPolicy, conditions ...metav1.Condition) error {
	changed := false
	for _, condition := range conditions {
		if meta.SetStatusCondition(&policy.Status.Conditions, condition) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := r.Status().Update(ctx, policy); err != nil {
		return errors.Wrap(err, "update access policy status")
	}
	ctrl.LoggerFrom(ctx).V(1).Info("access policy status updated", "namespace", policy.Namespace, "name", policy.Name)
	return nil
}

func accessCondition(policy *cfgwv1.AccessPolicy, conditionType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: policy.Generation,
	}
}

// policyServedHostnames resolves the policy's targets and returns the sorted
// union of the hostnames they serve. found is false when none of the targetRefs
// resolves to an HTTPRoute, which is the TargetNotFound status path. A partial
// resolution is not a failure: the refs that do resolve still describe what this
// policy serves, so a single missing ref cannot drop it from the claimant set.
func policyServedHostnames(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) ([]string, bool, error) {
	routes, err := resolvableRoutes(ctx, c, policy)
	if err != nil {
		return nil, false, err
	}
	if len(routes) == 0 {
		return nil, false, nil
	}

	var hostnames []string
	for _, route := range routes {
		served, err := RouteServedHostnames(ctx, c, route)
		if err != nil {
			return nil, false, err
		}
		hostnames = append(hostnames, served...)
	}
	return sortedUnique(hostnames), true, nil
}

// deletionHostnames is what teardown clears: the hostnames this policy may have
// provisioned. It is the same set the orphan sweep treats as live, so the two can
// never drift and leave a hostname the reconciler provisioned outside the set the
// sweep protects. A non-NotFound read error is returned so teardown fails rather
// than releasing the finalizer with nothing deleted; a ref naming no route is a
// legitimate gap and simply contributes nothing.
func deletionHostnames(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) ([]string, error) {
	hostnames, err := accessPolicyHostnames(ctx, c, policy)
	if err != nil {
		return nil, err
	}
	return sets.List(hostnames), nil
}

// accessPolicyHostnames is every hostname a policy may have caused an Access
// application for: the declared hostnames of its resolvable targets, plus the
// hostnames those routes serve through a listener this controller serves.
//
// The served half is computed without the route-status gate on purpose. Status is
// written after the application exists, and IntersectingHostnames can narrow a
// route hostname down to the listener's — a route that declares "*.example.com"
// on a listener for "app.example.com" is provisioned for "app.example.com",
// which is not a declared hostname at all. Gating on status would shrink this set
// on a flap, which leaks an application on teardown and, worse, lets the sweep
// delete a live protection. Both callers take this one set, so everything the
// reconciler provisions is covered.
func accessPolicyHostnames(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) (sets.Set[string], error) {
	routes, err := resolvableRoutes(ctx, c, policy)
	if err != nil {
		return nil, err
	}

	hostnames := sets.New[string]()
	for _, route := range routes {
		for _, hostname := range route.Spec.Hostnames {
			hostnames.Insert(string(hostname))
		}
		served, err := routeServedHostnames(ctx, c, route, false)
		if err != nil {
			return nil, err
		}
		hostnames.Insert(served...)
	}
	return hostnames, nil
}

// resolvableRoutes returns the HTTPRoutes the policy's targetRefs resolve in its
// own namespace. A ref of another kind or one naming no route contributes
// nothing: v1 targets HTTPRoute only, and guessing would touch the wrong object.
// A non-NotFound read error is returned so the caller does not build a false
// ownership map from a partial read.
func resolvableRoutes(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) ([]*gatewayv1.HTTPRoute, error) {
	routes := make([]*gatewayv1.HTTPRoute, 0, len(policy.Spec.TargetRefs))
	for _, ref := range policy.Spec.TargetRefs {
		if string(ref.Kind) != "HTTPRoute" || string(ref.Group) != gatewayv1.GroupVersion.Group {
			continue
		}
		route := &gatewayv1.HTTPRoute{}
		err := c.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: string(ref.Name)}, route)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, errors.Wrapf(err, "get HTTPRoute %q", ref.Name)
		}
		routes = append(routes, route)
	}
	return routes, nil
}

// acceptedMessage names the targetRefs that did not resolve alongside the
// accepted-but-programmed status, so a dangling target is visible in the policy
// status. It never affects ownership: a ref that does not resolve contributes no
// claim either way.
func acceptedMessage(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) string {
	unresolved, err := unresolvedTargets(ctx, c, policy)
	if err != nil || len(unresolved) == 0 {
		return "policy accepted"
	}
	return "policy accepted; targetRefs not found: " + strings.Join(unresolved, ", ")
}

// unresolvedTargets returns the names of the targetRefs that name no HTTPRoute in
// the policy's namespace, sorted. A ref read failure is swallowed here: the
// message is advisory, not a status the caller acts on.
func unresolvedTargets(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy) ([]string, error) {
	var unresolved []string
	for _, ref := range policy.Spec.TargetRefs {
		if string(ref.Kind) != "HTTPRoute" || string(ref.Group) != gatewayv1.GroupVersion.Group {
			unresolved = append(unresolved, string(ref.Name))
			continue
		}
		route := &gatewayv1.HTTPRoute{}
		err := c.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: string(ref.Name)}, route)
		if err != nil {
			if apierrors.IsNotFound(err) {
				unresolved = append(unresolved, string(ref.Name))
				continue
			}
			return nil, err
		}
	}
	return sortedUnique(unresolved), nil
}

// claimedHostnames splits hostnames into the ones policy owns and the ones an
// older AccessPolicy claims. Ownership is decided from the live policies, not
// Cloudflare, so it is deterministic and holds while Cloudflare is unreachable.
func claimedHostnames(ctx context.Context, c client.Client, policy *cfgwv1.AccessPolicy, hostnames []string) ([]string, []string, error) {
	claimants, err := claimantIndex(ctx, c)
	if err != nil {
		return nil, nil, err
	}

	var owned, conflicted []string
	for _, hostname := range hostnames {
		if owner, ok := claimants[hostname]; ok && owner.key != policyKey(policy) && owner.precedes(policy) {
			conflicted = append(conflicted, hostname)
			continue
		}
		owned = append(owned, hostname)
	}
	return owned, conflicted, nil
}

// claimantIndex maps each hostname to the earliest live AccessPolicy claiming it,
// ordered by creationTimestamp, then namespace, then name. Wildcards are compared
// as literal strings. A policy whose targets only partly resolve still claims the
// hostnames its resolvable targets serve; a read error fails the whole map rather
// than producing a false owner.
func claimantIndex(ctx context.Context, c client.Client) (map[string]claimant, error) {
	policies := &cfgwv1.AccessPolicyList{}
	if err := c.List(ctx, policies); err != nil {
		return nil, errors.Wrap(err, "list AccessPolicies")
	}

	live := make([]*cfgwv1.AccessPolicy, 0, len(policies.Items))
	for i := range policies.Items {
		candidate := &policies.Items[i]
		if !candidate.DeletionTimestamp.IsZero() {
			continue
		}
		live = append(live, candidate)
	}
	// The earliest claimant is the one created first, then the one whose
	// namespace sorts first, then its name.
	sort.SliceStable(live, func(i, j int) bool {
		return claimantBefore(live[i], live[j])
	})

	index := make(map[string]claimant)
	for _, candidate := range live {
		// A policy failing HasRule provisions nothing, so it owns nothing. It keeps
		// the application it provisioned before the invalid edit, but a valid
		// policy targeting the same hostname claims it and updates that application
		// in place — protection then persists under the new owner and its rules.
		// Counting the invalid policy as a claimant would block that take-over and
		// leave the stale rules in place forever.
		if !cfgwv1.HasRule(candidate.Spec) {
			continue
		}
		served, found, err := policyServedHostnames(ctx, c, candidate)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		for _, hostname := range served {
			if _, taken := index[hostname]; taken {
				continue
			}
			index[hostname] = claimant{key: policyKey(candidate), created: candidate.CreationTimestamp}
		}
	}
	return index, nil
}

// claimant is the policy at the head of a hostname's ownership order.
type claimant struct {
	key     types.NamespacedName
	created metav1.Time
}

func policyKey(policy *cfgwv1.AccessPolicy) types.NamespacedName {
	return types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}
}

// claimantBefore reports whether a precedes b in hostname ownership:
// creationTimestamp, then namespace, then name. Namespace and name are compared
// field by field, not through the "/"-joined String(), which would order "a-x"
// before "a" ("-" < "/") and invert the namespace tie-break.
func claimantBefore(a, b *cfgwv1.AccessPolicy) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	return a.Name < b.Name
}

// precedes orders a claimant record against a policy by the same rule.
func (c claimant) precedes(policy *cfgwv1.AccessPolicy) bool {
	if !c.created.Equal(&policy.CreationTimestamp) {
		return c.created.Before(&policy.CreationTimestamp)
	}
	if c.key.Namespace != policy.Namespace {
		return c.key.Namespace < policy.Namespace
	}
	return c.key.Name < policy.Name
}

// RouteServedHostnames is the deduped, sorted set of hostnames route serves
// across the Gateways its parentRefs name. A parentRef counts only when the
// route's own status says it accepted that parent for this controller, which is
// what routeAcceptedOn decides; a parentRef whose Gateway does not exist is
// skipped.
func RouteServedHostnames(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute) ([]string, error) {
	return routeServedHostnames(ctx, c, route, true)
}

// routeServedHostnames is RouteServedHostnames with the status gate optional. The
// orphan sweep and teardown ask for the ungated set: they need every hostname the
// reconciler could have provisioned, including one whose status write has not
// landed or has been flipped away.
func routeServedHostnames(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute, requireAccepted bool) ([]string, error) {
	routeNs, err := readNamespace(ctx, c, route.Namespace)
	if err != nil {
		return nil, err
	}

	var hostnames []string
	for i := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[i]
		if !parentRefIsGateway(ref) || (requireAccepted && !routeAcceptedOn(route, ref)) {
			continue
		}

		gw := &gatewayv1.Gateway{}
		err := c.Get(ctx, types.NamespacedName{Namespace: effectiveParentNamespace(route, *ref), Name: string(ref.Name)}, gw)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, errors.Wrapf(err, "get Gateway %q", ref.Name)
		}

		for _, listener := range AttachedListeners(gw, route, routeNs, ref) {
			served, ok := IntersectingHostnames(listener, route)
			if !ok {
				continue
			}
			hostnames = append(hostnames, served...)
		}
	}
	return sortedUnique(hostnames), nil
}

// parentRefIsGateway reports whether ref names a Gateway of the Gateway API group.
func parentRefIsGateway(ref *gatewayv1.ParentReference) bool {
	group := gatewayv1.GroupVersion.Group
	if ref.Group != nil {
		group = string(*ref.Group)
	}
	kind := "Gateway"
	if ref.Kind != nil {
		kind = string(*ref.Kind)
	}
	return group == gatewayv1.GroupVersion.Group && kind == "Gateway"
}

// SetupWithManager registers the reconciler for every AccessPolicy. Two watches
// re-run the policies whose claim can change without an edit to themselves: an
// HTTPRoute's status, and any other AccessPolicy appearing or going away.
func (r *AccessPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("accesspolicy").
		For(&cfgwv1.AccessPolicy{}).
		Watches(&gatewayv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(r.policiesTargetingRoute)).
		Watches(&cfgwv1.AccessPolicy{}, handler.EnqueueRequestsFromMapFunc(r.policiesForTransfer)).
		Complete(r)
}

// policiesForTransfer enqueues every other AccessPolicy whenever any AccessPolicy
// changes, so deleting the owner of a hostname re-runs the policies that were
// Conflicted on it and they take over without waiting for an unrelated event.
// This deliberately fans out to every policy instead of mapping by shared
// hostname: the transfer must not depend on resolving a policy that is
// disappearing, and a full list is cheap at this scale.
func (r *AccessPolicyReconciler) policiesForTransfer(ctx context.Context, obj client.Object) []reconcile.Request {
	changed, ok := obj.(*cfgwv1.AccessPolicy)
	if !ok {
		return nil
	}

	policies := &cfgwv1.AccessPolicyList{}
	if err := r.List(ctx, policies); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list AccessPolicies for ownership transfer", "accesspolicy", changed.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range policies.Items {
		policy := &policies.Items[i]
		if policyKey(policy) == policyKey(changed) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: policyKey(policy)})
	}
	return requests
}

// policiesTargetingRoute enqueues every AccessPolicy in the route's namespace
// whose targetRefs name it.
func (r *AccessPolicyReconciler) policiesTargetingRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayv1.HTTPRoute)
	if !ok {
		return nil
	}

	policies := &cfgwv1.AccessPolicyList{}
	if err := r.List(ctx, policies, client.InNamespace(route.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list AccessPolicies for HTTPRoute change", "httproute", route.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range policies.Items {
		policy := &policies.Items[i]
		if !targetsRoute(policy, route.Name) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: policyKey(policy)})
	}
	return requests
}

func targetsRoute(policy *cfgwv1.AccessPolicy, name string) bool {
	for _, ref := range policy.Spec.TargetRefs {
		if string(ref.Kind) == "HTTPRoute" && string(ref.Group) == gatewayv1.GroupVersion.Group && string(ref.Name) == name {
			return true
		}
	}
	return false
}

// sortedUnique returns values sorted, deduped, never nil.
func sortedUnique(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
