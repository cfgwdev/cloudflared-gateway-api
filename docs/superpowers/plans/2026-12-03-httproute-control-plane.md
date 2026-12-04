# HTTPRoute Control Plane (Plan 2) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An `HTTPRoute` that references one of this controller's Gateways attaches to the right listeners (gated by `allowedRoutes` and hostname intersection), resolves its backends (with cross-namespace `ReferenceGrant` enforcement), reports correct per-parent `Accepted`/`ResolvedRefs` status, bumps each listener's `attachedRoutes` count on the Gateway, and gets a proxied CNAME for every served hostname — all **control plane only**, no data-plane routing yet.

**Architecture:** Plan 2 of five (foundation → provisioning → **HTTPRoute control plane** → data-plane proxy → Access). Plan 1 made a `Gateway` provision a tunnel + cloudflared + proxy skeleton + address. Plan 2 adds the `HTTPRoute` reconciler that decides *which routes attach where* and makes their hostnames resolvable (CNAME → tunnel), but the proxy still has no routing table, so a request for an attached route's hostname reaches the proxy and gets a placeholder response until Plan 3 compiles the accepted routes into the proxy's route table. Attachment/acceptance logic computed here is the single source of truth Plan 3 will compile from.

**Tech Stack:** Go, sigs.k8s.io/controller-runtime v0.25.x, sigs.k8s.io/gateway-api v1.3.0 (`apis/v1` + `apis/v1beta1` for `ReferenceGrant`), k8s.io/api v0.37.x, envtest.

**Spec:** `docs/design/gateway-api-controller.md` (with ADR 0001, ADR 0002). Prior plans: `docs/superpowers/plans/2026-12-03-gateway-api-foundation.md`, `docs/superpowers/plans/2026-12-03-gateway-provisioning.md`.

> **Dependency note:** Plan 2 builds on Plan 1's surface — `GatewayReconciler`, the `CloudflareProvisioner` seam (`EnsureDNS`/`DeleteDNS`), `pkg/gateway/naming.go`, the `cfgw.dev/tunnel-id` annotation, and `ValidateListeners`. If any of those names drifted during Plan 1 execution, use the names as actually implemented; the shapes below assume Plan 1 as planned.

## Global Constraints

- Module `github.com/cfgwdev/cloudflared-gateway-api`; group `cfgw.dev` v1alpha1; `ControllerName = "cfgw.dev/controller"` (reuse).
- `ReferenceGrant` lives in `sigs.k8s.io/gateway-api/apis/v1beta1` — it **must** be added to `newScheme()` and the envtest scheme/CRD bundle (Plan 0/1 only installed `apis/v1`). Its CRD is in the gateway-api standard bundle already loaded by the envtest harness.
- Supported route kind: `HTTPRoute` only. Supported backend kind: core `Service` only (empty group).
- Status writes are **scoped to our parents**: only `RouteParentStatus` entries whose `ControllerName == ControllerName` may be created or modified; entries owned by other controllers are left byte-for-byte untouched.
- DNS is **Gateway-driven and declarative**: the Gateway reconciler owns the full managed CNAME/TXT set for its tunnel; the HTTPRoute reconciler never calls the Cloudflare seam directly. DNS deletes must be **tunnel-scoped** so a Gateway never removes another Gateway's records in a shared zone.
- No HTTPRoute finalizer in this plan — Gateway-driven declarative DNS means a deleted route is handled by recompute. The `HTTPRoute` finalizer arrives in Plan 4 (Access teardown).

## Review Focus

