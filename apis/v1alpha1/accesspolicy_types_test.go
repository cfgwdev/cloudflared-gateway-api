package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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
	require.Equal(t, AccessRuleDecision("ServiceAuth"), AccessDecisionServiceAuth)
}

// Every selector kind must count on its own: one admitted rule is enough to
// provision an Access application, while a policy whose rules carry no selector
// at all admits no one, which is the silent deny-all case HasRule exists to catch.
func TestHasRuleAcceptsEverySelector(t *testing.T) {
	yes, no := true, false

	require.False(t, HasRule(AccessPolicySpec{}), "a policy with no rules has no rule")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Everyone: &no}}}), "everyone=false selects no one")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Emails: []string{}, EmailDomains: []string{}, ServiceTokens: []string{}}}}), "empty selector lists select no one")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Include: &AccessSelectors{AnyValidServiceToken: &no, ValidCertificate: &no},
	}}}), "anyValidServiceToken=false and validCertificate=false select no one")
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Include: &AccessSelectors{Raw: []apiextensionsv1.JSON{{}}},
	}}}), "an empty raw entry selects no one")

	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Emails: []string{"a@example.com"}}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{EmailDomains: []string{"example.com"}}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Everyone: &yes}}}))
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{ServiceTokens: []string{"token-id"}}}}))

	selectors := map[string]AccessSelectors{
		"include-emails":                  {Emails: []string{"a@example.com"}},
		"include-email-domains":           {EmailDomains: []string{"example.com"}},
		"include-everyone":                {Everyone: &yes},
		"include-service-tokens":          {ServiceTokens: []string{"token-id"}},
		"include-any-valid-service-token": {AnyValidServiceToken: &yes},
		"include-ip-ranges":               {IPRanges: []string{"10.0.0.0/8"}},
		"include-countries":               {Countries: []string{"VN"}},
		"include-login-methods":           {LoginMethods: []string{"idp-id"}},
		"include-auth-method":             {AuthMethod: ptr.To("mfa")},
		"include-device-postures":         {DevicePostures: []string{"integration-uid"}},
		"include-valid-certificate":       {ValidCertificate: &yes},
		"include-certificate-common-name": {CertificateCommonNames: []string{"client.example.com"}},
		"include-github-orgs":             {GitHubOrgs: []GitHubOrgRef{{Org: "acme", Team: "platform", IdentityProviderID: "idp-id"}}},
		"include-access-groups":           {AccessGroups: []string{"group-id"}},
		"include-raw":                     {Raw: []apiextensionsv1.JSON{{Raw: []byte(`{"gateway":{"id":"g1"}}`)}}},
	}
	for name, selector := range selectors {
		t.Run(name, func(t *testing.T) {
			require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
				Decision: AccessDecisionAllow,
				Include:  &selector,
			}}}))
		})
	}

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
		"emails":            {Emails: []string{"a@example.com"}},
		"email-domains":     {EmailDomains: []string{"example.com"}},
		"everyone":          {Everyone: &everyone},
		"service-tokens":    {ServiceTokens: tokens},
		"include-countries": {Include: &AccessSelectors{Countries: []string{"VN"}}},
	}
	// An unset decision is the CRD default of Allow, so it admits.
	admitting := map[AccessRuleDecision]bool{
		AccessDecisionAllow:       true,
		AccessDecisionBypass:      true,
		AccessDecisionServiceAuth: true,
		"":                        true,
		AccessDecisionDeny:        false,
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
		"blank country": {
			Decision: AccessDecisionAllow,
			Include:  &AccessSelectors{Countries: []string{" "}},
		},
		"blank auth method": {
			Decision: AccessDecisionAllow,
			Include:  &AccessSelectors{AuthMethod: ptr.To("\t")},
		},
		"blank github org": {
			Decision: AccessDecisionAllow,
			Include:  &AccessSelectors{GitHubOrgs: []GitHubOrgRef{{Team: "platform", IdentityProviderID: "idp-id"}}},
		},
		"blank raw term": {
			Decision: AccessDecisionAllow,
			Include:  &AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte("  \n")}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}))
		})
	}

	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionAllow, Emails: []string{"", "a@example.com"}},
	}}), "one real value among empty ones still admits")
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionAllow, Include: &AccessSelectors{IPRanges: nil, Countries: []string{"", "VN"}}},
	}}), "one real include value among empty ones still admits")
}

