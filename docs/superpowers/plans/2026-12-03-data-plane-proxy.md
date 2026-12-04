# Data-Plane Proxy (Plan 3) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Real traffic flows end-to-end — edge → tunnel → cloudflared → **proxy** → backend. The controller compiles every `Accepted`+`ResolvedRefs` HTTPRoute into a per-Gateway route-table CR; a small in-cluster Go reverse proxy watches that CR and serves the full Gateway API HTTP profile (hostname/path/method/header/query matching with correct precedence, core + common extended filters, weighted backends); and the official `GATEWAY-HTTP` conformance suite runs through the real Cloudflare edge.

**Architecture:** Plan 3 of five (foundation → provisioning → HTTPRoute control plane → **data-plane proxy** → Access). Plans 1–2 provisioned the tunnel/connector/proxy-skeleton/DNS and computed route acceptance. Plan 3 closes the loop: the **route-table CR is the one contract** between control plane and data plane. The controller is the single source of truth (it already decided attachment + backend resolution in Plan 2); it compiles those decisions — pre-sorted by Gateway API precedence — into the CR. The proxy is deliberately dumb: it watches one CR, hot-swaps its table atomically, and serves the first matching rule. cloudflared stays pure transport (catch-all → proxy Service).

**Tech Stack:** Go (`net/http`, `net/http/httputil.ReverseProxy`), sigs.k8s.io/controller-runtime v0.25.x (informer in the proxy), sigs.k8s.io/gateway-api v1.3.0, k8s.io/api v0.37.x, envtest + `httptest` for proxy unit tests, the gateway-api conformance suite.

**Spec:** `docs/design/gateway-api-controller.md` (with ADR 0001, ADR 0002). Prior plans: foundation, provisioning, httproute-control-plane (all under `docs/superpowers/plans/`).

> **Dependency note:** Plan 3 builds on Plan 2's `pkg/gateway/attachment.go` + `backends.go` (reused by the compiler) and Plan 1's proxy Deployment, `naming.go`, and `CloudflareProvisioner`. If those names drifted during execution, use the real ones.

## Global Constraints

- Module `github.com/cfgwdev/cloudflared-gateway-api`; group `cfgw.dev` v1alpha1; `ControllerName = "cfgw.dev/controller"`.
- **One source of truth:** the proxy never reads Gateway API objects. It reads only its route-table CR. All acceptance/resolution decisions stay in the controller (Plan 2) and are compiled in, never re-derived in the proxy.
- The route-table CR is **pre-sorted** by the controller in Gateway API precedence order; the proxy evaluates rules top-down and takes the first match (no sorting in the proxy).
- Proxy serves **plain HTTP** only (TLS terminates at the edge; cloudflared→proxy is in-cluster HTTP). Original scheme/port are recovered from edge headers (`X-Forwarded-Proto`, `Cf-Visitor`), see Task 2 — **verify this early** (design OQ7); fall back safely if absent.
- Route updates must apply **without dropping in-flight connections** (atomic pointer swap of the compiled table), because conformance mutates routes constantly.
- Conformance is the **primary** test suite, run through the real edge; foreign-`Host` tests are skipped with a recorded reason (edge routes by Host). `sigs.k8s.io/gateway-api` module version must equal the installed CRD bundle (v1.3.0).

## Review Focus

