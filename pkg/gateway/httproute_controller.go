package gateway

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

// HTTPRouteReconciler reports whether a route attaches to the Gateways of this
// implementation, and why not when it does not. Status is shared between
// controllers, so it writes only the entries it owns.
type HTTPRouteReconciler struct {
	client.Client
}

// Reconcile reports the attachment of one HTTPRoute.
func (r *HTTPRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	route := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, req.NamespacedName, route); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !route.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	ours, err := r.parentStatuses(ctx, route)
	if err != nil {
		return ctrl.Result{}, err
	}

	merged := mergeParentStatuses(route.Status.Parents, ours)
	if equality.Semantic.DeepEqual(route.Status.Parents, merged) {
		return ctrl.Result{}, nil
	}

	route.Status.Parents = merged
	if err := r.Status().Update(ctx, route); err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "update HTTPRoute %s/%s status", route.Namespace, route.Name)
	}
	return ctrl.Result{}, nil
}

// parentStatuses computes one status entry per parentRef that selects a Gateway
// of this class. A parentRef that resolves to nothing — a missing Gateway, or one
// another controller owns — produces no entry at all, so we never report on a
// parent we do not serve.
func (r *HTTPRouteReconciler) parentStatuses(ctx context.Context, route *gatewayv1.HTTPRoute) ([]gatewayv1.RouteParentStatus, error) {
	var statuses []gatewayv1.RouteParentStatus
	for i := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[i]

		gw, ours, err := r.resolveParentGateway(ctx, route, ref)
		if err != nil {
			return nil, err
		}
		if !ours {
			continue
		}

		routeNs, err := r.routeNamespace(ctx, route)
		if err != nil {
			return nil, err
		}

		attached := AttachedListeners(gw, route, routeNs, ref)
		resolved, err := resolvedRefsCondition(ctx, r.Client, route)
		if err != nil {
			return nil, err
		}

		statuses = append(statuses, gatewayv1.RouteParentStatus{
			ParentRef:      *ref,
			ControllerName: ControllerName,
			Conditions: []metav1.Condition{
				acceptedCondition(route, gw, ref, attached, routeNs),
				resolved,
			},
		})
	}
	return statuses, nil
}

// resolveParentGateway returns the Gateway a parentRef names, and whether this
// implementation serves it.
func (r *HTTPRouteReconciler) resolveParentGateway(ctx context.Context, route *gatewayv1.HTTPRoute, ref *gatewayv1.ParentReference) (*gatewayv1.Gateway, bool, error) {
	group := gatewayv1.GroupVersion.Group
	if ref.Group != nil {
		group = string(*ref.Group)
	}
	kind := "Gateway"
	if ref.Kind != nil {
		kind = string(*ref.Kind)
	}
	if group != gatewayv1.GroupVersion.Group || kind != "Gateway" {
		return nil, false, nil
	}

	namespace := route.Namespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}

	gw := &gatewayv1.Gateway{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}, gw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrapf(err, "get parent Gateway %s/%s", namespace, ref.Name)
	}

	gc := &gatewayv1.GatewayClass{}
	if err := r.Get(ctx, types.NamespacedName{Name: string(gw.Spec.GatewayClassName)}, gc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrapf(err, "get GatewayClass %q", gw.Spec.GatewayClassName)
	}
	if gc.Spec.ControllerName != ControllerName {
		return nil, false, nil
	}
	return gw, true, nil
}

func (r *HTTPRouteReconciler) routeNamespace(ctx context.Context, route *gatewayv1.HTTPRoute) (*corev1.Namespace, error) {
	namespace := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: route.Namespace}, namespace); err != nil {
		if apierrors.IsNotFound(err) {
			// Not readable: the Selector form of allowedRoutes then matches
			// nothing, which is the safe answer.
			return nil, nil
		}
		return nil, errors.Wrapf(err, "get Namespace %q", route.Namespace)
	}
	return namespace, nil
}

// acceptedCondition reports whether any listener serves this route through this
// parent, and names the most specific reason why none does.
func acceptedCondition(
	route *gatewayv1.HTTPRoute,
	gw *gatewayv1.Gateway,
	ref *gatewayv1.ParentReference,
	attached []gatewayv1.Listener,
	routeNs *corev1.Namespace,
) metav1.Condition {
	if len(attached) > 0 {
		return metav1.Condition{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.RouteReasonAccepted),
			Message:            fmt.Sprintf("Route is accepted by %d listener(s) of Gateway %s/%s", len(attached), gw.Namespace, gw.Name),
			ObservedGeneration: route.Generation,
		}
	}

	reason, message := rejectionReason(route, gw, ref, routeNs)
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionAccepted),
		Status:             metav1.ConditionFalse,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: route.Generation,
	}
}

