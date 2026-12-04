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

func backendReturning(t *testing.T, body string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func hostRule(hostname string, target string) cfgwv1.CompiledRule {
	rule := prefixRule("/", target)
	rule.Hostnames = []string{hostname}
	return rule
}

func serve(t *testing.T, handler http.Handler, host string, path string) *httptest.ResponseRecorder {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
	request.Host = host
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestProxiesToBackend(t *testing.T) {
	var gotPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", backend.URL),
	}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "shop.example.com", "/hello")

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "ok", recorder.Body.String())
	assert.Equal(t, "/hello", gotPath, "the backend must see the original path")
}

// A request that already loaded the table keeps routing on it: the swap must not
// change the destination of a connection that is in flight.
func TestAtomicSwapUnderLoad(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "slow")
	}))
	t.Cleanup(slow.Close)
	fast := backendReturning(t, "fast")

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", slow.URL),
	}}))
	handler := NewHandler(store)

	inFlight := make(chan string, 1)
	go func() {
		inFlight <- serve(t, handler, "shop.example.com", "/").Body.String()
	}()

	<-entered

	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", fast.URL),
	}}))
	assert.Equal(t, "fast", serve(t, handler, "shop.example.com", "/").Body.String(),
		"a request that starts after the swap uses the new table")

	close(release)
	assert.Equal(t, "slow", <-inFlight, "the in-flight request finishes against the table it loaded")
}

func TestBackendDownReturns502(t *testing.T) {
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", "http://127.0.0.1:1"),
	}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "shop.example.com", "/")

	assert.Equal(t, http.StatusBadGateway, recorder.Code, "an unreachable backend is a 502, not a panic or a hang")
}

// The proxy fails closed: it serves a hostname only because the table carries it.
func TestUnknownHostIs404(t *testing.T) {
	backend := backendReturning(t, "should not be reached")

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", backend.URL),
	}}))
	handler := NewHandler(store)

	recorder := serve(t, handler, "unknown.example.com", "/")

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "should not be reached",
		"an unknown host must not be routed to any backend")
}

// An empty table is a Gateway that serves nothing yet, which readiness reports.
func TestEmptyTableServesNothing(t *testing.T) {
	store := NewStore()
	handler := NewHandler(store)

	assert.Equal(t, http.StatusNotFound, serve(t, handler, "shop.example.com", "/").Code)
	assert.False(t, store.Loaded())
}

func TestStoreSwapRejectsInvalidTableAndKeepsServing(t *testing.T) {
	backend := backendReturning(t, "still serving")

	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		hostRule("shop.example.com", backend.URL),
	}}))

	broken := prefixRule("", backend.URL)
	broken.Match.PathType = "RegularExpression"
	broken.Match.PathValue = "^(unclosed"
	assert.Error(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{broken}}))

	handler := NewHandler(store)
	assert.Equal(t, http.StatusOK, serve(t, handler, "shop.example.com", "/").Code,
		"a rejected table must not replace the one that works")
}

// A rule that resolves to no backend is a matched request with nothing to send it
// to: the proxy answers 503 rather than falling through to a different rule.
func TestMatchedRuleWithoutBackendReturns503(t *testing.T) {
	store := NewStore()
	require.NoError(t, store.Swap(&cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
		{Hostnames: []string{"shop.example.com"}, Match: cfgwv1.CompiledMatch{PathType: "PathPrefix", PathValue: "/"}},
	}}))
	handler := NewHandler(store)

	assert.Equal(t, http.StatusServiceUnavailable, serve(t, handler, "shop.example.com", "/").Code)
}
