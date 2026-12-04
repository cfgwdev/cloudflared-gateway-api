package gateway

import (
	"context"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/controller"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/recorder"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Finalizer blocks deletion of a Gateway until the remote Cloudflare state it
// caused (tunnel, DNS records) is gone. Owner references only cover in-cluster
// objects, so without this the tunnel would leak on every Gateway deletion.
const Finalizer = "cfgw.dev/finalizer"

// GatewayReconciler provisions the data plane of the Gateways that claim
// ControllerName through their GatewayClass.
type GatewayReconciler struct {
	client.Client

	Provisioner CloudflareProvisioner

	// ClusterDomain is used to build Service FQDNs inside the cluster.
	ClusterDomain string
	// DefaultProxyImage and DefaultProxyReplicas apply when the Gateway's
	// GatewayClassConfig does not set them.
	DefaultProxyImage    string
	DefaultProxyReplicas int32

	// The cloudflared connector settings, identical for every Gateway; only the
	// names, labels and owner are per Gateway.
	CloudflaredImage           string
	CloudflaredImagePullPolicy string
	CloudflaredProtocol        string
	CloudflaredExtraArgs       []string
	CloudflaredReplicas        int32
	// CloudflaredCustomization is the operator's pod template override, loaded
	// from --cloudflared-deployment-config; Hash identifies its content.
	CloudflaredCustomization     *controller.CloudflaredDeploymentConfig
	CloudflaredCustomizationHash string

	// Recorder publishes the problems a Gateway's status cannot express, such as
	// a hostname another tunnel already publishes. It may be nil.
	Recorder recorder.EventRecorder
}

// warn records an event, tolerating the reconcilers tests build without one.
func (r *GatewayReconciler) warn(gw *gatewayv1.Gateway, reason string, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(gw, nil, corev1.EventTypeWarning, reason, "PublishHostnames", "%s", message)
}

// Reconcile claims the Gateway, provisions its data plane, and tears the remote
// state down when it is deleted.
func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)

	gw := &gatewayv1.Gateway{}
	if err := r.Get(ctx, req.NamespacedName, gw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Deletion is decided before claiming: our finalizer, not the GatewayClass,
	// is the proof that the remote state is ours. Deleting the class first — what
	// `kubectl delete -f` and a Helm uninstall do — must not strand a Gateway in
	// Terminating forever.
	if !gw.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(gw, Finalizer) {
			return ctrl.Result{}, nil
		}
		if err := r.teardown(ctx, gw); err != nil {
			// Keeping the finalizer is what stops Kubernetes from garbage
			// collecting the in-cluster objects while the tunnel and its DNS
			// records still exist.
			return ctrl.Result{}, errors.Wrap(err, "teardown gateway")
		}
		controllerutil.RemoveFinalizer(gw, Finalizer)
		if err := r.Update(ctx, gw); err != nil {
			// The cache can still hold this object after the API server removed
			// it, in which case there is nothing left to release.
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		logger.V(1).Info("gateway released", "namespace", gw.Namespace, "name", gw.Name)
		return ctrl.Result{}, nil
	}

	claimed, err := r.claimed(ctx, gw)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !claimed {
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(gw, Finalizer) {
		controllerutil.AddFinalizer(gw, Finalizer)
		if err := r.Update(ctx, gw); err != nil {
			return ctrl.Result{}, err
		}
		logger.V(1).Info("gateway claimed", "namespace", gw.Namespace, "name", gw.Name)
		return ctrl.Result{}, nil
	}

	address, provisionErr := r.provision(ctx, gw)

	listeners := ValidateListeners(gw)
	counts, err := CountAttachedRoutes(ctx, r.Client, gw)
	if err != nil {
		return ctrl.Result{}, err
	}
	SetAttachedRoutes(listeners, counts)
	if provisionErr == nil {
		MarkProgrammed(listeners)
	}
	StampListenerTransitionTimes(listeners, gw.Status.Listeners, metav1.Now())

	statusChanged := meta.SetStatusCondition(&gw.Status.Conditions, GatewayAcceptedCondition(gw, listeners))

	var programmed metav1.Condition
	if provisionErr == nil {
		programmed = GatewayProgrammedCondition(gw, gatewayv1.GatewayReasonProgrammed, "Gateway programmed at "+address)
	} else {
		reason := gatewayv1.GatewayReasonPending
		if errors.Is(provisionErr, ErrNoBaseDomain) {
			reason = gatewayv1.GatewayReasonAddressNotAssigned
		}
		programmed = GatewayProgrammedCondition(gw, reason, provisionErr.Error())
	}
	if meta.SetStatusCondition(&gw.Status.Conditions, programmed) {
		statusChanged = true
	}

	if provisionErr == nil {
		addresses := []gatewayv1.GatewayStatusAddress{{
			Type:  ptr.To(gatewayv1.HostnameAddressType),
			Value: address,
		}}
		if !equality.Semantic.DeepEqual(gw.Status.Addresses, addresses) {
			gw.Status.Addresses = addresses
			statusChanged = true
		}
	}

	if !equality.Semantic.DeepEqual(gw.Status.Listeners, listeners) {
		gw.Status.Listeners = listeners
		statusChanged = true
	}

	if statusChanged {
		if err := r.Status().Update(ctx, gw); err != nil {
			return ctrl.Result{}, err
		}
		logger.V(1).Info("gateway status updated", "namespace", gw.Namespace, "name", gw.Name)
	}

	if provisionErr == nil {
		return ctrl.Result{}, nil
	}
	if errors.Is(provisionErr, ErrNoBaseDomain) {
		// A missing zone is a configuration gap the user can fix at any time, so
		// the Gateway is retried on a timer instead of hot-looping on an error.
		return ctrl.Result{RequeueAfter: baseDomainRetryInterval}, nil
	}
	return ctrl.Result{}, provisionErr
}

// claimed reports whether the GatewayClass of gw names this implementation. A
// class that does not exist yet claims nothing: the Gateway is reconciled again
// once it appears, see gatewaysReferencing.
func (r *GatewayReconciler) claimed(ctx context.Context, gw *gatewayv1.Gateway) (bool, error) {
	gc := &gatewayv1.GatewayClass{}
	err := r.Get(ctx, types.NamespacedName{Name: string(gw.Spec.GatewayClassName)}, gc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrapf(err, "get GatewayClass %q", gw.Spec.GatewayClassName)
	}
	return gc.Spec.ControllerName == ControllerName, nil
}

// SetupWithManager registers the reconciler for every Gateway. Claiming is
// decided in Reconcile rather than in a predicate because it needs the
// GatewayClass, an object the event does not carry.
func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("gateway").
		For(&gatewayv1.Gateway{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Secret{}).
		// The RouteTable is this Gateway's routing table: a hand-deleted or
		// hand-edited one must be rebuilt from the routes, not left to fail closed.
		Owns(&cfgwv1.RouteTable{}).
		Watches(&gatewayv1.GatewayClass{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysReferencing)).
		Watches(&cfgwv1.GatewayClassConfig{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysReferencingConfig)).
		Watches(&gatewayv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysForRoute)).
		Complete(r)
}

