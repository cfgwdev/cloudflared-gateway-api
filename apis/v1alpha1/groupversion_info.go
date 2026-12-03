// Package v1alpha1 contains the API schema definitions for the cfgw.dev group.
// +kubebuilder:object:generate=true
// +groupName=cfgw.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group and version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "cfgw.dev", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that add the cfgw.dev types to a scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the cfgw.dev types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
