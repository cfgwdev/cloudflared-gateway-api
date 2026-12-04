package conformance

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	confv1 "sigs.k8s.io/gateway-api/conformance/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/features"
)

// The harness validates the implementation identity whenever a report path is set,
// which is how `make conformance-test` invokes it: an empty identity fails on the
// first statement and the whole package can never run.
func TestImplementationIdentityIsValid(t *testing.T) {
	identified := identifiedImplementation(confv1.Implementation{})

	require.NoError(t, identified.Validate())
	assert.NotEmpty(t, identified.Organization)
	assert.NotEmpty(t, identified.Project)
	assert.NotEmpty(t, identified.Version)
}

// A value the caller passed must survive: the defaults only fill gaps.
func TestImplementationDefaultsDoNotOverrideFlags(t *testing.T) {
	identified := identifiedImplementation(confv1.Implementation{
		Organization: "Example Org",
		Contact:      []string{"team@example.com"},
	})

	assert.Equal(t, "Example Org", identified.Organization)
	assert.Equal(t, []string{"team@example.com"}, identified.Contact)
	assert.NotEmpty(t, identified.Project, "the fields the caller left empty are still filled")
}

// Without a feature set the suite runs the profile's core only and silently skips
// everything else, so a run would report success for features that never executed.
func TestSupportedFeaturesAreClaimed(t *testing.T) {
	claimed := implementedFeatures()

	assert.GreaterOrEqual(t, claimed.Len(), 10)
	for _, feature := range []features.FeatureName{
		features.SupportHTTPRouteMethodMatching,
		features.SupportHTTPRouteQueryParamMatching,
		features.SupportHTTPRoutePathRewrite,
		features.SupportHTTPRouteResponseHeaderModification,
	} {
		assert.True(t, claimed.Has(feature), "%s is implemented by the data plane and must be claimed", feature)
	}
}