func rejectionReason(
	route *gatewayv1.HTTPRoute,
	gw *gatewayv1.Gateway,
	ref *gatewayv1.ParentReference,
	routeNs *corev1.Namespace,
) (gatewayv1.RouteConditionReason, string) {
	var candidates []gatewayv1.Listener
	for _, listener := range gw.Spec.Listeners {
		if parentRefSelectsListener(ref, listener) {
			candidates = append(candidates, listener)
		}
	}
	if len(candidates) == 0 {
		return gatewayv1.RouteReasonNoMatchingParent,
			fmt.Sprintf("Gateway %s/%s has no listener matching sectionName %q and port %v",
				gw.Namespace, gw.Name, sectionNameOf(ref), portOf(ref))
	}

	for _, listener := range candidates {
		if RouteAllowedByListener(gw, listener, route, routeNs) {
			return gatewayv1.RouteReasonNoMatchingListenerHostname,
				fmt.Sprintf("No listener hostname of Gateway %s/%s matches the route hostnames %v",
					gw.Namespace, gw.Name, route.Spec.Hostnames)
		}
	}

	return gatewayv1.RouteReasonNotAllowedByListeners,
		fmt.Sprintf("No listener of Gateway %s/%s allows this route: allowedRoutes rejects its namespace or kind",
			gw.Namespace, gw.Name)
}

// resolvedRefsCondition reports whether every backend of the route can be
// served. A transient API error is returned rather than reported as a condition:
// an unreadable Service is not the same as a missing one.
func resolvedRefsCondition(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute) (metav1.Condition, error) {
	resolved, reason, message, err := ResolveBackends(ctx, c, route)
	if err != nil {
		return metav1.Condition{}, err
	}

	condition := metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             metav1.ConditionTrue,
		Reason:             string(reason),
		Message:            "All backendRefs resolved",
		ObservedGeneration: route.Generation,
	}
	if !resolved {
		condition.Status = metav1.ConditionFalse
		condition.Message = message
	}
	return condition, nil
}

func sectionNameOf(ref *gatewayv1.ParentReference) string {
	if ref.SectionName == nil {
		return ""
	}
	return string(*ref.SectionName)
}

func portOf(ref *gatewayv1.ParentReference) string {
	if ref.Port == nil {
		return ""
	}
	return fmt.Sprintf("%d", *ref.Port)
}

// mergeParentStatuses keeps every entry another controller wrote, exactly as it
// wrote it, and replaces ours. Conditions of ours that this reconcile did not
// recompute are carried over, so a later plan can add a condition without the
// earlier one being dropped.
func mergeParentStatuses(previous, ours []gatewayv1.RouteParentStatus) []gatewayv1.RouteParentStatus {
	merged := make([]gatewayv1.RouteParentStatus, 0, len(previous)+len(ours))
	for i := range previous {
		if previous[i].ControllerName != ControllerName {
			merged = append(merged, previous[i])
		}
	}

	for i := range ours {
		// Carry existing conditions over so a later plan can add one without
		// dropping the others; SetStatusCondition fills the required
		// lastTransitionTime and preserves it while the status is unchanged.
		entry := gatewayv1.RouteParentStatus{
			ParentRef:      ours[i].ParentRef,
			ControllerName: ControllerName,
		}
		if existing, ok := findOurParentStatus(previous, entry.ParentRef); ok {
			// Copy: SetStatusCondition writes into the slice, and sharing the
			// array would mutate the status object this reconcile compares
			// against, hiding the change from the equality guard.
			entry.Conditions = make([]metav1.Condition, len(existing.Conditions))
			copy(entry.Conditions, existing.Conditions)
		}
		for j := range ours[i].Conditions {
			meta.SetStatusCondition(&entry.Conditions, ours[i].Conditions[j])
		}
		merged = append(merged, entry)
	}
	return merged
}

func findOurParentStatus(parents []gatewayv1.RouteParentStatus, ref gatewayv1.ParentReference) (gatewayv1.RouteParentStatus, bool) {
	for i := range parents {
		if parents[i].ControllerName != ControllerName {
			continue
		}
		if equality.Semantic.DeepEqual(parents[i].ParentRef, ref) {
			return parents[i], true
		}
	}
	return gatewayv1.RouteParentStatus{}, false
}

