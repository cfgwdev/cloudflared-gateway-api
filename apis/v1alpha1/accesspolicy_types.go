package v1alpha1

import (
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
)

// AccessRuleDecision is the action Cloudflare Access takes on a request that a
// rule matches.
//
// +kubebuilder:validation:Enum=Allow;Deny;Bypass;ServiceAuth
type AccessRuleDecision string

const (
	// AccessDecisionAllow admits the matched identities, subject to Access.
	AccessDecisionAllow AccessRuleDecision = "Allow"
	// AccessDecisionDeny rejects the matched identities.
	AccessDecisionDeny AccessRuleDecision = "Deny"
	// AccessDecisionBypass lets the matched identities through without a login.
	AccessDecisionBypass AccessRuleDecision = "Bypass"
	// AccessDecisionServiceAuth admits the matched service tokens without an
	// identity, which Cloudflare calls a non_identity policy.
	AccessDecisionServiceAuth AccessRuleDecision = "ServiceAuth"
)

// AccessSelectors is one Access term list's worth of selector dimensions: every
// identity, device, network and group condition an Access policy can name. An
// empty struct selects nobody. Each field maps to one typed selector in the
// Cloudflare Access API.
type AccessSelectors struct {
	// Emails are the addresses this selector matches.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Emails []string `json:"emails,omitempty"`

	// EmailDomains are the domains whose addresses this selector matches.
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
	// selector matches.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	ServiceTokens []string `json:"serviceTokens,omitempty"`

	// AnyValidServiceToken matches any service token Cloudflare Access knows,
	// without naming the client IDs. True matches; false and unset select no
	// one.
	//
	// +optional
	AnyValidServiceToken *bool `json:"anyValidServiceToken,omitempty"`

	// IPRanges are the CIDR blocks this selector matches, e.g. "10.0.0.0/8".
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	IPRanges []string `json:"ipRanges,omitempty"`

	// Countries are the ISO-3166-1 alpha-2 country codes this selector matches,
	// e.g. "VN".
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Countries []string `json:"countries,omitempty"`

	// LoginMethods are the Cloudflare Access identity provider IDs this
	// selector matches: the identity must have logged in through one of them.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	LoginMethods []string `json:"loginMethods,omitempty"`

	// AuthMethod is the authentication method the identity must have used, e.g.
	// "mfa". Empty matches anything.
	//
	// +optional
	AuthMethod *string `json:"authMethod,omitempty"`

	// DevicePostures are the Cloudflare device posture integration UIDs the
	// client device must satisfy.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	DevicePostures []string `json:"devicePostures,omitempty"`

	// ValidCertificate matches identities presenting a client certificate
	// issued by a configured mutual-TLS root. True matches; false and unset
	// select no one.
	//
	// +optional
	ValidCertificate *bool `json:"validCertificate,omitempty"`

	// CertificateCommonNames are the client certificate common names this
	// selector matches.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	CertificateCommonNames []string `json:"certificateCommonNames,omitempty"`

	// GitHubOrgs select members of a GitHub organization, optionally narrowed
	// to one team.
	//
	// +optional
	GitHubOrgs []GitHubOrgRef `json:"githubOrgs,omitempty"`

	// AccessGroups are the Cloudflare Access group IDs this selector matches.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	AccessGroups []string `json:"accessGroups,omitempty"`

	// Raw is the escape hatch for selector dimensions Cloudflare supports but
	// this API does not model yet, such as WARP, Gateway, OIDC claims and user
	// risk score. Each entry is an object literal, e.g. {"gateway":{"id":"g1"}},
	// passed verbatim into the Access term list. Advanced and unstable.
	//
	// Admission counts any non-blank entry as a selector, so a raw: [{}] term
	// admits someone even though it carries no condition. Cloudflare rejecting
	// such a term is a reconcile failure by design, not a silent drop.
	//
	// +optional
	Raw []apiextensionsv1.JSON `json:"raw,omitempty"`
}

