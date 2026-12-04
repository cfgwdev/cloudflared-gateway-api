package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
)

func serviceGrant(namespace string, fromNs string, toName *string) gatewayv1beta1.ReferenceGrant {
	to := gatewayv1beta1.ReferenceGrantTo{Group: "", Kind: "Service"}
	if toName != nil {
		to.Name = ptr.To(gatewayv1beta1.ObjectName(*toName))
	}
	return gatewayv1beta1.ReferenceGrant{
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{{
				Group:     gatewayv1beta1.Group(gatewayv1.GroupVersion.Group),
				Kind:      gatewayv1beta1.Kind("HTTPRoute"),
				Namespace: gatewayv1beta1.Namespace(fromNs),
			}},
			To: []gatewayv1beta1.ReferenceGrantTo{to},
		},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "grant"},
	}
}

// A grant that names the route's namespace as a source and leaves the target
// name open permits any Service in that namespace.
func TestGrantAllowsWhenFromAndToMatch(t *testing.T) {
	grants := []gatewayv1beta1.ReferenceGrant{serviceGrant("backend", "frontend", nil)}

	assert.True(t, gateway.PermittedByReferenceGrant(grants, "frontend", "app"))
	assert.True(t, gateway.PermittedByReferenceGrant(grants, "frontend", "anything"))
}

func TestGrantDeniesWrongFromNamespace(t *testing.T) {
	grants := []gatewayv1beta1.ReferenceGrant{serviceGrant("backend", "other", nil)}

	assert.False(t, gateway.PermittedByReferenceGrant(grants, "frontend", "app"),
		"a grant for another namespace must not permit this route")
}

func TestGrantNameScoping(t *testing.T) {
	grants := []gatewayv1beta1.ReferenceGrant{serviceGrant("backend", "frontend", ptr.To("svc-x"))}

	assert.True(t, gateway.PermittedByReferenceGrant(grants, "frontend", "svc-x"))
	assert.False(t, gateway.PermittedByReferenceGrant(grants, "frontend", "svc-y"),
		"a grant naming one target must not permit another")
}

// A grant whose To entry names a kind other than Service cannot permit a Service
// backend, however permissive its From.
func TestGrantIgnoresNonServiceTargets(t *testing.T) {
	grant := serviceGrant("backend", "frontend", nil)
	grant.Spec.To = []gatewayv1beta1.ReferenceGrantTo{{Group: "", Kind: "ConfigMap"}}

	assert.False(t, gateway.PermittedByReferenceGrant([]gatewayv1beta1.ReferenceGrant{grant}, "frontend", "app"))
}

// No grant at all permits nothing across namespaces.
func TestNoGrantsPermitsNothing(t *testing.T) {
	assert.False(t, gateway.PermittedByReferenceGrant(nil, "frontend", "app"))
}
