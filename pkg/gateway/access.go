package gateway

import (
	"bytes"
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
// shape. A nil CORS sends nothing at all: on create the application gets Access's
// default, and on update it keeps the cross-origin policy it already has.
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
		include, err := accessSelectorsFrom(&effective, accessOrigin{
			emails:        len(rule.Emails),
			emailDomains:  len(rule.EmailDomains),
			serviceTokens: len(rule.ServiceTokens),
		})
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

// accessTerms accumulates Access terms in emission order. A repeat collapses only
// when it crosses sources: one identity named by a deprecated v1 flat field and
// again in include.* is one condition written twice, while a value duplicated
// inside a single field is the bytes a v1-only spec has always sent and must keep
// sending. First-occurrence order — the order Access evaluates — survives either
// way. Identity is the term's own JSON.
type accessTerms struct {
	terms  []interface{}
	owners map[string]string
}

func newAccessTerms() *accessTerms {
	return &accessTerms{owners: map[string]string{}}
}

func (t *accessTerms) add(source string, term interface{}) error {
	identity, err := json.Marshal(term)
	if err != nil {
		// Unreachable for the typed selectors, and a raw term was just parsed
		// from JSON. A term that cannot be identified must fail the reconcile
		// rather than be sent blind.
		return err
	}
	owner, emitted := t.owners[string(identity)]
	if emitted && owner != source {
		return nil
	}
	if !emitted {
		t.owners[string(identity)] = source
	}
	t.terms = append(t.terms, term)
	return nil
}

// accessOrigin counts how many leading values of each merged []string dimension
// came from a v1 flat field. EffectiveInclude joins the flat values ahead of the
// include ones, so these counts locate the seam of that merge without repeating
// it: everything before the prefix was named by a flat field, everything after it
// by include.*, and the two count as different sources for dedup.
type accessOrigin struct {
	emails        int
	emailDomains  int
	serviceTokens int
}

// accessSelectors turns one selector set into Access terms, treating the whole set
// as a single source. Which of the three lists the terms land in decides their
// logic: include is OR, require is AND, exclude is NOT. A nil set selects nobody
// and yields no terms.
//
// The dimensions are emitted in a fixed order — the four v1 ones first, because a
// spec that only uses them must keep producing exactly the terms it produced
// before this selector model existed. Values are trimmed and blanks skipped
// exactly as v1 did: MinLength refuses an empty value at admission, and sending
// one Cloudflare rejects would fail the create after the previous policies had
// already been deleted. A padded value is sent trimmed for the same reason.
func accessSelectors(sel *cfgwv1.AccessSelectors) ([]interface{}, error) {
	return accessSelectorsFrom(sel, accessOrigin{})
}

// accessSelectorsFrom is accessSelectors with the flat/include seam of a merged
// selector set, so a repeat that crosses it collapses and a repeat inside one
// field does not.
//
// Raw is the escape hatch for dimensions Cloudflare supports but this API does not
// model. Each entry must be a non-empty JSON object and is appended verbatim;
// anything else is an error, because a dropped term could narrow access and a
// term Cloudflare rejects takes the whole policy rewrite down with it.
func accessSelectorsFrom(sel *cfgwv1.AccessSelectors, origin accessOrigin) ([]interface{}, error) {
	if sel == nil {
		return nil, nil
	}

	terms := newAccessTerms()
	for position, email := range sel.Emails {
		if strings.TrimSpace(email) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmail{}
		selector.Email.Email = strings.TrimSpace(email)
		if err := terms.add(accessSource("emails", position, origin.emails), selector); err != nil {
			return nil, err
		}
	}
	for position, domain := range sel.EmailDomains {
		if strings.TrimSpace(domain) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmailDomain{}
		selector.EmailDomain.Domain = strings.TrimSpace(domain)
		if err := terms.add(accessSource("emailDomains", position, origin.emailDomains), selector); err != nil {
			return nil, err
		}
	}
	if sel.Everyone != nil && *sel.Everyone {
		if err := terms.add("everyone", cloudflare.AccessGroupEveryone{}); err != nil {
			return nil, err
		}
	}
	for position, token := range sel.ServiceTokens {
		if strings.TrimSpace(token) == "" {
			continue
		}
		selector := cloudflare.AccessGroupServiceToken{}
		selector.ServiceToken.ID = strings.TrimSpace(token)
		if err := terms.add(accessSource("serviceTokens", position, origin.serviceTokens), selector); err != nil {
			return nil, err
		}
	}
	if sel.AnyValidServiceToken != nil && *sel.AnyValidServiceToken {
		if err := terms.add("anyValidServiceToken", cloudflare.AccessGroupAnyValidServiceToken{}); err != nil {
			return nil, err
		}
	}
	for _, ipRange := range sel.IPRanges {
		if strings.TrimSpace(ipRange) == "" {
			continue
		}
		selector := cloudflare.AccessGroupIP{}
		selector.IP.IP = strings.TrimSpace(ipRange)
		if err := terms.add("ipRanges", selector); err != nil {
			return nil, err
		}
	}
	for _, country := range sel.Countries {
		if strings.TrimSpace(country) == "" {
			continue
		}
		selector := cloudflare.AccessGroupGeo{}
		selector.Geo.CountryCode = strings.TrimSpace(country)
		if err := terms.add("countries", selector); err != nil {
			return nil, err
		}
	}
	for _, loginMethod := range sel.LoginMethods {
		if strings.TrimSpace(loginMethod) == "" {
			continue
		}
		selector := cloudflare.AccessGroupLoginMethod{}
		selector.LoginMethod.ID = strings.TrimSpace(loginMethod)
		if err := terms.add("loginMethods", selector); err != nil {
			return nil, err
		}
	}
	if sel.AuthMethod != nil && strings.TrimSpace(*sel.AuthMethod) != "" {
		selector := cloudflare.AccessGroupAuthMethod{}
		selector.AuthMethod.AuthMethod = strings.TrimSpace(*sel.AuthMethod)
		if err := terms.add("authMethod", selector); err != nil {
			return nil, err
		}
	}
	for _, posture := range sel.DevicePostures {
		if strings.TrimSpace(posture) == "" {
			continue
		}
		selector := cloudflare.AccessGroupDevicePosture{}
		selector.DevicePosture.ID = strings.TrimSpace(posture)
		if err := terms.add("devicePostures", selector); err != nil {
			return nil, err
		}
	}
	if sel.ValidCertificate != nil && *sel.ValidCertificate {
		if err := terms.add("validCertificate", cloudflare.AccessGroupCertificate{}); err != nil {
			return nil, err
		}
	}
	for _, commonName := range sel.CertificateCommonNames {
		if strings.TrimSpace(commonName) == "" {
			continue
		}
		selector := cloudflare.AccessGroupCertificateCommonName{}
		selector.CommonName.CommonName = strings.TrimSpace(commonName)
		if err := terms.add("certificateCommonNames", selector); err != nil {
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
		if err := terms.add("githubOrgs", selector); err != nil {
			return nil, err
		}
	}
	for _, group := range sel.AccessGroups {
		if strings.TrimSpace(group) == "" {
			continue
		}
		selector := cloudflare.AccessGroupAccessGroup{}
		selector.Group.ID = strings.TrimSpace(group)
		if err := terms.add("accessGroups", selector); err != nil {
			return nil, err
		}
	}
	for index, raw := range sel.Raw {
		var term interface{}
		decoder := json.NewDecoder(bytes.NewReader(raw.Raw))
		// Numbers stay literal text. raw exists for the dimensions this API does
		// not model — a numeric user risk score among them — and a float64
		// round-trip would rewrite 12345678901234567890 as 1.234567890123457e+19.
		decoder.UseNumber()
		if err := decoder.Decode(&term); err != nil {
			return nil, fmt.Errorf("raw term %d: %w", index, err)
		}
		// One raw entry is one term. Decode reads a single value and leaves the
		// rest, so {"a":1}{"b":2} would otherwise send the first and discard the
		// remainder unseen — the one way a term could still disappear silently.
		if decoder.More() {
			return nil, fmt.Errorf("raw term %d: trailing data", index)
		}
		// null, "", 123, [] and {} all decode, and none of them names a selector.
		// Cloudflare rejects such a term after replaceAccessPolicies has already
		// deleted the previous policies, so the hostname would be left with none;
		// failing here keeps it on the policies it already had.
		object, isObject := term.(map[string]interface{})
		if !isObject || len(object) == 0 {
			return nil, fmt.Errorf("raw term %d: must be a non-empty JSON object", index)
		}
		if err := terms.add("raw", term); err != nil {
			return nil, err
		}
	}
	return terms.terms, nil
}

// accessSource labels where one value of a merged list came from. Values before
// the flat prefix were named by a deprecated flat field, the rest by include.*;
// the two are different sources on purpose, so the same address in both collapses
// to one term while a duplicate inside one field survives.
func accessSource(dimension string, position, flatValues int) string {
	if position < flatValues {
		return "flat." + dimension
	}
	return "include." + dimension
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
