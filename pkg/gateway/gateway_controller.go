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
			return ctrl.Result{}, err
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
		Watches(&gatewayv1.GatewayClass{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysReferencing)).
		Watches(&cfgwv1.GatewayClassConfig{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysReferencingConfig)).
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
