package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cloudflare/cloudflare-go"
)

const (
	// accessDefaultSessionDuration is how long an Access session lasts when the
	// spec does not override it.
	accessDefaultSessionDuration = "24h"

	// accessManagedTag marks every Access application this controller created.
	accessManagedTag = "cfgw-managed"

	// accessClusterTagPrefix scopes an application to one installation. Two
	// clusters sharing a Cloudflare account must never see each other's
	// applications as orphaned.
	accessClusterTagPrefix = "cfgw-cluster-"
)

// AccessOwnershipTags are the tags stamped on every Access application this
// installation creates, so the sweep can tell its own applications from the ones
// another installation or another tool owns.
func AccessOwnershipTags() []string {
	return []string{accessManagedTag, accessClusterTagPrefix + clusterTag}
}

// buildAccessApp shapes the self-hosted Access application protecting hostname.
// Policies are deliberately left empty: the application ID does not exist until
// after creation, so the wiring attaches them once the API returns it.
//
// Every knob is copied from the spec, pointers included: an explicit false and an
// unset field mean different things to Cloudflare for the cookie and interstitial
// knobs, so a *bool is passed through rather than dereferenced.
func buildAccessApp(hostname string, spec cfgwv1.AccessPolicySpec) cloudflare.CreateAccessApplicationParams {
	sessionDuration := accessDefaultSessionDuration
	if spec.SessionDuration != nil && *spec.SessionDuration != "" {
		sessionDuration = *spec.SessionDuration
	}

	params := cloudflare.CreateAccessApplicationParams{
		// A wildcard is passed through verbatim: Cloudflare self-hosted
		// applications accept one.
		Domain:                  hostname,
		Name:                    "cfgw: " + hostname,
		Type:                    cloudflare.SelfHosted,
		SessionDuration:         sessionDuration,
		Tags:                    AccessOwnershipTags(),
		AllowedIdps:             spec.AllowedIDPs,
		AppLauncherVisible:      spec.AppLauncherVisible,
		AutoRedirectToIdentity:  spec.AutoRedirectToIdentity,
		CorsHeaders:             accessCORSHeaders(spec.CORS),
		EnableBindingCookie:     spec.EnableBindingCookie,
		HttpOnlyCookieAttribute: spec.HTTPOnlyCookieAttribute,
		SkipInterstitial:        spec.SkipInterstitial,
	}
	// The CRD keeps these three optional but the API takes plain values, so an
	// unset field is left empty for Cloudflare's default instead of being sent.
	if spec.SameSiteCookieAttribute != nil {
		params.SameSiteCookieAttribute = *spec.SameSiteCookieAttribute
	}
	if spec.CustomDenyMessage != nil {
		params.CustomDenyMessage = *spec.CustomDenyMessage
	}
	if spec.CustomDenyURL != nil {
		params.CustomDenyURL = *spec.CustomDenyURL
	}
	return params
}

// accessCORSHeaders maps the CRD's camelCase CORS object onto the Cloudflare wire
// shape. A nil CORS sends nothing, which leaves Access's own cross-origin policy
// in place.
func accessCORSHeaders(cors *cfgwv1.AccessCORS) *cloudflare.AccessApplicationCorsHeaders {
	if cors == nil {
		return nil
	}
	return &cloudflare.AccessApplicationCorsHeaders{
		AllowedMethods:   cors.AllowedMethods,
		AllowedOrigins:   cors.AllowedOrigins,
		AllowedHeaders:   cors.AllowedHeaders,
		AllowAllMethods:  cors.AllowAllMethods,
		AllowAllHeaders:  cors.AllowAllHeaders,
		AllowAllOrigins:  cors.AllowAllOrigins,
		AllowCredentials: cors.AllowCredentials,
		MaxAge:           cors.MaxAge,
	}
}

