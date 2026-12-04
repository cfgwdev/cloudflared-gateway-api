package gateway

import (
	"context"
	"encoding/json"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cloudflare/cloudflare-go"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/utils/ptr"
)

// jsonOf marshals what a builder produced, so a test can assert the exact wire
// shape Cloudflare will see.
func jsonOf(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

func buildPolicies(t *testing.T, spec cfgwv1.AccessPolicySpec) []cloudflare.CreateAccessPolicyParams {
	t.Helper()
	policies, err := buildAccessPolicies(spec)
	require.NoError(t, err)
	return policies
}

func TestBuildAccessAppSelfHostedTaggedWildcardOK(t *testing.T) {
	SetClusterIdentity("cluster-x")
	app := buildAccessApp("*.team.example.com", cfgwv1.AccessPolicySpec{})
	require.Equal(t, "*.team.example.com", app.Domain)
	require.Equal(t, "24h", app.SessionDuration)
	require.Contains(t, app.Tags, "cfgw-managed")
	require.True(t, ownedByThisInstall(app.Tags))
}

func TestBuildAccessAppIsSelfHostedAndNamedForTheHostname(t *testing.T) {
	SetClusterIdentity("cluster-x")
	app := buildAccessApp("app.example.com", cfgwv1.AccessPolicySpec{SessionDuration: ptr.To("1h")})

	require.Equal(t, cloudflare.SelfHosted, app.Type)
	require.Equal(t, "cfgw: app.example.com", app.Name)
	require.Equal(t, "1h", app.SessionDuration)
	require.Equal(t, AccessOwnershipTags(), app.Tags)
	// The application ID does not exist until after creation, so the app is
	// shaped without policies and the wiring attaches them.
	require.Empty(t, app.Policies)
}

func TestBuildAccessAppFallsBackForEmptySessionDuration(t *testing.T) {
	SetClusterIdentity("cluster-x")
	app := buildAccessApp("app.example.com", cfgwv1.AccessPolicySpec{SessionDuration: ptr.To("")})

	require.Equal(t, "24h", app.SessionDuration)
}

// Every application-level knob the CRD exposes must reach the create params,
// including the ones whose false value is meaningful: a *bool passed through as
// nil would tell Cloudflare "unset", which is not what the operator wrote.
func TestBuildAccessAppSetsApplicationKnobs(t *testing.T) {
	SetClusterIdentity("cluster-x")
	app := buildAccessApp("app.example.com", cfgwv1.AccessPolicySpec{
		AllowedIDPs:             []string{"idp-1", "idp-2"},
		AutoRedirectToIdentity:  ptr.To(true),
		EnableBindingCookie:     ptr.To(true),
		HTTPOnlyCookieAttribute: ptr.To(false),
		SameSiteCookieAttribute: ptr.To("strict"),
		SkipInterstitial:        ptr.To(true),
		AppLauncherVisible:      ptr.To(false),
		CustomDenyMessage:       ptr.To("no access here"),
		CustomDenyURL:           ptr.To("https://deny.example.com"),
		CORS: &cfgwv1.AccessCORS{
			AllowedMethods:   []string{"GET", "POST"},
			AllowedOrigins:   []string{"https://x.example.com"},
			AllowedHeaders:   []string{"X-Token"},
			AllowCredentials: true,
			MaxAge:           600,
		},
	})

	require.Equal(t, []string{"idp-1", "idp-2"}, app.AllowedIdps)
	require.Equal(t, ptr.To(true), app.AutoRedirectToIdentity)
	require.Equal(t, ptr.To(true), app.EnableBindingCookie)
	require.Equal(t, ptr.To(false), app.HttpOnlyCookieAttribute)
	require.Equal(t, "strict", app.SameSiteCookieAttribute)
	require.Equal(t, ptr.To(true), app.SkipInterstitial)
	require.Equal(t, ptr.To(false), app.AppLauncherVisible)
	require.Equal(t, "no access here", app.CustomDenyMessage)
	require.Equal(t, "https://deny.example.com", app.CustomDenyURL)
	require.Equal(t, &cloudflare.AccessApplicationCorsHeaders{
		AllowedMethods:   []string{"GET", "POST"},
		AllowedOrigins:   []string{"https://x.example.com"},
		AllowedHeaders:   []string{"X-Token"},
		AllowCredentials: true,
		MaxAge:           600,
	}, app.CorsHeaders)

	// The v1 shape is untouched by the knobs.
	require.Equal(t, cloudflare.SelfHosted, app.Type)
	require.Equal(t, "24h", app.SessionDuration)
}

// An absent knob sends nothing, so Cloudflare keeps its own default rather than
// receiving a zero value the controller made up.
func TestBuildAccessAppLeavesUnsetKnobsUnset(t *testing.T) {
	SetClusterIdentity("cluster-x")
	app := buildAccessApp("app.example.com", cfgwv1.AccessPolicySpec{})

	require.Nil(t, app.AllowedIdps)
	require.Nil(t, app.AppLauncherVisible)
	require.Nil(t, app.AutoRedirectToIdentity)
	require.Nil(t, app.CorsHeaders)
	require.Nil(t, app.EnableBindingCookie)
	require.Nil(t, app.HttpOnlyCookieAttribute)
	require.Nil(t, app.SkipInterstitial)
	require.Empty(t, app.SameSiteCookieAttribute)
	require.Empty(t, app.CustomDenyMessage)
	require.Empty(t, app.CustomDenyURL)
}

// The emission order inside one term list is load-bearing twice: Cloudflare
// evaluates the terms as given, and a v1 spec must keep producing the four legacy
// terms first. Every dimension maps to exactly one typed selector, and the only
// legal JSON shape of each selector is asserted here.
func TestAccessSelectorsMapEveryTypedDimension(t *testing.T) {
	terms, err := accessSelectors(&cfgwv1.AccessSelectors{
		Emails:                 []string{"a@x.io"},
		EmailDomains:           []string{"example.com"},
		Everyone:               ptr.To(true),
		ServiceTokens:          []string{"token-id"},
		AnyValidServiceToken:   ptr.To(true),
		IPRanges:               []string{"10.0.0.0/8"},
		Countries:              []string{"VN"},
		LoginMethods:           []string{"idp-1"},
		AuthMethod:             ptr.To("mfa"),
		DevicePostures:         []string{"posture-1"},
		ValidCertificate:       ptr.To(true),
		CertificateCommonNames: []string{"client.example.com"},
		GitHubOrgs:             []cfgwv1.GitHubOrgRef{{Org: "acme", Team: "platform", IdentityProviderID: "idp-gh"}},
		AccessGroups:           []string{"group-1"},
		Raw:                    []apiextensionsv1.JSON{{Raw: []byte(`{"gateway":{"id":"g1"}}`)}},
	})
	require.NoError(t, err)

	require.JSONEq(t, `[
		{"email":{"email":"a@x.io"}},
		{"email_domain":{"domain":"example.com"}},
		{"everyone":{}},
		{"service_token":{"token_id":"token-id"}},
		{"any_valid_service_token":{}},
		{"ip":{"ip":"10.0.0.0/8"}},
		{"geo":{"country_code":"VN"}},
		{"login_method":{"id":"idp-1"}},
		{"auth_method":{"auth_method":"mfa"}},
		{"device_posture":{"integration_uid":"posture-1"}},
		{"certificate":{}},
		{"common_name":{"common_name":"client.example.com"}},
		{"github-organization":{"name":"acme","team":"platform","identity_provider_id":"idp-gh"}},
		{"group":{"id":"group-1"}},
		{"gateway":{"id":"g1"}}
	]`, jsonOf(t, terms))
}

// A GitHub org selector without a team leaves the team off the wire entirely,
// rather than sending an empty team Cloudflare would read as a team named "".
func TestAccessSelectorsOmitEmptyGitHubTeam(t *testing.T) {
	terms, err := accessSelectors(&cfgwv1.AccessSelectors{
		GitHubOrgs: []cfgwv1.GitHubOrgRef{{Org: "acme", IdentityProviderID: "idp-gh"}},
	})
	require.NoError(t, err)

	require.JSONEq(t, `[{"github-organization":{"name":"acme","identity_provider_id":"idp-gh"}}]`, jsonOf(t, terms))
}

// A nil selector set, and every selector whose flag is false or unset, select
// nobody: they must yield no terms at all, not a term Cloudflare would reject.
func TestAccessSelectorsSelectNothingWithoutPositiveSelectors(t *testing.T) {
	for name, selectors := range map[string]*cfgwv1.AccessSelectors{
		"nil":                 nil,
		"empty":               {},
		"false flags":         {Everyone: ptr.To(false), AnyValidServiceToken: ptr.To(false), ValidCertificate: ptr.To(false)},
		"blank auth method":   {AuthMethod: ptr.To("   ")},
		"blank github org":    {GitHubOrgs: []cfgwv1.GitHubOrgRef{{Org: "  ", IdentityProviderID: "idp"}}},
		"blank string values": {Emails: []string{""}, EmailDomains: []string{" "}, ServiceTokens: []string{"\t"}, IPRanges: []string{""}, Countries: []string{" "}, LoginMethods: []string{""}, DevicePostures: []string{" "}, CertificateCommonNames: []string{""}, AccessGroups: []string{" "}},
	} {
		t.Run(name, func(t *testing.T) {
			terms, err := accessSelectors(selectors)
			require.NoError(t, err)
			require.Empty(t, terms)
		})
	}
}

// Values are trimmed and blanks dropped exactly as v1 did: MinLength refuses an
// empty value at admission, and sending one Cloudflare rejects would fail the
// create after the previous policies had already been deleted.
func TestAccessSelectorsTrimValuesAndDropBlanks(t *testing.T) {
	terms, err := accessSelectors(&cfgwv1.AccessSelectors{
		Emails:        []string{" ", " a@x.io "},
		EmailDomains:  []string{""},
		ServiceTokens: []string{"\t"},
		Countries:     []string{" VN "},
		GitHubOrgs:    []cfgwv1.GitHubOrgRef{{Org: " acme ", IdentityProviderID: " idp-gh "}},
	})
	require.NoError(t, err)

	require.JSONEq(t, `[
		{"email":{"email":"a@x.io"}},
		{"geo":{"country_code":"VN"}},
		{"github-organization":{"name":"acme","identity_provider_id":"idp-gh"}}
	]`, jsonOf(t, terms))
}

// Require is AND: every term must hold on top of the include, so it is a separate
// list and the include stays intact.
func TestBuildAccessPoliciesSetsRequireAsAnd(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include:  &cfgwv1.AccessSelectors{EmailDomains: []string{"example.com"}},
		Require: &cfgwv1.AccessSelectors{
			Countries:      []string{"VN"},
			DevicePostures: []string{"posture-1"},
		},
	}}})

	require.Len(t, policies, 1)
	require.JSONEq(t, `[{"email_domain":{"domain":"example.com"}}]`, jsonOf(t, policies[0].Include))
	require.JSONEq(t, `[
		{"geo":{"country_code":"VN"}},
		{"device_posture":{"integration_uid":"posture-1"}}
	]`, jsonOf(t, policies[0].Require))
	require.Empty(t, policies[0].Exclude)
}

