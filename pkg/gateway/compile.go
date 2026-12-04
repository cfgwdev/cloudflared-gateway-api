package gateway

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// compiledRule is a CompiledRule plus the tie-break metadata the compiler sorts by
// and then discards, so the proxy never has to sort anything.
type compiledRule struct {
	spec      cfgwv1.CompiledRule
	namespace string
	name      string
	created   time.Time
	ruleIndex int
}

// CompileRouteTable turns every route that attaches to gw into the routing table
// the proxy serves. It reuses the attachment and resolution decisions that
// produced the route status, so the data plane cannot serve what the control
// plane reported as rejected.
func CompileRouteTable(ctx context.Context, c client.Reader, gw *gatewayv1.Gateway, clusterDomain string) (*cfgwv1.RouteTableSpec, error) {
	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes); err != nil {
		return nil, errors.Wrap(err, "list HTTPRoutes")
	}

	var rules []compiledRule
	for i := range routes.Items {
		route := &routes.Items[i]
		refs := parentRefsToGateway(route, gw)
		if len(refs) == 0 {
			continue
		}

		routeNamespace, err := readNamespace(ctx, c, route.Namespace)
		if err != nil {
			return nil, err
		}

		hostnames, attached := servedHostnames(gw, route, routeNamespace, refs)
		if !attached {
			continue
		}

		for ruleIndex := range route.Spec.Rules {
			rule := route.Spec.Rules[ruleIndex]
			backends := compiledBackends(rule, route.Namespace, clusterDomain)
			for _, match := range compiledMatches(rule) {
				rules = append(rules, compiledRule{
					spec: cfgwv1.CompiledRule{
						Hostnames: hostnames,
						Match:     match,
						Filters:   compiledFilters(rule.Filters),
						Backends:  backends,
					},
					namespace: route.Namespace,
					name:      route.Name,
					created:   route.CreationTimestamp.Time,
					ruleIndex: ruleIndex,
				})
			}
		}
	}

	return &cfgwv1.RouteTableSpec{Rules: sortCompiledRules(expandHostnames(rules))}, nil
}

// servedHostnames returns the hostnames route serves through gw, and whether the
// route is accepted and resolved on at least one of its parents.
func servedHostnames(
	gw *gatewayv1.Gateway,
	route *gatewayv1.HTTPRoute,
	routeNamespace *corev1.Namespace,
	refs []*gatewayv1.ParentReference,
) ([]string, bool) {
	var hostnames []string
	attached := false
	for _, ref := range refs {
		if !routeAcceptedOn(route, ref) || !routeResolvedOn(route, ref) {
			continue
		}
		for _, listener := range AttachedListeners(gw, route, routeNamespace, ref) {
			names, ok := IntersectingHostnames(listener, route)
			if !ok {
				continue
			}
			attached = true
			hostnames = append(hostnames, names...)
		}
	}
	return dedupe(hostnames), attached
}

// compiledMatches expands one route rule into its matches, defaulting to the
// Gateway API default when the rule names none.
func compiledMatches(rule gatewayv1.HTTPRouteRule) []cfgwv1.CompiledMatch {
	if len(rule.Matches) == 0 {
		return []cfgwv1.CompiledMatch{{PathType: string(gatewayv1.PathMatchPathPrefix), PathValue: "/"}}
	}

	matches := make([]cfgwv1.CompiledMatch, 0, len(rule.Matches))
	for i := range rule.Matches {
		match := rule.Matches[i]
		compiled := cfgwv1.CompiledMatch{
			PathType:  string(gatewayv1.PathMatchPathPrefix),
			PathValue: "/",
		}
		if match.Path != nil {
			compiled.PathType = string(*match.Path.Type)
			compiled.PathValue = *match.Path.Value
		}
		if match.Method != nil {
			compiled.Method = ptr.To(string(*match.Method))
		}
		for _, header := range match.Headers {
			compiled.Headers = append(compiled.Headers, cfgwv1.CompiledMatchValue{
				Name:  string(header.Name),
				Value: header.Value,
				Type:  headerMatchType(header.Type),
			})
		}
		for _, query := range match.QueryParams {
			compiled.QueryParams = append(compiled.QueryParams, cfgwv1.CompiledMatchValue{
				Name:  string(query.Name),
				Value: query.Value,
				Type:  queryMatchType(query.Type),
			})
		}
		matches = append(matches, compiled)
	}
	return matches
}

// headerMatchType and queryMatchType normalize the Gateway API match types to the
// values the data plane switches on. Exact is the default for both.
func headerMatchType(value *gatewayv1.HeaderMatchType) string {
	if value == nil {
		return string(gatewayv1.HeaderMatchExact)
	}
	return string(*value)
}