// buildAccessPolicies shapes one Access policy per rule that selects somebody, in
// the order Access evaluates them. A rule selecting nobody emits no policy,
// because Cloudflare rejects an empty include; dropping it cannot leave the
// application unprotected, since HasRule already rejects a spec whose every rule
// is selector-less. Names and precedence derive only from the rule index, so
// replaying the same spec yields the same picture in the Cloudflare dashboard.
// The policy-level knobs are set on every policy: they belong to the Access
// policy, not to one rule.
//
// The error return exists for the raw escape hatch. A term that does not parse is
// a reconcile failure, never a silent drop, because the dropped term could be the
// one that narrowed access. Nothing has been written when it fails: the caller
// builds the policies before it touches Cloudflare.
func buildAccessPolicies(spec cfgwv1.AccessPolicySpec) ([]cloudflare.CreateAccessPolicyParams, error) {
	policies := make([]cloudflare.CreateAccessPolicyParams, 0, len(spec.Rules))
	for index, rule := range spec.Rules {
		effective := cfgwv1.EffectiveInclude(rule)
		if !cfgwv1.SelectsSomeone(effective) {
			continue
		}
		include, err := accessSelectors(&effective)
		if err != nil {
			return nil, fmt.Errorf("access rule %d include: %w", index, err)
		}
		requires, err := accessSelectors(rule.Require)
		if err != nil {
			return nil, fmt.Errorf("access rule %d require: %w", index, err)
		}
		excludes, err := accessSelectors(rule.Exclude)
		if err != nil {
			return nil, fmt.Errorf("access rule %d exclude: %w", index, err)
		}
		decision := accessDecision(rule.Decision)
		policies = append(policies, cloudflare.CreateAccessPolicyParams{
			Decision:                     decision,
			Name:                         "cfgw: " + decision + " " + strconv.Itoa(index),
			Precedence:                   index + 1,
			IsolationRequired:            spec.IsolationRequired,
			PurposeJustificationRequired: spec.PurposeJustificationRequired,
			PurposeJustificationPrompt:   spec.PurposeJustificationPrompt,
			ApprovalRequired:             spec.ApprovalRequired,
			ApprovalGroups:               accessApprovalGroups(spec.ApprovalGroups),
			Include:                      include,
			Require:                      requires,
			Exclude:                      excludes,
		})
	}
	return policies, nil
}

// accessDecision maps a rule decision to the lower-case value the Access API
// expects. An unset decision admits the matched identities, which is the CRD's
// default. ServiceAuth is Cloudflare's non_identity policy: it admits a service
// token without an end-user identity.
func accessDecision(decision cfgwv1.AccessRuleDecision) string {
	switch decision {
	case cfgwv1.AccessDecisionDeny:
		return "deny"
	case cfgwv1.AccessDecisionBypass:
		return "bypass"
	case cfgwv1.AccessDecisionServiceAuth:
		return "non_identity"
	default:
		return "allow"
	}
}

// accessApprovalGroups copies the approver groups onto the policy unchanged. An
// empty group is operator error and Cloudflare rejects it loudly, which is better
// than dropping an approver the operator named: a policy that silently asks fewer
// people looks configured and is not.
func accessApprovalGroups(groups []cfgwv1.ApprovalGroup) []cloudflare.AccessApprovalGroup {
	if len(groups) == 0 {
		return nil
	}
	converted := make([]cloudflare.AccessApprovalGroup, 0, len(groups))
	for _, group := range groups {
		converted = append(converted, cloudflare.AccessApprovalGroup{
			EmailListUuid:   group.EmailListUUID,
			EmailAddresses:  group.EmailAddresses,
			ApprovalsNeeded: group.ApprovalsNeeded,
		})
	}
	return converted
}

// accessTerms accumulates Access terms in emission order, dropping repeats.
// Identity is the term's own JSON, so two terms that mean the same thing collapse
// into one no matter which field they came from, while first-occurrence order —
// the order Access evaluates — survives. The same selector can reach a rule
// through a flat v1 field and through include.*; Cloudflare would otherwise be
// asked the same question twice and the dashboard would show a rule nobody wrote.
type accessTerms struct {
	terms []interface{}
	seen  map[string]bool
}

func newAccessTerms() *accessTerms {
	return &accessTerms{seen: map[string]bool{}}
}

func (t *accessTerms) add(term interface{}) error {
	identity, err := json.Marshal(term)
	if err != nil {
		// Unreachable for the typed selectors, and a raw term was just parsed
		// from JSON. A term that cannot be identified must fail the reconcile
		// rather than be sent blind.
		return err
	}
	if t.seen[string(identity)] {
		return nil
	}
	t.seen[string(identity)] = true
	t.terms = append(t.terms, term)
	return nil
}

