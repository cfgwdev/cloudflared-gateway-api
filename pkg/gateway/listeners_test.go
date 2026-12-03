package gateway_test

import (
	"testing"
	"time"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestHTTPListenerAccepted(t *testing.T) {
	statuses := gateway.ValidateListeners(gatewayWith(listener("http", gatewayv1.HTTPProtocolType, 80, nil)))

	require.Len(t, statuses, 1)
	accepted := condOf(t, statuses[0], gatewayv1.ListenerConditionAccepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonAccepted), accepted.Reason)

	assert.Equal(t, int32(0), statuses[0].AttachedRoutes, "routes attach in the next plan")
	require.Len(t, statuses[0].SupportedKinds, 1)
	assert.Equal(t, gatewayv1.Kind("HTTPRoute"), statuses[0].SupportedKinds[0].Kind)
}

func TestHTTPListenerNotYetProgrammed(t *testing.T) {
	statuses := gateway.ValidateListeners(gatewayWith(listener("http", gatewayv1.HTTPProtocolType, 80, nil)))

	programmed := condOf(t, statuses[0], gatewayv1.ListenerConditionProgrammed)
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonPending), programmed.Reason)

	conflicted := condOf(t, statuses[0], gatewayv1.ListenerConditionConflicted)
	assert.Equal(t, metav1.ConditionFalse, conflicted.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonNoConflicts), conflicted.Reason)
}

// TLS terminates at the Cloudflare edge, so passthrough cannot be served and
// must be reported instead of silently accepted. Protocol TLS with passthrough
// mode is the admissible form of this listener; the Gateway CRD already refuses
// HTTPS with passthrough.
func TestTLSPassthroughRejected(t *testing.T) {
	l := listener("tls", gatewayv1.TLSProtocolType, 443, func(l *gatewayv1.Listener) {
		l.TLS = &gatewayv1.GatewayTLSConfig{Mode: ptrTo(gatewayv1.TLSModePassthrough)}
	})

	statuses := gateway.ValidateListeners(gatewayWith(l))

	accepted := condOf(t, statuses[0], gatewayv1.ListenerConditionAccepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedProtocol), accepted.Reason)
	assert.Contains(t, accepted.Message, "edge")
}

// Certificates live at the edge; a certificateRef is ignored with an
// explanation rather than rejected or resolved.
func TestHTTPSCertificateRefsIgnored(t *testing.T) {
	l := listener("https", gatewayv1.HTTPSProtocolType, 443, func(l *gatewayv1.Listener) {
		l.TLS = &gatewayv1.GatewayTLSConfig{
			Mode: ptrTo(gatewayv1.TLSModeTerminate),
			CertificateRefs: []gatewayv1.SecretObjectReference{
				{Name: gatewayv1.ObjectName("tls-cert")},
			},
		}
	})

	statuses := gateway.ValidateListeners(gatewayWith(l))

	accepted := condOf(t, statuses[0], gatewayv1.ListenerConditionAccepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)

	resolved := condOf(t, statuses[0], gatewayv1.ListenerConditionResolvedRefs)
	assert.Equal(t, metav1.ConditionTrue, resolved.Status)
	assert.Contains(t, resolved.Message, "edge")
}

func TestUnsupportedProtocolsRejected(t *testing.T) {
	protocols := map[string]gatewayv1.ProtocolType{
		"tcp": gatewayv1.TCPProtocolType,
		"tls": gatewayv1.TLSProtocolType,
		"udp": gatewayv1.UDPProtocolType,
	}

	for name, protocol := range protocols {
		t.Run(name, func(t *testing.T) {
			l := listener("l", protocol, 9000, func(l *gatewayv1.Listener) {
				if protocol == gatewayv1.TLSProtocolType {
					l.TLS = &gatewayv1.GatewayTLSConfig{Mode: ptrTo(gatewayv1.TLSModePassthrough)}
				}
			})

			statuses := gateway.ValidateListeners(gatewayWith(l))

			accepted := condOf(t, statuses[0], gatewayv1.ListenerConditionAccepted)
			assert.Equal(t, metav1.ConditionFalse, accepted.Status)
			assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedProtocol), accepted.Reason)
		})
	}
}

