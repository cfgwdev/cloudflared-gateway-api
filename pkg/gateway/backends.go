package gateway

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

// ResolveBackends reports whether every backend of route can be served: the kind
// must be a core Service, a cross-namespace reference must be permitted by a
// ReferenceGrant in the target namespace, and the Service must exist.
//
// The grant is checked before the Service, so a route cannot use the error reason
// to learn whether a Service it may not reference exists.
func ResolveBackends(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute) (bool, gatewayv1.RouteConditionReason, string, error) {
	for ruleIndex := range route.Spec.Rules {
		rule := &route.Spec.Rules[ruleIndex]
		for refIndex := range rule.BackendRefs {
			ref := rule.BackendRefs[refIndex].BackendRef
			group := ""
			if ref.Group != nil {
				group = string(*ref.Group)
			}
			kind := "Service"
			if ref.Kind != nil {
				kind = string(*ref.Kind)
			}
			if group != "" || kind != "Service" {
				return false, gatewayv1.RouteReasonInvalidKind,
					fmt.Sprintf("backendRef %q is a %s.%s: only a core Service is supported", ref.Name, kind, group), nil
			}

			namespace := route.Namespace
			if ref.Namespace != nil {
				namespace = string(*ref.Namespace)
			}

			if namespace != route.Namespace {
				permitted, err := permittedInNamespace(ctx, c, namespace, route.Namespace, string(ref.Name))
				if err != nil {
					return false, "", "", err
				}
				if !permitted {
					return false, gatewayv1.RouteReasonRefNotPermitted,
						fmt.Sprintf("backendRef %s/%s is not permitted: no ReferenceGrant in %s allows HTTPRoutes from %s",
							namespace, ref.Name, namespace, route.Namespace), nil
				}
			}

			service := &corev1.Service{}
			err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}, service)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return false, gatewayv1.RouteReasonBackendNotFound,
						fmt.Sprintf("backendRef Service %s/%s does not exist", namespace, ref.Name), nil
				}
				return false, "", "", errors.Wrapf(err, "get backend Service %s/%s", namespace, ref.Name)
			}
		}
	}

	return true, gatewayv1.RouteReasonResolvedRefs, "", nil
}

func permittedInNamespace(ctx context.Context, c client.Client, backendNamespace string, fromNamespace string, toName string) (bool, error) {
	grants := &gatewayv1beta1.ReferenceGrantList{}
	if err := c.List(ctx, grants, client.InNamespace(backendNamespace)); err != nil {
		return false, errors.Wrapf(err, "list ReferenceGrants in %s", backendNamespace)
	}
	return PermittedByReferenceGrant(grants.Items, fromNamespace, toName), nil
}

// PermittedByReferenceGrant reports whether any of grants permits an HTTPRoute in
// fromNamespace to reference the named Service. A grant with no target name
// permits every Service in its namespace.
func PermittedByReferenceGrant(grants []gatewayv1beta1.ReferenceGrant, fromNamespace string, toName string) bool {
	for i := range grants {
		if !grantHasFrom(&grants[i], fromNamespace) {
			continue
		}
		if grantHasServiceTarget(&grants[i], toName) {
			return true
		}
	}
	return false
}

func grantHasFrom(grant *gatewayv1beta1.ReferenceGrant, namespace string) bool {
	for _, from := range grant.Spec.From {
		if string(from.Group) == gatewayv1.GroupVersion.Group &&
			string(from.Kind) == "HTTPRoute" &&
			string(from.Namespace) == namespace {
			return true
		}
	}
	return false
}

func grantHasServiceTarget(grant *gatewayv1beta1.ReferenceGrant, name string) bool {
	for _, to := range grant.Spec.To {
		if string(to.Group) != "" || string(to.Kind) != "Service" {
			continue
		}
		if to.Name == nil || string(*to.Name) == name {
			return true
		}
	}
	return false
}
