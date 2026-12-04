package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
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
