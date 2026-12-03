// Package gateway holds the Gateway API controllers of this implementation.
package gateway

import (
	"context"
	"fmt"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ControllerName is the controller name this implementation claims on
// GatewayClass resources. GatewayClasses with any other value belong to another
// implementation and are never touched.
const ControllerName gatewayv1.GatewayController = "cfgw.dev/controller"

// parametersKind is the only kind accepted in GatewayClass.spec.parametersRef.
// The referent is cluster scoped, matching GatewayClass itself.
const parametersKind = "GatewayClassConfig"

// claimedByUs filters out GatewayClasses owned by other implementations before
// they are ever enqueued.
var claimedByUs = predicate.NewPredicateFuncs(func(obj client.Object) bool {
	gc, ok := obj.(*gatewayv1.GatewayClass)
	return ok && gc.Spec.ControllerName == ControllerName
})

// GatewayClassReconciler reports whether the GatewayClasses claiming
// ControllerName are accepted, based on the parameters they reference.
type GatewayClassReconciler struct {
	client.Client
}

// Reconcile sets the Accepted condition on the GatewayClass named in req.
func (r *GatewayClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)

	gc := &gatewayv1.GatewayClass{}
	if err := r.Get(ctx, req.NamespacedName, gc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if gc.Spec.ControllerName != ControllerName {
		// Another implementation owns this GatewayClass. Writing status here
		// would fight that controller, so leave the object completely untouched.
		return ctrl.Result{}, nil
	}

	condition := metav1.Condition{
		Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
		Status:             metav1.ConditionTrue,
		Reason:             string(gatewayv1.GatewayClassReasonAccepted),
		Message:            "GatewayClass accepted: no parametersRef configured",
		ObservedGeneration: gc.Generation,
	}

	if ref := gc.Spec.ParametersRef; ref != nil {
		accepted, message, err := r.resolveParametersRef(ctx, ref)
		if err != nil {
			return ctrl.Result{}, err
		}
		if accepted {
			condition.Message = fmt.Sprintf("GatewayClass accepted: parameters resolved from GatewayClassConfig %q", ref.Name)
		} else {
			condition.Status = metav1.ConditionFalse
			condition.Reason = string(gatewayv1.GatewayClassReasonInvalidParameters)
			condition.Message = message
		}
	}

	// SetStatusCondition records the observed generation and only reports a
	// change when a field actually differs, which keeps a status write from
	// feeding an endless reconcile loop.
	if !meta.SetStatusCondition(&gc.Status.Conditions, condition) {
		return ctrl.Result{}, nil
	}
	if err := r.Status().Update(ctx, gc); err != nil {
		return ctrl.Result{}, err
	}

	logger.V(1).Info("GatewayClass status updated", "accepted", condition.Status == metav1.ConditionTrue, "reason", condition.Reason)
	return ctrl.Result{}, nil
}

// resolveParametersRef checks that ref points at an existing GatewayClassConfig
// and returns a message explaining any rejection. A non-nil error means the
// answer is unknown and the request should be retried.
func (r *GatewayClassReconciler) resolveParametersRef(ctx context.Context, ref *gatewayv1.ParametersReference) (bool, string, error) {
	if string(ref.Group) != cfgwv1.GroupVersion.Group || string(ref.Kind) != parametersKind {
		return false, fmt.Sprintf("unsupported parametersRef: want group %q kind %q, got group %q kind %q",
			cfgwv1.GroupVersion.Group, parametersKind, ref.Group, ref.Kind), nil
	}

	// A cluster-scoped referent must not name a namespace, so a set namespace is
	// a client error rather than a field to silently ignore.
	if ref.Namespace != nil && *ref.Namespace != "" {
		return false, fmt.Sprintf("parametersRef must not set namespace %q: %s is cluster scoped", *ref.Namespace, parametersKind), nil
	}

	config := &cfgwv1.GatewayClassConfig{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name}, config); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("referenced %s %q not found", parametersKind, ref.Name), nil
		}
		return false, "", err
	}

	// The referent exists but carries no usable zone. Rejecting it here keeps a
	// value the later DNS work would paste into record names from ever reaching
	// that code; the CRD's minimum length catches an absent value, so this also
	// covers a value made only of whitespace.
	if strings.TrimSpace(config.Spec.BaseDomain) == "" {
		return false, fmt.Sprintf("referenced %s %q has an empty spec.baseDomain; set it to the DNS zone this controller manages", parametersKind, ref.Name), nil
	}

	return true, "", nil
}

// SetupWithManager registers the reconciler for the GatewayClasses claiming
// ControllerName.
func (r *GatewayClassReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("gatewayclass").
		For(&gatewayv1.GatewayClass{}, builder.WithPredicates(claimedByUs)).
		Watches(&cfgwv1.GatewayClassConfig{}, handler.EnqueueRequestsFromMapFunc(r.gatewayClassesReferencing)).
		Complete(r)
}

// gatewayClassesReferencing enqueues the GatewayClasses whose parametersRef
// names the changed GatewayClassConfig. Without this, a GatewayClass rejected
// because its config did not exist yet would stay rejected until the class
// itself was edited.
func (r *GatewayClassReconciler) gatewayClassesReferencing(ctx context.Context, obj client.Object) []reconcile.Request {
	classes := &gatewayv1.GatewayClassList{}
	if err := r.List(ctx, classes); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "unable to list GatewayClasses for GatewayClassConfig change", "gatewayclassconfig", obj.GetName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(classes.Items))
	for i := range classes.Items {
		gc := &classes.Items[i]
		ref := gc.Spec.ParametersRef
		if gc.Spec.ControllerName != ControllerName || ref == nil || ref.Name != obj.GetName() {
			continue
		}
		if string(ref.Group) != cfgwv1.GroupVersion.Group || string(ref.Kind) != parametersKind {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: gc.Name}})
	}
	return requests
}
