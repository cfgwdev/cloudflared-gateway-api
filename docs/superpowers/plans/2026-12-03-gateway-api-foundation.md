# Gateway API Foundation (Plan 0) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Rebrand the fork, strip Ingress support, wire in the Gateway API scheme, and make a `GatewayClass` for this controller report `Accepted: True` — the conformance suite's setup gate.

**Architecture:** This is plan 0 of five (see the design doc's decomposition). It turns the Ingress controller into a Gateway-API-only controller's skeleton: no Ingress code, the `sigs.k8s.io/gateway-api` types registered, and one reconciler that claims `GatewayClass` objects by `controllerName` and sets their acceptance status. No tunnel, proxy, or routing yet — those are plans 1–4. The Cloudflare plumbing packages (`pkg/cloudflare-controller`, `pkg/exposure`) are preserved and only rebranded, not rewired.

**Tech Stack:** Go, sigs.k8s.io/controller-runtime v0.25.2, k8s.io/api v0.37.2, sigs.k8s.io/gateway-api (pinned, see constraints), controller-gen for CRD/deepcopy, envtest for controller tests.

**Spec:** `docs/design/gateway-api-controller.md` (with ADR 0001, ADR 0002).

## Global Constraints

- Go module path: `github.com/cfgwdev/cloudflared-gateway-api` (every import uses it).
- Custom API group: `cfgw.dev`, version `v1alpha1`.
- GatewayClass `controllerName`: `cfgw.dev/controller` (exact string, a package-level constant).
- DNS ownership TXT prefix: `_cfgw_managed` (was `_ctic_managed`).
- Tunnel / Access naming prefix: `cfgw-` / `cfgw:` (introduced in later plans; do not reintroduce `ctic`/`strrl`).
- Pin `sigs.k8s.io/gateway-api` to the version whose CRD bundle is installed in the test cluster; target **v1.3.0** and keep `go.mod` and the installed CRDs on the same version (the conformance suite refuses to run on a mismatch).
- Zero new third-party runtime dependencies beyond `sigs.k8s.io/gateway-api`. `controller-gen` is a build-time tool only.
- Keep `pkg/cloudflare-controller/**` and `pkg/exposure/**` behavior unchanged except the identifier rebrand; their existing unit tests must stay green.

## Review Focus

- A `GatewayClass` whose `controllerName` is **not** ours must be left completely untouched (no status write, no finalizer) — a controller that grabs foreign GatewayClasses breaks every other Gateway implementation in the cluster. *(Task 4 test.)*
- A `GatewayClass` with a `parametersRef` that does not resolve must report `Accepted: False` with a stable reason, not be silently accepted and not crash the reconciler. *(Task 4 test.)*
- `status.conditions[Accepted].observedGeneration` must equal the object's `generation` after reconcile, and a spec change that bumps generation must be re-observed — the conformance `GatewayClassObservedGenerationBump` test asserts exactly this. *(Task 4 test.)*
- After the rebrand, no load-bearing `strrl`/`ctic` identifier may remain (old module import path, `_ctic_managed`) — a leftover splits DNS ownership and import graphs. *(Task 1 verify step, grep.)*
- Removing Ingress must not break the reused Cloudflare packages — they compile and their unit tests pass with no Ingress types in scope. *(Task 2 verify step.)*

---

## File Structure

- `go.mod` — module path + gateway-api dependency.
- `cmd/controller/main.go` — renamed from `cmd/cloudflare-tunnel-ingress-controller/main.go`; manager setup, scheme registration, controller registration. Ingress flags and the global connector loop removed.
- `pkg/controller/**` — Ingress reconciler/transform/annotations deleted; `controlled-cloudflared-*.go` and `cloudflared_config.go` kept (used by plan 1).
- `pkg/cloudflare-controller/**`, `pkg/exposure/**` — rebrand only.
- `apis/v1alpha1/` (new) — `GatewayClassConfig` CRD type, group registration, generated deepcopy.
- `pkg/gateway/gatewayclass_controller.go` (new) — the GatewayClass reconciler.
- `pkg/gateway/gatewayclass_controller_test.go` (new) — envtest tests.
- `config/crd/**` (new or regenerated) — CRD manifests for `GatewayClassConfig`.

---

### Task 1: Rebrand identifiers

**Files:**
- Modify: `go.mod` (module path)
- Modify: every `*.go` importing the old module path
- Modify: `pkg/cloudflare-controller/dns.go` (TXT prefix constant)

**Interfaces:**
- Produces: the module path `github.com/cfgwdev/cloudflared-gateway-api` and the constant value `_cfgw_managed` that all later tasks import/assume.

- [ ] **Step 1: Rewrite the module path**

Run: `go mod edit -module github.com/cfgwdev/cloudflared-gateway-api`
Then rewrite imports:
```bash
grep -rl 'STRRL/cloudflare-tunnel-ingress-controller' --include='*.go' . \
  | xargs sed -i '' 's|github.com/STRRL/cloudflare-tunnel-ingress-controller|github.com/cfgwdev/cloudflared-gateway-api|g'
```

- [ ] **Step 2: Rename the DNS ownership TXT prefix**

In `pkg/cloudflare-controller/dns.go`, change the managed-record TXT prefix constant value from `_ctic_managed` to `_cfgw_managed` (keep the Go identifier name; change only the string value). Update any test in `pkg/cloudflare-controller/dns_test.go` asserting the old value.

- [ ] **Step 3: Verify build and that no load-bearing old identifier remains**

Run: `go build ./... && go vet ./...`
Run: `grep -rn 'STRRL/cloudflare-tunnel-ingress-controller\|_ctic_managed' --include='*.go' . ; test $? -eq 1`
Expected: build/vet pass; grep finds nothing (exit 1).

- [ ] **Step 4: Run reused-package unit tests**

Run: `go test ./pkg/cloudflare-controller/... ./pkg/exposure/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "refactor: rebrand module path and DNS TXT prefix to cfgwdev/cfgw.dev"
```

---

### Task 2: Remove Ingress support

**Files:**
- Delete: `pkg/controller/ingress-controller.go`, `pkg/controller/transform.go`, `pkg/controller/well_known_annotations.go`, and their `_test.go` siblings
- Modify: `pkg/controller/bootstrap.go` (drop `RegisterIngressController` and the Ingress watch/predicates)
- Modify: `cmd/controller/main.go` (drop `--ingress-class`, `--controller-class`, `--cloudflare-tunnel-name` flags; drop the Ingress reconciler registration and the global connector reconcile loop)

**Interfaces:**
- Produces: a `cmd/controller/main.go` that builds a controller-runtime manager with no Ingress controller and no Ingress RBAC. Later tasks register controllers onto this manager.

- [ ] **Step 1: Delete the Ingress reconciler, transform, and annotations files** (and their tests).

- [ ] **Step 2: Remove Ingress wiring**

In `pkg/controller/bootstrap.go` remove `RegisterIngressController` and its `networking.k8s.io/v1` watch. In `cmd/controller/main.go` remove the three flags above, the Ingress reconciler registration, and the global `reconcileConnector` goroutine (the connector becomes per-Gateway in plan 1; keep `controlled-cloudflared-*.go` and `cloudflared_config.go` as unused library code for now).

- [ ] **Step 3: Remove Ingress RBAC**

Remove `+kubebuilder:rbac` markers and any static RBAC manifest granting `networking.k8s.io` `ingresses`/`ingressclasses`.

- [ ] **Step 4: Verify the project builds with no Ingress types**

Run: `go build ./... && go vet ./...`
Run: `grep -rn 'networking.k8s.io/v1"\|v1.Ingress\|IngressClass' --include='*.go' pkg/ cmd/ ; test $? -eq 1`
Expected: build/vet pass; grep finds no Ingress API usage (exit 1).

- [ ] **Step 5: Verify reused tests still pass**

Run: `go test ./pkg/cloudflare-controller/... ./pkg/exposure/...`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "feat!: remove Ingress controller; Gateway API only"
```

---

### Task 3: Register the Gateway API scheme and manager

**Files:**
- Modify: `go.mod` (add `sigs.k8s.io/gateway-api`)
- Modify: `cmd/controller/main.go` (scheme registration)

**Interfaces:**
- Consumes: the manager built in Task 2.
- Produces: a runtime `*runtime.Scheme` with Gateway API v1 types installed, available to controllers registered in Task 4 and later plans.

- [ ] **Step 1: Add the dependency**

Run: `go get sigs.k8s.io/gateway-api@v1.3.0` (or the version matching the installed CRD bundle; keep them equal).

- [ ] **Step 2: Write the failing test**

`cmd/controller/scheme_test.go`:
```go
func TestSchemeHasGatewayAPI(t *testing.T) {
    s := newScheme() // the helper main.go uses to build its manager scheme
    gvk := gatewayv1.SchemeGroupVersion.WithKind("GatewayClass")
    _, err := s.New(gvk)
    assert.NoError(t, err)
}
```

- [ ] **Step 3: Run test to verify it fails**

Run: `go test ./cmd/controller/ -run TestSchemeHasGatewayAPI`
Expected: FAIL (`newScheme` undefined, or GatewayClass not registered).

- [ ] **Step 4: Implement `newScheme() *runtime.Scheme` in `cmd/controller/main.go`**

Build a scheme with `clientgoscheme.AddToScheme` plus `gatewayv1.Install` (and `apiextensions`/the `cfgw.dev` group added in Task 4). Use it for the manager's `Scheme` option.

- [ ] **Step 5: Run test to verify it passes**

Run: `go test ./cmd/controller/ -run TestSchemeHasGatewayAPI`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "feat: register Gateway API scheme in the manager"
```

---

### Task 4: GatewayClass acceptance

**Files:**
- Create: `apis/v1alpha1/gatewayclassconfig_types.go`, `apis/v1alpha1/groupversion_info.go`, `apis/v1alpha1/zz_generated.deepcopy.go` (generated)
- Create: `pkg/gateway/gatewayclass_controller.go`
- Create: `pkg/gateway/gatewayclass_controller_test.go`
- Modify: `cmd/controller/main.go` (register the reconciler; add `cfgw.dev` group to `newScheme`)
- Create/Modify: `config/crd/**` (generated CRD manifest)

**Interfaces:**
- Consumes: `newScheme()` from Task 3.
- Produces:
  - const `ControllerName gatewayv1.GatewayController = "cfgw.dev/controller"` in `pkg/gateway`.
  - type `GatewayClassConfig` (group `cfgw.dev`, v1alpha1) with at least `Spec.BaseDomain string`.
  - `GatewayClassReconciler` with `SetupWithManager(mgr) error`, claiming GatewayClasses whose `spec.controllerName == ControllerName`. Later plans add Gateway/HTTPRoute reconcilers next to it.

- [ ] **Step 1: Define the `GatewayClassConfig` type and group**

In `apis/v1alpha1/`: `groupversion_info.go` registers group `cfgw.dev`, version `v1alpha1`; `gatewayclassconfig_types.go` defines `GatewayClassConfig`/`GatewayClassConfigSpec{ BaseDomain string }` with kubebuilder object + root markers. Run `controller-gen object` and `controller-gen crd` to generate deepcopy and `config/crd/**`.

- [ ] **Step 2: Write the failing tests** (`pkg/gateway/gatewayclass_controller_test.go`, envtest)

```go
func TestGatewayClassAccepted(t *testing.T) {
    // create GatewayClass{ spec.controllerName: "cfgw.dev/controller" }
    // reconcile; then re-get
    cond := meta.FindStatusCondition(gc.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
    assert.Equal(t, metav1.ConditionTrue, cond.Status)
    assert.Equal(t, gc.Generation, cond.ObservedGeneration)
}

func TestGatewayClassWrongControllerIgnored(t *testing.T) {
    // create GatewayClass{ spec.controllerName: "example.com/other" }
    // reconcile
    assert.Empty(t, gc.Status.Conditions) // we wrote nothing
}

func TestGatewayClassInvalidParams(t *testing.T) {
    // our controllerName + parametersRef to a non-existent GatewayClassConfig
    cond := meta.FindStatusCondition(gc.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
    assert.Equal(t, metav1.ConditionFalse, cond.Status)
    assert.Equal(t, "InvalidParameters", cond.Reason)
}
```

- [ ] **Step 3: Run tests to verify they fail**

Run: `make integration-test` (envtest) or `go test ./pkg/gateway/ -run TestGatewayClass`
Expected: FAIL (reconciler not implemented).

- [ ] **Step 4: Implement the reconciler**

`GatewayClassReconciler.Reconcile`: get the GatewayClass; if `spec.controllerName != ControllerName`, return without writing status. Otherwise, if `spec.parametersRef` is set, resolve it to a `GatewayClassConfig` (group `cfgw.dev`, kind `GatewayClassConfig`); on failure set `Accepted=False` reason `InvalidParameters`. On success set `Accepted=True` reason `Accepted`. Always set the condition's `ObservedGeneration` to the object generation via `meta.SetStatusCondition`, then `Status().Update`. `SetupWithManager` watches `GatewayClass`.

- [ ] **Step 5: Register and run**

Register `GatewayClassReconciler` in `cmd/controller/main.go` and add the `cfgw.dev` group to `newScheme`.
Run: `go test ./pkg/gateway/ -run TestGatewayClass`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "feat: GatewayClass reconciler sets Accepted condition"
```

---

## Notes for plan 1

The connector (`controlled-cloudflared-*.go`) and `TunnelClient` are left intact and unused after this plan; plan 1 wires them per-Gateway behind the `GatewayReconciler`, introduces the `cfgw.dev/finalizer` and the `cfgw-gw-<ns>-<name>` tunnel naming, and provisions the proxy skeleton. Do not delete them here.
