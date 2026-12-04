// Package conformance runs the Gateway API GATEWAY-HTTP conformance profile
// against a real Cloudflare edge, through a tunnel this controller provisioned.
//
// It needs a cluster the controller runs in, a zone the API token can manage, and
// a GatewayClass that already exists. Run it with `make conformance-test` and read
// test/conformance/README.md for the zone prerequisites; without --gateway-class
// the test skips, so it never breaks a plain `go test ./...`.
package conformance

import (
	"flag"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/gateway-api/conformance"
	_ "sigs.k8s.io/gateway-api/conformance/utils/flags"
	"sigs.k8s.io/gateway-api/conformance/utils/suite"
)

// edgeTimeout is generous on purpose: every assertion crosses the public
// internet, and a newly created record has to propagate before the edge can route
// the first request.
const edgeTimeout = 90 * time.Second

func TestConformance(t *testing.T) {
	// The harness registers --gateway-class with a default of "gateway-conformance",
	// so an empty value cannot tell "not configured" from "set to the default".
	// Only a flag the caller actually passed counts as intent to run.
	if !conformanceRequested() {
		t.Skip("pass --gateway-class (see test/conformance/README.md) to run the GATEWAY-HTTP profile through a real edge")
	}

	options := conformance.DefaultOptions(t)
	options.ConformanceProfiles = sets.New(suite.GatewayHTTPConformanceProfileName)
	options.SkipTests = append(options.SkipTests, skippedTests()...)
	options.TimeoutConfig.MaxTimeToConsistency = edgeTimeout

	logSkips(t)
	conformance.RunConformanceWithOptions(t, options)
}

func conformanceRequested() bool {
	requested := false
	flag.Visit(func(set *flag.Flag) {
		if set.Name == "gateway-class" || set.Name == "run-test" {
			requested = true
		}
	})
	return requested
}
