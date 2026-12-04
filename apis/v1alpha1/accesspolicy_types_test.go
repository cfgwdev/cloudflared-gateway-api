package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

func TestAccessPolicyRegisteredInScheme(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, AddToScheme(s))
	require.True(t, s.Recognizes(GroupVersion.WithKind("AccessPolicy")))
	require.True(t, s.Recognizes(GroupVersion.WithKind("AccessPolicyList")))
}

func TestHasRuleRejectsEmptySelectors(t *testing.T) {
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Decision: AccessDecisionAllow}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Decision: AccessDecisionAllow, EmailDomains: []string{"example.com"}}}}))
}

// Task 2 lowercases these into the values the Cloudflare Access API takes, so
// the spelling here is the wire contract and not an internal label.
func TestAccessDecisionValues(t *testing.T) {
	require.Equal(t, AccessRuleDecision("Allow"), AccessDecisionAllow)
	require.Equal(t, AccessRuleDecision("Deny"), AccessDecisionDeny)
	require.Equal(t, AccessRuleDecision("Bypass"), AccessDecisionBypass)
}

// Every selector kind must count on its own: one admitted rule is enough to
// provision an Access application, while a policy whose rules carry no selector
// at all admits no one, which is the silent deny-all case HasRule exists to catch.
func TestHasRuleAcceptsEverySelector(t *testing.T) {
	yes, no := true, false

	require.False(t, HasRule(AccessPolicySpec{}), "a policy with no rules has no rule")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Everyone: &no}}}), "everyone=false selects no one")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Emails: []string{}, EmailDomains: []string{}, ServiceTokens: []string{}}}}), "empty selector lists select no one")

	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Emails: []string{"a@example.com"}}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{EmailDomains: []string{"example.com"}}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Everyone: &yes}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{ServiceTokens: []string{"token-id"}}}}))

	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionDeny},
		{Decision: AccessDecisionBypass, Emails: []string{"a@example.com"}},
	}}), "one real rule is enough, even after a selector-less one")
}

// A rule that names someone only to deny them admits nobody, so a deny-only spec
// would provision an application nobody can pass while both conditions read
// Programmed. It is a lockout, not a policy, and HasRule rejects it.
func TestHasRuleRejectsDenyOnlySpecs(t *testing.T) {
	for name, rule := range map[string]AccessRule{
		"everyone":       {Decision: AccessDecisionDeny, Everyone: ptr.To(true)},
		"emails":         {Decision: AccessDecisionDeny, Emails: []string{"a@example.com"}},
		"email-domains":  {Decision: AccessDecisionDeny, EmailDomains: []string{"example.com"}},
		"service-tokens": {Decision: AccessDecisionDeny, ServiceTokens: []string{"token-id"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}))
		})
	}
}

// One admitting rule is enough however many denying rules sit beside it.
func TestHasRuleAcceptsADenyRuleAlongsideAnAdmittingOne(t *testing.T) {
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionDeny, Everyone: ptr.To(true)},
		{Decision: AccessDecisionAllow, Emails: []string{"a@example.com"}},
	}}))
}

// Every selector shape against every decision, so a future decision added to the
// enum cannot silently start counting as an admission.
func TestHasRuleSelectsOnlyOnAdmittingDecisions(t *testing.T) {
	tokens := []string{"token-id"}
	everyone := true
	shapes := map[string]AccessRule{
		"emails":         {Emails: []string{"a@example.com"}},
		"email-domains":  {EmailDomains: []string{"example.com"}},
		"everyone":       {Everyone: &everyone},
		"service-tokens": {ServiceTokens: tokens},
	}
	// An unset decision is the CRD default of Allow, so it admits.
	admitting := map[AccessRuleDecision]bool{
		AccessDecisionAllow:  true,
		AccessDecisionBypass: true,
		"":                   true,
		AccessDecisionDeny:   false,
	}

	for shapeName, shape := range shapes {
		for decision, want := range admitting {
			rule := shape
			rule.Decision = decision
			require.Equal(t, want, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}),
				"shape %q with decision %q", shapeName, decision)
		}
	}
}

// An empty selector value selects nobody. The CRD forbids one with MinLength, and
// a spec that reached the controller without admission must not be accepted: the
// include term it would produce is one Cloudflare rejects, after the previous
// policies were already deleted.
func TestHasRuleIgnoresEmptySelectorValues(t *testing.T) {
	for name, rule := range map[string]AccessRule{
		"email":           {Decision: AccessDecisionAllow, Emails: []string{""}},
		"email-domain":    {Decision: AccessDecisionAllow, EmailDomains: []string{""}},
		"service-token":   {Decision: AccessDecisionAllow, ServiceTokens: []string{""}},
		"blank email":     {Decision: AccessDecisionAllow, Emails: []string{" "}},
		"blank domain":    {Decision: AccessDecisionAllow, EmailDomains: []string{"\t"}},
		"blank svc token": {Decision: AccessDecisionAllow, ServiceTokens: []string{"  "}},
	} {
		t.Run(name, func(t *testing.T) {
			require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}))
		})
	}

	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionAllow, Emails: []string{"", "a@example.com"}},
	}}), "one real value among empty ones still admits")
}
