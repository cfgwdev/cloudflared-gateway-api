package gateway_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The controller writes the finalizer and the tunnel id on the Gateway object
// itself, so it needs update and patch on gateways, not only on
// gateways/status. Without them every claimed Gateway fails on its first
// reconcile and nothing is ever provisioned.
func TestShippedRBACAllowsGatewayWrites(t *testing.T) {
	for _, path := range []string{
		"../../helm/cfgw-gateway-controller/templates/clusterrole.yaml",
		"../../hack/dev/deployment.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(path)
			require.NoError(t, err)

			granted := verbsOf(t, string(body), "gateways")
			for _, verb := range []string{"get", "list", "watch", "update", "patch"} {
				assert.Contains(t, granted, verb, "the gateways rule must grant %q", verb)
			}
		})
	}
}

// The install identity comes from the kube-system namespace UID, so the shipped
// RBAC has to let the controller read it.
func TestShippedRBACAllowsReadingTheClusterIdentity(t *testing.T) {
	body, err := os.ReadFile("../../helm/cfgw-gateway-controller/templates/clusterrole.yaml")
	require.NoError(t, err)

	assert.Contains(t, verbsOf(t, string(body), "namespaces"), "get")
}

// The route reconciler writes httproutes/status and reads httproutes,
// referencegrants and namespaces. A missing verb here is a 403 the cached client
// turns into a silently empty list, or a reconcile that can never report.
func TestShippedRBACAllowsRouteStatusWrites(t *testing.T) {
	expected := map[string][]string{
		"httproutes":        {"get", "list", "watch"},
		"httproutes/status": {"update", "patch"},
		"referencegrants":   {"get", "list", "watch"},
		"namespaces":        {"get", "list", "watch"},
	}

	for _, path := range []string{
		"../../helm/cfgw-gateway-controller/templates/clusterrole.yaml",
		"../../hack/dev/deployment.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(path)
			require.NoError(t, err)

			for resource, verbs := range expected {
				granted := verbsOf(t, string(body), resource)
				for _, verb := range verbs {
					assert.Contains(t, granted, verb, "the %s rule must grant %q", resource, verb)
				}
			}
		})
	}
}

// The controller writes one RouteTable per Gateway, and the proxy watches it, so
// the controller role needs write verbs on routetables. A missing rule here means
// the compiled table is never created and the data plane serves 404 for
// everything.
func TestShippedRBACAllowsRouteTableWrites(t *testing.T) {
	for _, path := range []string{
		"../../helm/cfgw-gateway-controller/templates/clusterrole.yaml",
		"../../hack/dev/deployment.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(path)
			require.NoError(t, err)

			granted := verbsOf(t, string(body), "routetables")
			for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
				assert.Contains(t, granted, verb, "the routetables rule must grant %q", verb)
			}
		})
	}
}

// The controller creates a ServiceAccount and a RoleBinding per Gateway for its
// proxy, so it needs write verbs on both; a read-only grant leaves the proxy pod
// with no identity and the Deployment never becomes Ready.
func TestShippedRBACAllowsProxyIdentityWrites(t *testing.T) {
	for _, path := range []string{
		"../../helm/cfgw-gateway-controller/templates/clusterrole.yaml",
		"../../hack/dev/deployment.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(path)
			require.NoError(t, err)

			for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
				assert.Contains(t, verbsOf(t, string(body), "serviceaccounts"), verb, "the serviceaccounts rule must grant %q", verb)
				assert.Contains(t, verbsOf(t, string(body), "rolebindings"), verb, "the rolebindings rule must grant %q", verb)
			}
		})
	}
}

// The proxy runs as its own ServiceAccount, so the read grant it needs must live
// in a dedicated ClusterRole rather than in the controller's role.
func TestChartShipsProxyClusterRole(t *testing.T) {
	body, err := os.ReadFile("../../helm/cfgw-gateway-controller/templates/proxy-clusterrole.yaml")
	require.NoError(t, err, "the proxy ClusterRole the RoleBindings point at must ship with the chart")

	assert.Contains(t, string(body), "name: cfgw-proxy", "the RoleBindings reference this name")
	verbs := verbsOf(t, string(body), "routetables")
	for _, verb := range []string{"get", "list", "watch"} {
		assert.Contains(t, verbs, verb)
	}
	for _, verb := range []string{"create", "update", "patch", "delete", "*"} {
		assert.NotContains(t, verbs, verb, "the proxy may only read the table it serves")
	}
}

