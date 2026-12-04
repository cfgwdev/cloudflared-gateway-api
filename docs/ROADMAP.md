# Roadmap — Feature Backlog

> Future features that can be integrated as CRDs to grow this from a basic
> Gateway API HTTP implementation into a full "Gateway API + Zero Trust + CDN +
> WAF-at-edge" platform. This is a backlog, not a committed plan — each item
> becomes its own spec + implementation plan when picked up (same flow as
> Plans 0–4).
>
> **Legend:** ✅ done · 📝 spec/plan drafted · ⭐ differentiator · 💰 Cloudflare paid add-on

## Current state (where the source is today)

| Area | Status |
|------|--------|
| Plan 0 — Foundation | ✅ done |
| Plan 1 — Gateway provisioning | ✅ done |
| Plan 2 — HTTPRoute control plane | ✅ done |
| Plan 3 — Data-plane proxy | ✅ done |
| Deploy & test runbook | ✅ validated on real edge |
| Plan 4 — Cloudflare Access | 📝 plan written, pending execution |
| Conformance GATEWAY-HTTP passing | ❓ to confirm (the real "done" milestone) |
| Helm chart cleanup / CLAUDE.md refresh | 🧹 tech debt |

**Capability now:** full Gateway API HTTP core profile over Cloudflare Tunnel —
Gateway/HTTPRoute, host/path/method/header/query matching, filters
(redirect/rewrite/header mod), weighted backends, cross-namespace +
ReferenceGrant, automatic DNS, finalizer-driven teardown. Dedicated data plane
(proxy + cloudflared + tunnel) per Gateway.

**Architectural thesis:** traffic flows *through the Cloudflare edge*, so the
highest-value features push config *down to the edge* (WAF, rate-limit, cache, LB,
Zero Trust) rather than cramming everything into the in-cluster proxy — something
in-cluster-only implementations (Envoy Gateway, NGF, Istio) cannot do. The SDK
(`cloudflare-go`) mirrors nearly the entire dashboard, so almost any Cloudflare
feature is automatable as a CRD; the craft is picking the ones that fit a
Gateway + Zero Trust + edge control plane.

**Drafted specs:** [`specs/2026-12-04-private-route-design.md`](superpowers/specs/2026-12-04-private-route-design.md) (PrivateRoute, DRAFT).

---

## Part 1 — Complete the standard Gateway API surface

Toward a "complete" conformant implementation.

| Feature | Channel | Note for the tunnel model |
|---------|---------|---------------------------|
| **GRPCRoute** | standard | Route gRPC — big one, widely wanted |
| **HTTPRoute timeouts / retries** | standard/ext | `rules.timeouts`, retry — done in the proxy |
| **BackendTLSPolicy** | standard | TLS from proxy → backend (HTTPS origin) |
| **RequestMirror filter** | core | Deferred in Plan 3 — mirror traffic |
| **Session persistence** | ext (GEP-1619) | Sticky sessions — done in the proxy |
| **TLSRoute / TCPRoute / UDPRoute** | experimental | See the TCP/UDP note below |

### TCPRoute / UDPRoute — decision: deferred, go Spectrum-enterprise

Technically mappable (cloudflared supports `tcp://`, no L7 proxy needed). **Blocker
is the client access model, not our code:**

- **Public raw TCP** requires **Cloudflare Spectrum** 💰 (`spectrum` in the SDK).
- **Without Spectrum**, clients must run **WARP** / `cloudflared access tcp`, i.e.
  Zero Trust *private* access (SSH / Postgres / Redis / RDP) — not public ingress.
  That path is covered by **PrivateRoute** (Part 3), not a route type.
- TCPRoute is **experimental channel** only (separate CRDs + conformance profile).

**Direction if/when done:** go full **Spectrum-enterprise** for real public L4, not
the half-measure WARP path. Low priority until then.

## Part 2 — In-cluster proxy traffic policies (`cfgw.dev` CRDs)

Modeled on Envoy Gateway's `BackendTrafficPolicy`, attached via `targetRef`:

- Load balancing algorithm (round-robin / least-conn / ring-hash)
- Health check / outlier detection / circuit breaker
- Retry + timeout + connection limit + keepalive
- Local rate limit (per-proxy)

## Part 3 — Security & Zero Trust (`cfgw.dev` CRDs)

**Core auth / access**
- **Access** ✅ (Plan 4) — identity in front of public apps
- JWT / OIDC validation, CORS, Basic auth
- IP allow/deny list, **mTLS** client cert (`mtls_certificates`, `authenticated_origin_pulls` for edge↔origin)

**Private networking (VPN replacement)** ⭐
- **PrivateRoute** 📝 — expose an internal Service to enrolled WARP users only
  (no public hostname/port). Tunnel-side automated via `tunnel_routes` +
  `tunnel_virtual_networks`; SSH/RDP mode via `infrastructure_access_target`.
  See the drafted spec. WARP/org/device setup is an admin prerequisite.

**Modern threat / data protection** (newer SDK surface)
- **API Shield** ⭐ (`api_shield*`) — schema validation, endpoint discovery, mTLS →
  turns this into a *secure API gateway*
