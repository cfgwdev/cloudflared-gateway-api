package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	cloudflarecontroller "github.com/cfgwdev/cloudflared-gateway-api/pkg/cloudflare-controller"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/controller"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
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

	hostnames, err := ServedHostnames(ctx, r.Client, gw, strings.TrimSpace(config.Spec.BaseDomain))
	if err != nil {
		return "", err
	}
	if err := r.Provisioner.EnsureDNS(ctx, tunnel, hostnames); err != nil {
		// A hostname another tunnel owns, or one outside every zone this account
		// manages, leaves the Gateway itself healthy: its address was written, so
		// failing the whole provision would report a working Gateway as broken and
		// retry the same conflict forever.
		if !isUnpublishableHostname(err) {
			return "", errors.Wrapf(err, "publish DNS records for %s", strings.Join(hostnames, ", "))
		}
		r.warn(gw, "DNSConflict", err.Error())
		logger.Error(err, "left hostnames unpublished", "namespace", gw.Namespace, "name", gw.Name)
	}

	if err := r.ensureRouteTable(ctx, gw); err != nil {
		return "", err
	}

	logger.V(1).Info("gateway data plane provisioned", "namespace", gw.Namespace, "name", gw.Name, "tunnel-id", tunnelID, "address", address)
	return address, nil
}

// isUnpublishableHostname reports an error that concerns individual hostnames
// rather than the Gateway.
func isUnpublishableHostname(err error) bool {
	return errors.Is(err, cloudflarecontroller.ErrHostnameOwnedByAnotherTunnel) ||
		errors.Is(err, cloudflarecontroller.ErrHostnameOutsideManagedZones)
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

	if err := r.Provisioner.DeleteDNS(ctx, tunnel, r.teardownHostnames(ctx, gw)); err != nil {
		return errors.Wrap(err, "delete gateway DNS records")
	}
	if err := r.deleteRouteTable(ctx, gw); err != nil {
		return err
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

// ServedHostnames is every DNS name this Gateway publishes: its own address, plus
// the hostnames of each route that attaches to it and resolves. A route that
// attaches but cannot resolve a backend is excluded, because publishing its name
// would send traffic to a Gateway that cannot serve it.
func ServedHostnames(ctx context.Context, c client.Reader, gw *gatewayv1.Gateway, baseDomain string) ([]string, error) {
	var hostnames []string
	if strings.TrimSpace(baseDomain) != "" {
		hostnames = append(hostnames, GatewayAddressHostname(gw, baseDomain))
	}

	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes); err != nil {
		return nil, errors.Wrap(err, "list HTTPRoutes")
	}

	for i := range routes.Items {
		route := &routes.Items[i]
		refs := parentRefsToGateway(route, gw)
		if len(refs) == 0 {
			continue
		}

		routeNs, err := readNamespace(ctx, c, route.Namespace)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if !routeAcceptedOn(route, ref) || !routeResolvedOn(route, ref) {
				continue
			}
			for _, listener := range AttachedListeners(gw, route, routeNs, ref) {
				names, ok := IntersectingHostnames(listener, route)
				if !ok {
					continue
				}
				hostnames = append(hostnames, names...)
			}
		}
	}
	return dedupe(hostnames), nil
}

// routeResolvedOn reports whether the route's own status says every reference it
// makes could be resolved.
func routeResolvedOn(route *gatewayv1.HTTPRoute, ref *gatewayv1.ParentReference) bool {
	for i := range route.Status.Parents {
		parent := &route.Status.Parents[i]
		if parent.ControllerName != ControllerName || !sameParentRef(route, parent.ParentRef, *ref) {
			continue
		}
		condition := meta.FindStatusCondition(parent.Conditions, string(gatewayv1.RouteConditionResolvedRefs))
		return condition != nil && condition.Status == metav1.ConditionTrue
	}
	return false
}

// teardownHostnames is everything the Gateway may have published. Deletion is
// scoped to records this tunnel owns, so an over-broad list is safe, and a
// Gateway whose class configuration is already gone still deletes what its status
// remembers.
func (r *GatewayReconciler) teardownHostnames(ctx context.Context, gw *gatewayv1.Gateway) []string {
	hostnames := GatewayHostnames(gw)

	config, err := r.resolveClassConfig(ctx, gw)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(1).Info("unable to resolve the class configuration while tearing down, deleting the recorded hostnames only", "gateway", gw.Name, "error", err)
		return hostnames
	}

	served, err := ServedHostnames(ctx, r.Client, gw, strings.TrimSpace(config.Spec.BaseDomain))
	if err != nil {
		ctrl.LoggerFrom(ctx).V(1).Info("unable to recompute the served hostnames while tearing down", "gateway", gw.Name, "error", err)
		return hostnames
	}
	return dedupe(append(hostnames, served...))
}

// ensureRouteTable writes the compiled routing table the proxy of gw watches. It
// is owned by the Gateway, so a deleted Gateway takes it with it.
func (r *GatewayReconciler) ensureRouteTable(ctx context.Context, gw *gatewayv1.Gateway) error {
	spec, err := CompileRouteTable(ctx, r.Client, gw, r.ClusterDomain)
	if err != nil {
		return errors.Wrap(err, "compile route table")
	}

	table := &cfgwv1.RouteTable{ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: RouteTableName(gw)}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, table, func() error {
		table.Labels = GatewayLabels(gw)
		table.OwnerReferences = []metav1.OwnerReference{*gatewayOwnerReference(gw)}
		table.Spec = *spec
		return nil
	}); err != nil {
		return errors.Wrap(err, "write route table")
	}
	return nil
}

// deleteRouteTable removes the table of gw. The owner reference would collect it
// too, but only where a garbage collector runs; teardown leaves nothing behind.
func (r *GatewayReconciler) deleteRouteTable(ctx context.Context, gw *gatewayv1.Gateway) error {
	table := &cfgwv1.RouteTable{ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: RouteTableName(gw)}}
	if err := r.Delete(ctx, table); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrap(err, "delete route table")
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
	if err := r.ensureServiceAccount(ctx, ProxyServiceAccount(gw)); err != nil {
		return errors.Wrap(err, "reconcile proxy service account")
	}
	if err := r.ensureRoleBinding(ctx, ProxyRoleBinding(gw)); err != nil {
		return errors.Wrap(err, "reconcile proxy role binding")
	}
	if err := r.ensureService(ctx, ProxyService(gw)); err != nil {
		return errors.Wrap(err, "reconcile proxy service")
	}
	return nil
}

func (r *GatewayReconciler) ensureServiceAccount(ctx context.Context, desired *corev1.ServiceAccount) error {
	current := &corev1.ServiceAccount{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	return nil
}

func (r *GatewayReconciler) ensureRoleBinding(ctx context.Context, desired *rbacv1.RoleBinding) error {
	current := &rbacv1.RoleBinding{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	// RoleRef is immutable, so a changed reference means the object has to be
	// recreated; only the subject list is mutable.
	if equality.Semantic.DeepEqual(current.Subjects, desired.Subjects) {
		return nil
	}
	current.Subjects = desired.Subjects
	return r.Update(ctx, current)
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
