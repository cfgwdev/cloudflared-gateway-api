package dataplane

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Host identity comes from the request line, never from a header: any client that
// can reach one hostname of a Gateway must not be able to route as another.
func TestClientForwardedHostDoesNotChooseTheRoute(t *testing.T) {
	var gotForwardedHost string
	tenantB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForwardedHost = r.Header.Get("X-Forwarded-Host")
		_, _ = io.WriteString(w, "tenant-b")
	}))
	t.Cleanup(tenantB.Close)
	tenantA := backendReturning(t, "tenant-a")

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("a.example.com", tenantA.URL),
		hostRule("b.example.com", tenantB.URL),
	}}))
	handler := NewHandler(store)

	request := httptest.NewRequest(http.MethodGet, "http://a.example.com/", nil)
	request.Host = "a.example.com"
	request.Header.Set("X-Forwarded-Host", "b.example.com")
	request.Header.Set("Forwarded", "host=b.example.com")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "tenant-a", recorder.Body.String(), "the request line decides the route, not the header")
	assert.Empty(t, gotForwardedHost, "the other tenant's backend must not be reached at all")
}

// The backend must be told the real client host, not the spoofable one.
func TestBackendSeesTheRequestHostNotTheSpoofedOne(t *testing.T) {
	var forwardedHost, host string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardedHost = r.Header.Get("X-Forwarded-Host")
		host = r.Host
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("a.example.com", backend.URL),
	}}))
	handler := NewHandler(store)

	request := httptest.NewRequest(http.MethodGet, "http://a.example.com/", nil)
	request.Host = "a.example.com"
	request.Header.Set("X-Forwarded-Host", "evil.example.com")
	request.Header.Set("X-Forwarded-Port", "9999")
	request.Header.Set("Forwarded", "host=evil.example.com")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "a.example.com", forwardedHost)
	assert.Equal(t, "a.example.com", host)
}

// A spoofed X-Forwarded-Port must not reshape a redirect: the port follows the
// scheme the edge reported.
func TestSpoofedForwardedPortDoesNotReachTheRedirect(t *testing.T) {
	redirect := prefixRule("/", "")
	redirect.Filters.RequestRedirect = &cfgwv1.CompiledRedirect{
		Scheme:     ptrTo("https"),
		StatusCode: ptrTo(int32(http.StatusMovedPermanently)),
	}

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{redirect}}))
	handler := NewHandler(store)

	request := httptest.NewRequest(http.MethodGet, "http://shop.example.com/", nil)
	request.Host = "shop.example.com"
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Port", "9999")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusMovedPermanently, recorder.Code)
	assert.Equal(t, "https://shop.example.com/", recorder.Header().Get("Location"),
		"an attacker-chosen port must not appear in the Location")
}

// A path rule is written for the decoded path, so an encoded spelling of it must
// not match: otherwise a path-scoped route is reachable through its encoding.
func TestEncodedSlashDoesNotMatchTheDecodedRule(t *testing.T) {
	backend := backendReturning(t, "secret")

	rule := prefixRule("/", backend.URL)
	rule.Match.PathType = "Exact"
	rule.Match.PathValue = "/admin/panel"

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))
	handler := NewHandler(store)

	exact := serve(t, handler, "shop.example.com", "/admin/panel")
	assert.Equal(t, http.StatusOK, exact.Code)
	assert.Equal(t, "secret", exact.Body.String())

	encoded := serve(t, handler, "shop.example.com", "/admin%2Fpanel")
	assert.Equal(t, http.StatusNotFound, encoded.Code,
		"the encoded form decodes to the same path, so matching on it would bypass a path rule")
}

// Weights come from a user-writable object. A sum that overflows must not panic
// the request path.
func TestHugeWeightsDoNotPanic(t *testing.T) {
	backend := backendReturning(t, "ok")
	rule := prefixRule("/", backend.URL)
	rule.Backends = []cfgwv1.CompiledBackend{
		{Target: backend.URL, Weight: 2147483647},
		{Target: backend.URL, Weight: 2147483647},
	}

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "shop.example.com", "/")

	assert.Equal(t, http.StatusOK, recorder.Code)
}

// A backend carries its own filters in Gateway API; dropping them silently means
// the route reports success while the filter does not happen.
func TestBackendLevelRequestHeaderModifierReachesTheBackend(t *testing.T) {
	var got string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Tenant")
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rule := prefixRule("/", backend.URL)
	rule.Backends = []cfgwv1.CompiledBackend{{
		Target: backend.URL,
		Weight: 1,
		Filters: &cfgwv1.CompiledFilters{
			RequestHeaderModifier: &cfgwv1.CompiledHeaderModifier{
				Set: []cfgwv1.CompiledHeader{{Name: "X-Tenant", Value: "acme"}},
			},
		},
	}}

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "shop.example.com", "/")

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "acme", got)
}

func TestBackendLevelResponseHeaderModifierReachesTheClient(t *testing.T) {
	backend := backendReturning(t, "ok")

	rule := prefixRule("/", backend.URL)
	rule.Backends = []cfgwv1.CompiledBackend{{
		Target: backend.URL,
		Weight: 1,
		Filters: &cfgwv1.CompiledFilters{
			ResponseHeaderModifier: &cfgwv1.CompiledHeaderModifier{
				Set: []cfgwv1.CompiledHeader{{Name: "X-Served-By", Value: "backend"}},
			},
		},
	}}

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{rule}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "shop.example.com", "/")

	assert.Equal(t, "backend", recorder.Header().Get("X-Served-By"))
}

func ptrTo[T any](value T) *T { return &value }