// The Gateway is only rejected when nothing can be served: one bad listener
// among good ones still yields an accepted Gateway, matching the Gateway API
// rule that per-listener problems are reported per listener.
func TestGatewayAcceptedCondition(t *testing.T) {
	good := listener("http", gatewayv1.HTTPProtocolType, 80, nil)
	bad := listener("tcp", gatewayv1.TCPProtocolType, 9000, nil)

	allGood := gatewayWith(good)
	assert.Equal(t, metav1.ConditionTrue,
		gateway.GatewayAcceptedCondition(allGood, gateway.ValidateListeners(allGood)).Status)

	mixed := gatewayWith(good, *bad.DeepCopy())
	assert.Equal(t, metav1.ConditionTrue,
		gateway.GatewayAcceptedCondition(mixed, gateway.ValidateListeners(mixed)).Status)

	allBad := gatewayWith(bad)
	condition := gateway.GatewayAcceptedCondition(allBad, gateway.ValidateListeners(allBad))
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonListenersNotValid), condition.Reason)
}

func TestGatewayAcceptedConditionObservedGeneration(t *testing.T) {
	gw := gatewayWith(listener("http", gatewayv1.HTTPProtocolType, 80, nil))
	gw.Generation = 7

	condition := gateway.GatewayAcceptedCondition(gw, gateway.ValidateListeners(gw))
	assert.Equal(t, int64(7), condition.ObservedGeneration)
}

// Recomputing the statuses of an unchanged Gateway must produce identical
// values, or every reconcile would write status and re-trigger itself.
func TestListenerStatusesAreStable(t *testing.T) {
	gw := gatewayWith(
		listener("http", gatewayv1.HTTPProtocolType, 80, nil),
		listener("https", gatewayv1.HTTPSProtocolType, 443, nil),
	)

	assert.Equal(t, gateway.ValidateListeners(gw), gateway.ValidateListeners(gw))
}

func gatewayWith(listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw"},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "class", Listeners: listeners},
	}
}

func listener(name string, protocol gatewayv1.ProtocolType, port gatewayv1.PortNumber, mutate func(*gatewayv1.Listener)) gatewayv1.Listener {
	l := gatewayv1.Listener{
		Name:     gatewayv1.SectionName(name),
		Protocol: protocol,
		Port:     port,
	}
	if mutate != nil {
		mutate(&l)
	}
	return l
}

func condOf(t *testing.T, status gatewayv1.ListenerStatus, conditionType gatewayv1.ListenerConditionType) *metav1.Condition {
	t.Helper()
	for i := range status.Conditions {
		if status.Conditions[i].Type == string(conditionType) {
			return &status.Conditions[i]
		}
	}
	t.Fatalf("listener %q has no %s condition: %v", status.Name, conditionType, status.Conditions)
	return nil
}

func ptrTo[T any](v T) *T {
	return &v
}

func TestTransitionTimesArePreservedWhenStatusIsUnchanged(t *testing.T) {
	gw := gatewayWith(listener("http", gatewayv1.HTTPProtocolType, 80, nil))
	first := gateway.ValidateListeners(gw)
	earlier := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	gateway.StampListenerTransitionTimes(first, nil, earlier)

	second := gateway.ValidateListeners(gw)
	gateway.StampListenerTransitionTimes(second, first, metav1.Now())

	assert.Equal(t, first, second, "an unchanged status must keep its transition time, or every reconcile rewrites it")
}

func TestTransitionTimeAdvancesWhenStatusChanges(t *testing.T) {
	rejected := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	previous := []gatewayv1.ListenerStatus{{
		Name: "http",
		Conditions: []metav1.Condition{
			{Type: string(gatewayv1.ListenerConditionAccepted), Status: metav1.ConditionTrue, Reason: string(gatewayv1.ListenerReasonAccepted), LastTransitionTime: rejected},
		},
	}}

	now := metav1.Now()
	next := []gatewayv1.ListenerStatus{{
		Name: "http",
		Conditions: []metav1.Condition{
			{Type: string(gatewayv1.ListenerConditionAccepted), Status: metav1.ConditionFalse, Reason: string(gatewayv1.ListenerReasonUnsupportedProtocol)},
		},
	}}
	gateway.StampListenerTransitionTimes(next, previous, now)

	assert.Equal(t, now, next[0].Conditions[0].LastTransitionTime,
		"a status change must record a new transition time")
}
