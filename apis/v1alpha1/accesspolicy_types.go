package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
)

// AccessRuleDecision is the action Cloudflare Access takes on a request that a
// rule matches.
//
// +kubebuilder:validation:Enum=Allow;Deny;Bypass
type AccessRuleDecision string

const (
	// AccessDecisionAllow admits the matched identities, subject to Access.
	AccessDecisionAllow AccessRuleDecision = "Allow"
	// AccessDecisionDeny rejects the matched identities.
	AccessDecisionDeny AccessRuleDecision = "Deny"
	// AccessDecisionBypass lets the matched identities through without a login.
	AccessDecisionBypass AccessRuleDecision = "Bypass"
)

// AccessRule is one Access policy rule: a decision plus the identities it
// applies to. A rule that selects no one is not a rule.
type AccessRule struct {
	// Decision is what Access does with a request whose identity matches this
	// rule.
	//
	// +kubebuilder:default=Allow
	// +optional
	Decision AccessRuleDecision `json:"decision,omitempty"`

	// Emails are the addresses this rule applies to.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Emails []string `json:"emails,omitempty"`

	// EmailDomains are the domains whose addresses this rule applies to.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	EmailDomains []string `json:"emailDomains,omitempty"`

	// Everyone selects every identity. True matches anyone; false and unset
	// select no one.
	//
	// +optional
	Everyone *bool `json:"everyone,omitempty"`

	// ServiceTokens are the Cloudflare Access service token client IDs this
	// rule applies to.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	ServiceTokens []string `json:"serviceTokens,omitempty"`
}

// AccessPolicySpec is the desired Access protection for the hostnames the
// targetRefs serve.
type AccessPolicySpec struct {
	// TargetRefs name the resources this policy protects. They must live in the
	// AccessPolicy's namespace.
	//
	// +kubebuilder:validation:MinItems=1
	TargetRefs []gatewayv1alpha2.LocalPolicyTargetReference `json:"targetRefs"`

	// SessionDuration overrides how long an Access session lasts. Empty uses
	// the controller default.
	//
	// +optional
	SessionDuration *string `json:"sessionDuration,omitempty"`

	// Rules are the Access policy rules, in the order Access evaluates them.
	//
	// +kubebuilder:validation:MinItems=1
	Rules []AccessRule `json:"rules"`
}

// AccessPolicyStatus is the observed state of an AccessPolicy.
type AccessPolicyStatus struct {
	// Conditions describe whether the policy was accepted and provisioned.
	//
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AccessPolicy opts the hostnames served by its targetRefs into Cloudflare
// Access protection.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
type AccessPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AccessPolicySpec   `json:"spec,omitempty"`
	Status AccessPolicyStatus `json:"status,omitempty"`
}

// AccessPolicyList is the list of AccessPolicy objects.
//
// +kubebuilder:object:root=true
type AccessPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AccessPolicy `json:"items"`
}

// HasRule reports whether spec carries at least one rule that admits somebody.
// A rule counts only when it selects at least one identity and its decision is
// Allow or Bypass; an unset decision is the CRD default of Allow. Deny-only specs
// are rejected: an Access application whose policies admit no one is a lockout,
// not a policy, and reporting it Programmed=True would tell an operator a hostname
// is protected while nobody can get through it. v1 has no deny-list modelling, so
// such a spec is invalid rather than silently provisioned. An empty or
// whitespace-only selector value selects nobody: MinLength forbids the empty one at
// admission, and a value that slipped past it must not be accepted either.
func HasRule(spec AccessPolicySpec) bool {
	for _, rule := range spec.Rules {
		if ruleAdmits(rule) {
			return true
		}
	}
	return false
}

// ruleAdmits reports whether rule lets at least one identity in.
func ruleAdmits(rule AccessRule) bool {
	switch rule.Decision {
	case AccessDecisionAllow, AccessDecisionBypass, "":
	default:
		return false
	}
	return ruleSelectsSomeone(rule)
}

func ruleSelectsSomeone(rule AccessRule) bool {
	return hasSelectorValue(rule.Emails) ||
		hasSelectorValue(rule.EmailDomains) ||
		(rule.Everyone != nil && *rule.Everyone) ||
		hasSelectorValue(rule.ServiceTokens)
}

func hasSelectorValue(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}