// Exclude is NOT: a match here is refused even when the include selected it, so it
// is a separate list too.
func TestBuildAccessPoliciesSetsExcludeAsNot(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include:  &cfgwv1.AccessSelectors{EmailDomains: []string{"example.com"}},
		Exclude:  &cfgwv1.AccessSelectors{Emails: []string{"contractor@example.com"}},
	}}})

	require.Len(t, policies, 1)
	require.JSONEq(t, `[{"email_domain":{"domain":"example.com"}}]`, jsonOf(t, policies[0].Include))
	require.JSONEq(t, `[{"email":{"email":"contractor@example.com"}}]`, jsonOf(t, policies[0].Exclude))
	require.Empty(t, policies[0].Require)
}

// Require and Exclude narrow an identity the include already admitted. A rule
// with neither an include nor a flat selector admits nobody, and turning it into a
// policy with an empty include would be the opposite: an empty include does not
// mean "no one", it means the builder failed to fill it.
func TestBuildAccessPoliciesNeverEmitsAPolicyWithoutInclude(t *testing.T) {
	for name, rule := range map[string]cfgwv1.AccessRule{
		"require only": {Decision: cfgwv1.AccessDecisionAllow, Require: &cfgwv1.AccessSelectors{Countries: []string{"VN"}}},
		"exclude only": {Decision: cfgwv1.AccessDecisionAllow, Exclude: &cfgwv1.AccessSelectors{Emails: []string{"a@x.io"}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}}))
		})
	}
}

