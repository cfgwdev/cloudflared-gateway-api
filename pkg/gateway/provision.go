package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/controller"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TunnelIDAnnotation records the tunnel id on the Gateway, so teardown and later
// reconciles read it instead of listing tunnels by name on every pass.
const TunnelIDAnnotation = "cfgw.dev/tunnel-id"

// baseDomainRetryInterval is how long a Gateway waits before the controller looks
// again for the zone its address needs. It is a poll rather than a watch because
// the missing piece is two hops away: a GatewayClassConfig referenced by the
// Gateway's GatewayClass.
const baseDomainRetryInterval = 30 * time.Second

// ErrNoBaseDomain reports that the Gateway's class chain gives no usable address
// zone. It is a status condition, not a retryable failure.
var ErrNoBaseDomain = errors.New("no usable base domain")

// ProxyServiceFQDN is the in-cluster target the tunnel sends every request to.
func ProxyServiceFQDN(gw *gatewayv1.Gateway, clusterDomain string) string {
	return fmt.Sprintf("http://%s.%s.svc.%s:%d", ProxyName(gw), gw.Namespace, clusterDomain, proxyPort)
}

// resolveClassConfig follows Gateway -> GatewayClass -> parametersRef ->
// GatewayClassConfig and returns the configuration the data plane is built from.
func (r *GatewayReconciler) resolveClassConfig(ctx context.Context, gw *gatewayv1.Gateway) (*cfgwv1.GatewayClassConfig, error) {
	gc := &gatewayv1.GatewayClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: string(gw.Spec.GatewayClassName)}, gc); err != nil {
		return nil, errors.Wrapf(err, "get GatewayClass %q", gw.Spec.GatewayClassName)
	}

	ref := gc.Spec.ParametersRef
	if ref == nil {
		return nil, fmt.Errorf("%w: GatewayClass %q has no parametersRef, so the address zone is unknown", ErrNoBaseDomain, gc.Name)
	}
	if string(ref.Group) != cfgwv1.GroupVersion.Group || string(ref.Kind) != parametersKind {
		return nil, fmt.Errorf("%w: GatewayClass %q parametersRef must be %s/%s, got %s/%s",
			ErrNoBaseDomain, gc.Name, cfgwv1.GroupVersion.Group, parametersKind, ref.Group, ref.Kind)
	}

	config := &cfgwv1.GatewayClassConfig{}
	if err := r.Get(ctx, client.ObjectKey{Name: ref.Name}, config); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: GatewayClassConfig %q not found", ErrNoBaseDomain, ref.Name)
		}
		return nil, errors.Wrapf(err, "get GatewayClassConfig %q", ref.Name)
	}
	if strings.TrimSpace(config.Spec.BaseDomain) == "" {
		return nil, fmt.Errorf("%w: GatewayClassConfig %q has an empty spec.baseDomain", ErrNoBaseDomain, ref.Name)
	}
	return config, nil
}

// baseDomainOf resolves the base domain of gc, returning "" when the class has no
// usable configuration. Callers that only want to know which hostnames exist
// treat that as "nothing to derive", never as a failure.
func baseDomainOf(ctx context.Context, reader client.Reader, gc *gatewayv1.GatewayClass) (string, error) {
	ref := gc.Spec.ParametersRef
	if ref == nil || string(ref.Group) != cfgwv1.GroupVersion.Group || string(ref.Kind) != parametersKind {
		return "", nil
	}

	config := &cfgwv1.GatewayClassConfig{}
	if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, config); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", errors.Wrapf(err, "get GatewayClassConfig %q", ref.Name)
	}
	return strings.TrimSpace(config.Spec.BaseDomain), nil
}

