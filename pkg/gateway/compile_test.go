package gateway

import (
	"testing"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func pathRule(pathType string, value string) compiledRule {
	return compiledRule{spec: cfgwv1.CompiledRule{
		Match: cfgwv1.CompiledMatch{PathType: pathType, PathValue: value},
	}}
}

// Gateway API precedence: an Exact match outranks any prefix that covers the same
// path, and conformance asserts which backend answers.
func TestPrecedenceExactBeforePrefix(t *testing.T) {
	sorted := sortCompiledRules([]compiledRule{
		pathRule("PathPrefix", "/a"),
		pathRule("Exact", "/a"),
	})

	require.Len(t, sorted, 2)
	assert.Equal(t, "Exact", sorted[0].Match.PathType)
	assert.Equal(t, "PathPrefix", sorted[1].Match.PathType)
}

// Between prefixes the longer one wins, so a more specific route is not shadowed
// by a broader one.
func TestPrecedenceLongerPrefixFirst(t *testing.T) {
	sorted := sortCompiledRules([]compiledRule{
		pathRule("PathPrefix", "/a"),
		pathRule("PathPrefix", "/a/b"),
		pathRule("PathPrefix", "/a/b/c"),
	})

	require.Len(t, sorted, 3)
	assert.Equal(t, "/a/b/c", sorted[0].Match.PathValue)
	assert.Equal(t, "/a/b", sorted[1].Match.PathValue)
	assert.Equal(t, "/a", sorted[2].Match.PathValue)
}

// On the same path, a method match outranks no method match, then more header
// matches outrank fewer, then more query matches outrank fewer.
func TestPrecedenceMethodThenHeaderThenQuery(t *testing.T) {
	method := pathRule("Exact", "/a")
	method.spec.Match.Method = ptr.To("GET")

	withHeader := pathRule("Exact", "/a")
	withHeader.spec.Match.Headers = []cfgwv1.CompiledMatchValue{{Name: "x-trace", Value: "1"}}

	withHeaders := pathRule("Exact", "/a")
	withHeaders.spec.Match.Headers = []cfgwv1.CompiledMatchValue{
		{Name: "x-trace", Value: "1"},
		{Name: "x-region", Value: "eu"},
	}

	withQuery := pathRule("Exact", "/a")
	withQuery.spec.Match.QueryParams = []cfgwv1.CompiledMatchValue{{Name: "v", Value: "2"}}

	plain := pathRule("Exact", "/a")

	sorted := sortCompiledRules([]compiledRule{plain, withQuery, withHeader, withHeaders, method})

	require.Len(t, sorted, 5)
	assert.NotNil(t, sorted[0].Match.Method, "a method match must outrank every header and query match")
	assert.Len(t, sorted[1].Match.Headers, 2, "two header matches outrank one")
	assert.Len(t, sorted[2].Match.Headers, 1)
	assert.Len(t, sorted[3].Match.QueryParams, 1, "a query match outranks no match at all")
	assert.Empty(t, sorted[4].Match.QueryParams)
}

// An exact hostname outranks a wildcard that also covers the name.
func TestPrecedenceExactHostnameBeforeWildcard(t *testing.T) {
	exact := pathRule("PathPrefix", "/")
	exact.spec.Hostnames = []string{"shop.example.com"}

	wildcard := pathRule("PathPrefix", "/")
	wildcard.spec.Hostnames = []string{"*.example.com"}

	sorted := sortCompiledRules([]compiledRule{wildcard, exact})

	require.Len(t, sorted, 2)
	assert.Equal(t, []string{"shop.example.com"}, sorted[0].Hostnames)
}

// Everything else equal, the older route wins, then the lower namespace/name, then
// the earlier rule within one route. All four paths are the same length so the
// tie-breaks are what decide.
func TestPrecedenceTieBreaksByAgeThenNameThenRuleIndex(t *testing.T) {
	sameLength := func(path string, name string, created time.Time, ruleIndex int) compiledRule {
		rule := pathRule("PathPrefix", path)
		rule.name = name
		rule.created = created
		rule.ruleIndex = ruleIndex
		return rule
	}

	older2026 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer2026 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	alphaOldestName := sameLength("/a-rule4", "a-route", older2026, 0)
	olderFirstRule := sameLength("/a-rule1", "b-route", older2026, 0)
	olderSecondRule := sameLength("/a-rule2", "b-route", older2026, 1)
	newerRoute := sameLength("/a-rule3", "a-route", newer2026, 0)

	sorted := sortCompiledRules([]compiledRule{newerRoute, olderSecondRule, alphaOldestName, olderFirstRule})

	require.Len(t, sorted, 4)
	paths := []string{sorted[0].Match.PathValue, sorted[1].Match.PathValue, sorted[2].Match.PathValue, sorted[3].Match.PathValue}
	assert.Equal(t, []string{"/a-rule4", "/a-rule1", "/a-rule2", "/a-rule3"}, paths,
		"oldest first, then name, then rule index; a newer route always loses")
}

func TestBackendTargetResolution(t *testing.T) {
	rule := gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{{
		BackendRef: gatewayv1.BackendRef{
			BackendObjectReference: gatewayv1.BackendObjectReference{
				Name: "svc",
				Port: ptr.To(gatewayv1.PortNumber(80)),
			},
		},
	}}}

	backends := compiledBackends(rule, "shop", "cluster.local")

	require.Len(t, backends, 1)
	assert.Equal(t, "http://svc.shop.svc.cluster.local:80", backends[0].Target)
	assert.EqualValues(t, 1, backends[0].Weight, "an unset weight defaults to 1")
}