// The ServiceAuth decision is Cloudflare's non_identity policy: it admits a
// service token without an end-user identity.
func TestAccessDecisionServiceAuthMapsToNonIdentity(t *testing.T) {
	require.Equal(t, "non_identity", accessDecision(cfgwv1.AccessDecisionServiceAuth))
	require.Equal(t, "allow", accessDecision(cfgwv1.AccessDecisionAllow))
	require.Equal(t, "deny", accessDecision(cfgwv1.AccessDecisionDeny))
	require.Equal(t, "bypass", accessDecision(cfgwv1.AccessDecisionBypass))
	require.Equal(t, "allow", accessDecision(""))

	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionServiceAuth,
		Include:  &cfgwv1.AccessSelectors{AnyValidServiceToken: ptr.To(true)},
	}}})

	require.Len(t, policies, 1)
	require.Equal(t, "non_identity", policies[0].Decision)
	require.Equal(t, "cfgw: non_identity 0", policies[0].Name)
}

// The same identity can reach a rule twice — through a deprecated flat field and
// through include.* — and must emit one term. Two terms would ask Cloudflare the
// same question twice while the dashboard shows a rule nobody wrote.
func TestFlatIncludeUnionedWithV2IncludeDedups(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Emails:   []string{"a@x.io", "b@x.io"},
		Include: &cfgwv1.AccessSelectors{
			Emails:       []string{"a@x.io"},
			EmailDomains: []string{"example.com"},
		},
	}}})

	require.Len(t, policies, 1)
	require.JSONEq(t, `[
		{"email":{"email":"a@x.io"}},
		{"email":{"email":"b@x.io"}},
		{"email_domain":{"domain":"example.com"}}
	]`, jsonOf(t, policies[0].Include))

	// A padded duplicate is the same value: dedup runs on the trimmed term.
	padded := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Emails:   []string{"a@x.io"},
		Include:  &cfgwv1.AccessSelectors{Emails: []string{" a@x.io "}},
	}}})
	require.Len(t, padded, 1)
	require.JSONEq(t, `[{"email":{"email":"a@x.io"}}]`, jsonOf(t, padded[0].Include))

	// A flag set both ways is one term too.
	flag := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Everyone: ptr.To(true),
		Include:  &cfgwv1.AccessSelectors{Everyone: ptr.To(true)},
	}}})
	require.Len(t, flag, 1)
	require.JSONEq(t, `[{"everyone":{}}]`, jsonOf(t, flag[0].Include))

	// The seam is per dimension, not a property of the four v1 lists in general:
	// domains and service tokens collapse across it exactly as addresses do.
	domains := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		EmailDomains: []string{"example.com"},
		Include:      &cfgwv1.AccessSelectors{EmailDomains: []string{"example.com"}},
	}}})
	require.Len(t, domains, 1)
	require.JSONEq(t, `[{"email_domain":{"domain":"example.com"}}]`, jsonOf(t, domains[0].Include))

	tokens := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:      cfgwv1.AccessDecisionAllow,
		ServiceTokens: []string{"token-id"},
		Include:       &cfgwv1.AccessSelectors{ServiceTokens: []string{"token-id"}},
	}}})
	require.Len(t, tokens, 1)
	require.JSONEq(t, `[{"service_token":{"token_id":"token-id"}}]`, jsonOf(t, tokens[0].Include))
}

