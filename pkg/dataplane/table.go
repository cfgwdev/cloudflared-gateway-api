// Package dataplane is the in-cluster HTTP proxy that sits behind cloudflared. It
// reads exactly one object — the RouteTable its Gateway compiled — and never
// reads Gateway API objects or decides whether a route is accepted.
package dataplane

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/pkg/errors"
)

// Table is a compiled, immutable routing table. Everything expensive — regular
// expressions, hostname splitting — is resolved once in Build, so a request only
// walks the rules in order.
type Table struct {
	rules []compiledRouteRule
}

// compiledRouteRule is one RouteTable rule with its matchers compiled.
type compiledRouteRule struct {
	hostnames []hostnameMatcher
	path      pathMatcher
	method    *string
	headers   []valueMatcher
	query     []valueMatcher
	spec      *cfgwv1.CompiledRule
}

type hostnameMatcher struct {
	exact      string
	wildcard   string
	isWildcard bool
}

type pathMatcher struct {
	kind  string
	value string
	regex *regexp.Regexp
}

type valueMatcher struct {
	name  string
	value string
	regex *regexp.Regexp
}

// Build compiles a RouteTable spec into a Table. It fails on an invalid regular
// expression so the store can keep serving the previous table instead of serving
// a half-broken one.
func Build(spec *cfgwv1.RouteTableSpec) (*Table, error) {
	if spec == nil {
		return &Table{}, nil
	}

	table := &Table{rules: make([]compiledRouteRule, 0, len(spec.Rules))}
	for i := range spec.Rules {
		rule := &spec.Rules[i]

		compiled := compiledRouteRule{
			method: rule.Match.Method,
			spec:   rule,
		}

		for _, hostname := range rule.Hostnames {
			matcher, err := compileHostname(hostname)
			if err != nil {
				return nil, err
			}
			compiled.hostnames = append(compiled.hostnames, matcher)
		}

		path, err := compilePath(rule.Match)
		if err != nil {
			return nil, err
		}
		compiled.path = path

		if compiled.headers, err = compileValues("header", rule.Match.Headers); err != nil {
			return nil, err
		}
		if compiled.query, err = compileValues("query parameter", rule.Match.QueryParams); err != nil {
			return nil, err
		}

		table.rules = append(table.rules, compiled)
	}
	return table, nil
}

// Match returns the first rule that serves this request, or nil.
func (t *Table) Match(host string, path string, method string, header http.Header, query url.Values) (*cfgwv1.CompiledRule, bool) {
	if t == nil {
		return nil, false
	}

	for i := range t.rules {
		rule := &t.rules[i]
		if !rule.matchesHost(host) || !rule.path.matches(path) {
			continue
		}
		if rule.method != nil && *rule.method != method {
			continue
		}
		if !matchesAll(rule.headers, header.Get) || !matchesAll(rule.query, query.Get) {
			continue
		}
		return rule.spec, true
	}
	return nil, false
}

func (r *compiledRouteRule) matchesHost(host string) bool {
	if len(r.hostnames) == 0 {
		return true
	}
	for _, matcher := range r.hostnames {
		if matcher.matches(host) {
			return true
		}
	}
	return false
}

func (m hostnameMatcher) matches(host string) bool {
	host = strings.ToLower(host)
	if !m.isWildcard {
		return host == m.exact
	}
	// A Gateway API wildcard covers exactly one label.
	suffix := "." + m.wildcard
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	label := strings.TrimSuffix(host, suffix)
	return label != "" && !strings.Contains(label, ".")
}

// matches is the element-wise path comparison Gateway API specifies: a prefix
// matches whole path segments, never a partial one.
func (m pathMatcher) matches(path string) bool {
	switch m.kind {
	case "Exact":
		return path == m.value
	case "RegularExpression":
		return m.regex != nil && m.regex.MatchString(path)
	default:
		if m.value == "" || m.value == "/" {
			return strings.HasPrefix(path, "/")
		}
		return path == m.value || strings.HasPrefix(path, m.value+"/")
	}
}