- **Page Shield** ⭐ (`page_shield*`) — client-side JS / supply-chain (Magecart) monitoring
- **DLP** (`dlp_profile`/`dataset`/`payload_log`) — data loss prevention
- **Content scanning** (`content_scanning`) — malware/content scan on uploads
- **Leaked credential check** (`leaked_credential_check`) — flag leaked creds in requests
- **Zero Trust risk scoring** (`zt_risk_behaviors`, `zt_risk_score_integration`) — risk-based policy

## Part 4 — Cloudflare edge-native (push config to the edge) ⭐

The differentiator — none of the other implementations have this. Policy CRDs that
program the edge instead of the in-cluster proxy.

| CRD (suggested) | Maps to (SDK) | Value |
|-----------------|---------------|-------|
| **WAFPolicy** | `waf`, `rulesets` | Block OWASP, SQLi/XSS at the edge |
| **RateLimitPolicy** | `rate_limiting` | Stop DDoS/abuse before the cluster |
| **CachePolicy** | `rulesets`, `tiered_cache`, `cache_reserve`, `regional_tiered_cache` | Big origin offload |
| **BotPolicy** | `bot_management`, `turnstile` | Block bots / CAPTCHA |
| **TransformPolicy** | `rulesets` (transform/redirect) | Rewrite/redirect at the edge |
| **ZoneTLSPolicy** | `ssl`, `total_tls`, `universal_ssl` | Always-HTTPS, min TLS, HSTS per listener |
| **GeoPolicy** | `ip_access_rules`, `firewall_rules` | Country / IP geo blocking |
| **SnippetPolicy** ⭐ | `snippets`, `snippets_rules` | Lightweight edge JS per route (mini-Workers) |
| **CloudConnectorPolicy** | `cloud_connector` | Route a path to R2 / S3 / GCS at the edge |
| **WaitingRoomPolicy** 💰 | `waiting_room` | Queue/overflow protection on traffic spikes |
| **CustomHostnamePolicy** ⭐ | `custom_hostname` (SSL for SaaS) | Let tenants bring their own domain — multi-tenant/SaaS enabler |
| **DataResidency** | `regional_hostnames` | Pin processing to a region (GDPR / data residency) |
| **MediaPolicy** | `images`, `images_variants`, `stream` | Image/video optimization & delivery |

→ Part 4 is what turns this from "yet another Gateway controller" into
**"Gateway API + Zero Trust + CDN + WAF at the edge, declared as K8s CRDs."**

## Part 5 — Traffic management & HA

- **LoadBalancerPolicy** ⭐💰 (`load_balancing`) — multi-cluster/region failover +
  geo/proximity steering + session affinity. Each per-Gateway **tunnel is an LB
  origin** (`LoadBalancerOrigin.Address = <tunnel-id>.cfargotunnel.com`, or private
  IP + `VirtualNetworkID`). **Two integration challenges:** (1) the LB *owns* the
  hostname's DNS record, so the Gateway reconciler must skip its CNAME for
  LB-managed hostnames; (2) cross-cluster visibility — v1 declares member origins
  explicitly with one owning cluster, v2 adds self-registration. Single-cluster
  value is low; the point is multi-region HA and blue-green between tunnels.
- **Merged mode** — parked. A scaling feature: collapse many Gateways onto one
  shared data plane, grouped per-GatewayClass (like Envoy Gateway `mergeGateways`).
  Dropped for now — the "one central Gateway + cross-ns HTTPRoute" pattern covers
  small scale without new code.
- **Progressive delivery** — advanced canary / blue-green on top of weighted backends.

## Part 6 — Platform / operations

- **Observability**: proxy metrics, access logs, **Logpush** (`logpush`/`logpull`),
  status dashboard, RUM (`observatory`, `web_analytics`)
- **GatewayClassConfig expansion**: resource limits, nodeSelector, tolerations, HPA
  for proxy / cloudflared
- **Enterprise networking** (likely out of scope): Magic Transit / Magic WAN
  (`magic_transit_*`, `magic_firewall_rulesets`) — network-layer, far from the K8s
  gateway model; only if pivoting toward a network provider.

---

## Suggested priority (highest leverage first)

1. **Finish the MVP** — execute Plan 4 (Access), confirm **conformance GATEWAY-HTTP
   passes**, clean up Helm chart + CLAUDE.md. Nothing below matters until this is green.
2. **Close the standard surface** — GRPCRoute + timeouts/retries + BackendTLSPolicy
   (Part 1); least surprising, makes it a credible "complete" implementation.
3. **Edge quick wins** — RateLimitPolicy + WAFPolicy (Part 4); value shows
   immediately, on-brand for Cloudflare, easy to sell.
4. **Differentiators** — API Shield + Page Shield (Part 3) and LoadBalancerPolicy
   (Part 5, multi-cluster HA); the biggest architectural/competitive moats.
5. **Zero Trust private** — PrivateRoute (Part 3); a deliberate product direction
   toward where enterprises actually use Tunnel.
6. **Everything else** — remaining traffic/security/edge policies, Spectrum (public
   L4), platform/ops, as demand dictates.
