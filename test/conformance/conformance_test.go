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
	confv1 "sigs.k8s.io/gateway-api/conformance/apis/v1"
	_ "sigs.k8s.io/gateway-api/conformance/utils/flags"
	"sigs.k8s.io/gateway-api/conformance/utils/suite"
	"sigs.k8s.io/gateway-api/pkg/features"
)

// edgeTimeout is generous on purpose: every assertion crosses the public
// internet, and a newly created record has to propagate before the edge can route
// the first request.
const edgeTimeout = 90 * time.Second

// implementationVersion is what the conformance report names for this build.
// Override it with --implementation-version when publishing a report.
const implementationVersion = "dev"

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
	// A report is only written when the implementation identifies itself, so the
	// harness fails on its first statement without these.
	options.Implementation = identifiedImplementation(options.Implementation)
	// Without an explicit feature set the suite runs the profile's core only and
	// silently skips every test behind a feature: the report then reads "partial"
	// with no trace of what never ran. Claim exactly what the data plane
	// implements, so an unimplemented feature fails instead of disappearing.
	if options.SupportedFeatures.Len() == 0 {
		options.SupportedFeatures = implementedFeatures()
	}

	logSkips(t)
	conformance.RunConformanceWithOptions(t, options)
}

// identifiedImplementation fills in the identity fields the flags left empty, so
// passing --implementation-organization and friends still wins.
func identifiedImplementation(implementation confv1.Implementation) confv1.Implementation {
	defaults := suite.ParseImplementation(
		"cfgw.dev",
		"cloudflared-gateway-api",
		"https://github.com/cfgwdev/cloudflared-gateway-api",
		implementationVersion,
		"maintainers@cfgw.dev",
	)
	if implementation.Organization != "" {
		defaults.Organization = implementation.Organization
	}
	if implementation.Project != "" {
		defaults.Project = implementation.Project
	}
	if implementation.URL != "" {
		defaults.URL = implementation.URL
	}
	if implementation.Version != "" {
		defaults.Version = implementation.Version
	}
	if len(implementation.Contact) > 0 && implementation.Contact[0] != "" {
		defaults.Contact = implementation.Contact
	}
	return defaults
}

// implementedFeatures is the claim this repository makes, and the suite holds it
// to it. Each entry names the code that implements it:
//
//   - MethodMatching, QueryParamMatching: pkg/dataplane/table.go matchers
//   - PathRewrite, HostRewrite: pkg/dataplane/filters.go applyRewrite
//   - SchemeRedirect, PathRedirect, PortRedirect: buildRedirect
//   - ResponseHeaderModification: ApplyResponseFilters
//   - BackendRequestHeaderModification: CompiledBackend.Filters
//   - ParentRefPort: pkg/gateway/attachment.go parentRefSelectsListener
func implementedFeatures() sets.Set[features.FeatureName] {
	return sets.New(
		features.SupportGateway,
		features.SupportHTTPRoute,
		features.SupportReferenceGrant,
		features.SupportHTTPRouteMethodMatching,
		features.SupportHTTPRouteQueryParamMatching,
		features.SupportHTTPRoutePathRewrite,
		features.SupportHTTPRouteHostRewrite,
		features.SupportHTTPRouteSchemeRedirect,
		features.SupportHTTPRoutePathRedirect,
		features.SupportHTTPRoutePortRedirect,
		features.SupportHTTPRouteResponseHeaderModification,
		features.SupportHTTPRouteBackendRequestHeaderModification,
		features.SupportHTTPRouteParentRefPort,
	)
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