// Dedup is scoped to the seam between the deprecated flat fields and include.*: a
// value written twice in one flat field is the bytes a v1 spec has always sent and
// must keep sending, so collapsing it would change a v1 request.
func TestDuplicateInsideOneFlatFieldStaysTwoTerms(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		Emails:       []string{"dup@x.io", "dup@x.io"},
		EmailDomains: []string{"example.com", "example.com"},
		ServiceTokens: []string{
			"token-id",
			"token-id",
		},
	}}})

	require.Len(t, policies, 1)
	require.JSONEq(t, `[
		{"email":{"email":"dup@x.io"}},
		{"email":{"email":"dup@x.io"}},
		{"email_domain":{"domain":"example.com"}},
		{"email_domain":{"domain":"example.com"}},
		{"service_token":{"token_id":"token-id"}},
		{"service_token":{"token_id":"token-id"}}
	]`, jsonOf(t, policies[0].Include))

	// The rule is "a repeat inside one source survives", not "a flat field is
	// special": a v2-only spec that names one address twice in include.emails
	// keeps both terms, so a future same-source shortcut keyed on the flat
	// prefix would be caught here.
	v2Only := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include:  &cfgwv1.AccessSelectors{Emails: []string{"dup@x.io", "dup@x.io"}},
	}}})

	require.Len(t, v2Only, 1)
	require.JSONEq(t, `[
		{"email":{"email":"dup@x.io"}},
		{"email":{"email":"dup@x.io"}}
	]`, jsonOf(t, v2Only[0].Include))
}

// A raw term is the escape hatch for a dimension this API does not model. It
// reaches Cloudflare verbatim, and it alone is enough to select someone.
func TestAccessRawTermIsPassedThrough(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include: &cfgwv1.AccessSelectors{
			Everyone: ptr.To(true),
			Raw:      []apiextensionsv1.JSON{{Raw: []byte(`{"gateway":{"id":"g1"}}`)}},
		},
	}}})

	require.Len(t, policies, 1)
	require.JSONEq(t, `[{"everyone":{}},{"gateway":{"id":"g1"}}]`, jsonOf(t, policies[0].Include))

	rawOnly := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include:  &cfgwv1.AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte(`{"gateway":{"id":"g1"}}`)}}},
	}}})
	require.Len(t, rawOnly, 1)
	require.JSONEq(t, `[{"gateway":{"id":"g1"}}]`, jsonOf(t, rawOnly[0].Include))
}

