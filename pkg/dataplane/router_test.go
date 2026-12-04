package dataplane

import (
	"net/http"
	"net/url"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func prefixRule(prefix string, backend string) cfgwv1.CompiledRule {
	return cfgwv1.CompiledRule{
		Match:    cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: prefix},
		Backends: []cfgwv1.CompiledBackend{{Target: backend, Weight: 1}},
	}
}

func tableFrom(t *testing.T, rules ...cfgwv1.CompiledRule) *Table {
	t.Helper()

	table, err := Build(&cfgwv1.RouteTableSpec{Rules: rules})
	require.NoError(t, err)
	return table
}

func match(t *testing.T, table *Table, host string, path string) (string, bool) {
	t.Helper()

	rule, ok := table.Match(host, path, http.MethodGet, http.Header{}, url.Values{})
	if !ok || rule == nil {
		return "", false
	}
	if len(rule.Backends) == 0 {
		return "", true
	}
	return rule.Backends[0].Target, true
}

// A path prefix is matched element by element, never as a string prefix:
// "/foo" covers "/foo" and "/foo/bar" but not "/foobar", which belongs to a
// different route.
func TestPathPrefixIsElementWise(t *testing.T) {
	table := tableFrom(t, prefixRule("/foo", "http://foo"))

	for _, path := range []string{"/foo", "/foo/", "/foo/bar", "/foo/bar/baz"} {
		target, ok := match(t, table, "any.example.com", path)
		assert.True(t, ok, "prefix /foo must match %q", path)
		assert.Equal(t, "http://foo", target)
	}

	for _, path := range []string{"/foobar", "/fo", "/"} {
		_, ok := match(t, table, "any.example.com", path)
		assert.False(t, ok, "prefix /foo must not match %q", path)
	}
}

// The root prefix matches everything, which is what a route with no path match
// compiles to.
func TestRootPrefixMatchesEveryPath(t *testing.T) {
	table := tableFrom(t, prefixRule("/", "http://root"))

	for _, path := range []string{"/", "/a", "/a/b/c"} {
		target, ok := match(t, table, "any.example.com", path)
		assert.True(t, ok, "prefix / must match %q", path)
		assert.Equal(t, "http://root", target)
	}
}

func TestExactPath(t *testing.T) {
	rule := prefixRule("/foo", "http://exact")
	rule.Match.PathType = "Exact"
	table := tableFrom(t, rule)

	_, ok := match(t, table, "any.example.com", "/foo")
	assert.True(t, ok)

	for _, path := range []string{"/foo/", "/foo/bar", "/foobar"} {
		_, ok := match(t, table, "any.example.com", path)
		assert.False(t, ok, "exact /foo must not match %q", path)
	}
}

// A Gateway API wildcard covers exactly one label: "*.ex.com" serves "a.ex.com"
// but neither the bare domain nor a deeper name.
func TestWildcardHostname(t *testing.T) {
	rule := prefixRule("/", "http://wild")
	rule.Hostnames = []string{"*.ex.com"}
	table := tableFrom(t, rule)

	_, ok := match(t, table, "a.ex.com", "/")
	assert.True(t, ok)

	for _, host := range []string{"ex.com", "a.b.ex.com", "other.com"} {
		_, ok := match(t, table, host, "/")
		assert.False(t, ok, "*.ex.com must not match %q", host)
	}
}

func TestExactHostnameIgnoresCase(t *testing.T) {
	rule := prefixRule("/", "http://exact")
	rule.Hostnames = []string{"shop.ex.com"}
	table := tableFrom(t, rule)

	_, ok := match(t, table, "SHOP.EX.com", "/")
	assert.True(t, ok, "a Host header is case-insensitive")
}

// The proxy fails closed: a hostname the table does not carry is not served by
// some default backend.
func TestUnknownHostDoesNotMatch(t *testing.T) {
	rule := prefixRule("/", "http://exact")
	rule.Hostnames = []string{"shop.ex.com"}
	table := tableFrom(t, rule)

	_, ok := match(t, table, "unknown.ex.com", "/")
	assert.False(t, ok)
}

// Rules arrive already sorted; the proxy takes the first match and never sorts.
func TestFirstMatchWins(t *testing.T) {
	table := tableFrom(t,
		prefixRule("/foo", "http://first"),
		prefixRule("/", "http://second"),
	)

	target, ok := match(t, table, "any.example.com", "/foo/bar")
	require.True(t, ok)
	assert.Equal(t, "http://first", target)
}

func TestRuleWithoutHostnamesServesAnyHost(t *testing.T) {
	table := tableFrom(t, prefixRule("/", "http://any"))

	_, ok := match(t, table, "arbitrary.example.org", "/")
	assert.True(t, ok, "a rule with no hostnames is not host-scoped")
}

func TestRegularExpressionPath(t *testing.T) {
	rule := prefixRule("", "http://regex")
	rule.Match.PathType = "RegularExpression"
	rule.Match.PathValue = `^/users/[0-9]+$`
	table := tableFrom(t, rule)

	_, ok := match(t, table, "any.ex.com", "/users/42")
	assert.True(t, ok)

	_, ok = match(t, table, "any.ex.com", "/users/abc")
	assert.False(t, ok)
}

// An invalid regular expression must not silently match everything: Build refuses
// the table so the store keeps serving the previous one.
func TestBuildRejectsInvalidRegularExpression(t *testing.T) {
	rule := prefixRule("", "http://regex")
	rule.Match.PathType = "RegularExpression"
	rule.Match.PathValue = `^(unclosed`

	_, err := Build(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}})
	assert.Error(t, err)
}

func TestMethodMatch(t *testing.T) {
	rule := prefixRule("/", "http://get-only")
	rule.Match.Method = ptr.To(http.MethodGet)
	table := tableFrom(t, rule, prefixRule("/", "http://fallback"))

	matched, ok := table.Match("any.ex.com", "/", http.MethodGet, http.Header{}, url.Values{})
	require.True(t, ok)
	assert.Equal(t, "http://get-only", matched.Backends[0].Target)

	matched, ok = table.Match("any.ex.com", "/", http.MethodPost, http.Header{}, url.Values{})
	require.True(t, ok)
	assert.Equal(t, "http://fallback", matched.Backends[0].Target, "a POST falls through to the rule without a method match")
}

// Readiness means "the informer has told me what to serve", not "the table has
// rules": a Gateway with no attached routes has an empty table, and answering
// 404 is the correct behaviour for it. Reporting NotReady would make every
// freshly created Gateway look broken.
func TestAppliedFollowsTheInformerNotTheRuleCount(t *testing.T) {
	store := NewStore()
	assert.False(t, store.Applied(), "nothing has been published yet")

	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{}))
	assert.True(t, store.Applied())
	assert.False(t, store.Loaded(), "an empty table still has no rules to serve")

	require.NoError(t, store.Swap(nil))
	assert.False(t, store.Applied(), "a deleted table means fail closed")
}
