package dataplane

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

// Header and query matchers were compiled in Build but never pinned; method
// matching already has a test in router_test.go.
func TestHeaderExactAndRegexMatch(t *testing.T) {
	rule := cfgwv1.CompiledRule{
		Hostnames: []string{"api.example.com"},
		Match: cfgwv1.CompiledMatch{
			PathType:  "PathPrefix",
			PathValue: "/",
			Headers: []cfgwv1.CompiledMatchValue{
				{Name: "X-Tenant", Value: "acme", Type: "Exact"},
				{Name: "X-Version", Value: `^v[0-9]+$`, Type: "RegularExpression"},
			},
		},
		Backends: []cfgwv1.CompiledBackend{{Target: "http://a", Weight: 1}},
	}
	table := tableFrom(t, rule)

	headers := http.Header{"X-Tenant": {"acme"}, "X-Version": {"v2"}}
	_, ok := table.Match("api.example.com", "/", "GET", headers, url.Values{})
	assert.True(t, ok)

	headers.Set("X-Version", "latest")
	_, ok = table.Match("api.example.com", "/", "GET", headers, url.Values{})
	assert.False(t, ok, "a header that fails its expression must not match")

	headers.Set("X-Version", "v2")
	headers.Set("X-Tenant", "other")
	_, ok = table.Match("api.example.com", "/", "GET", headers, url.Values{})
	assert.False(t, ok, "a header that differs from the exact value must not match")
}

func TestQueryParamMatch(t *testing.T) {
	rule := cfgwv1.CompiledRule{
		Hostnames: []string{"api.example.com"},
		Match: cfgwv1.CompiledMatch{
			PathType:  "PathPrefix",
			PathValue: "/",
			QueryParams: []cfgwv1.CompiledMatchValue{
				{Name: "version", Value: "v1", Type: "Exact"},
			},
		},
		Backends: []cfgwv1.CompiledBackend{{Target: "http://a", Weight: 1}},
	}
	table := tableFrom(t, rule)

	_, ok := table.Match("api.example.com", "/", "GET", http.Header{}, url.Values{"version": {"v1"}})
	assert.True(t, ok)

	_, ok = table.Match("api.example.com", "/", "GET", http.Header{}, url.Values{"version": {"v2"}})
	assert.False(t, ok)

	_, ok = table.Match("api.example.com", "/", "GET", http.Header{}, url.Values{})
	assert.False(t, ok, "a missing query parameter must not match")
}

func TestRequestHeaderModifierSetAddRemove(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	request.Header.Set("X-Remove-Me", "gone")
	request.Header.Set("X-Overwrite", "before")

	rule := &cfgwv1.CompiledRule{Filters: cfgwv1.CompiledFilters{
		RequestHeaderModifier: &cfgwv1.CompiledHeaderModifier{
			Remove: []string{"X-Remove-Me"},
			Set:    []cfgwv1.CompiledHeader{{Name: "X-Overwrite", Value: "after"}},
			Add:    []cfgwv1.CompiledHeader{{Name: "X-Added", Value: "one"}},
		},
	}}

	redirect, err := ApplyRequestFilters(request, rule)
	require.NoError(t, err)
	assert.Nil(t, redirect, "a header modifier does not redirect")

	assert.Empty(t, request.Header.Get("X-Remove-Me"))
	assert.Equal(t, "after", request.Header.Get("X-Overwrite"))
	assert.Equal(t, "one", request.Header.Get("X-Added"))
}

func TestResponseHeaderModifier(t *testing.T) {
	response := &http.Response{Header: http.Header{}}
	response.Header.Set("X-Remove-Me", "gone")
	response.Header.Set("X-Overwrite", "before")

	ApplyResponseFilters(response, cfgwv1.CompiledFilters{
		ResponseHeaderModifier: &cfgwv1.CompiledHeaderModifier{
			Remove: []string{"X-Remove-Me"},
			Set:    []cfgwv1.CompiledHeader{{Name: "X-Overwrite", Value: "after"}},
			Add:    []cfgwv1.CompiledHeader{{Name: "X-Added", Value: "one"}},
		},
	})

	assert.Empty(t, response.Header.Get("X-Remove-Me"))
	assert.Equal(t, "after", response.Header.Get("X-Overwrite"))
	assert.Equal(t, "one", response.Header.Get("X-Added"))
}

