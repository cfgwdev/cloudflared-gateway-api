package dataplane

import (
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
)

// redirectResponse is what a RequestRedirect filter resolves to. The handler
// writes it instead of proxying, so the filter can be tested without a backend.
type redirectResponse struct {
	location string
	status   int
}

func (r *redirectResponse) write(w http.ResponseWriter) {
	w.Header().Set("Location", r.location)
	w.WriteHeader(r.status)
}

// ApplyRequestFilters applies the request-phase filters of rule in the order the
// Gateway API evaluates them: a redirect short-circuits the request, then the
// hostname and path rewrite, then the header modifier, so the backend sees the
// headers the route set.
//
// It takes the whole rule rather than just the filter because ReplacePrefixMatch
// is defined in terms of the prefix the rule matched.
func ApplyRequestFilters(request *http.Request, rule *cfgwv1.CompiledRule) (*redirectResponse, error) {
	if rule == nil {
		return nil, nil
	}

	if redirect := rule.Filters.RequestRedirect; redirect != nil {
		return buildRedirect(request, rule.Match, redirect), nil
	}

	if rewrite := rule.Filters.URLRewrite; rewrite != nil {
		applyRewrite(request, rule.Match, rewrite)
	}
	applyHeaderModifier(request.Header, rule.Filters.RequestHeaderModifier)

	return nil, nil
}

// ApplyResponseFilters applies the response header modifier to what the backend
// returned, before it reaches the client.
func ApplyResponseFilters(response *http.Response, filters cfgwv1.CompiledFilters) {
	if response == nil {
		return
	}
	applyHeaderModifier(response.Header, filters.ResponseHeaderModifier)
}

func applyHeaderModifier(header http.Header, modifier *cfgwv1.CompiledHeaderModifier) {
	if modifier == nil {
		return
	}
	for _, name := range modifier.Remove {
		header.Del(name)
	}
	for _, set := range modifier.Set {
		header.Set(set.Name, set.Value)
	}
	for _, add := range modifier.Add {
		header.Add(add.Name, add.Value)
	}
}

// buildRedirect assembles the Location from the recovered request scheme, host
// and port, overridden only by what the filter sets. The query string is carried
// over: a redirect changes where a request goes, not what it asked for.
func buildRedirect(request *http.Request, match cfgwv1.CompiledMatch, redirect *cfgwv1.CompiledRedirect) *redirectResponse {
	info := requestInfoFrom(request)

	scheme := info.scheme
	if scheme == "" {
		scheme = "http"
	}
	if redirect.Scheme != nil && *redirect.Scheme != "" {
		scheme = *redirect.Scheme
	}

	host := info.host
	if redirect.Hostname != nil && *redirect.Hostname != "" {
		host = *redirect.Hostname
	}

	// A default port is implicit: carrying ":80" into an https redirect would
	// point the client at 80 over TLS. A non-default port is preserved.
	port := info.port
	if port == defaultPort(info.scheme) {
		port = ""
	}
	if redirect.Port != nil {
		port = strconv.Itoa(int(*redirect.Port))
	}

	target := url.URL{Scheme: scheme, Host: host, Path: redirectedPath(request.URL.Path, match, redirect), RawQuery: request.URL.RawQuery}
	if port != "" && port != defaultPort(scheme) {
		target.Host = host + ":" + port
	}

	status := http.StatusFound
	if redirect.StatusCode != nil {
		status = int(*redirect.StatusCode)
	}

	return &redirectResponse{location: target.String(), status: status}
}

func redirectedPath(path string, match cfgwv1.CompiledMatch, redirect *cfgwv1.CompiledRedirect) string {
	switch {
	case redirect.ReplaceFullPath != nil:
		return *redirect.ReplaceFullPath
	case redirect.ReplacePrefixMatch != nil:
		return replacePrefix(path, matchedPrefix(match), *redirect.ReplacePrefixMatch)
	default:
		return path
	}
}

func applyRewrite(request *http.Request, match cfgwv1.CompiledMatch, rewrite *cfgwv1.CompiledRewrite) {
	if rewrite.Hostname != nil && *rewrite.Hostname != "" {
		// The proxied request carries this as its Host header; X-Forwarded-Host
		// keeps telling the backend which name the client used.
		request.Host = *rewrite.Hostname
	}

	switch {
	case rewrite.ReplaceFullPath != nil:
		request.URL.Path = *rewrite.ReplaceFullPath
	case rewrite.ReplacePrefixMatch != nil:
		request.URL.Path = replacePrefix(request.URL.Path, matchedPrefix(match), *rewrite.ReplacePrefixMatch)
	}
}

// matchedPrefix is the part of the path a PathPrefix rule matched, which is what
// ReplacePrefixMatch is allowed to replace. Any other path type has no prefix.
func matchedPrefix(match cfgwv1.CompiledMatch) string {
	if match.PathType != "" && match.PathType != "PathPrefix" {
		return ""
	}
	if match.PathValue == "" {
		return "/"
	}
	return match.PathValue
}

// replacePrefix swaps whole path segments: `/api` + `/api/x` → `/x`, never a
// substring of a segment.
func replacePrefix(path, prefix, replacement string) string {
	var rest string
	switch {
	case prefix == "" || prefix == "/":
		rest = path
	case path == prefix:
		rest = "/"
	case strings.HasPrefix(path, prefix+"/"):
		rest = path[len(prefix):]
	default:
		rest = path
	}

	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	joined := strings.TrimSuffix(replacement, "/") + rest
	for strings.Contains(joined, "//") {
		joined = strings.ReplaceAll(joined, "//", "/")
	}
	if joined == "" {
		return "/"
	}
	return joined
}

// pickBackend selects one backend by weight. A zero weight is never selected, and
// a rule whose weights are all zero has no backend to send the request to. The
// sum is int64 because the weights come from a user-writable object: two weights
// near the int32 limit must not overflow into a negative total.
func pickBackend(rule *cfgwv1.CompiledRule) (*cfgwv1.CompiledBackend, bool) {
	if rule == nil {
		return nil, false
	}

	total := int64(0)
	for i := range rule.Backends {
		backend := &rule.Backends[i]
		if backend.Target == "" || backend.Weight <= 0 {
			continue
		}
		total += int64(backend.Weight)
	}
	if total <= 0 {
		return nil, false
	}

	pick := rand.Int64N(total)
	for i := range rule.Backends {
		backend := &rule.Backends[i]
		if backend.Target == "" || backend.Weight <= 0 {
			continue
		}
		if pick < int64(backend.Weight) {
			return backend, true
		}
		pick -= int64(backend.Weight)
	}
	return nil, false
}

func requestInfoFrom(request *http.Request) requestInfo {
	info, _ := request.Context().Value(requestInfoKey{}).(requestInfo)
	return info
}

func defaultPort(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}
