package dataplane

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
)

// requestInfo is what the edge told us about the original request. The
// cloudflared hop is plain HTTP inside the cluster, so without this the proxy
// cannot know the client's scheme or port.
type requestInfo struct {
	scheme string
	host   string
	port   string
}

type requestInfoKey struct{}

// Handler is the data-plane HTTP handler: match, filter, proxy.
type Handler struct {
	store     *Store
	transport http.RoundTripper
}

// NewHandler returns a handler serving the tables of store.
func NewHandler(store *Store) *Handler {
	return &Handler{store: store, transport: http.DefaultTransport}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// One snapshot per request: a swap during the request cannot change where
	// this request is routed.
	table := h.store.Load()

	info := requestInfo{scheme: requestScheme(r), host: requestHost(r), port: requestPort(r)}
	r = r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info))

	rule, ok := table.Match(info.host, r.URL.Path, r.Method, r.Header, r.URL.Query())
	if !ok {
		http.Error(w, "no route for this host", http.StatusNotFound)
		return
	}

	// Filters run before backend selection: a redirect answers the request
	// itself, and a rewrite changes what the backend is asked for.
	redirect, err := ApplyRequestFilters(r, rule)
	if err != nil {
		http.Error(w, "invalid route filter", http.StatusInternalServerError)
		return
	}
	if redirect != nil {
		redirect.write(w)
		return
	}

	target, ok := pickBackend(rule)
	if !ok {
		http.Error(w, "no backend available for this route", http.StatusServiceUnavailable)
		return
	}

	h.proxyTo(w, r, target, rule.Filters)
}

func (h *Handler) proxyTo(w http.ResponseWriter, r *http.Request, target string, filters cfgwv1.CompiledFilters) {
	destination, err := url.Parse(target)
	if err != nil {
		http.Error(w, "invalid backend target", http.StatusBadGateway)
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport: h.transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(destination)
			request.SetXForwarded()
			request.Out.Host = request.In.Host
			// SetXForwarded derives proto and port from the in-cluster hop; the
			// client's own values are what a backend needs.
			if info := requestInfoFrom(request.In); info.scheme != "" {
				request.Out.Header.Set("X-Forwarded-Proto", info.scheme)
				request.Out.Header.Set("X-Forwarded-Host", info.host)
				request.Out.Header.Set("X-Forwarded-Port", info.port)
			}
		},
		ModifyResponse: func(response *http.Response) error {
			ApplyResponseFilters(response, filters)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// requestHost recovers the hostname the client asked for. cloudflared forwards the
// original Host, but an edge header is preferred when present so a proxy behind
// another hop still sees the public name.
func requestHost(r *http.Request) string {
	if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
		return stripPort(forwarded)
	}
	return stripPort(r.Host)
}

// requestScheme recovers the scheme the client used. TLS terminates at the
// Cloudflare edge, so the in-cluster hop is always plain HTTP and the original
// scheme only exists in the edge headers.
func requestScheme(r *http.Request) string {
	if visitor := r.Header.Get("Cf-Visitor"); visitor != "" {
		var payload struct {
			Scheme string `json:"scheme"`
		}
		if err := json.Unmarshal([]byte(visitor), &payload); err == nil && payload.Scheme != "" {
			return payload.Scheme
		}
	}
	if forwarded := r.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		return firstValue(forwarded)
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func requestPort(r *http.Request) string {
	if port := r.Header.Get("X-Forwarded-Port"); port != "" {
		return firstValue(port)
	}
	switch requestScheme(r) {
	case "https":
		return "443"
	default:
		return "80"
	}
}

func stripPort(host string) string {
	if trimmed := strings.TrimSpace(host); trimmed != "" {
		if name, _, err := net.SplitHostPort(trimmed); err == nil {
			return name
		}
		return trimmed
	}
	return host
}

func firstValue(header string) string {
	if index := strings.Index(header, ","); index >= 0 {
		return strings.TrimSpace(header[:index])
	}
	return strings.TrimSpace(header)
}