// gatewaysReferencingConfig enqueues the Gateways of every class that reads the
// changed configuration, so an edit to the base domain or the proxy settings is
// applied instead of waiting for an unrelated event.
func (r *GatewayReconciler) gatewaysReferencingConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	config, ok := obj.(*cfgwv1.GatewayClassConfig)
	if !ok {
		return nil
	}

	classes := &gatewayv1.GatewayClassList{}
	if err := r.List(ctx, classes); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list GatewayClasses for GatewayClassConfig change", "gatewayclassconfig", config.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range classes.Items {
		gc := &classes.Items[i]
		if gc.Spec.ControllerName != ControllerName || gc.Spec.ParametersRef == nil || gc.Spec.ParametersRef.Name != config.Name {
			continue
		}
		requests = append(requests, r.gatewaysReferencing(ctx, gc)...)
	}
	return requests
}

// gatewaysReferencing enqueues the Gateways whose gatewayClassName names the
// changed GatewayClass, so a Gateway created before its class is still adopted.
func (r *GatewayReconciler) gatewaysReferencing(ctx context.Context, obj client.Object) []reconcile.Request {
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
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name},
		})
	}
	return requests
}

// CountAttachedRoutes reports, per listener, how many HTTPRoutes attach to it. A
// route only counts once it reports itself accepted on this parent, so the number
// matches what the route says rather than a second opinion computed here.
func CountAttachedRoutes(ctx context.Context, c client.Reader, gw *gatewayv1.Gateway) (map[gatewayv1.SectionName]int32, error) {
	counts := make(map[gatewayv1.SectionName]int32, len(gw.Spec.Listeners))
	for i := range gw.Spec.Listeners {
		counts[gw.Spec.Listeners[i].Name] = 0
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes); err != nil {
		return nil, errors.Wrap(err, "list HTTPRoutes")
	}

	for i := range routes.Items {
		route := &routes.Items[i]
		refs := parentRefsToGateway(route, gw)
		if len(refs) == 0 {
			continue
		}

		routeNs, err := readNamespace(ctx, c, route.Namespace)
		if err != nil {
			return nil, err
		}

		// Two parentRefs can select the same listener, so a route counts once
		// per listener however many of its refs reach it.
		counted := map[gatewayv1.SectionName]bool{}
		for _, ref := range refs {
			if !routeAcceptedOn(route, ref) {
				continue
			}
			for _, listener := range AttachedListeners(gw, route, routeNs, ref) {
				if counted[listener.Name] {
					continue
				}
				counted[listener.Name] = true
				counts[listener.Name]++
			}
		}
	}
	return counts, nil
}

