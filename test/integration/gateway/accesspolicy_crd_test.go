package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
)

func accessPolicySpec(rules ...cfgwv1.AccessRule) cfgwv1.AccessPolicySpec {
	return cfgwv1.AccessPolicySpec{
		TargetRefs: []gatewayv1alpha2.LocalPolicyTargetReference{{
			Group: gatewayv1alpha2.Group("gateway.networking.k8s.io"),
			Kind:  "HTTPRoute",
			Name:  "web",
		}},
		Rules: rules,
	}
}

// An empty selector value is rejected at admission, so it never reaches the
// controller: without the MinLength markers the apply succeeds, HasRule accepts
// it, and the Cloudflare create fails after the previous policies were deleted,
// leaving the hostname with no policy at all.
func TestAccessPolicyRejectsEmptySelectorValues(t *testing.T) {
	for name, rule := range map[string]cfgwv1.AccessRule{
		"emails":         {Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"a@example.com", ""}},
		"email-domains":  {Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{""}},
		"service-tokens": {Decision: cfgwv1.AccessDecisionAllow, ServiceTokens: []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			policy := &cfgwv1.AccessPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "empty-" + name},
				Spec:       accessPolicySpec(rule),
			}

			err := k8sClient.Create(testCtx, policy)

			require.Error(t, err)
			require.True(t, apierrors.IsInvalid(err), "expected an admission rejection, got %v", err)
			require.Contains(t, err.Error(), "should be at least 1 chars long")
		})
	}
}

// A rule that selects somebody with a non-empty value is still admitted, so the
// markers narrow the schema instead of rejecting the field.
func TestAccessPolicyAcceptsNonEmptySelectors(t *testing.T) {
	policy := &cfgwv1.AccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "populated"},
		Spec: accessPolicySpec(cfgwv1.AccessRule{
			Decision:      cfgwv1.AccessDecisionAllow,
			Emails:        []string{"a@example.com"},
			EmailDomains:  []string{"example.com"},
			Everyone:      ptr.To(true),
			ServiceTokens: []string{"token-id"},
		}),
	}

	require.NoError(t, k8sClient.Create(testCtx, policy))
	requireCleanup(t, policy)
}