// provision brings the per-Gateway data plane up and returns the address the
// Gateway is reachable at. Every step is idempotent, so it runs on each
// reconcile.
func (r *GatewayReconciler) provision(ctx context.Context, gw *gatewayv1.Gateway) (string, error) {
	logger := ctrl.LoggerFrom(ctx)

	config, err := r.resolveClassConfig(ctx, gw)
	if err != nil {
		return "", err
	}
	address := GatewayAddressHostname(gw, strings.TrimSpace(config.Spec.BaseDomain))

	// The tunnel id is recorded on the Gateway, so the steady state costs no
	// name lookup: a full ListTunnels on every Deployment event would burn the
	// API budget for nothing.
	tunnel := TunnelRef{Name: TunnelName(gw), ID: gw.Annotations[TunnelIDAnnotation]}
	tunnelID := tunnel.ID
	if tunnelID == "" {
		tunnelID, err = r.Provisioner.EnsureTunnel(ctx, tunnel.Name)
		if err != nil {
			return "", errors.Wrapf(err, "ensure tunnel %s", tunnel.Name)
		}
		tunnel.ID = tunnelID
	}

	if gw.Annotations[TunnelIDAnnotation] != tunnelID {
		if gw.Annotations == nil {
			gw.Annotations = map[string]string{}
		}
		gw.Annotations[TunnelIDAnnotation] = tunnelID
		if err := r.Update(ctx, gw); err != nil {
			return "", errors.Wrap(err, "record tunnel id on the gateway")
		}
	}

	token, err := r.Provisioner.TunnelToken(ctx, tunnel)
	if err != nil {
		// A recorded id that no longer resolves means the tunnel was deleted
		// outside the controller. Forget it so the next reconcile rebuilds.
		r.forgetTunnelID(ctx, gw)
		return "", errors.Wrap(err, "fetch tunnel token")
	}

	if err := controller.CreateOrUpdateCloudflaredWithToken(ctx, r.Client, gw.Namespace, token, r.connectorConfig(gw)); err != nil {
		return "", errors.Wrap(err, "reconcile cloudflared connector")
	}

	if err := r.ensureProxy(ctx, gw, config); err != nil {
		return "", err
	}

	if err := r.Provisioner.SetCatchAll(ctx, tunnel, ProxyServiceFQDN(gw, r.ClusterDomain)); err != nil {
		return "", errors.Wrap(err, "set tunnel catch-all")
	}

	if err := r.Provisioner.EnsureDNS(ctx, tunnel, []string{address}); err != nil {
		return "", errors.Wrapf(err, "publish DNS record for %s", address)
	}

	logger.V(1).Info("gateway data plane provisioned", "namespace", gw.Namespace, "name", gw.Name, "tunnel-id", tunnelID, "address", address)
	return address, nil
}

// teardown removes the remote state of gw. DNS goes first: a tunnel deletion
// leaves the records behind, and a failure at any step keeps the finalizer so the
// whole teardown is retried instead of leaking.
func (r *GatewayReconciler) teardown(ctx context.Context, gw *gatewayv1.Gateway) error {
	logger := ctrl.LoggerFrom(ctx)
	tunnel := TunnelRef{
		Name: TunnelName(gw),
		ID:   gw.Annotations[TunnelIDAnnotation],
	}

	if err := r.Provisioner.DeleteDNS(ctx, tunnel, GatewayHostnames(gw)); err != nil {
		return errors.Wrap(err, "delete gateway DNS records")
	}

	// Cloudflare refuses to delete a tunnel that still holds connections, and
	// the connector Deployment is what holds them. Stop it, then let the retry
	// that follows a failed deletion find the connections gone.
	if err := r.stopConnector(ctx, gw); err != nil {
		return err
	}
	if err := r.Provisioner.CleanupTunnelConnections(ctx, tunnel); err != nil {
		logger.V(1).Info("unable to clean up tunnel connections, retrying", "tunnel-name", tunnel.Name, "error", err)
	}
	if err := r.Provisioner.DeleteTunnel(ctx, tunnel.Name); err != nil {
		return errors.Wrapf(err, "delete tunnel %s", tunnel.Name)
	}
	return nil
}

// forgetTunnelID drops the recorded tunnel id, so a tunnel deleted behind the
// controller's back is recreated instead of failing every later call.
func (r *GatewayReconciler) forgetTunnelID(ctx context.Context, gw *gatewayv1.Gateway) {
	if gw.Annotations[TunnelIDAnnotation] == "" {
		return
	}
	delete(gw.Annotations, TunnelIDAnnotation)
	if err := r.Update(ctx, gw); err != nil {
		ctrl.LoggerFrom(ctx).V(1).Info("unable to forget tunnel id", "namespace", gw.Namespace, "name", gw.Name, "error", err)
	}
}

