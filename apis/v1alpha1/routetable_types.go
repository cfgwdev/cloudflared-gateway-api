package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RouteTableSpec is the compiled routing decision for one Gateway: every route
// that attaches to it, already in the order the data plane must evaluate them.
// It is the only contract between the control plane and the proxy, so the proxy
// never reads Gateway API objects and never sorts anything.
type RouteTableSpec struct {
	// Rules are in Gateway API precedence order: the first match wins.
	//
	// +optional
	Rules []CompiledRule `json:"rules,omitempty"`
}

// CompiledRule is one HTTPRoute match, expanded from a route rule, with the
// filters and backends that apply to it.
type CompiledRule struct {
	// Hostnames are the names this rule serves, exact or wildcard ("*.ex.com").
	//
	// +optional
	Hostnames []string `json:"hostnames,omitempty"`

	// Match is the request predicate.
	//
	// +optional
	Match CompiledMatch `json:"match,omitempty"`

	// Filters are applied in the order the Gateway API defines them.
	//
	// +optional
	Filters CompiledFilters `json:"filters,omitempty"`

	// Backends are the targets of this rule. An empty list is a rule that
	// resolves to nothing.
	//
	// +optional
	Backends []CompiledBackend `json:"backends,omitempty"`
}

// CompiledMatch is the request predicate of a rule. Empty fields match anything.
type CompiledMatch struct {
	// PathType is the Gateway API path match type.
	//
	// +kubebuilder:validation:Enum=Exact;PathPrefix;RegularExpression
	// +optional
	PathType string `json:"pathType,omitempty"`

	// PathValue is the path the type is applied to. Empty means the default
	// "PathPrefix /".
	//
	// +optional
	PathValue string `json:"pathValue,omitempty"`

	// Method matches the HTTP method exactly. Nil matches any method.
	//
	// +optional
	Method *string `json:"method,omitempty"`

	// Headers are header matches, all of which must hold.
	//
	// +optional
	Headers []CompiledMatchValue `json:"headers,omitempty"`

	// QueryParams are query parameter matches, all of which must hold.
	//
	// +optional
	QueryParams []CompiledMatchValue `json:"queryParams,omitempty"`
}

// CompiledMatchValue is a name/value predicate. An empty Type means Exact.
type CompiledMatchValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`

	// Type is Exact or RegularExpression.
	//
	// +kubebuilder:validation:Enum=Exact;RegularExpression
	// +optional
	Type string `json:"type,omitempty"`
}

// CompiledFilters are the request and response transformations of a rule.
type CompiledFilters struct {
	// +optional
	RequestHeaderModifier *CompiledHeaderModifier `json:"requestHeaderModifier,omitempty"`

	// +optional
	ResponseHeaderModifier *CompiledHeaderModifier `json:"responseHeaderModifier,omitempty"`

	// +optional
	RequestRedirect *CompiledRedirect `json:"requestRedirect,omitempty"`

	// +optional
	URLRewrite *CompiledRewrite `json:"urlRewrite,omitempty"`
}

// CompiledHeaderModifier sets, adds and removes headers, in that order.
type CompiledHeaderModifier struct {
	// +optional
	Set []CompiledHeader `json:"set,omitempty"`

	// +optional
	Add []CompiledHeader `json:"add,omitempty"`

	// +optional
	Remove []string `json:"remove,omitempty"`
}

// CompiledHeader is one header name/value pair.
type CompiledHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CompiledRedirect answers the request with a redirect instead of proxying it.
type CompiledRedirect struct {
	// +optional
	Scheme *string `json:"scheme,omitempty"`

	// +optional
	Hostname *string `json:"hostname,omitempty"`

	// +optional
	Port *int32 `json:"port,omitempty"`

	// +optional
	StatusCode *int32 `json:"statusCode,omitempty"`

	// +optional
	ReplaceFullPath *string `json:"replaceFullPath,omitempty"`

	// +optional
	ReplacePrefixMatch *string `json:"replacePrefixMatch,omitempty"`
}

// CompiledRewrite rewrites the request before proxying it.
type CompiledRewrite struct {
	// +optional
	Hostname *string `json:"hostname,omitempty"`

	// +optional
	ReplaceFullPath *string `json:"replaceFullPath,omitempty"`

	// +optional
	ReplacePrefixMatch *string `json:"replacePrefixMatch,omitempty"`
}

// CompiledBackend is one target of a rule. Weight 0 means never selected.
type CompiledBackend struct {
	// Target is the in-cluster URL, for example
	// "http://svc.shop.svc.cluster.local:80".
	Target string `json:"target"`

	// Weight is the relative share of traffic, defaulting to 1.
	//
	// +optional
	Weight int32 `json:"weight,omitempty"`

	// Filters apply only when this backend is the one selected, which is what
	// Gateway API's per-backendRef filters mean.
	//
	// +optional
	Filters *CompiledFilters `json:"filters,omitempty"`
}

// RouteTable is the per-Gateway routing table the proxy serves. It is owned by
// its Gateway, so it is garbage collected with it.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
type RouteTable struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec RouteTableSpec `json:"spec,omitempty"`
}

// RouteTableList is the list of RouteTable objects.
//
// +kubebuilder:object:root=true
type RouteTableList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RouteTable `json:"items"`
}
