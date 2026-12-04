package main

import (
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

func TestSchemeRegistersControllerGroups(t *testing.T) {
	s, err := newScheme() // the helper main.go uses to build its manager scheme
	require.NoError(t, err, "newScheme should build the runtime scheme")
	require.NotNil(t, s, "newScheme must not return a scheme alongside an error")

	// Dropping any one of these builders leaves the manager unable to read the
	// objects the controllers depend on.
	gvks := []schema.GroupVersionKind{
		gatewayv1.SchemeGroupVersion.WithKind("GatewayClass"),
		gatewayv1.SchemeGroupVersion.WithKind("Gateway"),
		gatewayv1.SchemeGroupVersion.WithKind("HTTPRoute"),
		gatewayv1beta1.SchemeGroupVersion.WithKind("ReferenceGrant"),
		corev1.SchemeGroupVersion.WithKind("Secret"),
		cfgwv1.GroupVersion.WithKind("GatewayClassConfig"),
	}

	for _, gvk := range gvks {
		obj, err := s.New(gvk)
		require.NoError(t, err, "scheme should know %s", gvk)
		require.NotNil(t, obj, "scheme returned no object for %s", gvk)
	}
}
