# GatewayClassConfig

**Group/Version/Kind:** `cfgw.dev/v1alpha1`, `GatewayClassConfig` · **Scope:** Cluster
**Source:** `apis/v1alpha1/gatewayclassconfig_types.go`

Controller-specific configuration for a `GatewayClass`. A GatewayClass references
one of these (via its `parametersRef`) to declare the DNS zone the controller
manages for that class's Gateways and to override the data-plane proxy image and
replica count.

## Spec

| Field | Type | Notes |
|-------|------|-------|
| `baseDomain` | `string` | **Required.** DNS zone this controller manages for the Gateways using the referring GatewayClass. |
| `proxyImage` | `string` | Override the per-Gateway proxy image for this class. Empty uses the controller default. |
| `proxyReplicas` | `*int32` | Override the proxy replica count. Unset uses the controller default. |

## Example

```yaml
apiVersion: cfgw.dev/v1alpha1
kind: GatewayClassConfig
metadata:
  name: cfgw
spec:
  baseDomain: example.com
  proxyReplicas: 2
```

Referenced from a GatewayClass:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: cfgw
spec:
  controllerName: cfgw.dev/controller
  parametersRef:
    group: cfgw.dev
    kind: GatewayClassConfig
    name: cfgw
```
