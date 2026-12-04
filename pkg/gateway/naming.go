package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// maxResourceNameLength is the longest name a Kubernetes object may carry: the
// name must be a DNS-1123 label, and a label is capped at 63 characters.
const maxResourceNameLength = 63

// Label keys stamped on every in-cluster object this controller creates for a
// Gateway, so two per-Gateway data planes are distinguishable and a selector
// never has to re-derive names.
const (
	LabelManagedBy        = "app.kubernetes.io/managed-by"
	LabelGatewayName      = "cfgw.dev/gateway-name"
	LabelGatewayNamespace = "cfgw.dev/gateway-namespace"
	LabelRole             = "cfgw.dev/role"
)

// ManagedByValue is the label value identifying this controller. It cannot be
// ControllerName: a label value may not contain a slash.
const ManagedByValue = "cfgw-controller"

// clusterTag scopes every remote name to one installation. Two clusters sharing
// a Cloudflare account must never see each other's tunnels as orphaned.
var clusterTag = "000000"

// SetClusterIdentity pins the identity used in tunnel names. It is called once at
// startup, before any reconciler runs: the tag it derives is what the orphan
// sweep filters on, so a sweep can only ever delete its own cluster's tunnels.
func SetClusterIdentity(identity string) {
	sum := sha256.Sum256([]byte(identity))
	clusterTag = hex.EncodeToString(sum[:])[:6]
}

// TunnelNamePrefix is the name prefix every tunnel of this installation carries.
func TunnelNamePrefix() string { return tunnelNamePrefix + clusterTag + "-" }

const (
	tunnelNamePrefix     = "cfgw-gw-"
	connectorNamePrefix  = "cfgw-cloudflared-"
	proxyNamePrefix      = "cfgw-proxy-"
	routeTableNamePrefix = "cfgw-routes-"
	tokenSecretPrefix    = "cfgw-token-"
)

// TunnelName is the Cloudflare tunnel name of gw. The namespace is part of it
// because tunnels live in the Cloudflare account, not in a namespace. Namespace
// and name are joined by "-", which is legal inside both, so the identity hash is
// what keeps "team-a/edge" and "team/a-edge" apart.
func TunnelName(gw *gatewayv1.Gateway) string {
	return withIdentityHash(TunnelNamePrefix()+gw.Namespace+"-"+gw.Name, gw)
}

// ConnectorName is the name of the cloudflared Deployment serving gw.
func ConnectorName(gw *gatewayv1.Gateway) string {
	return plainName(connectorNamePrefix, gw.Name, gw)
}

// ProxyName is the name of the proxy Deployment and Service serving gw.
func ProxyName(gw *gatewayv1.Gateway) string {
	return plainName(proxyNamePrefix, gw.Name, gw)
}

// TokenSecretName is the name of the Secret holding the tunnel token of gw.
func TokenSecretName(gw *gatewayv1.Gateway) string {
	return plainName(tokenSecretPrefix, gw.Name, gw)
}

// RouteTableName is the name of the routing table the proxy of gw watches. It is
// derived from the Gateway exactly like the other per-Gateway objects, so two
// Gateways can never share one table.
func RouteTableName(gw *gatewayv1.Gateway) string {
	return plainName(routeTableNamePrefix, gw.Name, gw)
}

// GatewayLabels are the labels carried by every object this controller creates
// for gw.
func GatewayLabels(gw *gatewayv1.Gateway) map[string]string {
	return map[string]string{
		LabelManagedBy:        ManagedByValue,
		LabelGatewayName:      boundedLabelValue(gw.Name),
		LabelGatewayNamespace: boundedLabelValue(gw.Namespace),
	}
}

// plainName keeps the readable form when it is already a valid, short label, and
// falls back to the hashed form when sanitising or truncation could otherwise let
// two Gateways collide. Two Gateways whose names differ only past the cut, or
// one whose dot becomes a dash, must never share an object.
func plainName(prefix, subject string, gw *gatewayv1.Gateway) string {
	name := prefix + subject
	if sanitized := prefix + sanitizeLabel(subject); sanitized == name && len(name) <= maxResourceNameLength {
		return name
	}
	return withIdentityHash(name, gw)
}

// withIdentityHash appends the stable identity fingerprint, cutting the readable
// part so the whole stays a DNS-1123 label.
func withIdentityHash(name string, gw *gatewayv1.Gateway) string {
	suffix := "-" + identityHash(gw)
	head := sanitizeLabel(name)
	if len(head) > maxResourceNameLength-len(suffix) {
		head = strings.TrimRight(head[:maxResourceNameLength-len(suffix)], "-")
	}
	return head + suffix
}

// identityHash is the stable fingerprint of a Gateway identity, safe as both a
// name suffix and a DNS label component.
func identityHash(gw *gatewayv1.Gateway) string {
	sum := sha256.Sum256([]byte(gw.Namespace + "/" + gw.Name))
	return hex.EncodeToString(sum[:])[:8]
}

// sanitizeLabel lowercases name and replaces everything that is not allowed in a
// DNS-1123 label with a dash. A Gateway name is a DNS-1123 subdomain, so it may
// contain dots; a Deployment, Service or Secret name may not.
func sanitizeLabel(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// boundedLabelValue keeps a label value inside its 63-character limit, which is
// shorter than the 253 characters a Gateway name may have.
func boundedLabelValue(value string) string {
	if len(value) <= maxResourceNameLength {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	head := strings.TrimRight(value[:maxResourceNameLength-9], "-.")
	return head + "-" + hex.EncodeToString(sum[:])[:8]
}