- **Foreign parent status untouched.** An HTTPRoute with parentRefs to *both* our Gateway and another controller's Gateway: we write only our `RouteParentStatus` entry and never drop or edit the other's. *(Task 1 test.)*
- **`allowedRoutes` namespace gating.** A route in a namespace the listener disallows (`From: Same` from a different namespace, or a `Selector` whose labels don't match) must get `Accepted: False` reason `NotAllowedByListeners` and must **not** be counted in `attachedRoutes` or get DNS. *(Task 1 & 3 tests.)*
- **Cross-namespace backend without a `ReferenceGrant`** must get `ResolvedRefs: False` reason `RefNotPermitted`; a later-created matching `ReferenceGrant` must flip it to `True` without editing the route (watch-driven re-reconcile). *(Task 2 test.)*
- **Shared-zone DNS isolation.** Two Gateways with routes in the same Cloudflare zone: each Gateway's DNS sync touches only records owned by *its* tunnel, never the other's. *(Task 4 test.)*
- **Hostname intersection.** A route hostname that intersects no listener hostname ⇒ that parent `Accepted: False` reason `NoMatchingListenerHostname`, and no CNAME is created for it. A route with no hostnames inherits the listener's. *(Task 1 & 4 tests.)*

---

## File Structure

- `pkg/gateway/attachment.go` (new) — pure attachment/intersection logic shared by both reconcilers.
- `pkg/gateway/httproute_controller.go` (new) — `HTTPRouteReconciler`: parent status + backend resolution.
- `pkg/gateway/backends.go` (new) — backendRef resolution + ReferenceGrant checks.
- `pkg/gateway/gateway_controller.go` (modify) — count `attachedRoutes`; compute the route-hostname DNS union; enqueue routes on Gateway change.
- `pkg/gateway/cloudflare.go` / `pkg/cloudflare-controller/*` (modify) — make `EnsureDNS` tunnel-scoped (ownership filtering).
- `cmd/controller/main.go` (modify) — register `apis/v1beta1` in `newScheme`; register `HTTPRouteReconciler`.
- `test/integration/gateway/{suite_test.go,httproute_controller_test.go}` (modify/new) — add v1beta1 to the suite scheme; route tests.
- `pkg/gateway/attachment_test.go`, `pkg/gateway/backends_test.go` (new) — pure unit tests.

---

### Task 1: Route attachment and per-parent `Accepted` status

**Files:**
- Create: `pkg/gateway/attachment.go`, `pkg/gateway/attachment_test.go`, `pkg/gateway/httproute_controller.go`
- Modify: `cmd/controller/main.go` (v1beta1 scheme + register reconciler), `test/integration/gateway/suite_test.go` (v1beta1 scheme)
- Test: `test/integration/gateway/httproute_controller_test.go`

**Interfaces:**
- Consumes: `gateway.ControllerName`, Plan 1's Gateway resolution helper (`claimed`/GatewayClass lookup).
- Produces:
  - `func RouteAllowedByListener(gw *gatewayv1.Gateway, l gatewayv1.Listener, route *gatewayv1.HTTPRoute, routeNs *corev1.Namespace) bool` — `allowedRoutes` namespace `From` (`Same`/`All`/`Selector`, selector matched against `routeNs.Labels`) and kind (`HTTPRoute`) gating. `routeNs` supplied for the Selector case.
  - `func IntersectingHostnames(l gatewayv1.Listener, route *gatewayv1.HTTPRoute) ([]string, bool)` — listener∩route hostname set (wildcard-aware); `ok=false` when the route declares hostnames but none intersect. A route with no hostnames inherits the listener hostname (or matches all if the listener has none).
  - `func AttachedListeners(gw *gatewayv1.Gateway, route *gatewayv1.HTTPRoute, routeNs *corev1.Namespace) []gatewayv1.Listener` — listeners this route attaches to, honoring the parentRef `sectionName`/`port` selection plus the two functions above.
  - `type HTTPRouteReconciler struct { client.Client }` with `SetupWithManager`.
  - `func OurParents(route *gatewayv1.HTTPRoute, resolve func(parentRef) (*gatewayv1.Gateway, bool)) []parentMatch` — the parentRefs that select a Gateway on our class.

- [ ] **Step 1: Write attachment unit tests** (`attachment_test.go`, pure)

```go
func TestNamespaceFromSameRejectsOtherNamespace(t *testing.T) { /* From:Same, route in other ns -> false */ }
func TestNamespaceFromSelectorMatchesLabels(t *testing.T)     { /* Selector matches routeNs.Labels -> true */ }
func TestHostnameIntersectionWildcard(t *testing.T) {
    // listener "*.example.com" ∩ route "a.example.com" -> ["a.example.com"], ok
    // listener "a.example.com" ∩ route "b.example.com" -> nil, !ok
}
func TestNoRouteHostnamesInheritsListener(t *testing.T) { /* route hostnames empty -> listener hostname, ok */ }
```

- [ ] **Step 2: Run to verify fail, then implement `attachment.go`.**

- [ ] **Step 3: Write the parent-status integration tests** (`httproute_controller_test.go`)

```go
func TestRouteAcceptedOnMatchingGateway(t *testing.T) {
    // Gateway (our class) + HTTPRoute parentRef -> reconcile
    ps := ourParentStatus(route) // the RouteParentStatus with ControllerName == ControllerName
    assert.Equal(t, metav1.ConditionTrue, condOf(ps, gatewayv1.RouteConditionAccepted).Status)
    assert.Equal(t, string(gatewayv1.RouteReasonAccepted), condOf(ps, gatewayv1.RouteConditionAccepted).Reason)
}

func TestRouteNotAllowedByListeners(t *testing.T) {
    // listener allowedRoutes From:Same, route in a different namespace
    assert.Equal(t, string(gatewayv1.RouteReasonNotAllowedByListeners), reason)
}

func TestRouteNoMatchingListenerHostname(t *testing.T) {
    // route hostname disjoint from all listener hostnames
    assert.Equal(t, string(gatewayv1.RouteReasonNoMatchingListenerHostname), reason)
}

func TestForeignParentStatusUntouched(t *testing.T) {
    // route with a pre-set RouteParentStatus for "other.io/ctrl" + a parentRef to our Gateway
    // reconcile; the foreign entry is byte-for-byte unchanged, ours is added
    assert.True(t, foreignParentStatusUnchanged(route))
}
```

- [ ] **Step 4: Run to verify fail, implement the reconciler.**

`Reconcile`: get the HTTPRoute; for each parentRef resolving to a Gateway on our class, compute `AttachedListeners`; set that parent's `Accepted` condition — `Accepted` if ≥1 listener attaches, else the most specific failure reason (`NotAllowedByListeners` vs `NoMatchingListenerHostname` vs `NoMatchingParent` when the parentRef `sectionName`/`port` matches no listener). Rebuild `route.Status.Parents` preserving all entries whose `ControllerName != ControllerName`, upsert ours, `Status().Update`. `ResolvedRefs` is set in Task 2 (leave it `Unknown`/absent for now or stub `True`). `SetupWithManager`: `For(&HTTPRoute{})`, `Watches(&Gateway{}, ...enqueue routes referencing it)`, `Watches(&GatewayClass{}, ...)`, `Watches(&corev1.Namespace{}, ...)` (namespace label changes affect Selector gating).

- [ ] **Step 5: Wire `main.go` + suite scheme**

Add `gatewayv1beta1.Install(s)` to `newScheme()` and to `test/integration/gateway/suite_test.go`. Register `HTTPRouteReconciler`. RBAC: `httproutes` + `httproutes/status`, `referencegrants` (get/list/watch), `namespaces` (get/list/watch).

Run: `go test ./pkg/gateway/... && go test ./test/integration/gateway/...`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "feat: HTTPRoute attachment and per-parent Accepted status"
```

---

### Task 2: Backend resolution and `ReferenceGrant` → `ResolvedRefs`

**Files:**
- Create: `pkg/gateway/backends.go`, `pkg/gateway/backends_test.go`
- Modify: `pkg/gateway/httproute_controller.go` (set `ResolvedRefs`)
- Test: `test/integration/gateway/httproute_controller_test.go`

**Interfaces:**
- Produces:
  - `func ResolveBackends(ctx, c client.Client, route *gatewayv1.HTTPRoute) (resolved bool, reason gatewayv1.RouteConditionReason, msg string)` — iterate every `rule.backendRefs`: non-empty/core `Service` group+kind (else `InvalidKind`); Service exists in the target namespace (else `BackendNotFound`); if `backendRef.Namespace` differs from the route's, require a `ReferenceGrant` in the backend namespace allowing From `{group: gateway.networking.k8s.io, kind: HTTPRoute, namespace: <route ns>}` To `{group: "", kind: Service, name: <svc or any>}` (else `RefNotPermitted`). All refs must pass for `resolved=true`.
  - `func PermittedByReferenceGrant(grants []gatewayv1beta1.ReferenceGrant, fromNs string, toName string) bool` — pure, unit-tested.

- [ ] **Step 1: Write `PermittedByReferenceGrant` unit tests**

```go
func TestGrantAllowsWhenFromAndToMatch(t *testing.T) { /* From HTTPRoute@ns-a, To Service (name nil = any) -> true */ }
func TestGrantDeniesWrongFromNamespace(t *testing.T)  { /* grant From ns-b, request from ns-a -> false */ }
func TestGrantNameScoping(t *testing.T)               { /* To.Name set to "svc-x": "svc-x" true, "svc-y" false */ }
```

- [ ] **Step 2: Run to verify fail, implement `backends.go`.**

- [ ] **Step 3: Write backend integration tests**

```go
func TestBackendNotFound(t *testing.T)   { /* ResolvedRefs False, reason BackendNotFound */ }
func TestBackendInvalidKind(t *testing.T){ /* backendRef kind=Secret -> ResolvedRefs False, InvalidKind */ }
func TestCrossNamespaceNeedsGrant(t *testing.T) {
    // backend in ns-b, no grant -> ResolvedRefs False, RefNotPermitted
    // then create a matching ReferenceGrant -> reconcile (via watch) -> ResolvedRefs True
}
```

- [ ] **Step 4: Run to verify fail; set `ResolvedRefs` in the reconciler.**

In `Reconcile`, after `Accepted`, call `ResolveBackends` and set the parent's `ResolvedRefs` condition. Ensure the ReferenceGrant watch (Task 1's `SetupWithManager`) enqueues routes with a backend in the grant's namespace, so a new grant flips the status.

- [ ] **Step 5: Run and commit**

Run: `go test ./pkg/gateway/... && go test ./test/integration/gateway/...`
```bash
git add -A
git commit -m "feat: resolve HTTPRoute backends with ReferenceGrant enforcement"
```

---

### Task 3: `attachedRoutes` count on the Gateway + enqueue wiring

**Files:**
- Modify: `pkg/gateway/gateway_controller.go`, `pkg/gateway/listeners.go` (accept an attached-route count per listener)
- Test: `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Consumes: `AttachedListeners` (Task 1).
- Produces: `func CountAttachedRoutes(ctx, c client.Client, gw *gatewayv1.Gateway) (map[gatewayv1.SectionName]int32, error)` — for each listener, the number of HTTPRoutes that attach to it (reusing `AttachedListeners`; a route counts for a listener only if it is `Accepted` on this parent). The Gateway reconciler writes these into `status.listeners[].attachedRoutes`.

- [ ] **Step 1: Write the integration test** (conformance `GatewayWithAttachedRoutes` shape)

```go
func TestListenerAttachedRoutesCount(t *testing.T) {
    // Gateway with one listener + two attaching HTTPRoutes + one non-attaching (wrong ns)
    ls := listenerStatus(gw, "http")
    assert.EqualValues(t, 2, ls.AttachedRoutes)
}
```

- [ ] **Step 2: Run to verify fail; implement.**

Extend the Gateway reconcile: after `ValidateListeners`, call `CountAttachedRoutes` and set each listener status's `AttachedRoutes`. Add the Gateway↔route enqueue edges: HTTPRoute changes already enqueue Gateways via Task 1's route watch; ensure the Gateway reconciler also re-counts when routes change (the `Owns`/`Watches` wiring from Plan 1 + a `Watches(&HTTPRoute{}, enqueueParentGateways)` on the Gateway controller). Keep the count idempotent (no status write when unchanged — `meta`/`equality.Semantic.DeepEqual` guard).

- [ ] **Step 3: Run and commit**

```bash
git add -A
git commit -m "feat: report attachedRoutes per listener on the Gateway"
```

---

### Task 4: Per-route DNS — Gateway-driven and tunnel-scoped

**Files:**
- Modify: `pkg/gateway/gateway_controller.go` (compute hostname union, call `EnsureDNS`), `pkg/gateway/cloudflare.go` + `pkg/cloudflare-controller/{tunnel-client.go,dns.go}` (tunnel-scoped ownership)
- Test: `test/integration/gateway/gateway_controller_test.go`, `pkg/cloudflare-controller/dns_test.go`

**Interfaces:**
- Produces:
  - `func DesiredHostnames(ctx, c client.Client, gw *gatewayv1.Gateway, baseDomain string) ([]string, error)` — `{<name>-<ns>.<baseDomain>}` (the address) ∪ every hostname that an `Accepted`+`ResolvedRefs` route serves on an attached listener (from `IntersectingHostnames`). Deduplicated.
  - **Tunnel-scoped `EnsureDNS`:** the DNS sync considers for deletion only managed records whose ownership TXT identifies *this* Gateway's tunnel (`tunnelId`/`tunnelName`), never all `_cfgw_managed` records in the zone. Confirm/extend `syncDNSRecord` ownership filtering so a Gateway's reconcile cannot delete another Gateway's records (the existing filter is prefix-only).

- [ ] **Step 1: Write the ownership-scoping unit test** (`dns_test.go`)

```go
func TestSyncDoesNotTouchOtherTunnelRecords(t *testing.T) {
    // existing managed CNAME/TXT owned by tunnel "B"; desired set for tunnel "A" is empty
    _, _, toDelete, _ := syncDNSRecord(logger, nil /*A desired*/, cnames, txts, "A-id", "cfgw-gw-ns-a")
    assert.Empty(t, toDelete) // B's records are not ours to delete
}
```

- [ ] **Step 2: Run to verify fail; make sync tunnel-scoped.**

Filter the "existing managed records" the sync may delete to those whose ownership TXT content points at the current tunnel. (If the TXT already encodes `tunnelId`/`tunnelName`, scope the delete candidates by it; otherwise extend the ownership encoding and migrate — keep the `_cfgw_managed` prefix.)

- [ ] **Step 3: Write the Gateway-driven DNS integration tests** (fake provisioner)

```go
func TestAcceptedRouteAddsHostnameToDNS(t *testing.T) {
    // Gateway + accepted route "shop.example.com" -> reconcile Gateway
    assert.Contains(t, fake.lastEnsureDNSHostnames, "shop.example.com")
    assert.Contains(t, fake.lastEnsureDNSHostnames, "edge-ns.example.com") // address still present
}

func TestDeletedRouteRemovesHostname(t *testing.T) {
    // delete the route -> reconcile Gateway -> union no longer includes "shop.example.com"
    assert.NotContains(t, fake.lastEnsureDNSHostnames, "shop.example.com")
}

func TestUnresolvedRouteGetsNoDNS(t *testing.T) {
    // route Accepted but ResolvedRefs False (missing backend) -> hostname excluded from DNS
    assert.NotContains(t, fake.lastEnsureDNSHostnames, "broken.example.com")
}
```

- [ ] **Step 4: Run to verify fail; wire `DesiredHostnames` into the Gateway reconcile.**

Replace Plan 1's `EnsureDNS(tunnelID, []string{address})` call with `EnsureDNS(tunnelID, DesiredHostnames(...))`. Only hostnames of routes that are both `Accepted` and `ResolvedRefs: True` are included (a route that resolves nothing must not advertise DNS).

- [ ] **Step 5: Run full suite and commit**

Run: `go test ./pkg/... && go test ./test/integration/gateway/...`
Expected: PASS.
```bash
git add -A
git commit -m "feat: Gateway-driven tunnel-scoped DNS for accepted route hostnames"
```

---

## Notes for plan 3

After Plan 2, the control plane is complete: routes attach, backends resolve, status is correct, `attachedRoutes` is counted, and every served hostname has a proxied CNAME to the tunnel — so a request reaches the edge → tunnel → cloudflared → proxy. But the proxy has **no routing table**, so it returns a placeholder. Plan 3 is the data plane: define the internal per-Gateway **route-table CRD** (design OQ1), compile the `Accepted`+`ResolvedRefs` routes (reusing `attachment.go` and `backends.go` — the one source of truth built here) into it, and build the proxy (`cmd/proxy`, `pkg/dataplane`) that watches the CR and serves full HTTP-profile matching + core filters + weighted backends. The first meaningful real-edge conformance run lands there. Plan 2 deliberately left routing semantics (match precedence, filters, weights) out of status — those are proxy behavior, verified end-to-end in Plan 3.

## Deferred / cross-plan notes

- **No HTTPRoute finalizer here** (DNS is Gateway-driven + declarative). Plan 4 adds it for Access-application teardown.
- **Route-table CRD (OQ1)** is Plan 3, not here — its schema is driven by what the proxy consumes; Plan 2 keeps acceptance in HTTPRoute status + the recomputable hostname union.
- **DNS ownership scoping** touched in Task 4 also hardens Plan 1's address record against shared-zone multi-Gateway setups; if Plan 1 shipped prefix-only ownership, Task 4 is where it becomes tunnel-scoped.
