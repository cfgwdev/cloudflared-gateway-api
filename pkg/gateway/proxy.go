package gateway

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// proxyPort is the port the per-Gateway proxy listens on, and the port the
// tunnel's catch-all points at.
const proxyPort = 8080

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

// ProxyDeployment is the skeleton data plane of gw: the container is the proxy
// image, and its routing table arrives in a later plan. It is owned by the
// Gateway so garbage collection removes it with the Gateway.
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
					Containers: []corev1.Container{{
						Name:            "proxy",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Ports: []corev1.ContainerPort{{
							Name:          "http",
							ContainerPort: proxyPort,
							Protocol:      corev1.ProtocolTCP,
						}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")},
							},
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")},
							},
						},
					}},
				},
			},
		},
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
