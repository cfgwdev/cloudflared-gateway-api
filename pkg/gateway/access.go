package gateway

import (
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
func buildAccessApp(hostname string, spec cfgwv1.AccessPolicySpec) cloudflare.CreateAccessApplicationParams {
	sessionDuration := accessDefaultSessionDuration
	if spec.SessionDuration != nil && *spec.SessionDuration != "" {
		sessionDuration = *spec.SessionDuration
	}

	return cloudflare.CreateAccessApplicationParams{
		// A wildcard is passed through verbatim: Cloudflare self-hosted
		// applications accept one.
		Domain:          hostname,
		Name:            "cfgw: " + hostname,
		Type:            cloudflare.SelfHosted,
		SessionDuration: sessionDuration,
		Tags:            AccessOwnershipTags(),
	}
}

// buildAccessPolicies shapes one Access policy per rule that selects somebody, in
// the order Access evaluates them. A rule selecting nobody emits no policy,
// because Cloudflare rejects an empty include; dropping it cannot leave the
// application unprotected, since HasRule already rejects a spec whose every rule
// is selector-less. Names and precedence derive only from the rule index, so
// replaying the same spec yields the same picture in the Cloudflare dashboard.
func buildAccessPolicies(spec cfgwv1.AccessPolicySpec) []cloudflare.CreateAccessPolicyParams {
	policies := make([]cloudflare.CreateAccessPolicyParams, 0, len(spec.Rules))
	for index, rule := range spec.Rules {
		include := accessInclude(rule)
		if len(include) == 0 {
			continue
		}
		decision := accessDecision(rule.Decision)
		policies = append(policies, cloudflare.CreateAccessPolicyParams{
			Decision:   decision,
			Name:       "cfgw: " + decision + " " + strconv.Itoa(index),
			Precedence: index + 1,
			Include:    include,
		})
	}
	return policies
}

// accessDecision maps a rule decision to the lower-case value the Access API
// expects. An unset decision admits the matched identities, which is the CRD's
// default.
func accessDecision(decision cfgwv1.AccessRuleDecision) string {
	switch decision {
	case cfgwv1.AccessDecisionDeny:
		return "deny"
	case cfgwv1.AccessDecisionBypass:
		return "bypass"
	default:
		return "allow"
	}
}

// accessInclude turns a rule's selectors into Access include terms, which are
// ORed: a request matching any one of them satisfies the rule. A rule with no
// selector yields no terms, which buildAccessPolicies treats as a rule to drop
// rather than a policy Cloudflare would reject. An empty or whitespace-only value
// selects nobody and is dropped even when the rule carries other, real ones:
// MinLength refuses the empty one at admission, and sending either would fail the
// create after the previous policies had already been deleted. A padded value is
// sent trimmed for the same reason.
func accessInclude(rule cfgwv1.AccessRule) []interface{} {
	include := make([]interface{}, 0, len(rule.Emails)+len(rule.EmailDomains)+len(rule.ServiceTokens)+1)
	for _, email := range rule.Emails {
		if strings.TrimSpace(email) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmail{}
		selector.Email.Email = strings.TrimSpace(email)
		include = append(include, selector)
	}
	for _, domain := range rule.EmailDomains {
		if strings.TrimSpace(domain) == "" {
			continue
		}
		selector := cloudflare.AccessGroupEmailDomain{}
		selector.EmailDomain.Domain = strings.TrimSpace(domain)
		include = append(include, selector)
	}
	if rule.Everyone != nil && *rule.Everyone {
		include = append(include, cloudflare.AccessGroupEveryone{})
	}
	for _, token := range rule.ServiceTokens {
		if strings.TrimSpace(token) == "" {
			continue
		}
		selector := cloudflare.AccessGroupServiceToken{}
		selector.ServiceToken.ID = strings.TrimSpace(token)
		include = append(include, selector)
	}
	return include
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
