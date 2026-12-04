package gateway

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// supportedRouteKinds is what every listener of this implementation advertises.
// GRPCRoute and the L4 routes are separate, later paths.
var supportedRouteKinds = []gatewayv1.RouteGroupKind{
	{Group: ptr.To(gatewayv1.Group(gatewayv1.GroupName)), Kind: gatewayv1.Kind("HTTPRoute")},
}

// ValidateListeners computes the status of every listener of gw. It is a pure
// function of the spec so it can be recomputed on each reconcile and compared
// against the stored status without writing.
func ValidateListeners(gw *gatewayv1.Gateway) []gatewayv1.ListenerStatus {
	statuses := make([]gatewayv1.ListenerStatus, 0, len(gw.Spec.Listeners))
	for i := range gw.Spec.Listeners {
		statuses = append(statuses, validateListener(&gw.Spec.Listeners[i]))
	}
	return statuses
}

func validateListener(listener *gatewayv1.Listener) gatewayv1.ListenerStatus {
	status := gatewayv1.ListenerStatus{
		Name:           listener.Name,
		SupportedKinds: supportedRouteKinds,
		AttachedRoutes: 0,
		Conditions: []metav1.Condition{
			{
				Type:    string(gatewayv1.ListenerConditionConflicted),
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.ListenerReasonNoConflicts),
				Message: "No conflicts detected",
			},
			{
				Type:    string(gatewayv1.ListenerConditionAccepted),
				Status:  metav1.ConditionTrue,
				Reason:  string(gatewayv1.ListenerReasonAccepted),
				Message: "Listener accepted: HTTP and HTTPS listeners are served through the Cloudflare edge",
			},
			{
				Type:    string(gatewayv1.ListenerConditionResolvedRefs),
				Status:  metav1.ConditionTrue,
				Reason:  string(gatewayv1.ListenerReasonResolvedRefs),
				Message: resolvedRefsMessage(listener),
			},
			{
				Type:    string(gatewayv1.ListenerConditionProgrammed),
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.ListenerReasonPending),
				Message: "Waiting for the per-Gateway data plane to be provisioned",
			},
		},
	}

	if message, ok := unsupportedReason(listener); !ok {
		status.Conditions[1].Status = metav1.ConditionFalse
		status.Conditions[1].Reason = string(gatewayv1.ListenerReasonUnsupportedProtocol)
		status.Conditions[1].Message = message
	}

	return status
}

// unsupportedReason explains why a listener cannot be served. TLS terminates at
// the Cloudflare edge, so passthrough mode is impossible; the L4 protocols
// bypass the HTTP proxy and are a later phase.
func unsupportedReason(listener *gatewayv1.Listener) (string, bool) {
	if listener.TLS != nil && listener.TLS.Mode != nil && *listener.TLS.Mode == gatewayv1.TLSModePassthrough {
		return "TLS mode Passthrough is not supported: TLS terminates at the Cloudflare edge, which cannot forward an encrypted handshake", false
	}

	switch listener.Protocol {
	case gatewayv1.HTTPProtocolType, gatewayv1.HTTPSProtocolType:
		return "", true
	default:
		return fmt.Sprintf("Protocol %q is not supported: this controller serves HTTP and HTTPS listeners only", listener.Protocol), false
	}
}

func resolvedRefsMessage(listener *gatewayv1.Listener) string {
	if listener.Protocol == gatewayv1.HTTPSProtocolType && listener.TLS != nil && len(listener.TLS.CertificateRefs) > 0 {
		return "certificateRefs are ignored: certificates are managed by Cloudflare at the edge"
	}
	return "No reference to resolve"
}