// A ServiceAuth rule is Cloudflare's non_identity policy: it admits callers
// holding a valid service token, so it has to count toward the lockout invariant
// or a perfectly good token-only policy would be rejected as a lockout.
func TestHasRuleServiceAuthWithSelectorAdmits(t *testing.T) {
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Decision: AccessDecisionServiceAuth,
		Include:  &AccessSelectors{AnyValidServiceToken: ptr.To(true)},
	}}}))
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Decision: AccessDecisionServiceAuth,
	}}}), "ServiceAuth with no selector admits no one")
}

// Require is AND applied to an identity that already got in through the include
// list. A rule that only requires conditions therefore admits no one, and
// provisioning it would produce an Access policy nobody can satisfy.
func TestHasRuleRequireOnlyRuleAdmitsNoOne(t *testing.T) {
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Decision: AccessDecisionAllow,
		Require: &AccessSelectors{
			Emails:    []string{"a@example.com"},
			Countries: []string{"VN"},
		},
	}}}))
}

// Exclude is NOT: it can only remove identities that some include term admitted.
// A rule carrying nothing but excludes admits no one, so it is a lockout too.
func TestHasRuleExcludeOnlyRuleAdmitsNoOne(t *testing.T) {
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Decision: AccessDecisionAllow,
		Exclude: &AccessSelectors{
			EmailDomains: []string{"contractor.example.com"},
			IPRanges:     []string{"10.0.0.0/8"},
		},
	}}}))
}

// v1 specs are the compatibility contract: a rule that names people through the
// flat include fields keeps admitting them after the merge was introduced.
func TestHasRuleFlatIncludeStillAdmits(t *testing.T) {
	everyone := true
	for name, rule := range map[string]AccessRule{
		"emails":         {Decision: AccessDecisionAllow, Emails: []string{"a@example.com"}},
		"email-domains":  {Decision: AccessDecisionAllow, EmailDomains: []string{"example.com"}},
		"everyone":       {Decision: AccessDecisionAllow, Everyone: &everyone},
		"service-tokens": {Decision: AccessDecisionAllow, ServiceTokens: []string{"token-id"}},
		"unset decision": {Emails: []string{"a@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}))
		})
	}
}

// The v2 include is the same admission path as the flat fields, so a selector a
// v1 spec could not express admits someone exactly like the legacy ones do.
func TestHasRuleV2IncludeSelectorAdmits(t *testing.T) {
	require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{
		Decision: AccessDecisionAllow,
		Include:  &AccessSelectors{Countries: []string{"VN"}},
	}}}))
	require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{
		{Decision: AccessDecisionAllow, Include: &AccessSelectors{}},
		{Decision: AccessDecisionAllow, Include: nil, Emails: []string{" "}},
	}}), "an include that names nobody, and a blank flat email, admit nobody")
}

// A deny-only spec is still a lockout after the rule model grew: the new
// selectors do not make a Deny rule admit anyone.
func TestHasRuleDenyOnlyStillRejected(t *testing.T) {
	yes := true
	for name, rule := range map[string]AccessRule{
		"flat-emails":     {Decision: AccessDecisionDeny, Emails: []string{"a@example.com"}},
		"include-country": {Decision: AccessDecisionDeny, Include: &AccessSelectors{Countries: []string{"VN"}}},
		"include-ip":      {Decision: AccessDecisionDeny, Include: &AccessSelectors{IPRanges: []string{"10.0.0.0/8"}}},
		"include-group":   {Decision: AccessDecisionDeny, Include: &AccessSelectors{AccessGroups: []string{"group-id"}}},
		"include-any-token": {
			Decision: AccessDecisionDeny,
			Include:  &AccessSelectors{AnyValidServiceToken: &yes},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{rule}}))
		})
	}
}

