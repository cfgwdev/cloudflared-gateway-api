# PrivateRoute CRD — Preliminary Design (DRAFT)

> **Status:** preliminary / exploratory. Not approved, not a plan. This sketches
> the shape of a Zero-Trust *private networking* feature so it can later become a
> full spec + implementation plan (like Plans 0–4). Expect open questions.

## Intent & why

Today the controller does **public** ingress (Gateway/HTTPRoute → public hostname
via tunnel) and, with Plan 4, **Access** (identity in front of public apps).
`PrivateRoute` adds the other half of Cloudflare Zero Trust: expose a
cluster-internal Service to **enrolled WARP users only** — no public hostname, no
open port, no public DNS. This is the VPN-replacement model, which is where
enterprises actually concentrate on Cloudflare Tunnel.

The controller automates the **tunnel side** declaratively; the client/org side
(WARP, device posture, IdP) stays an admin prerequisite (see Non-goals).

## Goals

- A namespaced CRD that exposes a Kubernetes Service as a **private route**
  reachable over WARP, scoped to a Cloudflare virtual network, optionally gated
  by Access rules (reuse `AccessPolicy`'s rule model).
- Deterministic, owner-tagged Cloudflare objects with finalizer teardown + orphan
  sweep — same lifecycle discipline as tunnels/DNS/Access apps.
- Cleanly separated from public ingress: a dedicated controller-managed **private
  tunnel per cluster**, so private exposure lifecycle never couples to a Gateway.

## Non-goals (and hard prerequisites the controller cannot automate)

- **WARP client enrollment, device posture, the Zero Trust org/team domain, IdP
  setup, Cloudflare Gateway (SWG) policies.** These are org/IT setup; the CRD
  assumes they exist.
- Public exposure of the Service (that is Gateway/HTTPRoute).
- L7 routing/matching — private routes are L3/L4 (IP/CIDR). No Host/path matching.
- Internal DNS/hostname resolution for the private IP (Cloudflare Gateway resolver
  policies) — status surfaces the IP; a friendly hostname is a later extension.

## Anti-goals

- Do **not** reuse HTTPRoute/Gateway semantics for this — it is not public L7, and
  forcing it into Gateway API types would mislead users.
- Do **not** route broad cluster CIDRs by default (Pod/Service CIDR) — that is a
  big blast radius; default to the single Service ClusterIP (`/32`).

## Approaches considered

1. **IP/CIDR private route (chosen for v1).** Route the Service's ClusterIP (`/32`)
   through a cluster-scoped virtual network via `TunnelRoute` + `TunnelVirtualNetwork`.
   WARP users in the vnet reach the ClusterIP. Simplest, most general ("reach this
   service privately"). cloudflared runs in-cluster so it can dial ClusterIP/Pod IPs.
2. **Access for Infrastructure targets (future/second mode).** Register
   `InfrastructureAccessTarget` (hostname + IP) + an infrastructure Access app for
   granular SSH/RDP with short-lived certs and command logging. More powerful,
   narrower (protocol-specific). Defer.
3. **Attach private routes to a Gateway's existing public tunnel.** Rejected for v1:
   couples private exposure to public ingress lifecycle; a dedicated private tunnel
   is cleaner and matches the "separate production concerns" guidance.

## Design sketch

### CRD: `PrivateRoute` (`cfgw.dev/v1alpha1`, namespaced)

```
spec:
  serviceRef:            # the Service to expose privately (same namespace)
    name: string
    port: int32?         # optional; informational (routing is IP-level)
  # OR, mutually exclusive with serviceRef:
  network: string?       # explicit CIDR to route (advanced)
  virtualNetwork: string?  # Cloudflare vnet name; default = controller's per-cluster vnet
  access:                # optional gate; reuse AccessPolicy rule model
    rules: []AccessRule?   # if omitted → reachable by any enrolled WARP user in the org
status:
  conditions: []metav1.Condition   # Accepted, Programmed
  network: string                  # the routed CIDR (e.g. 10.96.3.17/32)
  virtualNetworkId: string
  # how a WARP user reaches it: this IP within virtualNetwork
```

### Controller behavior

- **Cluster bootstrap (once):** ensure a controller-managed private tunnel
  (`cfgw-private-<clusterTag>`) + its cloudflared Deployment, and a per-cluster
  `TunnelVirtualNetwork` (`cfgw-vnet-<clusterTag>`) to disambiguate overlapping
  ClusterIP ranges across clusters sharing the account.
- **Per PrivateRoute:** resolve `serviceRef` → ClusterIP; `CreateTunnelRoute`
  `{Network: <clusterIP>/32, TunnelID: <private tunnel>, VirtualNetworkID: <vnet>,
  Comment: owner-tag}`. If `access.rules` set, create an Access application +
  policy for the target (reuse Plan 4's Access helpers).
- **Finalizer teardown:** delete the TunnelRoute (+ Access app) on deletion.
- **Orphan sweep:** list owned TunnelRoutes/Access apps (Comment/Tags carry the
  installation tag), delete those no live PrivateRoute claims — mirrors the
  DNS/Access sweep.
- **Status:** `Accepted` (serviceRef resolved, ClusterIP found), `Programmed`
  (route created). `ServiceNotFound` / `NoClusterIP` when unresolved.

### Provisioner seam (extend `CloudflareProvisioner`)

- `EnsurePrivateTunnel(ctx) (TunnelRef, error)`
- `EnsureVirtualNetwork(ctx, name string) (vnetID string, error)`
- `EnsurePrivateRoute(ctx, tunnel TunnelRef, vnetID, cidr string) error`
- `DeletePrivateRoute(ctx, vnetID, cidr string) error`
- `SweepOrphanPrivateRoutes(ctx, liveCIDRs []string) error`

Ownership: `Comment` on the TunnelRoute carries the install tag (parallel to DNS
comment + Access tags), so the sweep only ever deletes our own routes.

### Reachability (what the user does)

A WARP user enrolled in the org, selecting virtual network `cfgw-vnet-<clusterTag>`,
reaches the Service at the ClusterIP shown in `status.network` — gated by Access if
`access.rules` is set. No public DNS, no open port.

## Key open questions (resolve before planning)

1. **Access default:** no rules = org-wide WARP reachable, or require ≥1 rule? (Private
   but unauthenticated-within-org may be undesirable.)
2. **ClusterIP churn:** ClusterIP is stable per Service but lost on Service recreate →
   route must track it (watch Service, re-reconcile). Headless/ExternalName Services?
3. **Virtual network model:** one vnet per cluster (proposed) vs per-namespace vs
   user-specified. Overlap handling across clusters sharing an account.
4. **Private tunnel vs reuse Gateway tunnel:** confirm the dedicated-private-tunnel
   choice; cost is an extra cloudflared Deployment per cluster.
5. **Token scope:** private routes/vnets need `Account → Cloudflare Tunnel → Edit`
   (already have); Access-for-Infrastructure (mode 2) needs additional scope.
6. **Mode 2 (Access for Infrastructure):** worth folding in for SSH/RDP, or keep v1
   to IP routes only?

## What's left to the builder (when this becomes a plan)

- Exact CRD validation/defaults, condition reasons, naming helpers.
- cloudflare-go v0.119 wiring: `tunnel_routes.go`, `tunnel_virtual_networks.go`
  (+ `infrastructure_access_target.go` for mode 2).
- TDD task breakdown (CRD → provisioner seam → bootstrap → reconciler → sweep/RBAC →
  WARP end-to-end verification).
