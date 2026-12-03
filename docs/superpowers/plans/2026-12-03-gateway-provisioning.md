# Gateway Provisioning (Plan 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `Gateway` on this controller's `GatewayClass` validates its listeners, provisions a per-Gateway Cloudflare tunnel + cloudflared connector + data-plane proxy skeleton, publishes a routable hostname in `status.addresses`, reports `Accepted`/`Programmed`/listener conditions, and tears all of that remote + in-cluster state down on deletion via a finalizer.

**Architecture:** Plan 1 of five (design doc's decomposition: foundation → **provisioning** → HTTPRoute control plane → data-plane proxy → Access). It turns the accepted-GatewayClass skeleton from Plan 0 into real infrastructure: one `Gateway` ⇒ one tunnel (`cfgw-gw-<ns>-<name>`) + one cloudflared Deployment + one proxy Deployment/Service, all owner-referenced to the Gateway so in-cluster GC removes them, with a `cfgw.dev/finalizer` driving teardown of the *remote* Cloudflare state (tunnel + DNS) that GC cannot reach. The tunnel carries a single catch-all rule to the proxy; the proxy itself is a **skeleton** here (its routing/matching/filter logic is Plan 3), so Plan 1's tests are control-plane (envtest) plus in-cluster-object provisioning against a faked Cloudflare seam — the first meaningful real-edge run arrives in Plan 3.

**Tech Stack:** Go, sigs.k8s.io/controller-runtime v0.25.x, k8s.io/api v0.37.x, sigs.k8s.io/gateway-api v1.3.0, github.com/cloudflare/cloudflare-go v0.119.0, controller-gen, envtest.

**Spec:** `docs/design/gateway-api-controller.md` (with ADR 0001, ADR 0002). Plan 0: `docs/superpowers/plans/2026-12-03-gateway-api-foundation.md`.

## Global Constraints

- Module path `github.com/cfgwdev/cloudflared-gateway-api`; API group `cfgw.dev`, version `v1alpha1`.
- `ControllerName gatewayv1.GatewayController = "cfgw.dev/controller"` (already defined in `pkg/gateway`, Plan 0) — reuse, do not redefine.
- Finalizer: `cfgw.dev/finalizer` (on `Gateway` this plan; `HTTPRoute` in Plan 2).
- Per-Gateway tunnel name: `cfgw-gw-<namespace>-<name>`, deterministic, truncated to a valid identifier (see Review Focus). The resource is tracked by tunnel **id** once created, never re-looked-up by name on the hot path.
- DNS ownership TXT prefix `_cfgw_managed` (Plan 0); per-route/address CNAMEs are proxied records to the tunnel domain.
- Gateway address hostname: `<gateway-name>-<namespace>.<baseDomain>`, where `baseDomain` comes from the `GatewayClassConfig` the Gateway's `GatewayClass.spec.parametersRef` names.
- In-cluster per-Gateway objects (cloudflared Deployment/Secret, proxy Deployment/Service) live in the **Gateway's own namespace** and set the Gateway as `OwnerReference` — owner refs cannot cross namespaces, and this is what makes GC work. (Upstream put the connector in a fixed `--namespace`; that model is gone.)
- No new third-party runtime deps beyond what `go.mod` already pins. All Cloudflare access goes through one seam (Task 3) so envtest stays hermetic — no test may reach the real Cloudflare API.
- TLS terminates at the edge: `mode: Passthrough` is rejected; `certificateRefs` are ignored. No in-cluster listener certificates.

## Review Focus

- **Two Gateways in one namespace must not collide.** Connector/proxy/Secret object names, labels/selectors, and the tunnel name must each be unique per Gateway; a shared name would make two Gateways fight over one Deployment or tunnel. *(Task 3 & 4 tests.)*
- **A Gateway name that makes an identifier exceed its limit** (k8s object name / DNS-1123 label ≤ 63 chars; Cloudflare tunnel name) must be truncated deterministically (stable hash suffix), never produce an invalid or colliding name. *(Task 3 test: `naming` with a 60-char Gateway name.)*
- **Deleting a Gateway while Cloudflare is unreachable** must keep the finalizer and requeue — never remove the finalizer (which lets GC wipe the in-cluster objects) before the remote tunnel + DNS are confirmed gone. Remote teardown failure ⇒ Gateway stuck `Terminating`, retried; no silent leak. *(Task 3 test with a failing fake seam.)*
- **A Gateway whose resolved `GatewayClassConfig` has no usable `baseDomain`** must report `Programmed: False` with a stable reason and provision nothing into DNS — not crash, not CNAME into an empty zone. *(Task 4 test.)*
- **Reconcile must be idempotent under churn.** Repeated reconciles of an unchanged Gateway must not thrash tunnel config or DNS (keep the existing `reflect.DeepEqual` guard in the tunnel path) and must not create a second connector/proxy. *(Task 3 test: reconcile twice, assert one Deployment and no second write.)*

---

## File Structure

- `cmd/controller/main.go` — build `*cloudflare.API` from `--cloudflare-api-token`/`--cloudflare-account-id`; re-enable the Secret cache; register `GatewayReconciler`. Add `--proxy-image`, `--proxy-replicas`.
- `apis/v1alpha1/gatewayclassconfig_types.go` — extend `GatewayClassConfigSpec` with optional proxy settings. Regenerate deepcopy + CRD.
- `pkg/gateway/gateway_controller.go` (new) — `GatewayReconciler`: claim, finalizer, orchestration, status.
- `pkg/gateway/listeners.go` (new) — listener validation → listener conditions.
- `pkg/gateway/naming.go` (new) — deterministic per-Gateway names.
- `pkg/gateway/provision.go` (new) — provision/teardown of tunnel + connector + proxy + address, driving the Cloudflare seam and the connector helpers.
- `pkg/gateway/cloudflare.go` (new) — the `CloudflareProvisioner` interface (the single Cloudflare seam) + its real implementation.
- `pkg/gateway/proxy.go` (new) — per-Gateway proxy Deployment + Service builders (skeleton).
- `pkg/cloudflare-controller/tunnel-client.go` — add catch-all + DNS-only methods (split from `PutExposures`); `bootstrap.go` — add tunnel delete.
- `pkg/controller/controlled-cloudflared-*.go` — parameterize the connector by a per-Gateway name set + Gateway owner (it has no caller after Plan 0, so adapt freely).
- `pkg/gateway/*_test.go`, `test/integration/gateway/gateway_controller_test.go` (new) — envtest + fake-seam tests.

---

### Task 1: Gateway reconciler skeleton — claim, finalizer, Cloudflare client wiring

**Files:**
- Create: `pkg/gateway/gateway_controller.go`, `pkg/gateway/naming.go`, `pkg/gateway/cloudflare.go` (interface only)
- Modify: `cmd/controller/main.go`
- Test: `pkg/gateway/naming_test.go`, `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Consumes: `gateway.ControllerName`, `cfgwv1.GatewayClassConfig`, `newScheme()` (Plan 0).
- Produces:
  - const `Finalizer = "cfgw.dev/finalizer"` in `pkg/gateway`.
  - `type CloudflareProvisioner interface { ... }` in `pkg/gateway/cloudflare.go` — **define the full method set here** (listed under Task 3's Interfaces) so the reconciler compiles and tests can fake it; its real implementation lands in Task 3. Task 1's integration test uses a hand-written no-op fake of it.
  - `type GatewayReconciler struct { client.Client; Provisioner CloudflareProvisioner; ClusterDomain string; DefaultProxyImage string; DefaultProxyReplicas int32 }` with `SetupWithManager(mgr ctrl.Manager) error`. Provisioning/teardown calls are `TODO` no-ops until Task 3 (the interface exists; no method is called yet).
  - `func TunnelName(gw *gatewayv1.Gateway) string`, `func ConnectorName(gw *gatewayv1.Gateway) string`, `func ProxyName(gw *gatewayv1.Gateway) string`, `func TokenSecretName(gw *gatewayv1.Gateway) string`, `func GatewayLabels(gw *gatewayv1.Gateway) map[string]string` in `naming.go`. Later tasks consume these.
  - `func (r *GatewayReconciler) claimed(ctx, gw) (bool, error)` — true iff the Gateway's `spec.gatewayClassName` resolves to a GatewayClass whose `spec.controllerName == ControllerName`.

- [ ] **Step 1: Write the naming tests** (`pkg/gateway/naming_test.go`)

```go
func TestTunnelName(t *testing.T) {
    gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "edge"}}
    assert.Equal(t, "cfgw-gw-team-a-edge", TunnelName(gw))
}