func queryMatchType(value *gatewayv1.QueryParamMatchType) string {
	if value == nil {
		return string(gatewayv1.QueryParamMatchExact)
	}
	return string(*value)
}

// compiledFilters translates the filters of one route rule into the data-plane
// shape. Filters the proxy does not implement are dropped rather than guessed at.
func compiledFilters(routeFilters []gatewayv1.HTTPRouteFilter) cfgwv1.CompiledFilters {
	var filters cfgwv1.CompiledFilters
	for i := range routeFilters {
		filter := routeFilters[i]
		switch filter.Type {
		case gatewayv1.HTTPRouteFilterRequestHeaderModifier:
			filters.RequestHeaderModifier = compiledHeaderModifier(filter.RequestHeaderModifier)
		case gatewayv1.HTTPRouteFilterResponseHeaderModifier:
			filters.ResponseHeaderModifier = compiledHeaderModifier(filter.ResponseHeaderModifier)
		case gatewayv1.HTTPRouteFilterRequestRedirect:
			if filter.RequestRedirect != nil {
				filters.RequestRedirect = compiledRedirect(filter.RequestRedirect)
			}
		case gatewayv1.HTTPRouteFilterURLRewrite:
			if filter.URLRewrite != nil {
				filters.URLRewrite = compiledRewrite(filter.URLRewrite)
			}
		}
	}
	return filters
}

func compiledHeaderModifier(modifier *gatewayv1.HTTPHeaderFilter) *cfgwv1.CompiledHeaderModifier {
	if modifier == nil {
		return nil
	}

	compiled := &cfgwv1.CompiledHeaderModifier{Remove: append([]string(nil), modifier.Remove...)}
	for _, header := range modifier.Set {
		compiled.Set = append(compiled.Set, cfgwv1.CompiledHeader{Name: string(header.Name), Value: header.Value})
	}
	for _, header := range modifier.Add {
		compiled.Add = append(compiled.Add, cfgwv1.CompiledHeader{Name: string(header.Name), Value: header.Value})
	}
	return compiled
}

func compiledRedirect(redirect *gatewayv1.HTTPRequestRedirectFilter) *cfgwv1.CompiledRedirect {
	compiled := &cfgwv1.CompiledRedirect{}
	if redirect.Scheme != nil {
		compiled.Scheme = ptr.To(*redirect.Scheme)
	}
	if redirect.Hostname != nil {
		compiled.Hostname = ptr.To(string(*redirect.Hostname))
	}
	if redirect.Port != nil {
		compiled.Port = ptr.To(int32(*redirect.Port))
	}
	if redirect.StatusCode != nil {
		compiled.StatusCode = ptr.To(int32(*redirect.StatusCode))
	}
	if redirect.Path != nil {
		compiled.ReplaceFullPath = redirect.Path.ReplaceFullPath
		compiled.ReplacePrefixMatch = redirect.Path.ReplacePrefixMatch
	}
	return compiled
}

func compiledRewrite(rewrite *gatewayv1.HTTPURLRewriteFilter) *cfgwv1.CompiledRewrite {
	compiled := &cfgwv1.CompiledRewrite{}
	if rewrite.Hostname != nil {
		compiled.Hostname = ptr.To(string(*rewrite.Hostname))
	}
	if rewrite.Path != nil {
		compiled.ReplaceFullPath = rewrite.Path.ReplaceFullPath
		compiled.ReplacePrefixMatch = rewrite.Path.ReplacePrefixMatch
	}
	return compiled
}

// compiledBackends resolves the backendRefs of one route rule into in-cluster
// URLs. A weight of zero is kept: the proxy must never select it, but the rule is
// still valid.
func compiledBackends(rule gatewayv1.HTTPRouteRule, routeNamespace string, clusterDomain string) []cfgwv1.CompiledBackend {
	backends := make([]cfgwv1.CompiledBackend, 0, len(rule.BackendRefs))
	for i := range rule.BackendRefs {
		ref := rule.BackendRefs[i].BackendObjectReference

		namespace := routeNamespace
		if ref.Namespace != nil {
			namespace = string(*ref.Namespace)
		}
		port := int32(80)
		if ref.Port != nil {
			port = int32(*ref.Port)
		}

		weight := int32(1)
		if rule.BackendRefs[i].Weight != nil {
			weight = *rule.BackendRefs[i].Weight
		}

		backend := cfgwv1.CompiledBackend{
			Target: backendTarget(string(ref.Name), namespace, port, clusterDomain),
			Weight: weight,
		}
		// A backendRef may carry its own filters; they apply only when this
		// backend is the one the proxy selects.
		if backendFilters := compiledFilters(rule.BackendRefs[i].Filters); !filtersEmpty(backendFilters) {
			backend.Filters = &backendFilters
		}
		backends = append(backends, backend)
	}
	return backends
}

