package gateway

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// proxyPort is the port the per-Gateway proxy listens on, and the port the
// tunnel's catch-all points at.
const proxyPort = 8080

// adminPort serves the proxy's probes and metrics. Readiness lives here rather
// than on proxyPort because proxyPort answers traffic, not health.
const adminPort = 8081

// ProxyClusterRoleName is the static ClusterRole a per-Gateway RoleBinding points
// at. It grants exactly the read the proxy needs on its own RouteTable, so the
// chart's controller permissions are never handed to a pod serving traffic.
const ProxyClusterRoleName = "cfgw-proxy"

// ConnectorLabels identify the cloudflared connector of gw.
func ConnectorLabels(gw *gatewayv1.Gateway) map[string]string {
	return withRole(GatewayLabels(gw), "connector")
}

// ProxyLabels identify the data-plane proxy of gw.
func ProxyLabels(gw *gatewayv1.Gateway) map[string]string {
	return withRole(GatewayLabels(gw), "proxy")
}

// withRole adds the component role, so the connector and the proxy of one
// Gateway stay distinguishable while sharing its identity labels.
func withRole(labels map[string]string, role string) map[string]string {
	labels[LabelRole] = role
	return labels
}

// ProxyDeployment runs the data-plane proxy of gw, told which RouteTable to
// serve. It is owned by the Gateway so garbage collection removes it with the
// Gateway.
func ProxyDeployment(gw *gatewayv1.Gateway, image string, replicas int32) *appsv1.Deployment {
	labels := ProxyLabels(gw)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ProxyName(gw),
			Namespace:       gw.Namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{*gatewayOwnerReference(gw)},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: ProxyName(gw),
					Containers: []corev1.Container{{
						Name:            "proxy",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Args: []string{
							"--route-table-namespace=" + gw.Namespace,
							"--route-table-name=" + RouteTableName(gw),
						},
						Ports: []corev1.ContainerPort{
							{
								Name:          "http",
								ContainerPort: proxyPort,
								Protocol:      corev1.ProtocolTCP,
							},
							{
								Name:          "admin",
								ContainerPort: adminPort,
								Protocol:      corev1.ProtocolTCP,
							},
						},
						// Readiness waits for a loaded table: a proxy that is up but
						// has nothing to serve answers 404 for every request, and
						// routing traffic to it is worse than not routing at all.
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/readyz",
									Port: intstr.FromString("admin"),
								},
							},
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/healthz",
									Port: intstr.FromString("admin"),
								},
							},
						},
					}},
				},
			},
		},
	}
}

// ProxyServiceAccount is the identity the proxy pod runs as. It is per Gateway
// because the RoleBinding that grants it is namespaced.
func ProxyServiceAccount(gw *gatewayv1.Gateway) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ProxyName(gw),
			Namespace:       gw.Namespace,
			Labels:          ProxyLabels(gw),
			OwnerReferences: []metav1.OwnerReference{*gatewayOwnerReference(gw)},
		},
	}
}

// ProxyRoleBinding binds the proxy identity to the static ClusterRole that lets
// it read its own RouteTable. It is namespaced, so it lives beside the Gateway.
func ProxyRoleBinding(gw *gatewayv1.Gateway) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ProxyName(gw),
			Namespace:       gw.Namespace,
			Labels:          ProxyLabels(gw),
			OwnerReferences: []metav1.OwnerReference{*gatewayOwnerReference(gw)},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     ProxyClusterRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      ProxyName(gw),
			Namespace: gw.Namespace,
		}},
	}
}

// ProxyService exposes the proxy to cloudflared inside the cluster.
func ProxyService(gw *gatewayv1.Gateway) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ProxyName(gw),
			Namespace:       gw.Namespace,
			Labels:          ProxyLabels(gw),
			OwnerReferences: []metav1.OwnerReference{*gatewayOwnerReference(gw)},
		},
		Spec: corev1.ServiceSpec{
			Selector: ProxyLabels(gw),
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Port:       proxyPort,
				TargetPort: intstr.FromString("http"),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// GatewayAddressHostname is the routable hostname published in
// status.addresses: unique per Gateway and namespace, inside the operator's zone.
// A name that needs sanitising or truncation falls back to the hashed form, so the
// label stays a valid DNS-1123 label whatever the Gateway is called.
func GatewayAddressHostname(gw *gatewayv1.Gateway, baseDomain string) string {
	label := plainName("", strings.ToLower(gw.Name)+"-"+strings.ToLower(gw.Namespace), gw)
	return fmt.Sprintf("%s.%s", label, strings.ToLower(baseDomain))
}