// A raw entry that does not parse fails the reconcile instead of being dropped: a
// dropped term narrows access, and the operator never learns their rule changed,
// while a silent widening is the failure this test exists to prevent in the other
// direction — the controller must never guess what the operator meant.
func TestAccessRawMalformedTermErrors(t *testing.T) {
	malformed := []apiextensionsv1.JSON{{Raw: []byte(`{`)}}
	for name, rule := range map[string]cfgwv1.AccessRule{
		"include": {
			Decision: cfgwv1.AccessDecisionAllow,
			Include:  &cfgwv1.AccessSelectors{Raw: malformed},
		},
		"require": {
			Decision: cfgwv1.AccessDecisionAllow,
			Emails:   []string{"a@x.io"},
			Require:  &cfgwv1.AccessSelectors{Raw: malformed},
		},
		"exclude": {
			Decision: cfgwv1.AccessDecisionAllow,
			Emails:   []string{"a@x.io"},
			Exclude:  &cfgwv1.AccessSelectors{Raw: malformed},
		},
	} {
		t.Run(name, func(t *testing.T) {
			policies, err := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}})

			require.Error(t, err)
			require.Contains(t, err.Error(), "raw term")
			require.Nil(t, policies, "a failed build must not hand back a partial policy list")
		})
	}
}

// A raw entry that parses but names no selector is not a term. null, "", 123, []
// and {} all decode, and every one of them is rejected by Cloudflare — after
// replaceAccessPolicies has already deleted the previous policies, which would
// leave the hostname with none. Failing here keeps the old policies in place.
func TestAccessRawTermMustNameACondition(t *testing.T) {
	termNamingNothing := map[string]string{
		"null":         `null`,
		"empty object": `{}`,
		"string":       `"x"`,
		"number":       `123`,
		"array":        `[]`,
		"empty":        ``,
		"blank":        `  `,
	}

	for name, raw := range termNamingNothing {
		t.Run("converter/"+name, func(t *testing.T) {
			terms, err := accessSelectors(&cfgwv1.AccessSelectors{
				Raw: []apiextensionsv1.JSON{{Raw: []byte(raw)}},
			})

			require.Error(t, err)
			require.Contains(t, err.Error(), "raw term 0")
			require.Nil(t, terms)
		})
	}

	// The shapes that parse reach the converter through the selector gate, so a
	// reconcile fails instead of creating a policy Cloudflare rejects.
	for name, raw := range termNamingNothing {
		t.Run("reconcile/"+name, func(t *testing.T) {
			policies, err := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
				Decision: cfgwv1.AccessDecisionAllow,
				Include:  &cfgwv1.AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte(raw)}}},
			}}})

			if raw == `` || raw == `  ` {
				// A blank entry names no selector at all, so the rule selects
				// nobody and is dropped before it reaches the converter. The
				// converter still refuses the bytes, as asserted above.
				require.NoError(t, err)
				require.Empty(t, policies)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), "must be a non-empty JSON object")
			require.Nil(t, policies, "a failed build must not hand back a partial policy list")
		})
	}

	// One term is exactly one JSON value. Decode stops after the first, so
	// without the trailing-data check {"a":1}{"b":2} would send one term and drop
	// the second — the only way a term could still vanish silently, and a dropped
	// exclude term widens access.
	for name, raw := range map[string]string{
		"second value":     `{"a":1}{"b":2}`,
		"trailing garbage": `{"a":1} garbage`,
	} {
		t.Run("converter/trailing-"+name, func(t *testing.T) {
			terms, err := accessSelectors(&cfgwv1.AccessSelectors{
				Raw: []apiextensionsv1.JSON{{Raw: []byte(raw)}},
			})

			require.Error(t, err)
			require.Contains(t, err.Error(), "raw term 0: trailing data")
			require.Nil(t, terms)
		})

		t.Run("reconcile/trailing-"+name, func(t *testing.T) {
			policies, err := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
				Decision: cfgwv1.AccessDecisionAllow,
				Include:  &cfgwv1.AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte(raw)}}},
			}}})

			require.Error(t, err)
			require.Contains(t, err.Error(), "trailing data")
			require.Nil(t, policies, "a failed build must not hand back a partial policy list")
		})
	}
}

// raw is the escape hatch for the numeric dimensions this API does not model, such
// as a user risk score. Decoding into float64 would round a large integer, so the
// term must keep its literal digits.
func TestAccessRawTermKeepsNumericPrecision(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Include:  &cfgwv1.AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte(`{"risk":{"score":12345678901234567890}}`)}}},
	}}})

	require.Len(t, policies, 1)
	require.Equal(t, `[{"risk":{"score":12345678901234567890}}]`, jsonOf(t, policies[0].Include))
}