- **Match precedence must be exact.** Overlapping rules (e.g. `Exact /a` vs `PathPrefix /a` vs `PathPrefix /`) must resolve in Gateway API order — Exact before longer-prefix before shorter-prefix, then method, then header count, then query count, ties broken by older route then name — because conformance asserts the winning backend. *(Task 1 compiler test + Task 3 proxy test.)*
- **`PathPrefix` is element-wise, not string-prefix.** `/foo` must match `/foo` and `/foo/bar` but **not** `/foobar`; and `ReplacePrefixMatch` must replace only the matched prefix segments. *(Task 2 & 3 tests.)*
- **Atomic hot-swap under load.** A route-table update during concurrent requests must never serve a half-applied table or drop a connection. *(Task 2 test: swap while a slow request is in flight.)*
- **Backend down / no backend.** A matched rule whose backend is unreachable returns `502`/`503` (not a panic/hang); a rule with zero weight-eligible backends returns the spec's invalid-backend behavior. *(Task 3 test.)*
- **Proxy fails closed on its own identity.** The proxy serves a hostname only if the compiled table has a rule for it; an unknown `Host` gets `404` (not a default backend), matching edge-routes-by-Host isolation. *(Task 2 test.)*

---

## File Structure

- `apis/v1alpha1/routetable_types.go` (new) — the internal `RouteTable` CRD (namespaced, one per Gateway). Regenerate deepcopy + CRD.
- `pkg/gateway/compile.go` (new) — `CompileRouteTable`: accepted routes → sorted `RouteTableSpec` (reuses `attachment.go`/`backends.go`).
- `pkg/gateway/gateway_controller.go` (modify) — write/update the Gateway-owned `RouteTable` CR alongside DNS.
- `cmd/proxy/main.go` (new) — the proxy binary: informer on one `RouteTable`, HTTP server.
- `pkg/dataplane/table.go` (new) — in-memory compiled table + atomic swap.
- `pkg/dataplane/router.go` (new) — match evaluation (hostname/path/method/header/query).
- `pkg/dataplane/filters.go` (new) — request/response filters, redirect, rewrite.
- `pkg/dataplane/proxy.go` (new) — `http.Handler`: match → filters → reverse-proxy → backend.
- `build/proxy/Dockerfile` (new), `Makefile` (modify) — proxy image.
- `pkg/gateway/proxy.go` (modify) — real image, args, ServiceAccount/RBAC for the proxy.
- `config/rbac/**` (modify) — proxy ClusterRole (read routetables).
- `test/conformance/conformance_test.go` (new) — `GATEWAY-HTTP` runner + skip list.
- `*_test.go` throughout.

---

### Task 1: Route-table CRD and the compiler (controller side)

**Files:**
- Create: `apis/v1alpha1/routetable_types.go`, `pkg/gateway/compile.go`, `pkg/gateway/compile_test.go`
- Modify: `pkg/gateway/gateway_controller.go`, `apis/v1alpha1/groupversion_info.go` (register), `config/crd/**`
- Test: `test/integration/gateway/gateway_controller_test.go`

**Interfaces:**
- Produces:
  - `RouteTable`/`RouteTableSpec` (group `cfgw.dev`, v1alpha1, **namespaced**). Shape (data-plane contract — keep it flat and proxy-friendly):
    ```
    RouteTableSpec{ Rules []CompiledRule }  // already in precedence order
    CompiledRule{
      Hostnames []string                    // listener∩route, exact + wildcard ("*.ex.com")
      Match CompiledMatch{ PathType, PathValue, Method *string,
                           Headers []KV, QueryParams []KV }   // one rule per HTTPRoute match
      Filters CompiledFilters{ RequestHeaderModifier, ResponseHeaderModifier *HeaderOp,
                               RequestRedirect *Redirect, URLRewrite *Rewrite }
      Backends []CompiledBackend{ Target string /* http://svc.ns.svc.cluster.local:port */, Weight int32 }
      // tie-break metadata the compiler already applied (route createTimestamp, ns/name) need not be stored
    }
    ```
  - `func CompileRouteTable(ctx, c client.Client, gw *gatewayv1.Gateway, clusterDomain string) (*cfgwv1.RouteTableSpec, error)` — gather routes attaching to `gw` (reuse `AttachedListeners`), keep only `Accepted`+`ResolvedRefs`, expand each `rule.matches` into a `CompiledRule`, resolve backends to in-cluster URLs with weights, translate filters, then **sort** by Gateway API precedence.
  - `func RouteTableName(gw *gatewayv1.Gateway) string` in `naming.go` (deterministic; the proxy is told this name).

