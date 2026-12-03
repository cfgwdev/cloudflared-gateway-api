package gateway

import (
	"context"
	"fmt"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/controller"
	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TunnelIDAnnotation records the tunnel id on the Gateway, so teardown and later
// reconciles read it instead of listing tunnels by name on every pass.
const TunnelIDAnnotation = "cfgw.dev/tunnel-id"

// proxyPort is the port the per-Gateway proxy listens on.
const proxyPort = 8080

// ProxyServiceFQDN is the in-cluster target the tunnel sends every request to.
func ProxyServiceFQDN(gw *gatewayv1.Gateway, clusterDomain string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", ProxyName(gw), gw.Namespace, clusterDomain, proxyPort)
}

// provision brings the per-Gateway data plane up: one tunnel, its connector and
// the catch-all that points the tunnel at the proxy. Every step is idempotent, so
// it runs on each reconcile.
func (r *GatewayReconciler) provision(ctx context.Context, gw *gatewayv1.Gateway) error {
	logger := ctrl.LoggerFrom(ctx)

	tunnel := TunnelRef{Name: TunnelName(gw)}
	tunnelID, err := r.Provisioner.EnsureTunnel(ctx, tunnel.Name)
	if err != nil {
		return errors.Wrapf(err, "ensure tunnel %s", tunnel.Name)
	}
	tunnel.ID = tunnelID

	if gw.Annotations[TunnelIDAnnotation] != tunnelID {
		if gw.Annotations == nil {
			gw.Annotations = map[string]string{}
		}
		gw.Annotations[TunnelIDAnnotation] = tunnelID
		if err := r.Update(ctx, gw); err != nil {
			return errors.Wrap(err, "record tunnel id on the gateway")
		}
	}

	token, err := r.Provisioner.TunnelToken(ctx, tunnel)
	if err != nil {
		return errors.Wrap(err, "fetch tunnel token")
	}

	if err := controller.CreateOrUpdateCloudflaredWithToken(ctx, r.Client, gw.Namespace, token, r.connectorConfig(gw)); err != nil {
		return errors.Wrap(err, "reconcile cloudflared connector")
	}

	if err := r.Provisioner.SetCatchAll(ctx, tunnel, ProxyServiceFQDN(gw, r.ClusterDomain)); err != nil {
		return errors.Wrap(err, "set tunnel catch-all")
	}

	logger.V(1).Info("gateway data plane provisioned", "namespace", gw.Namespace, "name", gw.Name, "tunnel-id", tunnelID)
	return nil
}

// teardown removes the remote state of gw. DNS goes first: a tunnel deletion
// leaves the records behind, and a failure at either step keeps the finalizer so
// the whole teardown is retried instead of leaking.
func (r *GatewayReconciler) teardown(ctx context.Context, gw *gatewayv1.Gateway) error {
	tunnel := TunnelRef{
		Name: TunnelName(gw),
		ID:   gw.Annotations[TunnelIDAnnotation],
	}

	if err := r.Provisioner.DeleteDNS(ctx, tunnel, GatewayHostnames(gw)); err != nil {
		return errors.Wrap(err, "delete gateway DNS records")
	}
	if err := r.Provisioner.DeleteTunnel(ctx, tunnel.Name); err != nil {
		return errors.Wrapf(err, "delete tunnel %s", tunnel.Name)
	}
	return nil
}

// GatewayHostnames are the DNS names this Gateway owns. The address hostname is
// added by the provisioning of the address itself.
func GatewayHostnames(gw *gatewayv1.Gateway) []string {
	var hostnames []string
	for i := range gw.Status.Addresses {
		if gw.Status.Addresses[i].Type == nil || *gw.Status.Addresses[i].Type == gatewayv1.HostnameAddressType {
			hostnames = append(hostnames, gw.Status.Addresses[i].Value)
		}
	}
	return hostnames
}

func (r *GatewayReconciler) connectorConfig(gw *gatewayv1.Gateway) controller.CloudflaredConfig {
	return controller.CloudflaredConfig{
		Name:            ConnectorName(gw),
		TokenSecretName: TokenSecretName(gw),
		Selector:        GatewayLabels(gw),
		Image:           r.CloudflaredImage,
		ImagePullPolicy: r.CloudflaredImagePullPolicy,
		Replicas:        r.CloudflaredReplicas,
		Protocol:        r.CloudflaredProtocol,
		ExtraArgs:       r.CloudflaredExtraArgs,
		Owner:           gatewayOwnerReference(gw),
	}
}

// gatewayOwnerReference ties the in-cluster data plane to the Gateway, so
// Kubernetes garbage collection removes it with the Gateway. Remote Cloudflare
// state needs the finalizer instead: owner references cannot reach it.
func gatewayOwnerReference(gw *gatewayv1.Gateway) *metav1.OwnerReference {
	return &metav1.OwnerReference{
		APIVersion:         gatewayv1.GroupVersion.String(),
		Kind:               "Gateway",
		Name:               gw.Name,
		UID:                gw.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}