func TestRequestRedirectSchemeHostStatus(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "http://old.example.com/api/x?q=1", nil)
	request = withRequestInfo(request, requestInfo{scheme: "http", host: "old.example.com", port: "80"})

	rule := &cfgwv1.CompiledRule{
		Match: cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/api"},
		Filters: cfgwv1.CompiledFilters{RequestRedirect: &cfgwv1.CompiledRedirect{
			Scheme:     ptr.To("https"),
			Hostname:   ptr.To("new.example.com"),
			StatusCode: ptr.To(int32(301)),
		}},
	}

	redirect, err := ApplyRequestFilters(request, rule)
	require.NoError(t, err)
	require.NotNil(t, redirect)
	assert.Equal(t, 301, redirect.status)
	assert.Equal(t, "https://new.example.com/api/x?q=1", redirect.location,
		"the default port of the target scheme must not be spelled out, and the query must survive")
}

func TestURLRewriteReplacePrefix(t *testing.T) {
	rule := &cfgwv1.CompiledRule{
		Match: cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/api"},
		Filters: cfgwv1.CompiledFilters{URLRewrite: &cfgwv1.CompiledRewrite{
			ReplacePrefixMatch: ptr.To("/"),
		}},
	}

	for _, testCase := range []struct{ path, want string }{
		{"/api/x", "/x"},
		{"/api", "/"},
		{"/api/deep/nested", "/deep/nested"},
	} {
		request := httptest.NewRequest(http.MethodGet, "http://app.example.com"+testCase.path, nil)
		redirect, err := ApplyRequestFilters(request, rule)
		require.NoError(t, err)
		assert.Nil(t, redirect)
		assert.Equal(t, testCase.want, request.URL.Path, "prefix %q", testCase.path)
	}
}

func TestURLRewriteReplaceFullPath(t *testing.T) {
	rule := &cfgwv1.CompiledRule{
		Match: cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/old"},
		Filters: cfgwv1.CompiledFilters{URLRewrite: &cfgwv1.CompiledRewrite{
			Hostname:        ptr.To("backend.example.com"),
			ReplaceFullPath: ptr.To("/fixed"),
		}},
	}

	request := httptest.NewRequest(http.MethodGet, "http://app.example.com/old/path", nil)
	redirect, err := ApplyRequestFilters(request, rule)
	require.NoError(t, err)
	assert.Nil(t, redirect)
	assert.Equal(t, "/fixed", request.URL.Path)
	assert.Equal(t, "backend.example.com", request.Host)
}

func TestWeightedBackendDistribution(t *testing.T) {
	rule := &cfgwv1.CompiledRule{Backends: []cfgwv1.CompiledBackend{
		{Target: "http://heavy", Weight: 3},
		{Target: "http://light", Weight: 1},
		{Target: "http://never", Weight: 0},
	}}

	const picks = 1000
	counts := map[string]int{}
	for i := 0; i < picks; i++ {
		backend, ok := pickBackend(rule)
		require.True(t, ok)
		counts[backend.Target]++
	}

	assert.Zero(t, counts["http://never"], "a zero weight must never be picked")
	assert.InDelta(t, 750, counts["http://heavy"], 100, "3:1 must land near 75/25")
	assert.InDelta(t, 250, counts["http://light"], 100)
}

func TestBackendsWithoutWeightAreNotPickable(t *testing.T) {
	rule := &cfgwv1.CompiledRule{Backends: []cfgwv1.CompiledBackend{{Target: "http://a", Weight: 0}}}
	_, ok := pickBackend(rule)
	assert.False(t, ok)

	_, ok = pickBackend(&cfgwv1.CompiledRule{})
	assert.False(t, ok)

	_, ok = pickBackend(nil)
	assert.False(t, ok)
}