func TestResourceNamesAreUniquePerGateway(t *testing.T) {
    a := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}
    b := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "b"}}
    assert.NotEqual(t, ConnectorName(a), ConnectorName(b))
    assert.NotEqual(t, ProxyName(a), ProxyName(b))
}

func TestNamesStayWithinDNS1123(t *testing.T) {
    long := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "a-very-long-namespace-name", Name: strings.Repeat("x", 60)}}
    for _, n := range []string{ConnectorName(long), ProxyName(long), TokenSecretName(long)} {
        assert.LessOrEqual(t, len(n), 63)
        assert.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, n)
    }
}
```

- [ ] **Step 2: Run the naming tests, verify they fail**

Run: `go test ./pkg/gateway/ -run 'TestTunnelName|TestResourceNames|TestNamesStay'`
Expected: FAIL (functions undefined).

- [ ] **Step 3: Implement `naming.go`**

Deterministic names with a fixed prefix (`cfgw-cloudflared-`, `cfgw-proxy-`, `cfgw-token-`) plus the Gateway name; when the composed name would exceed 63 chars, truncate and append a short stable hash of `namespace/name` (e.g. first 8 hex of sha256) so the result is unique and DNS-1123-valid. `TunnelName` uses the full `cfgw-gw-<ns>-<name>` form (Cloudflare tunnel names are not DNS labels; still apply the same hash-truncation for safety).

- [ ] **Step 4: Write the claim + finalizer integration test** (`test/integration/gateway/gateway_controller_test.go`, reuse `suite_test.go` harness)

```go
func TestGatewayGetsFinalizerWhenClaimed(t *testing.T) {
    // GatewayClass{controllerName: ControllerName} + Gateway referencing it
    // reconcile; re-get Gateway
    assert.Contains(t, gw.Finalizers, gateway.Finalizer)
}

