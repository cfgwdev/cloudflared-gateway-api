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

const (
	tunnelNamePrefix    = "cfgw-gw-"
	connectorNamePrefix = "cfgw-cloudflared-"
	proxyNamePrefix     = "cfgw-proxy-"
	tokenSecretPrefix   = "cfgw-token-"
)

// TunnelName is the Cloudflare tunnel name of gw. The namespace is part of it
// because tunnels live in the Cloudflare account, not in a namespace, so two
// Gateways with the same name in different namespaces must not collide.
func TunnelName(gw *gatewayv1.Gateway) string {
	return boundedName(tunnelNamePrefix+gw.Namespace+"-"+gw.Name, gw)
}

// ConnectorName is the name of the cloudflared Deployment serving gw.
func ConnectorName(gw *gatewayv1.Gateway) string {
	return boundedName(connectorNamePrefix+gw.Name, gw)
}

// ProxyName is the name of the proxy Deployment and Service serving gw.
func ProxyName(gw *gatewayv1.Gateway) string {
	return boundedName(proxyNamePrefix+gw.Name, gw)
}

// TokenSecretName is the name of the Secret holding the tunnel token of gw.
func TokenSecretName(gw *gatewayv1.Gateway) string {
	return boundedName(tokenSecretPrefix+gw.Name, gw)
}

// GatewayLabels are the labels carried by every object this controller creates
// for gw.
func GatewayLabels(gw *gatewayv1.Gateway) map[string]string {
	return map[string]string{
		LabelManagedBy:        ManagedByValue,
		LabelGatewayName:      gw.Name,
		LabelGatewayNamespace: gw.Namespace,
	}
}

// boundedName keeps a composed name inside the DNS-1123 label limit. A name
// that already fits is returned unchanged; a longer one is cut and given a
// stable hash of the Gateway identity as a suffix, so it stays valid (no
// trailing dash), stable across reconciles, and distinct from the name of any
// Gateway whose own name differs only past the cut.
func boundedName(name string, gw *gatewayv1.Gateway) string {
	if len(name) <= maxResourceNameLength {
		return name
	}

	sum := sha256.Sum256([]byte(gw.Namespace + "/" + gw.Name))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	head := strings.TrimRight(name[:maxResourceNameLength-len(suffix)], "-")
	return head + suffix
}