// GitHubOrgRef selects the members of a GitHub organization, or of one team in
// it, as seen through a Cloudflare Access identity provider.
type GitHubOrgRef struct {
	// Org is the GitHub organization name.
	//
	// +kubebuilder:validation:MinLength=1
	Org string `json:"org"`

	// Team narrows the selector to one team of Org. Empty selects every member
	// of the organization.
	//
	// +optional
	Team string `json:"team,omitempty"`

	// IdentityProviderID is the Cloudflare Access identity provider that
	// federates GitHub. Access requires it.
	//
	// +kubebuilder:validation:MinLength=1
	IdentityProviderID string `json:"identityProviderId"`
}

// AccessRule is one Access policy rule: a decision plus the identities it
// applies to. A rule that selects no one is not a rule.
type AccessRule struct {
	// Decision is what Access does with a request whose identity matches this
	// rule.
	//
	// +kubebuilder:default=Allow
	// +optional
	Decision AccessRuleDecision `json:"decision,omitempty"`

	// Emails are the addresses this rule applies to. Prefer Include: this field
	// stays honored as include shorthand and is merged into the effective
	// include.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Emails []string `json:"emails,omitempty"`

	// EmailDomains are the domains whose addresses this rule applies to. Prefer
	// Include: this field stays honored as include shorthand and is merged into
	// the effective include.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	EmailDomains []string `json:"emailDomains,omitempty"`

	// Everyone selects every identity. True matches anyone; false and unset
	// select no one. Prefer Include: this field stays honored as include
	// shorthand and is merged into the effective include.
	//
	// +optional
	Everyone *bool `json:"everyone,omitempty"`

	// ServiceTokens are the Cloudflare Access service token client IDs this
	// rule applies to. Prefer Include: this field stays honored as include
	// shorthand and is merged into the effective include.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	ServiceTokens []string `json:"serviceTokens,omitempty"`

	// Include selects who this rule applies to, OR-ed together. It is merged
	// with the flat include fields above, which stay valid as shorthand.
	//
	// +optional
	Include *AccessSelectors `json:"include,omitempty"`

	// Require narrows the matched identities further, AND-ed together: every
	// requirement must hold in addition to the include. On its own it admits no
	// one.
	//
	// +optional
	Require *AccessSelectors `json:"require,omitempty"`

	// Exclude removes identities from what the include admitted, NOT-ed: a
	// match here is refused even when the include selected it. On its own it
	// admits no one.
	//
	// +optional
	Exclude *AccessSelectors `json:"exclude,omitempty"`
}

// AccessCORS is the cross-origin policy Cloudflare Access applies to the
// protected application. It mirrors the Cloudflare API's CORS header object, and
// its fields are camelCase like the rest of this API; the Cloudflare wire names
// are the builder's concern.
type AccessCORS struct {
	// AllowedMethods are the HTTP methods a cross-origin request may use.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	AllowedMethods []string `json:"allowedMethods,omitempty"`

	// AllowedOrigins are the origins a cross-origin request may come from.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`

	// AllowedHeaders are the request headers a cross-origin request may send.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	AllowedHeaders []string `json:"allowedHeaders,omitempty"`

	// AllowAllMethods lets a cross-origin request use any HTTP method.
	//
	// +optional
	AllowAllMethods bool `json:"allowAllMethods,omitempty"`

	// AllowAllHeaders lets a cross-origin request send any header.
	//
	// +optional
	AllowAllHeaders bool `json:"allowAllHeaders,omitempty"`

	// AllowAllOrigins lets any origin make a cross-origin request.
	//
	// +optional
	AllowAllOrigins bool `json:"allowAllOrigins,omitempty"`

	// AllowCredentials lets a cross-origin request carry credentials.
	//
	// +optional
	AllowCredentials bool `json:"allowCredentials,omitempty"`

	// MaxAge is how long, in seconds, a browser may cache the preflight
	// response.
	//
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxAge int `json:"maxAge,omitempty"`
}

