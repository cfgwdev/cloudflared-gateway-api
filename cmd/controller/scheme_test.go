package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestSchemeHasGatewayAPI(t *testing.T) {
	s, err := newScheme() // the helper main.go uses to build its manager scheme
	assert.NoError(t, err, "newScheme should build the runtime scheme")

	gvk := gatewayv1.SchemeGroupVersion.WithKind("GatewayClass")
	_, err = s.New(gvk)
	assert.NoError(t, err)
}