func TestForeignGatewayUntouched(t *testing.T) {
    // GatewayClass{controllerName: "example.com/other"} + Gateway on it
    // reconcile
    assert.NotContains(t, gw.Finalizers, gateway.Finalizer)
    assert.Empty(t, gw.Status.Conditions)
}
```

The suite registers `GatewayReconciler` with a **fake** `CloudflareProvisioner` (a no-op is fine for Task 1). Mirror Plan 0's reconcile-then-reget pattern (call `Reconcile` directly or run the manager; match whatever Plan 0's gatewayclass test used).

- [ ] **Step 5: Run to verify failure, then implement**

`GatewayReconciler.Reconcile`: get the Gateway; `claimed()` false ⇒ return without touching it. Claimed + not being deleted + missing finalizer ⇒ add finalizer, update, requeue. Being deleted + has finalizer ⇒ call teardown (no-op TODO until Task 3), then remove finalizer. `SetupWithManager`: `.Named("gateway").For(&gatewayv1.Gateway{}, builder.WithPredicates(<claimed predicate>))`; also `.Owns(&appsv1.Deployment{})` and `.Owns(&corev1.Secret{})` so connector/proxy changes re-enqueue (used from Task 3). The claim predicate needs the GatewayClass, so filter cheaply in the predicate (enqueue all Gateways) and do the authoritative `claimed()` check in `Reconcile`.

- [ ] **Step 6: Wire `main.go`**

Build `*cloudflare.API` via `cloudflare.NewWithAPIToken(token)` (guard: if token/account empty, log and skip Gateway controller registration so `newScheme`/manager still start — keeps non-Cloudflare envtest/dev paths alive). Re-enable the Secret cache (remove Plan 0's cache-scoping omission; the per-Gateway token Secrets must be cached/watched). Add flags `--proxy-image` (default e.g. `ghcr.io/cfgwdev/cfgw-proxy:dev`) and `--proxy-replicas` (default 1). Register `GatewayReconciler{Client: mgr.GetClient(), Provisioner: <real, Task 3>, ClusterDomain: options.clusterDomain, DefaultProxyImage: ..., DefaultProxyReplicas: ...}`.

Run: `go build ./... && go test ./pkg/gateway/... && make integration-test` (or `go test ./test/integration/gateway/...`)
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add -A
git commit -m "feat: Gateway reconciler claims gateways and manages finalizer"
```

