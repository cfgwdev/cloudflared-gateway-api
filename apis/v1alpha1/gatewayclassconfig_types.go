package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GatewayClassConfigSpec is the controller-specific configuration a GatewayClass
// points at through spec.parametersRef.
type GatewayClassConfigSpec struct {
	// BaseDomain is the DNS zone this controller manages on behalf of the
	// Gateways that use the referring GatewayClass.
	BaseDomain string `json:"baseDomain"`
}

// GatewayClassConfig holds controller-specific configuration. It is cluster
// scoped because GatewayClass is cluster scoped and a cluster-scoped referent
// cannot be named with a namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
type GatewayClassConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GatewayClassConfigSpec `json:"spec,omitempty"`
}

// GatewayClassConfigList is the list of GatewayClassConfig objects.
//
// +kubebuilder:object:root=true
type GatewayClassConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GatewayClassConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GatewayClassConfig{}, &GatewayClassConfigList{})
}