func TestBackendWeightIsCarried(t *testing.T) {
	rule := gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{
		{
			BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{
					Name: "a",
					Port: ptr.To(gatewayv1.PortNumber(8080)),
				},
				Weight: ptr.To(int32(3)),
			},
		},
		{
			BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{
					Name: "b",
					Port: ptr.To(gatewayv1.PortNumber(8080)),
				},
				Weight: ptr.To(int32(0)),
			},
		},
	}}

	backends := compiledBackends(rule, "shop", "cluster.local")

	require.Len(t, backends, 2)
	assert.EqualValues(t, 3, backends[0].Weight)
	assert.EqualValues(t, 0, backends[1].Weight, "weight 0 is carried, and the proxy never selects it")
}

// Every filter the proxy implements must survive the translation: the CRD is the
// only thing the data plane reads, so a dropped filter is a silently ignored
// route.
func TestFiltersAreCompiled(t *testing.T) {
	rule := gatewayv1.HTTPRouteRule{Filters: []gatewayv1.HTTPRouteFilter{
		{
			Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier,
			RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{
				Set:    []gatewayv1.HTTPHeader{{Name: "X-Set", Value: "set"}},
				Add:    []gatewayv1.HTTPHeader{{Name: "X-Add", Value: "add"}},
				Remove: []string{"X-Remove"},
			},
		},
		{
			Type: gatewayv1.HTTPRouteFilterResponseHeaderModifier,
			ResponseHeaderModifier: &gatewayv1.HTTPHeaderFilter{
				Set: []gatewayv1.HTTPHeader{{Name: "X-Response", Value: "yes"}},
			},
		},
		{
			Type: gatewayv1.HTTPRouteFilterURLRewrite,
			URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
				Hostname: ptr.To(gatewayv1.PreciseHostname("backend.example.com")),
				Path:     &gatewayv1.HTTPPathModifier{Type: gatewayv1.PrefixMatchHTTPPathModifier, ReplacePrefixMatch: ptr.To("/")},
			},
		},
		{
			Type: gatewayv1.HTTPRouteFilterRequestRedirect,
			RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
				Scheme:     ptr.To("https"),
				Hostname:   ptr.To(gatewayv1.PreciseHostname("secure.example.com")),
				Port:       ptr.To(gatewayv1.PortNumber(8443)),
				StatusCode: ptr.To(301),
			},
		},
	}}

	filters := compiledFilters(rule)

	require.NotNil(t, filters.RequestHeaderModifier)
	assert.Equal(t, []cfgwv1.CompiledHeader{{Name: "X-Set", Value: "set"}}, filters.RequestHeaderModifier.Set)
	assert.Equal(t, []cfgwv1.CompiledHeader{{Name: "X-Add", Value: "add"}}, filters.RequestHeaderModifier.Add)
	assert.Equal(t, []string{"X-Remove"}, filters.RequestHeaderModifier.Remove)

	require.NotNil(t, filters.ResponseHeaderModifier)
	assert.Equal(t, []cfgwv1.CompiledHeader{{Name: "X-Response", Value: "yes"}}, filters.ResponseHeaderModifier.Set)

	require.NotNil(t, filters.URLRewrite)
	assert.Equal(t, "backend.example.com", *filters.URLRewrite.Hostname)
	assert.Equal(t, "/", *filters.URLRewrite.ReplacePrefixMatch)

	require.NotNil(t, filters.RequestRedirect)
	assert.Equal(t, "https", *filters.RequestRedirect.Scheme)
	assert.Equal(t, "secure.example.com", *filters.RequestRedirect.Hostname)
	assert.EqualValues(t, 8443, *filters.RequestRedirect.Port)
	assert.EqualValues(t, 301, *filters.RequestRedirect.StatusCode)
}

// A filter the proxy does not implement is dropped rather than guessed at.
func TestUnknownFilterIsDropped(t *testing.T) {
	rule := gatewayv1.HTTPRouteRule{Filters: []gatewayv1.HTTPRouteFilter{
		{Type: gatewayv1.HTTPRouteFilterExtensionRef},
		{Type: gatewayv1.HTTPRouteFilterRequestMirror},
	}}

	assert.Equal(t, cfgwv1.CompiledFilters{}, compiledFilters(rule))
}