// backendTarget is the in-cluster URL of a Service. TLS terminates at the edge, so
// cloudflared to proxy to backend is always plain HTTP.
func backendTarget(name string, namespace string, port int32, clusterDomain string) string {
	return "http://" + name + "." + namespace + ".svc." + clusterDomain + ":" + strconv.FormatInt(int64(port), 10)
}

// sortCompiledRules orders the rules by Gateway API precedence and drops the
// tie-break metadata: the proxy takes the first match and never sorts.
// expandHostnames turns a rule that serves several names into one entry per name,
// so the proxy can keep taking the first match: precedence then always compares
// the hostname that actually matched, which is what Gateway API specifies.
func expandHostnames(rules []compiledRule) []compiledRule {
	expanded := make([]compiledRule, 0, len(rules))
	for _, rule := range rules {
		if len(rule.spec.Hostnames) == 0 {
			expanded = append(expanded, rule)
			continue
		}
		for _, hostname := range rule.spec.Hostnames {
			copied := rule
			copied.spec.Hostnames = []string{hostname}
			expanded = append(expanded, copied)
		}
	}
	return expanded
}

// filtersEmpty reports whether a filter set carries nothing to apply.
func filtersEmpty(filters cfgwv1.CompiledFilters) bool {
	return filters.RequestHeaderModifier == nil &&
		filters.ResponseHeaderModifier == nil &&
		filters.RequestRedirect == nil &&
		filters.URLRewrite == nil
}

func sortCompiledRules(rules []compiledRule) []cfgwv1.CompiledRule {
	ordered := append([]compiledRule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return outranks(ordered[i], ordered[j])
	})

	out := make([]cfgwv1.CompiledRule, 0, len(ordered))
	for i := range ordered {
		out = append(out, ordered[i].spec)
	}
	return out
}

// outranks reports whether a takes precedence over b.
func outranks(a compiledRule, b compiledRule) bool {
	aExact, aLength := hostnameSpecificity(a.spec.Hostnames)
	bExact, bLength := hostnameSpecificity(b.spec.Hostnames)
	if aExact != bExact {
		return aExact
	}
	if aLength != bLength {
		return aLength > bLength
	}

	if aRank, bRank := pathTypeRank(a.spec.Match.PathType), pathTypeRank(b.spec.Match.PathType); aRank != bRank {
		return aRank < bRank
	}
	if aPath, bPath := len(a.spec.Match.PathValue), len(b.spec.Match.PathValue); aPath != bPath {
		return aPath > bPath
	}

	aMethod, bMethod := a.spec.Match.Method != nil, b.spec.Match.Method != nil
	if aMethod != bMethod {
		return aMethod
	}
	if len(a.spec.Match.Headers) != len(b.spec.Match.Headers) {
		return len(a.spec.Match.Headers) > len(b.spec.Match.Headers)
	}
	if len(a.spec.Match.QueryParams) != len(b.spec.Match.QueryParams) {
		return len(a.spec.Match.QueryParams) > len(b.spec.Match.QueryParams)
	}

	if !a.created.Equal(b.created) {
		return a.created.Before(b.created)
	}
	if a.namespace != b.namespace {
		return a.namespace < b.namespace
	}
	if a.name != b.name {
		return a.name < b.name
	}
	return a.ruleIndex < b.ruleIndex
}

// hostnameSpecificity returns the precedence of the hostname of a rule: an exact
// name always beats a wildcard, and longer names beat shorter. Rules are expanded
// to one hostname each before sorting, so this is always the matching name.
func hostnameSpecificity(hostnames []string) (exact bool, length int) {
	for _, hostname := range hostnames {
		if !strings.HasPrefix(hostname, "*.") {
			return true, len(hostname)
		}
		if suffixLength := len(strings.TrimPrefix(hostname, "*.")); suffixLength > length {
			length = suffixLength
		}
	}
	return false, length
}

// pathTypeRank maps a path match type to its precedence: lower wins. An empty type
// is the Gateway API default, PathPrefix.
func pathTypeRank(pathType string) int {
	switch gatewayv1.PathMatchType(pathType) {
	case gatewayv1.PathMatchExact:
		return 0
	case gatewayv1.PathMatchPathPrefix, "":
		return 1
	case gatewayv1.PathMatchRegularExpression:
		return 2
	default:
		return 3
	}
}
