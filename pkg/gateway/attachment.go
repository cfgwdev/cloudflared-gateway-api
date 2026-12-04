package gateway

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// RouteAllowedByListener reports whether listener of gw admits route. Two things
// gate admission: the kind of route the listener opted into, and the namespace
// the route lives in. routeNs is the route's namespace object, needed for the
// Selector form; a namespace that cannot be read is never assumed to match.
func RouteAllowedByListener(gw *gatewayv1.Gateway, listener gatewayv1.Listener, route *gatewayv1.HTTPRoute, routeNs *corev1.Namespace) bool {
	return listenerAllowsKind(listener) && listenerAllowsNamespace(gw, listener, route, routeNs)
}

// listenerAllowsKind defaults to allowing HTTPRoute: a listener that names no
// kinds supports the kinds its protocol defines, and for HTTP that is HTTPRoute.
func listenerAllowsKind(listener gatewayv1.Listener) bool {
	if listener.AllowedRoutes == nil || len(listener.AllowedRoutes.Kinds) == 0 {
		return true
	}
	for _, kind := range listener.AllowedRoutes.Kinds {
		group := gatewayv1.GroupVersion.Group
		if kind.Group != nil {
			group = string(*kind.Group)
		}
		if group == gatewayv1.GroupVersion.Group && string(kind.Kind) == "HTTPRoute" {
			return true
		}
	}
	return false
}

func listenerAllowsNamespace(gw *gatewayv1.Gateway, listener gatewayv1.Listener, route *gatewayv1.HTTPRoute, routeNs *corev1.Namespace) bool {
	from := gatewayv1.NamespacesFromSame
	var selector *metav1.LabelSelector
	if listener.AllowedRoutes != nil && listener.AllowedRoutes.Namespaces != nil {
		if listener.AllowedRoutes.Namespaces.From != nil {
			from = *listener.AllowedRoutes.Namespaces.From
		}
		selector = listener.AllowedRoutes.Namespaces.Selector
	}

	switch from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSelector:
		if selector == nil || routeNs == nil {
			return false
		}
		compiled, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return false
		}
		return compiled.Matches(labels.Set(routeNs.Labels))
	default:
		return route.Namespace == gw.Namespace
	}
}

// IntersectingHostnames returns the hostnames the route serves through this
// listener, and whether it serves any. A route that declares no hostname serves
// whatever the listener serves; a route that declares hostnames outside the
// listener's serves nothing here.
func IntersectingHostnames(listener gatewayv1.Listener, route *gatewayv1.HTTPRoute) ([]string, bool) {
	if listener.Hostname == nil {
		if len(route.Spec.Hostnames) == 0 {
			return nil, true
		}
		// The listener serves every name, so the route's own names are the
		// intersection.
		hostnames := make([]string, 0, len(route.Spec.Hostnames))
		for _, hostname := range route.Spec.Hostnames {
			hostnames = append(hostnames, string(hostname))
		}
		return dedupe(hostnames), true
	}

	if len(route.Spec.Hostnames) == 0 {
		return []string{string(*listener.Hostname)}, true
	}

	var hostnames []string
	for _, hostname := range route.Spec.Hostnames {
		if match, ok := intersectHostname(*listener.Hostname, hostname); ok {
			hostnames = append(hostnames, match)
		}
	}
	if len(hostnames) == 0 {
		return nil, false
	}
	return dedupe(hostnames), true
}

// AttachedListeners returns the listeners of gw that serve route. A nil ref
// means "every listener of the Gateway"; a parentRef that names a section or a
// port narrows the candidates first, so a route attached to one listener never
// attaches to its siblings.
func AttachedListeners(gw *gatewayv1.Gateway, route *gatewayv1.HTTPRoute, routeNs *corev1.Namespace, ref *gatewayv1.ParentReference) []gatewayv1.Listener {
	var attached []gatewayv1.Listener
	for _, listener := range gw.Spec.Listeners {
		if ref != nil && !parentRefSelectsListener(ref, listener) {
			continue
		}
		// A listener this controller cannot serve reports Accepted=False, so a
		// route attaching to it would contradict the Gateway's own status.
		if status := validateListener(&listener); !listenerAccepted(status) {
			continue
		}
		if !RouteAllowedByListener(gw, listener, route, routeNs) {
			continue
		}
		if _, ok := IntersectingHostnames(listener, route); !ok {
			continue
		}
		attached = append(attached, listener)
	}
	return attached
}

func parentRefSelectsListener(ref *gatewayv1.ParentReference, listener gatewayv1.Listener) bool {
	if ref.SectionName != nil && *ref.SectionName != listener.Name {
		return false
	}
	if ref.Port != nil && *ref.Port != listener.Port {
		return false
	}
	return true
}

// intersectHostname returns the narrower of two hostnames when they cover a
// common name. The result is what actually gets served: a wildcard bounds a
// specific name, and an exact name bounds a wildcard.
func intersectHostname(a, b gatewayv1.Hostname) (string, bool) {
	aWildcard, aSuffix := splitHostname(a)
	bWildcard, bSuffix := splitHostname(b)

	switch {
	case !aWildcard && !bWildcard:
		if aSuffix == bSuffix {
			return aSuffix, true
		}
		return "", false
	case aWildcard && !bWildcard:
		if isSubdomainOf(bSuffix, aSuffix) {
			return bSuffix, true
		}
		return "", false
	case !aWildcard && bWildcard:
		if isSubdomainOf(aSuffix, bSuffix) {
			return aSuffix, true
		}
		return "", false
	default:
		// Both wildcards: the longer suffix covers fewer names, so it is the
		// intersection. A wildcard never matches its own parent domain, but two
		// identical wildcards cover exactly the same names.
		if aSuffix == bSuffix {
			return "*." + aSuffix, true
		}
		if isSubdomainOf(aSuffix, bSuffix) {
			return "*." + aSuffix, true
		}
		if isSubdomainOf(bSuffix, aSuffix) {
			return "*." + bSuffix, true
		}
		return "", false
	}
}

func splitHostname(hostname gatewayv1.Hostname) (wildcard bool, suffix string) {
	name := strings.ToLower(strings.TrimSuffix(string(hostname), "."))
	if strings.HasPrefix(name, "*.") {
		return true, name[len("*."):]
	}
	return false, name
}

func isSubdomainOf(name, parent string) bool {
	return strings.HasSuffix(name, "."+parent)
}

func dedupe(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