// GatewayAcceptedCondition summarizes the listener statuses. Individual listener
// problems stay on the listener; the Gateway is rejected only when it can serve
// no listener at all.
func GatewayAcceptedCondition(gw *gatewayv1.Gateway, listeners []gatewayv1.ListenerStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:               string(gatewayv1.GatewayConditionAccepted),
		Status:             metav1.ConditionTrue,
		Reason:             string(gatewayv1.GatewayReasonAccepted),
		Message:            "Gateway accepted",
		ObservedGeneration: gw.Generation,
	}

	for i := range listeners {
		for j := range listeners[i].Conditions {
			c := &listeners[i].Conditions[j]
			if c.Type == string(gatewayv1.ListenerConditionAccepted) && c.Status == metav1.ConditionTrue {
				return condition
			}
		}
	}

	condition.Status = metav1.ConditionFalse
	condition.Reason = string(gatewayv1.GatewayReasonListenersNotValid)
	condition.Message = "No listener can be served: every listener was rejected, see the listener statuses"
	return condition
}

// SetAttachedRoutes writes the number of routes attached to each listener into
// its status. The count comes from CountAttachedRoutes, so the listener status
// reports what was actually accepted rather than what was declared.
func SetAttachedRoutes(statuses []gatewayv1.ListenerStatus, counts map[gatewayv1.SectionName]int32) {
	for i := range statuses {
		statuses[i].AttachedRoutes = counts[statuses[i].Name]
	}
}

// StampListenerTransitionTimes fills the required lastTransitionTime of every
// condition in next, reusing the time the same condition already had in
// previous when its status did not change. The Gateway API records a transition
// time per status change, and keeping it stable is also what makes an unchanged
// status compare equal instead of being rewritten on every reconcile.
func StampListenerTransitionTimes(next, previous []gatewayv1.ListenerStatus, now metav1.Time) {
	type conditionKey struct {
		listener  gatewayv1.SectionName
		condition string
		status    metav1.ConditionStatus
	}

	previousTimes := make(map[conditionKey]metav1.Time)
	for i := range previous {
		for j := range previous[i].Conditions {
			c := &previous[i].Conditions[j]
			if c.LastTransitionTime.IsZero() {
				continue
			}
			previousTimes[conditionKey{previous[i].Name, c.Type, c.Status}] = c.LastTransitionTime
		}
	}

	for i := range next {
		for j := range next[i].Conditions {
			c := &next[i].Conditions[j]
			if t, ok := previousTimes[conditionKey{next[i].Name, c.Type, c.Status}]; ok {
				c.LastTransitionTime = t
				continue
			}
			c.LastTransitionTime = now
		}
	}
}

// MarkProgrammed flips the listeners that were accepted to Programmed. The
// reconciler calls it once the data plane the listeners announce is actually up,
// so a listener never claims to serve traffic before the tunnel and proxy exist.
func MarkProgrammed(listeners []gatewayv1.ListenerStatus) {
	for i := range listeners {
		if !listenerAccepted(listeners[i]) {
			continue
		}
		for j := range listeners[i].Conditions {
			condition := &listeners[i].Conditions[j]
			if condition.Type != string(gatewayv1.ListenerConditionProgrammed) {
				continue
			}
			condition.Status = metav1.ConditionTrue
			condition.Reason = string(gatewayv1.ListenerReasonProgrammed)
			condition.Message = "Listener programmed: the Cloudflare tunnel, connector and proxy are running"
		}
	}
}

func listenerAccepted(status gatewayv1.ListenerStatus) bool {
	for i := range status.Conditions {
		condition := &status.Conditions[i]
		if condition.Type == string(gatewayv1.ListenerConditionAccepted) && condition.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// GatewayProgrammedCondition reports whether the data plane of gw is up. The
// reason distinguishes "waiting for configuration" from "waiting for a retry",
// which is what a user needs to tell a misconfiguration from an outage.
func GatewayProgrammedCondition(gw *gatewayv1.Gateway, reason gatewayv1.GatewayConditionReason, message string) metav1.Condition {
	status := metav1.ConditionFalse
	if reason == gatewayv1.GatewayReasonProgrammed {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{
		Type:               string(gatewayv1.GatewayConditionProgrammed),
		Status:             status,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: gw.Generation,
	}
}