---

### Task 2: Listener validation and Gateway/listener status conditions

**Files:**
- Create: `pkg/gateway/listeners.go`, `pkg/gateway/listeners_test.go`
- Modify: `pkg/gateway/gateway_controller.go` (call validation; set Gateway conditions)
- Test: `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Consumes: the `Reconcile` loop from Task 1.
- Produces:
  - `func ValidateListeners(gw *gatewayv1.Gateway) []gatewayv1.ListenerStatus` — one `ListenerStatus` per listener with `Accepted`, `ResolvedRefs`, `Programmed`, `Conflicted` conditions and `SupportedKinds` (`HTTPRoute`), `AttachedRoutes: 0` (routes arrive in Plan 2).
  - a helper that sets the Gateway-level `Accepted` condition (True unless every listener is rejected) with `ObservedGeneration = gw.Generation`.

- [ ] **Step 1: Write listener validation tests** (`pkg/gateway/listeners_test.go`, pure unit)

```go
func TestHTTPListenerAccepted(t *testing.T) {
    ls := ValidateListeners(gatewayWith(listener("http", gatewayv1.HTTPProtocolType, 80, nil)))
    assert.Equal(t, metav1.ConditionTrue, condOf(ls[0], gatewayv1.ListenerConditionAccepted).Status)
}

func TestTLSPassthroughRejected(t *testing.T) {
    l := listener("tls", gatewayv1.HTTPSProtocolType, 443, tlsMode(gatewayv1.TLSModePassthrough))
    ls := ValidateListeners(gatewayWith(l))
    acc := condOf(ls[0], gatewayv1.ListenerConditionAccepted)
    assert.Equal(t, metav1.ConditionFalse, acc.Status)
    assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedProtocol), acc.Reason) // or a documented Invalid reason
}