// The AccessPolicy reconciler writes the finalizer (a normal update) and the
// status conditions. Read-only grants would leave every policy unclaimed and its
// Access app unprogrammed; create and delete are deliberately NOT granted
// because the policies are user-authored.
func TestShippedRBACAllowsAccessPolicyReconciliation(t *testing.T) {
	expected := map[string][]string{
		"accesspolicies":        {"get", "list", "watch", "update", "patch"},
		"accesspolicies/status": {"update", "patch"},
	}

	for _, path := range []string{
		"../../helm/cfgw-gateway-controller/templates/clusterrole.yaml",
		"../../hack/dev/deployment.yaml",
		"../../hack/dev/deployment.gateway.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			body, err := os.ReadFile(path)
			require.NoError(t, err)

			for resource, verbs := range expected {
				granted := verbsOf(t, string(body), resource)
				for _, verb := range verbs {
					assert.Contains(t, granted, verb, "the %s rule must grant %q", resource, verb)
				}
				for _, verb := range []string{"create", "delete"} {
					assert.NotContains(t, granted, verb, "the %s rule must not grant %q", resource, verb)
				}
			}
		})
	}
}

// verbsOf returns the verbs granted on resource by the rule that names it. The
// files are Helm templates, so they are scanned rather than parsed.
func verbsOf(t *testing.T, body string, resource string) map[string]bool {
	t.Helper()

	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "- "+resource {
			continue
		}
		// The rule ends at the next apiGroups entry or the end of the document.
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if strings.Contains(lines[j], "- apiGroups:") {
				end = j
				break
			}
		}
		verbs := map[string]bool{}
		for _, ruleLine := range lines[i:end] {
			trimmed := strings.TrimSpace(ruleLine)
			if strings.HasPrefix(trimmed, "- ") {
				verbs[strings.TrimPrefix(trimmed, "- ")] = true
			}
		}
		return verbs
	}

	t.Fatalf("no rule for %q", resource)
	return nil
}

// The proxy image is a controller flag with a development default, so the chart
// has to pass it: an install that never sets GatewayClassConfig.spec.proxyImage
// would otherwise pull a tag nothing publishes and every Gateway would answer 1033.
func TestChartPassesTheProxyImage(t *testing.T) {
	deployment, err := os.ReadFile("../../helm/cfgw-gateway-controller/templates/deployment.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(deployment), "--proxy-image={{ .Values.proxyImage }}")

	values, err := os.ReadFile("../../helm/cfgw-gateway-controller/values.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(values), "\nproxyImage:", "the key has to exist for the template to render")
}

// The Gateway creates a RoleBinding to a ClusterRole named cfgw-proxy. Only the
// chart shipped that role, so `make dev` produced a proxy whose informer was
// denied and whose /readyz never left 503.
func TestDevManifestShipsTheProxyClusterRole(t *testing.T) {
	role, err := os.ReadFile("../../hack/dev/proxy-clusterrole.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(role), "name: cfgw-proxy")
	assert.Contains(t, string(role), "routetables")
	assert.Contains(t, verbsOf(t, string(role), "routetables"), "watch")

	skaffold, err := os.ReadFile("../../skaffold.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(skaffold), "hack/dev/proxy-clusterrole.yaml",
		"an unlisted manifest is never applied by `make dev`")
}

// The dry-run switch is what makes the data plane testable without a Cloudflare
// account. Losing it silently turns the smoke script back into a dead end.
func TestChartExposesTheDryRunSwitch(t *testing.T) {
	values, err := os.ReadFile("../../helm/cfgw-gateway-controller/values.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(values), "dryRun:")

	deployment, err := os.ReadFile("../../helm/cfgw-gateway-controller/templates/deployment.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(deployment), "--cloudflare-dry-run")
}