- [ ] **Step 1: Define the CRD type + regenerate**

Add `RouteTable` with the spec above, kubebuilder object/root markers, namespaced. `controller-gen object` + `controller-gen crd`. Register in `apis/v1alpha1` scheme (already wired via `AddToScheme`).

- [ ] **Step 2: Write compiler precedence tests** (`compile_test.go`, pure where possible)

```go
func TestPrecedenceExactBeforePrefix(t *testing.T) {
    // rules for "/a" Exact and "/a" PathPrefix -> Exact sorts first
}
func TestPrecedenceLongerPrefixFirst(t *testing.T) {
    // "/a/b" PathPrefix before "/a" PathPrefix
}
func TestPrecedenceMethodThenHeaderThenQuery(t *testing.T) {
    // same path: a rule with a method match outranks one without; more header matches outrank fewer
}
func TestBackendTargetResolution(t *testing.T) {
    // Service "svc" port 80 in ns "shop" -> "http://svc.shop.svc.cluster.local:80", weight carried
}
```

- [ ] **Step 3: Run to verify fail, implement `compile.go`.**

Sort key (descending precedence): hostname specificity (non-wildcard > wildcard, then length) → path type (`Exact` > `PathPrefix` > `RegularExpression`) → path length → has-method → header-match count → query-match count → older route `creationTimestamp` → namespace/name → rule index. Backend target: `http://<svc>.<ns>.svc.<clusterDomain>:<port>`; default weight 1 when unset; a backendRef with weight 0 is excluded from selection but still valid.

- [ ] **Step 4: Write the integration test + wire the reconcile**

