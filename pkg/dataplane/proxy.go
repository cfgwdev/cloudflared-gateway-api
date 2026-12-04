package dataplane

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
)

// backendFiltersKey carries the chosen backend's filters to ModifyResponse.
type backendFiltersKey struct{}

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
	log       *slog.Logger
}

// NewHandler returns a handler serving the tables of store.
func NewHandler(store *Store) *Handler {
	return &Handler{store: store, transport: http.DefaultTransport, log: slog.Default()}
}

// WithLogger overrides where backend failures are reported.
func (h *Handler) WithLogger(logger *slog.Logger) *Handler {
	h.log = logger
	return h
}

func (h *Handler) logger() *slog.Logger {
	if h.log != nil {
		return h.log
	}
	return slog.Default()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// One snapshot per request: a swap during the request cannot change where
	// this request is routed.
	table := h.store.Load()

	info := requestInfo{scheme: requestScheme(r), host: requestHost(r), port: requestPort(r)}
	r = r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info))

	// The escaped form is matched so an encoded spelling cannot reach a path rule
	// written for the decoded path.
	rule, ok := table.Match(info.host, r.URL.EscapedPath(), r.Method, r.Header, r.URL.Query())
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

	backend, ok := pickBackend(rule)
	if !ok {
		http.Error(w, "no backend available for this route", http.StatusServiceUnavailable)
		return
	}

	// A backendRef's own filters apply only when that backend is the one chosen.
	if backend.Filters != nil {
		r = r.WithContext(context.WithValue(r.Context(), backendFiltersKey{}, *backend.Filters))
		backendRedirect, err := ApplyRequestFilters(r, &cfgwv1.CompiledRule{Filters: *backend.Filters})
		if err != nil {
			http.Error(w, "invalid backend filter", http.StatusInternalServerError)
			return
		}
		if backendRedirect != nil {
			backendRedirect.write(w)
			return
		}
	}

	h.proxyTo(w, r, backend, rule.Filters)
}

func (h *Handler) proxyTo(w http.ResponseWriter, r *http.Request, backend *cfgwv1.CompiledBackend, ruleFilters cfgwv1.CompiledFilters) {
	destination, err := url.Parse(backend.Target)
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
			// The client's own values are what a backend needs, and SetXForwarded
			// derived them from the in-cluster hop. A Forwarded header the client
			// sent is dropped: this proxy is the only forwarder in the path.
			request.Out.Header.Del("Forwarded")
			if info := requestInfoFrom(request.In); info.scheme != "" {
				request.Out.Header.Set("X-Forwarded-Proto", info.scheme)
				request.Out.Header.Set("X-Forwarded-Host", info.host)
				request.Out.Header.Set("X-Forwarded-Port", info.port)
			}
		},
		ModifyResponse: func(response *http.Response) error {
			// The rule's filters run for every backend; the chosen backend's own
			// filters run after them, which is the order Gateway API defines.
			ApplyResponseFilters(response, ruleFilters)
			ApplyResponseFilters(response, backendFilters(r))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, request *http.Request, err error) {
			h.logger().Error("backend request failed",
				"backend", backend.Target, "host", request.Host, "path", request.URL.Path, "error", err)
			http.Error(w, "backend unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// backendFilters reads the chosen backend's filters off the request context, so the
// response path applies the same set the request path did.
func backendFilters(r *http.Request) cfgwv1.CompiledFilters {
	filters, _ := r.Context().Value(backendFiltersKey{}).(cfgwv1.CompiledFilters)
	return filters
}

// requestHost recovers the hostname the client asked for. It comes from the
// request line only: a client-supplied X-Forwarded-Host must never decide the
// route, or any hostname published on a Gateway could reach any other one.
func requestHost(r *http.Request) string {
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

// requestPort follows the scheme the edge reported. A request's own
// X-Forwarded-Port is not consulted, because it would let a client choose the port
// a redirect advertises.
func requestPort(r *http.Request) string {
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