func readNamespace(ctx context.Context, c client.Reader, name string) (*corev1.Namespace, error) {
	namespace := &corev1.Namespace{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, namespace); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrapf(err, "get Namespace %q", name)
	}
	return namespace, nil
}

// parentRefsToGateway returns every parentRef of the route that names gw. A
// route may attach to more than one listener of the same Gateway through
// separate refs, so all of them have to be honoured.
func parentRefsToGateway(route *gatewayv1.HTTPRoute, gw *gatewayv1.Gateway) []*gatewayv1.ParentReference {
	var refs []*gatewayv1.ParentReference
	for i := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[i]
		namespace := route.Namespace
		if ref.Namespace != nil {
			namespace = string(*ref.Namespace)
		}
		if namespace == gw.Namespace && string(ref.Name) == gw.Name {
			refs = append(refs, ref)
		}
	}
	return refs
}

// routeAcceptedOn reports whether the route's own status says it accepted the
// parent. The comparison ignores the group and kind defaults the API server
// fills in, so the entry is found whether or not it was round-tripped.
func routeAcceptedOn(route *gatewayv1.HTTPRoute, ref *gatewayv1.ParentReference) bool {
	for i := range route.Status.Parents {
		parent := &route.Status.Parents[i]
		if parent.ControllerName != ControllerName || !sameParentRef(route, parent.ParentRef, *ref) {
			continue
		}
		condition := meta.FindStatusCondition(parent.Conditions, string(gatewayv1.RouteConditionAccepted))
		return condition != nil && condition.Status == metav1.ConditionTrue
	}
	return false
}

func sameParentRef(route *gatewayv1.HTTPRoute, a, b gatewayv1.ParentReference) bool {
	return effectiveParentNamespace(route, a) == effectiveParentNamespace(route, b) &&
		a.Name == b.Name &&
		ptr.Deref(a.SectionName, "") == ptr.Deref(b.SectionName, "") &&
		ptr.Deref(a.Port, 0) == ptr.Deref(b.Port, 0)
}

func effectiveParentNamespace(route *gatewayv1.HTTPRoute, ref gatewayv1.ParentReference) string {
	if ref.Namespace != nil {
		return string(*ref.Namespace)
	}
	return route.Namespace
}

// gatewaysForRoute enqueues the Gateway each parentRef of the route names, so a
// route appearing, changing or disappearing re-counts on the Gateway.
func (r *GatewayReconciler) gatewaysForRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayv1.HTTPRoute)
	if !ok {
		return nil
	}

	var requests []reconcile.Request
	for i := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[i]
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: effectiveParentNamespace(route, *ref),
				Name:      string(ref.Name),
			},
		})
	}
	return requests
}