// ApprovalGroup is one group of approvers that can sign off on a request when
// the policy requires approval.
type ApprovalGroup struct {
	// EmailListUUID is the Cloudflare Access email list that holds the
	// approvers. Leave it empty when EmailAddresses names them directly.
	//
	// +optional
	EmailListUUID string `json:"emailListUUID,omitempty"`

	// EmailAddresses are the approvers, by address.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	EmailAddresses []string `json:"emailAddresses,omitempty"`

	// ApprovalsNeeded is how many of the group's members must approve a
	// request. Unset lets Cloudflare apply its default.
	//
	// +kubebuilder:validation:Minimum=1
	// +optional
	ApprovalsNeeded int `json:"approvalsNeeded,omitempty"`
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

	// AllowedIDPs restricts the Access login page to these Cloudflare Access
	// identity provider IDs. Empty offers every IdP configured on the account.
	//
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	AllowedIDPs []string `json:"allowedIdPs,omitempty"`

	// AutoRedirectToIdentity skips the Access login page and sends the browser
	// straight to the identity provider.
	//
	// +optional
	AutoRedirectToIdentity *bool `json:"autoRedirectToIdentity,omitempty"`

	// EnableBindingCookie binds the Access session cookie to the client's
	// connection, so a copied cookie cannot be replayed from another client.
	//
	// +optional
	EnableBindingCookie *bool `json:"enableBindingCookie,omitempty"`

	// HTTPOnlyCookieAttribute hides the Access session cookie from page
	// scripts.
	//
	// +optional
	HTTPOnlyCookieAttribute *bool `json:"httpOnlyCookieAttribute,omitempty"`

	// SameSiteCookieAttribute sets the SameSite value of the Access session
	// cookie: "strict", "lax" or "none".
	//
	// +optional
	SameSiteCookieAttribute *string `json:"sameSiteCookieAttribute,omitempty"`

	// CORS is the cross-origin policy Access applies to the application.
	//
	// +optional
	CORS *AccessCORS `json:"cors,omitempty"`

	// CustomDenyMessage is the message the Access deny page shows.
	//
	// +optional
	CustomDenyMessage *string `json:"customDenyMessage,omitempty"`

	// CustomDenyURL sends a denied request to this URL instead of the Access
	// deny page.
	//
	// +optional
	CustomDenyURL *string `json:"customDenyURL,omitempty"`

	// AppLauncherVisible lists the application in the Access app launcher.
	//
	// +optional
	AppLauncherVisible *bool `json:"appLauncherVisible,omitempty"`

	// SkipInterstitial skips the Access "you are about to visit" interstitial
	// before the application loads.
	//
	// +optional
	SkipInterstitial *bool `json:"skipInterstitial,omitempty"`

	// IsolationRequired forces browser isolation for every session on the
	// application. It applies to each generated rule.
	//
	// +optional
	IsolationRequired *bool `json:"isolationRequired,omitempty"`

	// PurposeJustificationRequired makes the visitor justify why they need
	// access before Access grants a session. It applies to each generated rule.
	//
	// +optional
	PurposeJustificationRequired *bool `json:"purposeJustificationRequired,omitempty"`

	// PurposeJustificationPrompt is the question asked when
	// PurposeJustificationRequired is set.
	//
	// +optional
	PurposeJustificationPrompt *string `json:"purposeJustificationPrompt,omitempty"`

	// ApprovalRequired makes an approver sign off before Access grants a
	// session. It applies to each generated rule.
	//
	// +optional
	ApprovalRequired *bool `json:"approvalRequired,omitempty"`

	// ApprovalGroups are the approvers a request can be sent to when
	// ApprovalRequired is set.
	//
	// +optional
	ApprovalGroups []ApprovalGroup `json:"approvalGroups,omitempty"`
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
// A rule counts only when its effective include selects at least one identity and
// its decision is Allow, Bypass or ServiceAuth; an unset decision is the CRD
// default of Allow. Require and Exclude never count: they narrow an already
// admitted identity, so a rule that only requires conditions or only excludes
// people admits no one. Deny-only specs are rejected: an Access application whose
// policies admit no one is a lockout, not a policy, and reporting it
// Programmed=True would tell an operator a hostname is protected while nobody can
// get through it. An empty or whitespace-only selector value selects nobody:
// MinLength forbids the empty one at admission, and a value that slipped past it
// must not be accepted either.
func HasRule(spec AccessPolicySpec) bool {
	for _, rule := range spec.Rules {
		if ruleAdmits(rule) {
			return true
		}
	}
	return false
}

// EffectiveInclude returns every selector a rule admits through: the flat v1
// Emails, EmailDomains, Everyone and ServiceTokens merged with the rule's own
// Include selectors. Admission and the Access builder both read this one
// function, so a rule can never pass HasRule and then compile into a policy with
// no include term. Flat values come before Include values, in field order, so the
// merged order is deterministic; de-duplication is left to the builder.
//
// The merged slices are always fresh, so appending to them cannot write into the
// rule's own backing arrays. The boolean pointers may still alias the rule's:
// SelectsSomeone only reads them, and a copy would buy nothing.
func EffectiveInclude(rule AccessRule) AccessSelectors {
	merged := AccessSelectors{}
	if rule.Include != nil {
		merged = *rule.Include.DeepCopy()
	}

	merged.Emails = mergeValues(rule.Emails, merged.Emails)
	merged.EmailDomains = mergeValues(rule.EmailDomains, merged.EmailDomains)
	merged.Everyone = mergeFlag(rule.Everyone, merged.Everyone)
	merged.ServiceTokens = mergeValues(rule.ServiceTokens, merged.ServiceTokens)
	return merged
}

// mergeValues returns the flat values followed by the included ones. The result
// is a fresh slice whenever the flat list contributes, so appending to the merged
// selectors can never write into the rule's own backing array.
func mergeValues(flat, included []string) []string {
	if len(flat) == 0 {
		return included
	}
	merged := make([]string, 0, len(flat)+len(included))
	merged = append(merged, flat...)
	return append(merged, included...)
}

// mergeFlag unions a flat boolean selector with its include counterpart: an
// explicit true wins, otherwise the include value is used when set, otherwise the
// flat one. A false pointer therefore stays false and selects no one.
func mergeFlag(flat, included *bool) *bool {
	if flat != nil && *flat {
		return flat
	}
	if included != nil {
		return included
	}
	return flat
}

// ruleAdmits reports whether rule lets at least one identity in.
func ruleAdmits(rule AccessRule) bool {
	switch rule.Decision {
	case AccessDecisionAllow, AccessDecisionBypass, AccessDecisionServiceAuth, "":
	default:
		return false
	}
	return SelectsSomeone(EffectiveInclude(rule))
}

// SelectsSomeone reports whether sel selects at least one identity. The Access
// builder reads it to decide whether a rule emits a policy at all, and admission
// reads it through EffectiveInclude to decide whether a rule admits anyone, so a
// rule that passes HasRule can never compile into an empty include list. A value
// that is empty or whitespace-only selects nobody; a boolean selector counts only
// when it is true; a GitHub org counts only when it names one; a raw term counts
// when it carries any bytes.
func SelectsSomeone(sel AccessSelectors) bool {
	return hasSelectorValue(sel.Emails) ||
		hasSelectorValue(sel.EmailDomains) ||
		isTrue(sel.Everyone) ||
		hasSelectorValue(sel.ServiceTokens) ||
		isTrue(sel.AnyValidServiceToken) ||
		hasSelectorValue(sel.IPRanges) ||
		hasSelectorValue(sel.Countries) ||
		hasSelectorValue(sel.LoginMethods) ||
		hasSelectorText(sel.AuthMethod) ||
		hasSelectorValue(sel.DevicePostures) ||
		isTrue(sel.ValidCertificate) ||
		hasSelectorValue(sel.CertificateCommonNames) ||
		hasGitHubOrg(sel.GitHubOrgs) ||
		hasSelectorValue(sel.AccessGroups) ||
		hasRawTerm(sel.Raw)
}

func hasSelectorValue(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func hasSelectorText(value *string) bool {
	return value != nil && strings.TrimSpace(*value) != ""
}

func isTrue(value *bool) bool {
	return value != nil && *value
}

func hasGitHubOrg(refs []GitHubOrgRef) bool {
	for _, ref := range refs {
		if strings.TrimSpace(ref.Org) != "" {
			return true
		}
	}
	return false
}

func hasRawTerm(terms []apiextensionsv1.JSON) bool {
	for _, term := range terms {
		if strings.TrimSpace(string(term.Raw)) != "" {
			return true
		}
	}
	return false
}