// A redirect is a response in its own right: the request must never reach a
// backend.
func TestRedirectShortCircuitsTheProxy(t *testing.T) {
	called := false
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	t.Cleanup(backend.Close)

	rule := hostRule("app.example.com", backend.URL)
	rule.Filters = cfgwv1.CompiledFilters{RequestRedirect: &cfgwv1.CompiledRedirect{
		Scheme:   ptr.To("https"),
		Hostname: ptr.To("secure.example.com"),
	}}
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))

	recorder := serve(t, NewHandler(store), "app.example.com", "/orders")

	assert.Equal(t, http.StatusFound, recorder.Code)
	assert.Equal(t, "https://secure.example.com/orders", recorder.Header().Get("Location"))
	assert.False(t, called, "a redirected request must not be proxied")
}

func TestRequestHeaderModifierReachesTheBackend(t *testing.T) {
	var seen http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rule := hostRule("app.example.com", backend.URL)
	rule.Filters = cfgwv1.CompiledFilters{RequestHeaderModifier: &cfgwv1.CompiledHeaderModifier{
		Set: []cfgwv1.CompiledHeader{{Name: "X-Route", Value: "blue"}},
	}}
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))

	recorder := serve(t, NewHandler(store), "app.example.com", "/")

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "blue", seen.Get("X-Route"))
	assert.Equal(t, "app.example.com", seen.Get("X-Forwarded-Host"))
}

func TestResponseHeaderModifierReachesTheClient(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Backend", "origin")
		w.Header().Set("X-Remove-Me", "gone")
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rule := hostRule("app.example.com", backend.URL)
	rule.Filters = cfgwv1.CompiledFilters{ResponseHeaderModifier: &cfgwv1.CompiledHeaderModifier{
		Remove: []string{"X-Remove-Me"},
		Set:    []cfgwv1.CompiledHeader{{Name: "X-Served-By", Value: "edge"}},
	}}
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))

	recorder := serve(t, NewHandler(store), "app.example.com", "/")

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "origin", recorder.Header().Get("X-Backend"))
	assert.Equal(t, "edge", recorder.Header().Get("X-Served-By"))
	assert.Empty(t, recorder.Header().Get("X-Remove-Me"))
}

func TestRewriteReachesTheBackend(t *testing.T) {
	var seenPath, seenHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenHost = r.Host
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rule := cfgwv1.CompiledRule{
		Hostnames: []string{"app.example.com"},
		Match:     cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/api"},
		Filters: cfgwv1.CompiledFilters{URLRewrite: &cfgwv1.CompiledRewrite{
			Hostname:           ptr.To("internal.example.com"),
			ReplacePrefixMatch: ptr.To("/"),
		}},
		Backends: []cfgwv1.CompiledBackend{{Target: backend.URL, Weight: 1}},
	}
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))

	recorder := serve(t, NewHandler(store), "app.example.com", "/api/orders")

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "/orders", seenPath)
	assert.Equal(t, "internal.example.com", seenHost)
}

func withRequestInfo(request *http.Request, info requestInfo) *http.Request {
	return request.WithContext(context.WithValue(request.Context(), requestInfoKey{}, info))
}

// A route whose only action is a redirect has no backend at all, which is legal
// in the Gateway API. The redirect must therefore be answered before backend
// selection, not after it.
func TestRedirectWithoutBackendIsServed(t *testing.T) {
	rule := cfgwv1.CompiledRule{
		Hostnames: []string{"old.example.com"},
		Match:     cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/"},
		Filters: cfgwv1.CompiledFilters{RequestRedirect: &cfgwv1.CompiledRedirect{
			Scheme: ptr.To("https"),
		}},
	}
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))

	recorder := serve(t, NewHandler(store), "old.example.com", "/")

	assert.Equal(t, http.StatusFound, recorder.Code)
	assert.Equal(t, "https://old.example.com/", recorder.Header().Get("Location"))
}