func matchesAll(matchers []valueMatcher, lookup func(string) string) bool {
	for _, matcher := range matchers {
		value := lookup(matcher.name)
		if matcher.regex != nil {
			if !matcher.regex.MatchString(value) {
				return false
			}
			continue
		}
		if value != matcher.value {
			return false
		}
	}
	return true
}

func compileHostname(hostname string) (hostnameMatcher, error) {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	if name == "" {
		return hostnameMatcher{}, errors.New("empty hostname in route table")
	}
	if strings.HasPrefix(name, "*.") {
		suffix := strings.TrimPrefix(name, "*.")
		if suffix == "" || strings.Contains(suffix, "*") {
			return hostnameMatcher{}, errors.Errorf("unsupported hostname wildcard %q", hostname)
		}
		return hostnameMatcher{wildcard: suffix, isWildcard: true}, nil
	}
	return hostnameMatcher{exact: name}, nil
}

func compilePath(match cfgwv1.CompiledMatch) (pathMatcher, error) {
	matcher := pathMatcher{kind: match.PathType, value: match.PathValue}
	if matcher.kind == "" {
		matcher.kind = "PathPrefix"
	}
	if matcher.value == "" {
		matcher.value = "/"
	}
	if matcher.kind != "RegularExpression" {
		// Requests are matched in their escaped form, so a literal path is
		// compared in the same form: a route written as "/admin/panel" must not
		// be reachable as "/admin%2Fpanel".
		matcher.value = (&url.URL{Path: matcher.value}).EscapedPath()
	}
	if matcher.kind == "RegularExpression" {
		regex, err := regexp.Compile(matcher.value)
		if err != nil {
			return pathMatcher{}, errors.Wrapf(err, "compile path expression %q", matcher.value)
		}
		matcher.regex = regex
	}
	return matcher, nil
}

func compileValues(kind string, values []cfgwv1.CompiledMatchValue) ([]valueMatcher, error) {
	matchers := make([]valueMatcher, 0, len(values))
	for _, value := range values {
		matcher := valueMatcher{name: value.Name, value: value.Value}
		if value.Type == "RegularExpression" {
			regex, err := regexp.Compile(value.Value)
			if err != nil {
				return nil, errors.Wrapf(err, "compile %s expression %q for %s", kind, value.Value, value.Name)
			}
			matcher.regex = regex
		}
		matchers = append(matchers, matcher)
	}
	return matchers, nil
}

// Store holds the current table behind an atomic pointer, so a route update swaps
// it without blocking or dropping a request that is already in flight.
type Store struct {
	table   atomic.Pointer[Table]
	applied atomic.Bool
}

// NewStore returns a store that serves nothing until the first Swap.
func NewStore() *Store {
	store := &Store{}
	store.table.Store(&Table{})
	return store
}

// Load returns the table current at the time of the call. A request keeps the
// pointer it loaded, so a concurrent Swap cannot change its routing mid-request.
func (s *Store) Load() *Table {
	return s.table.Load()
}

// Swap compiles spec and publishes it atomically. An invalid spec leaves the
// previous table in place and returns the error.
func (s *Store) Swap(spec *cfgwv1.RouteTableSpec) error {
	table, err := Build(spec)
	if err != nil {
		return err
	}
	s.table.Store(table)
	s.applied.Store(spec != nil)
	return nil
}

// Applied reports whether a table has been published by the informer. It differs
// from Loaded for a Gateway with no attached routes, which is ready to serve 404
// and must not be reported unready.
func (s *Store) Applied() bool {
	return s.applied.Load()
}

// Loaded reports whether a table with at least one rule has been published, which
// is what readiness means to a proxy: it can serve something.
func (s *Store) Loaded() bool {
	table := s.table.Load()
	return table != nil && len(table.rules) > 0
}