// Building the policies is pure and happens before any write: a spec that cannot
// compile must fail the reconcile without touching Cloudflare, because creating or
// updating the application first would leave it holding its old policies and the
// new spec half applied.
func TestBuildAccessPoliciesMalformedRawNeverReachesCloudflare(t *testing.T) {
	server := &accessAPIServer{tags: AccessOwnershipTags()}
	provisioner := testAccessProvisioner(t, server)

	err := provisioner.EnsureAccessApp(context.Background(), "app.example.com", cfgwv1.AccessPolicySpec{
		Rules: []cfgwv1.AccessRule{{
			Decision: cfgwv1.AccessDecisionAllow,
			Include:  &cfgwv1.AccessSelectors{Raw: []apiextensionsv1.JSON{{Raw: []byte(`{`)}}},
		}},
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "raw term")
	require.Empty(t, server.requests(), "no Cloudflare request may be made for a spec that cannot compile")
}

// The policy-level knobs apply to every policy the spec generates: they are
// properties of the Access policy, not of one rule.
func TestBuildAccessPoliciesSetsPolicyLevelKnobs(t *testing.T) {
	spec := cfgwv1.AccessPolicySpec{
		IsolationRequired:            ptr.To(true),
		PurposeJustificationRequired: ptr.To(true),
		PurposeJustificationPrompt:   ptr.To("Why do you need this?"),
		ApprovalRequired:             ptr.To(true),
		ApprovalGroups: []cfgwv1.ApprovalGroup{{
			EmailListUUID:   "list-1",
			EmailAddresses:  []string{"approver@example.com"},
			ApprovalsNeeded: 2,
		}},
		Rules: []cfgwv1.AccessRule{
			{Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"a@x.io"}},
			{Decision: cfgwv1.AccessDecisionBypass, Everyone: ptr.To(true)},
		},
	}

	policies := buildPolicies(t, spec)
	require.Len(t, policies, 2)

	approvalGroups := []cloudflare.AccessApprovalGroup{{
		EmailListUuid:   "list-1",
		EmailAddresses:  []string{"approver@example.com"},
		ApprovalsNeeded: 2,
	}}
	for index, policy := range policies {
		require.Equal(t, ptr.To(true), policy.IsolationRequired, "policy %d", index)
		require.Equal(t, ptr.To(true), policy.PurposeJustificationRequired, "policy %d", index)
		require.Equal(t, ptr.To("Why do you need this?"), policy.PurposeJustificationPrompt, "policy %d", index)
		require.Equal(t, ptr.To(true), policy.ApprovalRequired, "policy %d", index)
		require.Equal(t, approvalGroups, policy.ApprovalGroups, "policy %d", index)
	}
}

// An approval group reaches Cloudflare exactly as written. An empty group is
// operator error that Cloudflare rejects loudly; dropping it would silently send
// fewer approvers than the operator configured, which looks protected and is not.
func TestBuildAccessPoliciesPassesApprovalGroupsThroughUnchanged(t *testing.T) {
	policies := buildPolicies(t, cfgwv1.AccessPolicySpec{
		ApprovalRequired: ptr.To(true),
		ApprovalGroups:   []cfgwv1.ApprovalGroup{{}},
		Rules:            []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"a@x.io"}}},
	})

	require.Len(t, policies, 1)
	require.Equal(t, []cloudflare.AccessApprovalGroup{{}}, policies[0].ApprovalGroups)
}