Integration: a Gateway + two accepted routes ⇒ a `RouteTable` CR (named `RouteTableName(gw)`, Gateway-owned, in the Gateway's ns) exists with rules in the expected order. Wire into the Gateway reconcile: after computing DNS, `CompileRouteTable` → create/update the CR (skip write when `equality.Semantic.DeepEqual` unchanged).

```go
func TestRouteTableWrittenForGateway(t *testing.T) {
    rt := getRouteTable(RouteTableName(gw), gw.Namespace)
    assertOwnedByGateway(t, rt, gw)
    require.Len(t, rt.Spec.Rules, 2)
}
```

- [ ] **Step 5: Run and commit**

Run: `go test ./pkg/gateway/... && go test ./test/integration/gateway/...`
```bash
git add -A
git commit -m "feat: compile accepted routes into a per-Gateway RouteTable CR"
```

---

### Task 2: Proxy core — watch, hostname/path matching, reverse proxy

**Files:**
- Create: `cmd/proxy/main.go`, `pkg/dataplane/table.go`, `pkg/dataplane/router.go`, `pkg/dataplane/proxy.go`, and their `_test.go`
- Test: `pkg/dataplane/*_test.go` (httptest; no cluster)

**Interfaces:**
- Produces:
  - `type Table struct { ... }` with `func (t *Table) Match(host, path, method string, header http.Header, query url.Values) (*CompiledRule, bool)` — evaluate rules top-down (already sorted), first match wins; hostname match is exact or wildcard-suffix.
  - `type Store struct { ... }` holding an `atomic.Pointer[Table]`; `func (s *Store) Load() *Table`; `func (s *Store) Swap(spec *cfgwv1.RouteTableSpec)` — compile spec → `Table`, atomic store.
  - `type Handler struct { store *Store; transport http.RoundTripper }` implementing `http.Handler` — recover scheme/port (Task 2 step), match, (filters in Task 3), reverse-proxy to the chosen backend; unknown host ⇒ `404`.
  - `cmd/proxy/main.go` flags: `--route-table-namespace`, `--route-table-name`, `--listen` (`:8080`), `--metrics`. Starts a controller-runtime informer/manager watching the single `RouteTable`, calling `store.Swap` on every event.

- [ ] **Step 1: Write matching tests** (`router_test.go`, table-driven)

```go
func TestPathPrefixIsElementWise(t *testing.T) {
    // prefix "/foo": matches "/foo","/foo/bar"; NOT "/foobar"
}
func TestExactPath(t *testing.T)           { /* "/foo" Exact matches only "/foo" */ }
func TestWildcardHostname(t *testing.T)    { /* "*.ex.com" matches "a.ex.com", not "ex.com" */ }
func TestUnknownHostIs404(t *testing.T)    { /* host absent from table -> (nil,false) */ }
func TestFirstMatchWins(t *testing.T)      { /* given pre-sorted rules, first matching returned */ }
```

- [ ] **Step 2: Run to verify fail, implement `router.go` + `table.go`.**

- [ ] **Step 3: Write proxy + hot-swap tests** (`proxy_test.go`, `httptest`)

```go
func TestProxiesToBackend(t *testing.T) {
    // backend httptest.Server returns "ok"; table routes "/" -> it; request gets "ok"
}
func TestAtomicSwapUnderLoad(t *testing.T) {
    // start a slow in-flight request; Swap() a new table; in-flight completes against old backend, new requests hit new
}
func TestBackendDownReturns502(t *testing.T) { /* target unreachable -> 502/503, no panic */ }
```

- [ ] **Step 4: Run to verify fail, implement `proxy.go`.**

`ServeHTTP`: recover original scheme (`Cf-Visitor` `{"scheme":...}` else `X-Forwarded-Proto` else `http`) and host/port (`X-Forwarded-Host`/`Host`), stash on the request context for Task 3's redirect filter; `store.Load().Match(...)`; no match ⇒ `404`; else pick a backend (single backend for now; weights in Task 3) and `httputil.ReverseProxy` to it with a sane `ErrorHandler` (502). **OQ7 probe:** add a short step to confirm `Cf-Visitor`/`X-Forwarded-Proto` actually arrive through cloudflared (log them once at debug in a manual run); the fallback chain makes a wrong assumption non-fatal.

- [ ] **Step 5: Implement `cmd/proxy/main.go`** (informer wiring; compiles, started in Task 4).

Run: `go test ./pkg/dataplane/... && go build ./cmd/proxy/...`
```bash
git add -A
git commit -m "feat: data-plane proxy core with route-table watch and matching"
```

---

### Task 3: Full match depth, filters, and weighted backends

**Files:**
- Modify: `pkg/dataplane/router.go` (method/header/query), `pkg/dataplane/proxy.go` (weights)
- Create: `pkg/dataplane/filters.go`, `pkg/dataplane/filters_test.go`
- Modify: `pkg/gateway/compile.go` (translate the remaining filters/matches into the CR)

**Interfaces:**
- Produces:
  - `Match` extended to method (`HTTPMethod`), header matches (`Exact`/`RegularExpression`), query-param matches.
  - `func ApplyRequestFilters(req *http.Request, f CompiledFilters) (*redirectResponse, error)` and `func ApplyResponseFilters(resp *http.Response, f CompiledFilters)` — `RequestHeaderModifier` (Set/Add/Remove), `ResponseHeaderModifier`, `URLRewrite` (hostname + `ReplaceFullPath`/`ReplacePrefixMatch`), `RequestRedirect` (scheme/hostname/path/port/statusCode; returns a `redirectResponse` the handler writes instead of proxying).
  - `func pickBackend(rule *CompiledRule) (target string, ok bool)` — weighted random selection; all-zero/empty ⇒ not ok (handler returns the invalid-backend status).

- [ ] **Step 1: Write match-depth + filter + weight tests**

```go
func TestMethodMatch(t *testing.T)                 {}
func TestHeaderExactAndRegexMatch(t *testing.T)    {}
func TestQueryParamMatch(t *testing.T)             {}
func TestRequestHeaderModifierSetAddRemove(t *testing.T) {}
func TestRequestRedirectSchemeHostStatus(t *testing.T) {
    // redirect filter -> 302 with Location "https://new.host/path", using recovered scheme/port
}
func TestURLRewriteReplacePrefix(t *testing.T) {
    // prefix "/api" rewrite to "/": request "/api/x" -> backend sees "/x"
}
func TestWeightedBackendDistribution(t *testing.T) {
    // 1000 picks over weights {A:3, B:1} land ~75/25 within tolerance; weight 0 never picked
}
```

- [ ] **Step 2: Run to verify fail, implement matching depth, `filters.go`, and `pickBackend`.**

Header/query match: support `Exact` (default) and `RegularExpression`. Redirect `Location` uses the recovered scheme/port from Task 2 unless the filter overrides them. `ReplacePrefixMatch` replaces only the matched prefix segments (element-wise), never a substring.

- [ ] **Step 3: Extend the compiler to emit all filters/matches** (add the translation in `compile.go`; update `compile_test.go` for a redirect + rewrite + weighted-backend route).

- [ ] **Step 4: Run and commit**

Run: `go test ./pkg/dataplane/... ./pkg/gateway/...`
```bash
git add -A
git commit -m "feat: proxy match depth, core+extended filters, weighted backends"
```

---

### Task 4: Proxy image, real per-Gateway Deployment, RBAC

**Files:**
- Create: `build/proxy/Dockerfile`
- Modify: `Makefile` (`proxy-image` target), `pkg/gateway/proxy.go` (real image + args + SA), `cmd/controller/main.go` (default `--proxy-image`), `config/rbac/**`
- Test: `pkg/gateway/proxy_test.go`, a kind-based smoke step

**Interfaces:**
- Produces:
  - `build/proxy/Dockerfile` — multi-stage, builds `cmd/proxy`, distroless/static final.
  - per-Gateway proxy wiring: `ProxyDeployment` now runs the real image with args `--route-table-namespace=<gw ns> --route-table-name=RouteTableName(gw)`, a per-Gateway `ServiceAccount` (`ProxyName(gw)`), and a readiness probe (`/healthz`). The controller creates the SA + a `RoleBinding` (Gateway-owned) binding it to the static proxy `ClusterRole`.
  - a static `ClusterRole` `cfgw-proxy` granting `get/list/watch` on `cfgw.dev/routetables`.

- [ ] **Step 1: Write the proxy builder test** (`proxy_test.go`)

```go
func TestProxyDeploymentUsesRealImageAndArgs(t *testing.T) {
    d := ProxyDeployment(gw, "ghcr.io/cfgwdev/cfgw-proxy:v0", 1)
    c := d.Spec.Template.Spec.Containers[0]
    assert.Contains(t, c.Args, "--route-table-name="+RouteTableName(gw))
    assert.Equal(t, ProxyName(gw), d.Spec.Template.Spec.ServiceAccountName)
    assert.NotNil(t, c.ReadinessProbe)
}
```

- [ ] **Step 2: Run to verify fail; implement the builder, SA/RoleBinding creation (in `provision.go`), Dockerfile, Makefile target, ClusterRole.**

Add `/healthz` (and `/readyz` once the first table is loaded) to `cmd/proxy`. The SA + RoleBinding are Gateway-owned so GC removes them with the Gateway.

- [ ] **Step 3: Smoke test on kind** (document + script, not a blocking unit test)

Build both images, `kind load`, install CRDs (cfgw.dev + gateway-api standard bundle + ReferenceGrant), apply a `GatewayClassConfig`/`GatewayClass`/`Gateway`/`HTTPRoute` + a demo backend; assert the proxy pod is Ready and `kubectl exec` curl of the proxy Service returns the backend (cluster-local, no edge yet). Put this in `hack/dev/smoke-dataplane.sh`.

- [ ] **Step 4: Run and commit**

Run: `go test ./pkg/gateway/... && make proxy-image && go build ./...`
```bash
git add -A
git commit -m "feat: build proxy image and wire real per-Gateway proxy with RBAC"
```

---

### Task 5: Conformance suite (`GATEWAY-HTTP`, real edge)

**Files:**
- Create: `test/conformance/conformance_test.go`, `test/conformance/skip.go`
- Modify: `Makefile` (`conformance-test`), `.env.e2e` docs, CI workflow (optional)

**Interfaces:**
- Produces: a `go test` entry calling `conformance.RunConformanceWithOptions` with profile `GATEWAY-HTTP`, `GatewayClassName` our class, generous `--timeout-config-overrides` (every assertion crosses the public internet), `--report-output`, and the foreign-`Host` skip list.

- [ ] **Step 1: Wire the suite + skip list**

`skip.go` lists the foreign-`Host` tests the edge cannot reach, each with a recorded reason (from the design doc): `GatewayHTTPListenerIsolation`, `HTTPRouteHostnameIntersection`, `HTTPRouteListenerHostnameMatching`, `HTTPRouteListenerPortMatching`, `HTTPRouteMatchingAcrossRoutes`, `HTTPRouteRedirectHostAndStatus`, `HTTPRouteRedirectPath`, `HTTPRouteRedirectPort`, `HTTPRouteRewriteHost` — **verify each against the installed suite during execution** (a test that targets the Gateway address, not a foreign Host, must NOT be skipped).

- [ ] **Step 2: Green the gate + first real-edge test**

Run (needs real `.env.e2e` + a cluster + Gateway API CRDs; the zone must have "Always Use HTTPS" and automatic HTTPS rewrites **off**):
```
go test ./test/conformance -run TestConformance -args \
  --gateway-class=<our class> --run-test=HTTPRouteSimpleSameNamespace --debug
```
Expected: the GatewayClass-accepted setup gate passes and `HTTPRouteSimpleSameNamespace` is green through the edge. Then widen (`--run-test` per the design's order: exact/prefix → method/header/query → redirects/header-modifiers). Full-profile green (minus the skip list) is iterative and lands in CI with `--report-output` uploaded as an artifact.

- [ ] **Step 3: Commit**

```bash
git add -A
git commit -m "test: run GATEWAY-HTTP conformance through the real Cloudflare edge"
```

---

## Notes for plan 4

After Plan 3, the data plane is real and conformant (minus documented skips). Plan 4 adds **Cloudflare Access**: the `CloudflareAccess` CRD (ADR 0001) targeting `HTTPRoute`, provisioning Access Applications scoped to the protected route's hostname+path, edge enforcement, and the proxy re-validating the Access JWT (AUD+team) as an additional filter stage before forwarding — reusing this plan's `filters.go` pipeline and the route-table CR (which Plan 4 extends with an optional per-rule Access AUD). The HTTPRoute finalizer deferred since Plan 2 is added in Plan 4 for Access-application teardown.

## Deferred / cross-plan notes

- **RequestMirror** filter: extended conformance only; left out of Task 3's core set — add later if the mirror tests are pursued (reported unsupported until then).
- **OQ7 (scheme/port recovery):** resolved to edge headers with a fallback chain (Task 2); the Step-4 probe confirms it on a real run before Task 3 relies on it for redirects.
- **OQ5 (`<id>.cfargotunnel.com` direct reachability):** the Gateway address hostname (Plan 1) is kept regardless; if the probe shows direct reachability, a future simplification could drop it — not pursued here.
- **Route-table transport (OQ1):** resolved — a per-Gateway namespaced CRD watched by the proxy, chosen over ConfigMap reload (too slow under churn) and the proxy watching Gateway API directly (would split "accepted" across two components).
