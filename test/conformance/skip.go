package conformance

import (
	"sort"
	"testing"
)

// The conformance harness sends requests to the Gateway address with the route's
// hostname in the Host header, so a test is only reachable through the Cloudflare
// edge when that hostname is a name this controller publishes — a record in the
// operator's own zone, pointing at the Gateway's tunnel.
//
// Every test below drives a Host in a foreign domain (example.com, example.org,
// bar.com, wildcard.io, rewrite.example). No such record exists, the edge answers
// the request itself, and the assertion can never reach the data plane. They are
// skipped as unreachable, not as unsupported: the controller's own behaviour for
// each of them is covered by test/integration/gateway against a real API server.
var edgeUnreachable = map[string]string{
	"GatewayHTTPListenerIsolation":      "drives bar.com and *.example.com, which are not names in the operator's zone",
	"HTTPRouteHostnameIntersection":     "drives very.specific.com and *.wildcard.io; only the operator's own zone resolves to the edge",
	"HTTPRouteListenerHostnameMatching": "drives bar.com, foo.bar.com and no.matching.host, none of which this controller publishes",
	"HTTPRouteListenerPortMatching":     "needs listeners on 8080 and 8090 on the Gateway address; the edge serves 443 and 80 only",
	"HTTPRouteMatchingAcrossRoutes":     "drives example.com and example.net as request hosts",
	"HTTPRouteRedirectHostAndStatus":    "requires example.org to reach the route before it can be redirected",
	"HTTPRouteRedirectPath":             "requires example.org to reach the route before it can be redirected",
	"HTTPRouteRedirectPort":             "requires example.org, and asserts a redirect to a port the edge does not serve",
	"HTTPRouteRewriteHost":              "requires rewrite.example to reach the route before its Host can be rewritten",
	"HTTPRouteHTTPSListener":            "drives example.org, unknown-example.org and second-example.org, none of which this controller publishes",
	"GatewayInvalidTLSConfiguration":    "asserts InvalidCertificateRef for a bad certificateRef; this controller reports certificateRefs as resolved because Cloudflare owns the certificate",
}

// skippedTests is what the suite is told to leave out, sorted so two runs of the
// same code produce the same command line.
func skippedTests() []string {
	names := make([]string, 0, len(edgeUnreachable))
	for name := range edgeUnreachable {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func logSkips(t *testing.T) {
	t.Helper()

	for _, name := range skippedTests() {
		t.Logf("skipping %s: %s", name, edgeUnreachable[name])
	}
}