// A spec that uses only the four v1 flat include fields must still produce exactly
// the wire shape it produced before the selector model existed: the same include
// terms in the same order, no require, no exclude, no knob, and an application
// carrying none of the new fields. These goldens were captured from the pre-v2
// builder and are asserted as literals — re-running a builder against itself would
// prove nothing. The third rule duplicates a value inside one flat field, which the
// pre-v2 builder emitted twice; cross-source dedup must not reach inside it.
func TestV1FlatSpecProducesIdenticalTerms(t *testing.T) {
	SetClusterIdentity("cluster-x")
	spec := cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"a@x.io"}, EmailDomains: []string{"example.com"}},
		{Decision: cfgwv1.AccessDecisionBypass, Everyone: ptr.To(true), ServiceTokens: []string{"token-id"}},
		{Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"dup@x.io", "dup@x.io"}},
	}}

	require.JSONEq(t, `{
		"domain": "app.example.com",
		"name": "cfgw: app.example.com",
		"private_address": "",
		"destinations": null,
		"session_duration": "24h",
		"type": "self_hosted",
		"tags": ["cfgw-managed", "cfgw-cluster-8e2816"],
		"landing_page_design": {
			"title": "", "message": "", "image_url": "", "button_color": "", "button_text_color": ""
		},
		"app_launcher_logo_url": "",
		"header_bg_color": "",
		"bg_color": "",
		"footer_links": null
	}`, jsonOf(t, buildAccessApp("app.example.com", spec)))

	require.JSONEq(t, `[
		{
			"precedence": 1,
			"decision": "allow",
			"name": "cfgw: allow 0",
			"approval_groups": null,
			"include": [
				{"email": {"email": "a@x.io"}},
				{"email_domain": {"domain": "example.com"}}
			],
			"exclude": null,
			"require": null
		},
		{
			"precedence": 2,
			"decision": "bypass",
			"name": "cfgw: bypass 1",
			"approval_groups": null,
			"include": [
				{"everyone": {}},
				{"service_token": {"token_id": "token-id"}}
			],
			"exclude": null,
			"require": null
		},
		{
			"precedence": 3,
			"decision": "allow",
			"name": "cfgw: allow 2",
			"approval_groups": null,
			"include": [
				{"email": {"email": "dup@x.io"}},
				{"email": {"email": "dup@x.io"}}
			],
			"exclude": null,
			"require": null
		}
	]`, jsonOf(t, buildPolicies(t, spec)))
}

func TestBuildAccessPoliciesMapsSelectorsAndDecision(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}, Emails: []string{"a@x.io"}},
		{Decision: cfgwv1.AccessDecisionBypass, Everyone: ptr.To(true)},
	}})

	require.Len(t, pols, 2)
	require.Equal(t, "allow", pols[0].Decision)
	require.Len(t, pols[0].Include, 2) // email + email-domain
	require.Equal(t, "bypass", pols[1].Decision)
}

func TestAccessSelectorsSerializeAsCloudflareExpects(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:      cfgwv1.AccessDecisionAllow,
		Emails:        []string{"a@x.io"},
		EmailDomains:  []string{"example.com"},
		Everyone:      ptr.To(true),
		ServiceTokens: []string{"token-id"},
	}}})

	require.Len(t, pols, 1)
	require.JSONEq(t,
		`[{"email":{"email":"a@x.io"}},{"email_domain":{"domain":"example.com"}},{"everyone":{}},{"service_token":{"token_id":"token-id"}}]`,
		jsonOf(t, pols[0].Include))
}

// Cloudflare rejects a policy whose include is empty, so a selector-less rule
// must not reach the API: creating it would fail after the previous policies
// were already deleted, leaving the hostname closed until someone edits the spec.
func TestAccessSelectorlessRulesEmitNoPolicy(t *testing.T) {
	for name, rule := range map[string]cfgwv1.AccessRule{
		"everyone-false": {Decision: cfgwv1.AccessDecisionAllow, Everyone: ptr.To(false)},
		"no-selectors":   {Decision: cfgwv1.AccessDecisionAllow},
	} {
		t.Run(name, func(t *testing.T) {
			pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}})

			require.Empty(t, pols)
		})
	}
}

// An empty selector value selects nobody. Admission rejects it with MinLength, but
// a spec that reached the controller without admission must not emit an include
// term Cloudflare rejects — the create would fail after replaceAccessPolicies had
// already deleted the previous ones, leaving the hostname with no policy at all.
func TestAccessEmptySelectorValuesEmitNoPolicy(t *testing.T) {
	for name, rule := range map[string]cfgwv1.AccessRule{
		"email":         {Decision: cfgwv1.AccessDecisionAllow, Emails: []string{""}},
		"email-domain":  {Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{""}},
		"service-token": {Decision: cfgwv1.AccessDecisionAllow, ServiceTokens: []string{""}},
		"blank email":   {Decision: cfgwv1.AccessDecisionAllow, Emails: []string{" "}},
		"blank domain":  {Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"  "}},
	} {
		t.Run(name, func(t *testing.T) {
			pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}})

			require.Empty(t, pols)
		})
	}
}

// An empty value among real ones is dropped, not sent: the policy keeps the terms
// that select somebody instead of being rejected wholesale.
func TestAccessEmptySelectorValueIsDroppedAmongValidOnes(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		Emails:       []string{"", "a@x.io"},
		EmailDomains: []string{""},
	}}})

	require.Len(t, pols, 1)
	require.JSONEq(t, `[{"email":{"email":"a@x.io"}}]`, jsonOf(t, pols[0].Include))
}

