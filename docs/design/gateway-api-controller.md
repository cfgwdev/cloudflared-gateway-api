# Design: Gateway API controller for Cloudflare Tunnel (Ingress-free, in-cluster data plane)

Date: 2026-12-03
Status: Draft — awaiting approval, then implementation plan.

## Relationship to existing docs

This fork diverges from upstream (STRRL). Two anchors:

- **Adopted from ADR 0002 (`docs/adr/0002-gateway-api-in-cluster-data-plane.md`):**
  the in-cluster data-plane decision. A Cloudflare tunnel rule matches
  only hostname + path, which cannot satisfy the Gateway API HTTP
  profile (method / header / query matching, redirect and header
  filters, weighted backends). So routing intelligence lives in a small
  in-cluster reverse proxy; cloudflared becomes pure transport. We keep
  this decision as-is — it is the correct one and the alternatives
  (pure-tunnel routing, Cloudflare edge-rule orchestration) were
  considered and rejected.
- **Reused from ADR 0001 (`docs/adr/0001-cloudflare-access-policy-attachment-crd.md`):**
  the `CloudflareAccess` policy-attachment CRD, extended to target
  `HTTPRoute`.

**Where this document diverges from upstream:** upstream keeps the
Ingress controller running next to Gateway API. **This fork removes
Ingress support entirely** and becomes a Gateway-API-only controller.
This supersedes `docs/design/gateway-api.md` (which assumes Ingress
coexistence) for everything except the data-plane and concept-mapping
reasoning, which it builds on.

## Intent and why

Turn this project from an Ingress controller into a focused, polished
**Gateway API provider for Cloudflare Tunnel**. The goal is maximum
honest capability: implement the Gateway API HTTP profile properly
(not a hostname+path subset), so a user can expose cluster services
through a Cloudflare tunnel using standard `GatewayClass` / `Gateway` /
`HTTPRoute` resources, with full L7 routing and edge authentication.

Removing Ingress is a deliberate simplification: one routing model, one
code path, a smaller and more coherent codebase, no dual-maintenance of
two reconcilers that share plumbing but not semantics.

## Goals

- Implement the Gateway API **HTTP profile**: `GatewayClass`, `Gateway`,
  `HTTPRoute`, with full match and core-filter support.
- Pass the official Gateway API **conformance suite** (`GATEWAY-HTTP`
  profile), run end-to-end through the real Cloudflare edge, with a
  documented skip list for foreign-`Host` tests that the edge-as-listener
  architecture makes physically unreachable.
- Reuse the existing, proven Cloudflare plumbing: tunnel management, DNS
  CNAME + ownership-TXT reconciliation, cloudflared connector lifecycle.
- Edge authentication via the `CloudflareAccess` CRD (ADR 0001),
  attachable to `HTTPRoute`.
- Proper structured status (`Accepted`, `ResolvedRefs`, `Programmed`,
  listener conditions, `attachedRoutes`) instead of Warning events.

## Non-goals

- Keeping Ingress support, or any migration shim from Ingress to Gateway
  API. Ingress is removed; existing Ingress users of upstream are not a
  concern for this fork.
- TLS **passthrough** (`mode: Passthrough`). The Cloudflare edge must
  terminate TLS, so passthrough is impossible and is rejected with
  `Accepted: False`.
- Honoring listener `certificateRefs`. Certificates live at the
  Cloudflare edge; `certificateRefs` are ignored with an explanatory
  listener condition.
- `TCPRoute` / `TLSRoute` in the first phase (see Future work). They map
  straight onto tunnel L4 rules and bypass the HTTP proxy, so they are a
  separate, later path.

## Anti-goals (these would mean failure even if it "works")

- A conformance suite that only exercises the control plane (status
  conditions) while real traffic never crosses the edge → tunnel →
  proxy → backend path. The data-plane run is the point.
- Silent degradation: a route using an unsupported feature must surface
  it in status, never drop it quietly.
- Routing logic duplicated between the controller and the proxy with two
  different notions of "accepted". There must be one source of truth.

## Constraints

- **Edge routes by `Host`.** A request for a hostname outside our managed
  zone never reaches the tunnel. This is why foreign-`Host` conformance
  tests are skipped in the edge run.