func TestHTTPSCertificateRefsIgnored(t *testing.T) {
    // HTTPS listener WITH a certificateRef -> Accepted True, ResolvedRefs True,
    // with a message explaining certs live at the Cloudflare edge.
    ls := ValidateListeners(gatewayWith(listener("https", gatewayv1.HTTPSProtocolType, 443, terminateWithCertRef())))
    assert.Equal(t, metav1.ConditionTrue, condOf(ls[0], gatewayv1.ListenerConditionAccepted).Status)
    assert.Equal(t, metav1.ConditionTrue, condOf(ls[0], gatewayv1.ListenerConditionResolvedRefs).Status)
}
```

- [ ] **Step 2: Run to verify failure, then implement `ValidateListeners`**

Accept `HTTP` and `HTTPS`; reject every other protocol (`TCP`, `TLS`, `UDP`) and `HTTPS`+`mode: Passthrough` with `Accepted: False`. For HTTPS+`Terminate`, ignore `certificateRefs` entirely and set `ResolvedRefs: True` with an explanatory message (divergence from upstream, per design — certs are at the edge). `Programmed` on each listener starts `False` reason `Pending`; Task 4 flips accepted listeners to `True` once infra is up. `SupportedKinds: [HTTPRoute]`.

- [ ] **Step 3: Wire into `Reconcile` + integration test**

In `Reconcile` (claimed, not deleting): set `gw.Status.Listeners = ValidateListeners(gw)`, set the Gateway `Accepted` condition, `Status().Update`. Integration test: a Gateway with one HTTP + one Passthrough listener ⇒ Gateway `Accepted: True` overall but the Passthrough listener `Accepted: False`; `observedGeneration` on the Gateway `Accepted` condition equals `gw.Generation`, and bumping the spec re-observes it (the conformance `GatewayObservedGenerationBump` shape).

```go
func TestGatewayObservedGenerationBump(t *testing.T) {
    // create+reconcile; edit spec (add a listener); reconcile again
    acc := meta.FindStatusCondition(gw.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
    assert.Equal(t, gw.Generation, acc.ObservedGeneration)
}
```

- [ ] **Step 4: Run and commit**

Run: `go test ./pkg/gateway/... && go test ./test/integration/gateway/...`
Expected: PASS.
```bash
git add -A
git commit -m "feat: validate Gateway listeners and set status conditions"
```

---

### Task 3: Per-Gateway tunnel + cloudflared provisioning and finalizer teardown

**Files:**
- Modify: `pkg/gateway/cloudflare.go` (add the real impl behind the Task-1 `CloudflareProvisioner` interface); Create: `pkg/gateway/provision.go`, `pkg/gateway/provision_test.go`
- Modify: `pkg/cloudflare-controller/tunnel-client.go` (split catch-all / DNS out of `PutExposures`), `pkg/cloudflare-controller/bootstrap.go` (tunnel delete), `pkg/controller/controlled-cloudflared-connector.go` + `controlled-cloudflared-deployment.go` (per-Gateway names/labels/owner)
- Modify: `pkg/gateway/gateway_controller.go` (call provision/teardown)
- Test: `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Produces:
  - the real implementation of the `CloudflareProvisioner` interface **defined in Task 1**, whose method set is:
    - `EnsureTunnel(ctx context.Context, tunnelName string) (tunnelID string, err error)` — find-or-create.
    - `DeleteTunnel(ctx context.Context, tunnelName string) error` — idempotent (missing ⇒ nil).
    - `TunnelToken(ctx context.Context, tunnelID string) (string, error)`
    - `TunnelDomain(tunnelID string) string` — `<tunnelID>.cfargotunnel.com`.
    - `SetCatchAll(ctx context.Context, tunnelID, proxyTarget string) error` — tunnel ingress = `[{service: proxyTarget}, {http_status:404}]`.
    - `EnsureDNS(ctx context.Context, tunnelID string, hostnames []string) error` — proxied CNAME + `_cfgw_managed` TXT per hostname.
    - `DeleteDNS(ctx context.Context, hostnames []string) error`
  - `}` — the real impl wraps `*cloudflare.API` + reuses `cloudflare-controller` helpers.
  - `cloudflarecontroller.DeleteTunnelByName(ctx, logger, cfClient, tunnelName, accountId) error`.
  - `(*cloudflarecontroller.TunnelClient).SetCatchAll(ctx, proxyTarget string) error` and `.SyncDNS(ctx, exposures []exposure.Exposure) error` — the catch-all and DNS halves of today's `PutExposures`, callable independently. Keep `PutExposures` or remove it (it has no caller after Plan 0 — removing is cleaner, but keep its tested private helpers).
  - adapted `controller.CloudflaredConfig` with per-Gateway identity: add `Name string`, `TokenSecretName string`, `Selector map[string]string` (empty ⇒ the old constants, for safety). `CreateOrUpdateControlledCloudflared` keys the Deployment/Secret/labels off these instead of package constants, and `config.Owner` is the **Gateway**.
- Consumes: `TunnelName/ConnectorName/TokenSecretName/GatewayLabels` (Task 1), `ProxyName`/proxy Service FQDN (Task 4 provides the target; in Task 3 the catch-all target can point at the not-yet-created proxy Service FQDN — it's just a string).

- [ ] **Step 1: Add tunnel delete + split the tunnel client**

Write `cloudflarecontroller.DeleteTunnelByName` (list by name like `GetTunnelIdFromTunnelName`, then `cfClient.DeleteTunnel`; not-found ⇒ nil). Extract `SetCatchAll` (reuse `updateTunnelIngressRules`' update path but with a fixed catch-all slice) and `SyncDNS` (the existing `updateDNSCNAMERecord` body) as exported methods. Unit-test `SetCatchAll` produces exactly `[{Service: proxyTarget}, {Service: "http_status:404"}]` and is a no-op when unchanged (keep the `reflect.DeepEqual` guard).

- [ ] **Step 2: Parameterize the connector (TDD)**

Add a test asserting `CreateOrUpdateControlledCloudflared` with `config.Name="cfgw-cloudflared-edge"`, `config.TokenSecretName="cfgw-token-edge"`, a Gateway owner, creates a Deployment+Secret with *those* names and the Gateway `OwnerReference`, and that a second call is a no-op (idempotent). Implement by replacing the `connectorAppName`/`tunnelTokenSecretName` constants in the create/update/build paths with the config fields (default to the constants when empty). Existing connector tests must stay green.

- [ ] **Step 3: Implement the `CloudflareProvisioner` real impl + a fake**

Real impl in `pkg/gateway/cloudflare.go` wrapping `*cloudflare.API` + `accountId` + `dnsCommentTemplate`, delegating to the `cloudflare-controller` functions/methods above (build a `TunnelClient` per tunnelID via `NewTunnelClient`). A `fakeProvisioner` in `provision_test.go` records calls and can be set to fail a chosen method (for the teardown-failure test).

- [ ] **Step 4: Write the provisioning + teardown integration tests** (fake provisioner)

```go
func TestProvisionCreatesTunnelAndConnector(t *testing.T) {
    // claimed Gateway -> reconcile
    assert.Equal(t, 1, fake.ensureTunnelCalls)
    // connector Deployment + token Secret exist in the Gateway's namespace, owned by the Gateway
    assertOwnedByGateway(t, connectorDeployment, gw)
}

func TestProvisionIsIdempotent(t *testing.T) {
    // reconcile twice -> still exactly one connector Deployment; SetCatchAll not spuriously re-called with a change
}

func TestTeardownDeletesRemoteStateBeforeFinalizer(t *testing.T) {
    // delete Gateway -> reconcile
    assert.Equal(t, 1, fake.deleteTunnelCalls)
    // finalizer removed only after DeleteTunnel+DeleteDNS succeed; in-cluster objects GC'd (owner ref)
}

func TestTeardownKeepsFinalizerWhenCloudflareFails(t *testing.T) {
    fake.failDeleteTunnel = true
    // delete Gateway -> reconcile returns error/requeue
    assert.Contains(t, gw.Finalizers, gateway.Finalizer) // NOT removed; no silent leak
}
```

- [ ] **Step 5: Implement `provision.go` and wire `Reconcile`**

`provision(ctx, gw, cfg)`: `EnsureTunnel(TunnelName(gw))` → tunnelID (persist on the Gateway as an annotation, e.g. `cfgw.dev/tunnel-id`, so teardown and later reconciles don't re-list by name); `TunnelToken`; `CreateOrUpdateControlledCloudflared` (per-Gateway, Gateway-owned); `SetCatchAll(tunnelID, proxyServiceFQDN(gw))`. `teardown(ctx, gw)`: `DeleteDNS` (addresses/routes — address hostname added in Task 4), `DeleteTunnel(TunnelName(gw))`; return error to keep the finalizer on any failure. Wire both into the Task 1 `Reconcile` branches (replace the TODO no-ops). The proxy Deployment/Service + address DNS are added in Task 4; here the catch-all target is the proxy Service FQDN string even though the Service lands next task (cloudflared will 502 until then — acceptable, no edge test yet).

- [ ] **Step 6: RBAC**

Add `+kubebuilder:rbac` for `apps/deployments`, `core/secrets`, `core/services` (create/get/list/watch/update/delete) across namespaces, and `gateway.networking.k8s.io` gateways/gatewayclasses (get/list/watch) + gateways/status, gateways/finalizers (update). Regenerate RBAC manifests.

- [ ] **Step 7: Run and commit**

Run: `go test ./pkg/... && go test ./test/integration/gateway/...`
Expected: PASS.
```bash
git add -A
git commit -m "feat: provision per-Gateway tunnel and cloudflared with finalizer teardown"
```

---

### Task 4: Proxy skeleton, Gateway address, and the Programmed condition

**Files:**
- Create: `pkg/gateway/proxy.go`, `pkg/gateway/proxy_test.go`
- Modify: `apis/v1alpha1/gatewayclassconfig_types.go` (optional proxy fields), `pkg/gateway/provision.go` (provision proxy + address; set Programmed), `pkg/gateway/gateway_controller.go`
- Test: `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Consumes: `CloudflareProvisioner` (Task 3), naming helpers, `GatewayClassConfig`.
- Produces:
  - `GatewayClassConfigSpec` gains `// +optional ProxyImage string` and `// +optional ProxyReplicas *int32` (controller flag defaults when unset).
  - `func ProxyDeployment(gw *gatewayv1.Gateway, image string, replicas int32) *appsv1.Deployment` and `func ProxyService(gw *gatewayv1.Gateway) *corev1.Service` — Gateway-owned, named `ProxyName(gw)`, exposing one HTTP port (e.g. 8080); the pod runs the (Plan 3) proxy image as a skeleton.
  - `func ProxyServiceFQDN(gw *gatewayv1.Gateway, clusterDomain string) string` — `http://<ProxyName>.<ns>.svc.<clusterDomain>:8080` (the catch-all target from Task 3).
  - `func GatewayAddressHostname(gw *gatewayv1.Gateway, baseDomain string) string` — `<name>-<ns>.<baseDomain>`.

- [ ] **Step 1: Resolve baseDomain + the no-baseDomain guard (TDD)**

Add a helper `resolveBaseDomain(ctx, gw) (string, error)` chaining Gateway → GatewayClass → `parametersRef` → `GatewayClassConfig.Spec.BaseDomain`. Integration test: a Gateway whose class has no `parametersRef` (or a config with empty baseDomain) ⇒ `Programmed: False`, a stable reason (e.g. `NoBaseDomain` / `Invalid`), and **no** `EnsureDNS` call.

- [ ] **Step 2: Write proxy builder + address tests**

```go
func TestProxyDeploymentOwnedAndNamed(t *testing.T) {
    d := ProxyDeployment(gw, "img:1", 2)
    assert.Equal(t, ProxyName(gw), d.Name)
    assert.Equal(t, gw.Namespace, d.Namespace)
    assertOwnedByGateway(t, d, gw)
}

func TestGatewayAddressHostname(t *testing.T) {
    assert.Equal(t, "edge-team-a.example.com", GatewayAddressHostname(gw /*team-a/edge*/, "example.com"))
}
```

- [ ] **Step 3: Implement proxy builders + provision wiring**

`provision` (extended): create/update `ProxyDeployment` + `ProxyService` (Gateway-owned); compute the address hostname; `EnsureDNS(tunnelID, []string{address})`; publish `gw.Status.Addresses = [{Type: Hostname, Value: address}]`. Image/replicas: `GatewayClassConfig` value if set, else the controller flag default. `teardown` also deletes the address via `DeleteDNS`.

- [ ] **Step 4: Set `Programmed` + flip listener `Programmed`**

Once tunnel + token + connector + proxy + address all succeed, set Gateway `Programmed: True` (reason `Programmed`) and each accepted listener's `Programmed: True`; on any provisioning error set `Programmed: False` (reason `Pending`/`Invalid`) and requeue. Integration test: a fully-configured Gateway ends with `Programmed: True` and exactly one `status.addresses` entry equal to `<name>-<ns>.<baseDomain>`.

```go
func TestGatewayProgrammedWithAddress(t *testing.T) {
    prog := meta.FindStatusCondition(gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
    assert.Equal(t, metav1.ConditionTrue, prog.Status)
    require.Len(t, gw.Status.Addresses, 1)
    assert.Equal(t, "edge-team-a.example.com", gw.Status.Addresses[0].Value)
}
```

- [ ] **Step 5: Run and commit**

Run: `go test ./pkg/... && go test ./test/integration/gateway/...`
Expected: PASS.
```bash
git add -A
git commit -m "feat: provision proxy skeleton, publish Gateway address, set Programmed"
```

---

### Task 5: Orphan sweep for crashed-mid-teardown remote state

**Files:**
- Create: `pkg/gateway/orphan_sweep.go`, `pkg/gateway/orphan_sweep_test.go`
- Modify: `cmd/controller/main.go` (start the sweep as a `manager.Runnable`)

**Interfaces:**
- Consumes: `CloudflareProvisioner` + a `client.Client` to list live Gateways.
- Produces: `type OrphanSweeper struct { client.Client; Provisioner CloudflareProvisioner; Interval time.Duration }` implementing `manager.Runnable` (`Start(ctx) error`), and a pure `func orphanTunnels(liveGatewayTunnelNames sets.Set[string], existing []string) []string` for a hermetic unit test.

- [ ] **Step 1: Write the pure-logic test**

```go
func TestOrphanTunnelsSelectsOnlyUnowned(t *testing.T) {
    live := sets.New("cfgw-gw-ns-a")
    existing := []string{"cfgw-gw-ns-a", "cfgw-gw-ns-gone", "unrelated-tunnel"}
    assert.Equal(t, []string{"cfgw-gw-ns-gone"}, orphanTunnels(live, existing))
    // "unrelated-tunnel" lacks the cfgw-gw- prefix -> never touched
}
```

- [ ] **Step 2: Implement + register**

`orphanTunnels` keeps only `cfgw-gw-`-prefixed names whose Gateway is not in the live set (**never** touch non-prefixed Cloudflare resources — that is someone else's state). `OrphanSweeper.Start` ticks every `Interval` (default e.g. 10m): list live claimed Gateways → build the expected tunnel-name set → list controller tunnels (prefix filter) → `DeleteTunnel` each orphan (and `DeleteDNS` for `_cfgw_managed` records with no live owner). Register it via `mgr.Add(&OrphanSweeper{...})` guarded by leader election. Keep it best-effort: log and continue on per-item errors.

- [ ] **Step 3: Run and commit**

Run: `go test ./pkg/gateway/... && go build ./...`
Expected: PASS.
```bash
git add -A
git commit -m "feat: periodic orphan sweep for leaked tunnels and DNS"
```

---

## Notes for plan 2

After Plan 1, a `Gateway` provisions real infrastructure and a routable address, but nothing routes yet — the tunnel is a catch-all to a proxy skeleton with no routing table. Plan 2 adds the **HTTPRoute control plane**: `parentRefs` attachment (gated by `allowedRoutes`), `ReferenceGrant` checks for cross-namespace backends, per-parent route status (`Accepted`/`ResolvedRefs`), and bumping each listener's `AttachedRoutes` count — but still no data-plane routing (that is Plan 3, where the proxy gains its routing table and the first real-edge conformance run becomes meaningful). The per-Gateway naming, finalizer, `CloudflareProvisioner` seam, and `EnsureDNS`/`DeleteDNS` for per-route hostnames established here are what Plan 2 builds on.

## Deferred design open questions touched here (provisional calls made)

- **OQ2 (proxy + cloudflared topology):** Plan 1 uses **two separate Deployments** (cloudflared reusing the existing connector builder; proxy independent) rather than two containers in one pod — it reuses the tested connector path unchanged and lets Plan 3 rebuild the proxy image without disturbing cloudflared. Revisit only if the extra Service hop proves costly.
- **OQ4 (`parametersRef` schema):** extended the existing typed `GatewayClassConfig` CRD with optional proxy fields rather than adding a ConfigMap.
- **OQ5 (`<id>.cfargotunnel.com` direct reachability) / OQ7 (scheme/port recovery):** untouched here; Plan 1 always provisions the address hostname (conformance reads `status.addresses`). Verify both before Plan 3's redirect/listener-isolation work, per the design.