// Padded values are sent trimmed: MinLength allows a blank string through, and the
// selector it would produce is one Cloudflare rejects.
func TestAccessSelectorValuesAreEmittedTrimmed(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		Emails:       []string{" a@x.io"},
		EmailDomains: []string{"example.com "},
	}}})

	require.Len(t, pols, 1)
	require.JSONEq(t, `[{"email":{"email":"a@x.io"}},{"email_domain":{"domain":"example.com"}}]`, jsonOf(t, pols[0].Include))
}

func TestAccessSelectorlessRuleIsDroppedAmongValidRules(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionAllow, Emails: []string{"a@x.io"}},
		{Decision: cfgwv1.AccessDecisionAllow, Everyone: ptr.To(false)},
	}})

	require.Len(t, pols, 1)
	require.Equal(t, "cfgw: allow 0", pols[0].Name)
	require.Equal(t, 1, pols[0].Precedence)
	require.Len(t, pols[0].Include, 1)
}

// A reconciler replays the same spec on every event, so the names and
// precedences a human sees in the Cloudflare dashboard must not drift.
func TestBuildAccessPoliciesNamesAndPrecedenceAreStable(t *testing.T) {
	spec := cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionDeny, Emails: []string{"bad@x.io"}},
		{Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}},
	}}

	first := buildPolicies(t, spec)
	require.Equal(t, first, buildPolicies(t, spec))

	require.Equal(t, "cfgw: deny 0", first[0].Name)
	require.Equal(t, 1, first[0].Precedence)
	require.Equal(t, "cfgw: allow 1", first[1].Name)
	require.Equal(t, 2, first[1].Precedence)

	// The application does not exist yet when the policy is shaped.
	require.Empty(t, first[0].ApplicationID)
	require.Empty(t, first[1].ApplicationID)
}

// An unset decision is the CRD's default, which admits the matched identities.
func TestBuildAccessPoliciesDefaultsUnsetDecisionToAllow(t *testing.T) {
	pols := buildPolicies(t, cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Emails: []string{"a@x.io"}},
	}})

	require.Len(t, pols, 1)
	require.Equal(t, "allow", pols[0].Decision)
	require.Equal(t, "cfgw: allow 0", pols[0].Name)
}

func TestOwnedByThisInstallRejectsForeignTag(t *testing.T) {
	SetClusterIdentity("cluster-x")
	require.False(t, ownedByThisInstall([]string{"cfgw-managed", "cfgw-cluster-deadbeef"}))
}

func TestAccessOwnershipTagsCarryTheInstallationTag(t *testing.T) {
	SetClusterIdentity("cluster-x")

	require.Equal(t, []string{"cfgw-managed", "cfgw-cluster-" + clusterTag}, AccessOwnershipTags())
	require.True(t, ownedByThisInstall(AccessOwnershipTags()))
}

// The account is shared: an application that carries no ownership tag, or one
// tagged by another installation, belongs to someone else and is never deleted
// even when this cluster no longer serves its hostname.
func TestOrphanAccessAppsNeverReturnsForeignApplications(t *testing.T) {
	SetClusterIdentity("cluster-x")

	apps := []accessAppRef{
		{ID: "ours", Domain: "ours.example.com", Tags: AccessOwnershipTags()},
		{ID: "untagged", Domain: "untagged.example.com"},
		{ID: "nil-tags", Domain: "nil-tags.example.com", Tags: nil},
		{ID: "foreign", Domain: "foreign.example.com", Tags: []string{"cfgw-managed", "cfgw-cluster-deadbeef"}},
	}

	require.Equal(t, []string{"ours"}, orphanAccessApps(apps, nil))
}

func TestOrphanAccessAppsKeepsLiveApplications(t *testing.T) {
	SetClusterIdentity("cluster-x")

	apps := []accessAppRef{
		{ID: "kept", Domain: "kept.example.com", Tags: AccessOwnershipTags()},
		{ID: "stale", Domain: "stale.example.com", Tags: AccessOwnershipTags()},
	}

	require.Equal(t, []string{"stale"}, orphanAccessApps(apps, []string{"kept.example.com"}))
}

// Two sweeps over the same state must delete the same applications in the same
// order, so a partial failure retries predictably.
func TestOrphanAccessAppsIsDeterministic(t *testing.T) {
	SetClusterIdentity("cluster-x")

	apps := []accessAppRef{
		{ID: "b", Domain: "b.example.com", Tags: AccessOwnershipTags()},
		{ID: "a", Domain: "a.example.com", Tags: AccessOwnershipTags()},
	}

	require.Equal(t, []string{"a", "b"}, orphanAccessApps(apps, nil))
	require.Empty(t, orphanAccessApps(nil, []string{"a.example.com"}))
}