// stopConnector deletes the cloudflared Deployment of gw. The Deployment, its
// ReplicaSet and its pods are all owned by the Gateway, so Kubernetes would
// remove them anyway — but only after the finalizer is released, which is too
// late for a tunnel that cannot be deleted while a connector is attached.
func (r *GatewayReconciler) stopConnector(ctx context.Context, gw *gatewayv1.Gateway) error {
	connector := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: ConnectorName(gw)}}
	if err := r.Delete(ctx, connector); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrap(err, "stop cloudflared connector")
	}
	return nil
}

// GatewayHostnames are the DNS names this Gateway owns, which is exactly what was
// published in its status.
func GatewayHostnames(gw *gatewayv1.Gateway) []string {
	var hostnames []string
	for i := range gw.Status.Addresses {
		if gw.Status.Addresses[i].Type == nil || *gw.Status.Addresses[i].Type == gatewayv1.HostnameAddressType {
			hostnames = append(hostnames, gw.Status.Addresses[i].Value)
		}
	}
	return hostnames
}

func (r *GatewayReconciler) ensureProxy(ctx context.Context, gw *gatewayv1.Gateway, config *cfgwv1.GatewayClassConfig) error {
	image := r.DefaultProxyImage
	if config.Spec.ProxyImage != "" {
		image = config.Spec.ProxyImage
	}
	replicas := r.DefaultProxyReplicas
	if config.Spec.ProxyReplicas != nil {
		replicas = *config.Spec.ProxyReplicas
	}

	if err := r.ensureDeployment(ctx, ProxyDeployment(gw, image, replicas)); err != nil {
		return errors.Wrap(err, "reconcile proxy deployment")
	}
	if err := r.ensureService(ctx, ProxyService(gw)); err != nil {
		return errors.Wrap(err, "reconcile proxy service")
	}
	return nil
}

func (r *GatewayReconciler) connectorConfig(gw *gatewayv1.Gateway) controller.CloudflaredConfig {
	return controller.CloudflaredConfig{
		Name:              ConnectorName(gw),
		TokenSecretName:   TokenSecretName(gw),
		Selector:          ConnectorLabels(gw),
		Image:             r.CloudflaredImage,
		ImagePullPolicy:   r.CloudflaredImagePullPolicy,
		Replicas:          r.CloudflaredReplicas,
		Protocol:          r.CloudflaredProtocol,
		ExtraArgs:         r.CloudflaredExtraArgs,
		Customization:     r.CloudflaredCustomization,
		CustomizationHash: r.CloudflaredCustomizationHash,
		Owner:             gatewayOwnerReference(gw),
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

// ensureDeployment creates desired, or updates an existing one when its spec or
// labels drifted. An unchanged Deployment is not rewritten, so a reconcile that
// found nothing to do does not roll the pods.
func (r *GatewayReconciler) ensureDeployment(ctx context.Context, desired *appsv1.Deployment) error {
	current := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(current.Spec, desired.Spec) && equality.Semantic.DeepEqual(current.Labels, desired.Labels) {
		return nil
	}
	current.Spec = desired.Spec
	current.Labels = desired.Labels
	return r.Update(ctx, current)
}

func (r *GatewayReconciler) ensureService(ctx context.Context, desired *corev1.Service) error {
	current := &corev1.Service{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	// ClusterIP is assigned by the API server, so only the fields this
	// controller owns are overwritten.
	if equality.Semantic.DeepEqual(current.Spec.Ports, desired.Spec.Ports) &&
		equality.Semantic.DeepEqual(current.Spec.Selector, desired.Spec.Selector) &&
		equality.Semantic.DeepEqual(current.Labels, desired.Labels) {
		return nil
	}
	current.Spec.Ports = desired.Spec.Ports
	current.Spec.Selector = desired.Spec.Selector
	current.Labels = desired.Labels
	return r.Update(ctx, current)
}