// accessSelectors turns one selector set into Access terms. Which of the three
// lists they land in decides their logic: include is OR, require is AND, exclude
// is NOT. A nil set selects nobody and yields no terms.
//
// The dimensions are emitted in a fixed order — the four v1 ones first, because a
// spec that only uses them must keep producing exactly the terms it produced
// before this selector model existed. Values are trimmed and blanks skipped
// exactly as v1 did: MinLength refuses an empty value at admission, and sending
// one Cloudflare rejects would fail the create after the previous policies had
// already been deleted. A padded value is sent trimmed for the same reason.
//
// Raw is the escape hatch for dimensions Cloudflare supports but this API does
// not model. Each entry is parsed and appended verbatim; an entry that does not
// parse is an error, because guessing what it meant could widen access.
func accessSelectors(sel *cfgwv1.AccessSelectors) ([]interface{}, error) {
	if sel == nil {
		return nil, nil
	}

	terms := newAccessTerms()
	for _, email := range sel.Emails {
		if strings.TrimSpace(email) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmail{}
		selector.Email.Email = strings.TrimSpace(email)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, domain := range sel.EmailDomains {
		if strings.TrimSpace(domain) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmailDomain{}
		selector.EmailDomain.Domain = strings.TrimSpace(domain)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	if sel.Everyone != nil && *sel.Everyone {
		if err := terms.add(cloudflare.AccessGroupEveryone{}); err != nil {
			return nil, err
		}
	}
	for _, token := range sel.ServiceTokens {
		if strings.TrimSpace(token) == "" {
			continue
		}
		selector := cloudflare.AccessGroupServiceToken{}
		selector.ServiceToken.ID = strings.TrimSpace(token)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	if sel.AnyValidServiceToken != nil && *sel.AnyValidServiceToken {
		if err := terms.add(cloudflare.AccessGroupAnyValidServiceToken{}); err != nil {
			return nil, err
		}
	}
	for _, ipRange := range sel.IPRanges {
		if strings.TrimSpace(ipRange) == "" {
			continue
		}
		selector := cloudflare.AccessGroupIP{}
		selector.IP.IP = strings.TrimSpace(ipRange)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, country := range sel.Countries {
		if strings.TrimSpace(country) == "" {
			continue
		}
		selector := cloudflare.AccessGroupGeo{}
		selector.Geo.CountryCode = strings.TrimSpace(country)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, loginMethod := range sel.LoginMethods {
		if strings.TrimSpace(loginMethod) == "" {
			continue
		}
		selector := cloudflare.AccessGroupLoginMethod{}
		selector.LoginMethod.ID = strings.TrimSpace(loginMethod)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	if sel.AuthMethod != nil && strings.TrimSpace(*sel.AuthMethod) != "" {
		selector := cloudflare.AccessGroupAuthMethod{}
		selector.AuthMethod.AuthMethod = strings.TrimSpace(*sel.AuthMethod)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, posture := range sel.DevicePostures {
		if strings.TrimSpace(posture) == "" {
			continue
		}
		selector := cloudflare.AccessGroupDevicePosture{}
		selector.DevicePosture.ID = strings.TrimSpace(posture)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	if sel.ValidCertificate != nil && *sel.ValidCertificate {
		if err := terms.add(cloudflare.AccessGroupCertificate{}); err != nil {
			return nil, err
		}
	}
	for _, commonName := range sel.CertificateCommonNames {
		if strings.TrimSpace(commonName) == "" {
			continue
		}
		selector := cloudflare.AccessGroupCertificateCommonName{}
		selector.CommonName.CommonName = strings.TrimSpace(commonName)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, organization := range sel.GitHubOrgs {
		if strings.TrimSpace(organization.Org) == "" {
			continue
		}
		selector := cloudflare.AccessGroupGitHub{}
		selector.GitHubOrganization.Name = strings.TrimSpace(organization.Org)
		selector.GitHubOrganization.Team = strings.TrimSpace(organization.Team)
		selector.GitHubOrganization.IdentityProviderID = strings.TrimSpace(organization.IdentityProviderID)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for _, group := range sel.AccessGroups {
		if strings.TrimSpace(group) == "" {
			continue
		}
		selector := cloudflare.AccessGroupAccessGroup{}
		selector.Group.ID = strings.TrimSpace(group)
		if err := terms.add(selector); err != nil {
			return nil, err
		}
	}
	for index, raw := range sel.Raw {
		// A blank entry names no condition at all, exactly as a blank email
		// names no identity; SelectsSomeone does not count it either.
		if strings.TrimSpace(string(raw.Raw)) == "" {
			continue
		}
		var term interface{}
		if err := json.Unmarshal(raw.Raw, &term); err != nil {
			return nil, fmt.Errorf("raw term %d: %w", index, err)
		}
		if err := terms.add(term); err != nil {
			return nil, err
		}
	}
	return terms.terms, nil
}

// ownedByThisInstall reports whether tags were stamped by this installation.
// The account is shared, so a tag written by another cluster proves the
// application is not ours to change or delete.
func ownedByThisInstall(tags []string) bool {
	own := accessClusterTagPrefix + clusterTag
	for _, tag := range tags {
		if tag == own {
			return true
		}
	}
	return false
}

// accessAppRef is the slice of an Access application the deletion planner needs:
// its identity, the hostname it protects and its ownership tags.
type accessAppRef struct {
	ID     string
	Domain string
	Tags   []string
}

// orphanAccessApps returns the IDs of the Access applications no live hostname
// claims, sorted so the sweep is deterministic. An application is a candidate
// only when this installation tagged it: an untagged application or one carrying
// another installation's tag belongs to someone else and is never returned.
func orphanAccessApps(apps []accessAppRef, live []string) []string {
	liveSet := make(map[string]bool, len(live))
	for _, hostname := range live {
		liveSet[hostname] = true
	}

	var orphans []string
	for _, app := range apps {
		if !ownedByThisInstall(app.Tags) {
			continue
		}
		if !liveSet[app.Domain] {
			orphans = append(orphans, app.ID)
		}
	}
	sort.Strings(orphans)
	return orphans
}