// EffectiveInclude is the single merge that admission and the Access builder
// share, so a rule can never pass admission and then emit no include term. The
// flat v1 fields come first so the merged order is deterministic, and neither
// Require nor Exclude leaks into the merged set.
func TestEffectiveIncludeMergesFlatFieldsBeforeInclude(t *testing.T) {
	everyone := true
	got := EffectiveInclude(AccessRule{
		Emails:        []string{"flat@example.com"},
		EmailDomains:  []string{"example.com"},
		Everyone:      &everyone,
		ServiceTokens: []string{"token-id"},
		Include: &AccessSelectors{
			Emails:        []string{"include@example.com"},
			EmailDomains:  []string{"include.example.com"},
			ServiceTokens: []string{"include-token-id"},
			Countries:     []string{"VN"},
		},
		Require: &AccessSelectors{Countries: []string{"JP"}},
		Exclude: &AccessSelectors{Emails: []string{"banned@example.com"}},
	})

	require.Equal(t, []string{"flat@example.com", "include@example.com"}, got.Emails)
	require.Equal(t, []string{"example.com", "include.example.com"}, got.EmailDomains)
	require.Equal(t, []string{"token-id", "include-token-id"}, got.ServiceTokens)
	require.True(t, got.Everyone != nil && *got.Everyone)
	require.Equal(t, []string{"VN"}, got.Countries, "Require is not part of the effective include")
	require.NotContains(t, got.Emails, "banned@example.com", "Exclude is not part of the effective include")
}

func TestEffectiveIncludeOfASelectorlessRuleIsEmpty(t *testing.T) {
	require.Equal(t, AccessSelectors{}, EffectiveInclude(AccessRule{
		Require: &AccessSelectors{Emails: []string{"a@example.com"}},
		Exclude: &AccessSelectors{Emails: []string{"a@example.com"}},
	}))
}

// Merge must not alias the rule's own slices: the caller keeps its spec intact
// and an append into the merged slice cannot overwrite a value the rule still
// points at.
func TestEffectiveIncludeDoesNotAliasTheRule(t *testing.T) {
	include := &AccessSelectors{Emails: []string{"include@example.com"}}
	rule := AccessRule{Emails: []string{"flat@example.com"}, Include: include}

	merged := EffectiveInclude(rule)
	merged.Emails[0] = "mutated@example.com"

	require.Equal(t, []string{"flat@example.com"}, rule.Emails)
	require.Equal(t, []string{"include@example.com"}, include.Emails)
}

// Everyone and the boolean selectors are unioned, not appended: true wins over
// unset, and an explicit false stays false when nothing else selects it.
func TestEffectiveIncludeUnionsBooleanSelectors(t *testing.T) {
	yes, no := true, false

	require.True(t, ptr.Deref(EffectiveInclude(AccessRule{
		Everyone: &no,
		Include:  &AccessSelectors{Everyone: &yes},
	}).Everyone, false), "a true include still selects everyone")

	require.False(t, ptr.Deref(EffectiveInclude(AccessRule{Everyone: &no}).Everyone, true),
		"everyone=false with no include stays false")

	require.True(t, ptr.Deref(EffectiveInclude(AccessRule{
		Include: &AccessSelectors{AnyValidServiceToken: &yes, ValidCertificate: &no},
	}).AnyValidServiceToken, false))
	require.False(t, ptr.Deref(EffectiveInclude(AccessRule{
		Include: &AccessSelectors{ValidCertificate: &no},
	}).ValidCertificate, true))
}
