package gateway

import (
	"encoding/json"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cloudflare/cloudflare-go"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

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

func TestBuildAccessPoliciesMapsSelectorsAndDecision(t *testing.T) {
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
		{Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}, Emails: []string{"a@x.io"}},
		{Decision: cfgwv1.AccessDecisionBypass, Everyone: ptr.To(true)},
	}})
	require.Len(t, pols, 2)
	require.Equal(t, "allow", pols[0].Decision)
	require.Len(t, pols[0].Include, 2) // email-domain + email
	require.Equal(t, "bypass", pols[1].Decision)
}

func TestAccessSelectorsSerializeAsCloudflareExpects(t *testing.T) {
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:      cfgwv1.AccessDecisionAllow,
		Emails:        []string{"a@x.io"},
		EmailDomains:  []string{"example.com"},
		Everyone:      ptr.To(true),
		ServiceTokens: []string{"token-id"},
	}}})

	raw, err := json.Marshal(pols[0].Include)
	require.NoError(t, err)
	require.JSONEq(t,
		`[{"email":{"email":"a@x.io"}},{"email_domain":{"domain":"example.com"}},{"everyone":{}},{"service_token":{"token_id":"token-id"}}]`,
		string(raw))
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
			pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}})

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
			pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{rule}})

			require.Empty(t, pols)
		})
	}
}

// An empty value among real ones is dropped, not sent: the policy keeps the terms
// that select somebody instead of being rejected wholesale.
func TestAccessEmptySelectorValueIsDroppedAmongValidOnes(t *testing.T) {
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		Emails:       []string{"", "a@x.io"},
		EmailDomains: []string{""},
	}}})

	require.Len(t, pols, 1)
	raw, err := json.Marshal(pols[0].Include)
	require.NoError(t, err)
	require.JSONEq(t, `[{"email":{"email":"a@x.io"}}]`, string(raw))
}

// Padded values are sent trimmed: MinLength allows a blank string through, and the
// selector it would produce is one Cloudflare rejects.
func TestAccessSelectorValuesAreEmittedTrimmed(t *testing.T) {
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision:     cfgwv1.AccessDecisionAllow,
		Emails:       []string{" a@x.io"},
		EmailDomains: []string{"example.com "},
	}}})

	require.Len(t, pols, 1)
	raw, err := json.Marshal(pols[0].Include)
	require.NoError(t, err)
	require.JSONEq(t, `[{"email":{"email":"a@x.io"}},{"email_domain":{"domain":"example.com"}}]`, string(raw))
}

func TestAccessSelectorlessRuleIsDroppedAmongValidRules(t *testing.T) {
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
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

	first := buildAccessPolicies(spec)
	require.Equal(t, first, buildAccessPolicies(spec))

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
	pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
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
