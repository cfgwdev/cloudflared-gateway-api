// Package v1alpha1 contains the API schema definitions for the cfgw.dev group.
// +kubebuilder:object:generate=true
// +groupName=cfgw.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "cfgw.dev", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that add the cfgw.dev types to a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the cfgw.dev types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addKnownTypes registers the cfgw.dev types with scheme.
func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&GatewayClassConfig{},
		&GatewayClassConfigList{},
		&RouteTable{},
		&RouteTableList{},
		&AccessPolicy{},
		&AccessPolicyList{},
	)
	// AddToGroupVersion makes client types such as ListOptions serializable.
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