// SetupWithManager watches the objects that can change a route's attachment: the
// route itself, the Gateways it may attach to, the class those Gateways claim,
// and namespaces (their labels gate the Selector form of allowedRoutes).
func (r *HTTPRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("httproute").
		For(&gatewayv1.HTTPRoute{}).
		Watches(&gatewayv1.Gateway{}, handler.EnqueueRequestsFromMapFunc(r.routesReferencingGateway)).
		Watches(&gatewayv1.GatewayClass{}, handler.EnqueueRequestsFromMapFunc(r.routesReferencingClass)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.routesInChangedNamespace)).
		Watches(&gatewayv1beta1.ReferenceGrant{}, handler.EnqueueRequestsFromMapFunc(r.routesReferencingGrant)).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.routesReferencingService)).
		Complete(r)
}

func (r *HTTPRouteReconciler) routesReferencingGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	gw, ok := obj.(*gatewayv1.Gateway)
	if !ok {
		return nil
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, routes); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list HTTPRoutes for Gateway change", "gateway", gw.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range routes.Items {
		route := &routes.Items[i]
		if !routeParentRefsGateway(route, gw) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: route.Namespace, Name: route.Name},
		})
	}
	return requests
}

func routeParentRefsGateway(route *gatewayv1.HTTPRoute, gw *gatewayv1.Gateway) bool {
	for i := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[i]
		namespace := route.Namespace
		if ref.Namespace != nil {
			namespace = string(*ref.Namespace)
		}
		if namespace == gw.Namespace && string(ref.Name) == gw.Name {
			return true
		}
	}
	return false
}

func (r *HTTPRouteReconciler) routesReferencingClass(ctx context.Context, obj client.Object) []reconcile.Request {
	gc, ok := obj.(*gatewayv1.GatewayClass)
	if !ok || gc.Spec.ControllerName != ControllerName {
		return nil
	}

	gateways := &gatewayv1.GatewayList{}
	if err := r.List(ctx, gateways); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list Gateways for GatewayClass change", "gatewayclass", gc.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		if string(gw.Spec.GatewayClassName) != gc.Name {
			continue
		}
		requests = append(requests, r.routesReferencingGateway(ctx, gw)...)
	}
	return requests
}

func (r *HTTPRouteReconciler) routesInChangedNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	namespace, ok := obj.(*corev1.Namespace)
	if !ok {
		return nil
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, routes, client.InNamespace(namespace.Name)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list HTTPRoutes for Namespace change", "namespace", namespace.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range routes.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: routes.Items[i].Namespace, Name: routes.Items[i].Name},
		})
	}
	return requests
}

// routesReferencingGrant enqueues the routes that reference a backend in the
// grant's namespace, so granting cross-namespace access resolves a reference that
// was already reported as refused — without the route being edited.
// routesReferencingService covers both directions of backend churn: a Service
// created after the route (the order `kubectl apply -f dir/` produces) and one
// deleted underneath it. Without this the route keeps reporting the last answer
// until an unrelated event.
func (r *HTTPRouteReconciler) routesReferencingService(ctx context.Context, obj client.Object) []reconcile.Request {
	service, ok := obj.(*corev1.Service)
	if !ok {
		return nil
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, routes); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list HTTPRoutes for Service change", "service", service.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range routes.Items {
		route := &routes.Items[i]
		if !routeReferencesService(route, service.Namespace, service.Name) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	}
	return requests
}

func routeReferencesService(route *gatewayv1.HTTPRoute, namespace string, name string) bool {
	for _, rule := range route.Spec.Rules {
		for i := range rule.BackendRefs {
			backend := &rule.BackendRefs[i].BackendObjectReference
			backendNamespace := route.Namespace
			if backend.Namespace != nil {
				backendNamespace = string(*backend.Namespace)
			}
			if backendNamespace == namespace && string(backend.Name) == name {
				return true
			}
		}
	}
	return false
}

func (r *HTTPRouteReconciler) routesReferencingGrant(ctx context.Context, obj client.Object) []reconcile.Request {
	grant, ok := obj.(*gatewayv1beta1.ReferenceGrant)
	if !ok {
		return nil
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, routes); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list HTTPRoutes for ReferenceGrant change", "namespace", grant.Namespace)
		return nil
	}

	var requests []reconcile.Request
	for i := range routes.Items {
		route := &routes.Items[i]
		if !routeReferencesNamespace(route, grant.Namespace) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: route.Namespace, Name: route.Name},
		})
	}
	return requests
}

func routeReferencesNamespace(route *gatewayv1.HTTPRoute, namespace string) bool {
	for ruleIndex := range route.Spec.Rules {
		for refIndex := range route.Spec.Rules[ruleIndex].BackendRefs {
			ref := route.Spec.Rules[ruleIndex].BackendRefs[refIndex].BackendRef
			if ref.Namespace != nil && string(*ref.Namespace) == namespace {
				return true
			}
		}
	}
	return false
}
