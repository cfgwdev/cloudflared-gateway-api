package v1alpha1

import (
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
	// +optional
	Emails []string `json:"emails,omitempty"`

	// EmailDomains are the domains whose addresses this rule applies to.
	//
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

// HasRule reports whether spec carries at least one rule that selects someone.
// An Access application with no policy admits no one, so a spec whose rules all
// have a Decision but no selector would be a silent deny-all: the reconciler
// rejects it instead of creating an unreachable application.
func HasRule(spec AccessPolicySpec) bool {
	for _, rule := range spec.Rules {
		if len(rule.Emails) > 0 ||
			len(rule.EmailDomains) > 0 ||
			(rule.Everyone != nil && *rule.Everyone) ||
			len(rule.ServiceTokens) > 0 {
			return true
		}
	}
	return false
}