- **TLS terminates at the edge.** No in-cluster listener certificates.
- **Tunnel config is remote-managed** via the Cloudflare API, and the
  whole ingress-rule list is replaced on each update. Conformance churn
  creates/deletes routes rapidly, so batching tunnel-config updates is
  mandatory, and the per-Gateway tunnel rule stays a single catch-all
  (so route changes rarely touch the tunnel at all — they touch the
  proxy's routing table instead).
- **`sigs.k8s.io/gateway-api` module version must match the installed CRD
  bundle version**, or the conformance suite refuses to run.

## Identity and naming (rebrand)

Upstream identifiers carry `strrl` / `ctic`. This fork is a distinct
Gateway-API-only project, so it adopts its own identity. Several of these
are load-bearing — baked into CRD groups, `controllerName`, finalizers,
and **persistent external state** (DNS ownership TXT records, tunnel and
Access-app names) — and are expensive or breaking to change once anything
is deployed. This project is greenfield (nothing deployed yet), so the
values are fixed now, up front.

The chosen namespace domain is **`cfgw.dev`**. It is a reverse-DNS-style
uniqueness namespace only; it is deliberately *not* a registered/resolved
domain and need not be owned.

| Identifier | Value |
|---|---|
| Go module | `github.com/cfgwdev/cloudflared-gateway-api` |
| CRD API group | `cfgw.dev` (e.g. `v1alpha1` types under it) |
| GatewayClass `controllerName` | `cfgw.dev/controller` |
| Finalizer | `cfgw.dev/finalizer` (Gateway and HTTPRoute) |
| DNS ownership TXT prefix | `_cfgw_managed` (was `_ctic_managed`) |
| Tunnel / Access naming prefix | `cfgw-` / `cfgw:` (was `ctic-` / `ctic:`) |

**Cosmetic, not load-bearing (changeable anytime, not gating):** Helm
chart name, container image repo (`ghcr.io/strrl/...`), docs site URL
(`tunnel.strrl.dev`). These do not touch persistent state.

The rebrand is **implementation-plan step 1**: a single isolated commit
done before any Gateway feature code, so later feature diffs stay clean.

## Approaches considered

### Decision 1 — Remove Ingress vs keep it alongside Gateway API

- **Keep both (upstream's choice):** no breakage for Ingress users, but
  two reconcilers and two routing models to maintain, and a muddier
  codebase.
- **Remove Ingress (chosen):** one model, one path, smaller surface.
  Justified because this is a fresh-direction fork, not a drop-in
  upgrade for upstream deployments. **Chosen.**

### Decision 2 — Where the "smart routing" lives (the data plane)

- **Tunnel-native (hostname+path only):** compile `HTTPRoute` straight
  into tunnel rules; reject method/header/query matching, filters and
  weights with `Accepted: False`. Lightest, zero extra components, but
  cannot pass conformance and is a small subset of the HTTP profile.
  Rejected.
- **Cloudflare edge-rule orchestration:** drive Transform Rules / Load
  Balancing / Access at the edge to realize filters and weights.
  Rejected: needs paid features and broad API scope, many more failure
  modes, still awkward for arbitrary matching, and harder to test.
- **In-cluster reverse-proxy data plane (chosen):** tunnel = pure
  transport (catch-all → proxy); a small in-cluster Go reverse proxy
  implements the full HTTP profile. Most components and most code, but
  the only approach that honestly implements Gateway API and can pass
  conformance. **Chosen** (aligns with upstream ADR 0002).

## Architecture

```
client
  -> Cloudflare edge          (TLS termination; routes by Host)
  -> tunnel                   (one per Gateway; single catch-all rule)
  -> cloudflared              (managed, per Gateway; pure transport)
  -> data-plane proxy         (managed, per Gateway; HTTPRoute semantics)
  -> backend Service / Pod
```

**One `Gateway` provisions one tunnel + one cloudflared + one proxy.**
The *in-cluster* objects (cloudflared Deployment/Secret, proxy
Deployment/Service, route-table CR) are owned by the `Gateway` via owner
references, so Kubernetes garbage collection removes them when the
Gateway is deleted. (Upstream's connector is global and owned by the
controller Deployment; we make it per-Gateway.) The *remote Cloudflare
state* is NOT reachable by owner-reference GC and needs explicit
finalizer-driven teardown — see Lifecycle below.

### Lifecycle, naming, and teardown

Owner-reference GC only covers in-cluster objects. The three things that
actually leak into a live Cloudflare account — the per-Gateway **tunnel**,
the **DNS records** (Gateway address + per-route CNAME/TXT), and the
**Access Applications** — are remote and must be torn down explicitly.
Upstream today only ever creates a tunnel by name and keeps it (CLAUDE.md:
"the tunnel is intentionally kept and reused by name"); there is no delete
path. This fork needs one.

- **Finalizers.** A finalizer on `Gateway` (and on `HTTPRoute` for its
  per-route DNS + Access state) blocks deletion until the controller has
  removed the remote state, then is cleared. This is mandatory under
  conformance churn, where Gateways/routes are created and deleted
  rapidly; a wrong design here leaks tunnels, DNS records and Access apps
  and burns API quota (ties into open question #6).
- **Per-Gateway tunnel naming.** Deterministic, collision-free, derivable
  from the Gateway identity. *Provisional:* `cfgw-gw-<namespace>-<name>`
  (and the resource tracked by tunnel **id**, not name, once created).
  The Access-app naming (`cfgw:<tunnelName>:...`, rebranded from ADR
  0001's `ctic:`) keys off
  this, so the scheme must be fixed before the Access reconciler is built.
- **Tunnel create/delete.** The controller creates the per-Gateway tunnel
  on Gateway admission and deletes it on finalized teardown (new code;
  upstream has create+reuse only).
- **Orphan sweep.** A periodic reconcile that lists controller-owned
  Cloudflare resources (tunnels/DNS/Access, tagged or name-prefixed) and
  deletes any whose owning Gateway/route no longer exists, to catch
  crashes between "k8s object gone" and "finalizer ran".

The proxy holds all routing intelligence:

- hostname matching (exact + wildcard, from listeners and route hostnames)
- path matching: `Exact`, `PathPrefix`, `RegularExpression`
- `method`, `headers`, `queryParams` matching
- core filters: `RequestRedirect`, `RequestHeaderModifier`
- extended filters as adopted: `ResponseHeaderModifier`, `URLRewrite`,
  `RequestMirror`
- backend selection with weights

Backend **origin settings** (SSL verify, origin server name / host header,
connect/TLS timeouts, keepalive, http2-origin) that Ingress carried as
annotations are **deferred to phase 2**, exposed through a dedicated
policy-attachment CRD targeting `HTTPRoute` (same pattern as
`CloudflareAccess`) and/or `BackendTLSPolicy` for the TLS-to-origin
subset. None of this is exercised by `GATEWAY-HTTP` conformance, so phase
1 ships without an origin-config surface and the proxy uses sane
defaults (plain HTTP to the backend Service, no custom host header).

### Gateway addressing

The conformance suite reads `Gateway.status.addresses` and sends every
request there. The raw `<tunnel-id>.cfargotunnel.com` is not reliably
reachable directly, so each Gateway gets a routable hostname in a real
zone:

- `GatewayClass.parametersRef` points at a config object carrying
  `baseDomain` — the operator's own Cloudflare zone used for addresses
  (upstream's e2e zone is `strrl.cloud`; this fork sets its own) — plus
  proxy image /
  replicas / resources.
- The controller provisions `<gateway-name>-<namespace>.<baseDomain>` as
  a proxied record to the tunnel and publishes it in `status.addresses`.
- Per-route hostnames keep getting their proxied CNAME + `_cfgw_managed`
  ownership TXT record (rebranded from `_ctic_managed`), exactly as
  Ingress hostnames do today.

### What is reused / removed / new

**Reused (largely unchanged):**
- `pkg/cloudflare-controller/` — `TunnelClient`, `dns.go`, `domain.go`
  (tunnel lookup, ingress-rule sync, CNAME + TXT ownership).
- `pkg/exposure/` — internal exposure model (adapted for the catch-all +
  proxy-table split).
- `pkg/controller/controlled-cloudflared-*.go` — cloudflared Secret +
  Deployment lifecycle, **adapted** from global/controller-owned to
  per-Gateway/Gateway-owned.
- Helm chart, metrics, e2e harness.

**Removed entirely:**
- `pkg/controller/ingress-controller.go`, `transform.go`,
  `well_known_annotations.go`, and the Ingress parts of `bootstrap.go`.
- Flags `--ingress-class`, `--controller-class`,
  `--cloudflare-tunnel-name` (tunnel is now per-Gateway, not a flag).
- Ingress RBAC and the `networking.k8s.io/v1 Ingress` watch.

**New:**
- `apis/v1alpha1/` — a `GatewayClass` parameters CRD; the
  `CloudflareAccess` CRD (ADR 0001); and (open question) an internal
  route-table CRD for controller→proxy handoff.
- Gateway / HTTPRoute reconcilers; per-Gateway provisioning of tunnel +
  cloudflared + proxy.
- The data-plane proxy (`cmd/proxy`, `pkg/dataplane`).
- `test/conformance/` running `GATEWAY-HTTP`.
- Go module rename to `github.com/cfgwdev/cloudflared-gateway-api`.

### Authentication (Cloudflare Access)

Per ADR 0001, the `CloudflareAccess` CRD attaches to an `HTTPRoute` via
`targetRefs`. The controller provisions the Access Application (getting
its AUD) and the Access policies. Secrets (e.g. service-token client
secrets) are referenced by `secretRef` to a Kubernetes `Secret` — never
inlined — and cross-namespace references respect `ReferenceGrant`. Two
service-token patterns are supported: controller-generated (secret
written out to a `Secret` for clients) and user-supplied (read from a
`Secret`).

**Granularity (resolved — diverges from ADR 0001's hostname-only model).**
ADR 0001 modeled Access at *hostname* level because an Ingress claims
whole hostnames. An `HTTPRoute` is *path-scoped*, and multiple routes can
share one hostname with different paths — and here every hostname is a
catch-all into the proxy. So Access is scoped to the **targeted route's
hostname + path rules**, not the whole hostname. When two routes share a
hostname and only one is protected, the Access Application is created
with hostname+path destinations covering just the protected route. This
widens ADR 0001's object model from "one app per hostname set" to "one
app per protected route scope".

**Enforcement (resolved).** Primary enforcement is **at the edge** (the
Access Application on hostname+path), so unauthenticated requests are
rejected before the tunnel. The **proxy additionally re-validates the
Access JWT** (AUD + team) before forwarding to the backend, closing the
direct-to-proxy bypass — the same defense-in-depth the tunnel
`originRequest.access` binding gave in the hostname model. Because the
proxy already terminates every request, JWT re-validation is a filter
stage there rather than a tunnel-config concern.

## Conformance-driven TDD

Primary test suite is the official conformance suite, run end-to-end
through the real edge, reusing the e2e harness (`.env.e2e`, minikube/kind,
helm install, dedicated zone). The red/green loop runs one conformance
test at a time (`go test ./test/conformance -args --run-test=<Name>`).
Suggested order: GatewayClass acceptance → Gateway control plane →
Gateway provisioning (first real infra) → HTTPRoute control plane →
data-plane basics → matching depth → filters. Foreign-`Host` tests are
skipped in the edge run with a recorded reason, reachable only in a later
cluster-local supplement. The test zone must have "Always Use HTTPS" and
automatic HTTPS rewrites **off**.

## Open questions (builder must resolve; provisional calls noted)

1. **Route-table transport, controller → proxy.** ConfigMap reload is too
   slow for conformance churn. *Provisional:* controller compiles accepted
   routes into a per-Gateway internal CRD that the proxy watches via an
   informer and hot-swaps atomically (k8s-native, near-instant, one
   source of truth). Alternative: proxy watches Gateway API directly — but
   that splits "accepted" logic across two components.
2. **Proxy + cloudflared topology.** *Provisional:* two containers in one
   per-Gateway pod (removes a Service hop; shared lifecycle is acceptable
   since they are one logical data plane). Alternative: two Deployments.
3. **Proxy implementation.** *Provisional:* a small Go reverse proxy
   (`net/http/httputil.ReverseProxy` + a custom matcher), not Envoy —
   small image, tight control, no extra moving parts. Must apply routing
   updates without dropping connections.
4. **`parametersRef` schema.** *Provisional:* a small typed CRD (not a
   ConfigMap) carrying `baseDomain`, proxy image, replicas, resources.
5. **Is `<tunnel-id>.cfargotunnel.com` directly reachable?** If yes, the
   per-Gateway address hostname could become optional. Verify early.
6. **Cloudflare API rate limits** under conformance churn (routes created
   and deleted far faster than human use). Keep tunnel-config batching;
   measure.
7. **How the proxy recovers the original client scheme and port**
   (verify early). It needs them for scheme/port `RequestRedirect`
   `Location` headers and for HTTP-vs-HTTPS listener isolation, yet
   everything arrives through one catch-all tunnel rule. *Likely answer:*
   read `X-Forwarded-Proto` / `Cf-Visitor` (and forwarded host/port) that
   the edge/cloudflared set — but this is unverified and underpins the
   "listeners only declare intent" simplification, so probe it before
   committing to that simplification.

## Future work (explicitly out of first phase)

- `TCPRoute` / `TLSRoute`: map directly to tunnel L4 rules, bypassing the
  HTTP proxy. Separate path, separate conformance profile.
- `GRPCRoute`.
- **Backend origin-config CRD** (SSL verify, host header, timeouts,
  keepalive, http2-origin) + `BackendTLSPolicy`, replacing the Ingress
  origin-request annotations.
- A cluster-local conformance run (against the proxy Service) to cover the
  skipped foreign-`Host` tests.

## Builder hand-off

A builder with Go + controller-runtime + Gateway API experience should be
able to plan from this document plus ADR 0001 and ADR 0002. The
implementation plan (sequencing, package layout, the conformance red/green
order) is produced next, after this design is approved.
