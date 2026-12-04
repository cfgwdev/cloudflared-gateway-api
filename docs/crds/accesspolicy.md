# AccessPolicy

**Group/Version/Kind:** `cfgw.dev/v1alpha1`, `AccessPolicy` · **Scope:** Namespaced
**Source:** `apis/v1alpha1/accesspolicy_types.go` · **Controller:** `pkg/gateway/accesspolicy_controller.go`

Opts the hostnames served by its target HTTPRoutes into **Cloudflare Access**
(Zero Trust identity) protection. For each served hostname the controller
provisions a self-hosted Access application and its policies, owner-tagged so the
installation only ever manages its own, with finalizer teardown and an orphan
sweep.

## Spec

| Field | Type | Notes |
|-------|------|-------|
| `targetRefs` | `[]LocalPolicyTargetReference` | **Required, ≥1.** HTTPRoutes in this namespace to protect. v1 targets `HTTPRoute` only. |
| `rules` | `[]AccessRule` | **Required, ≥1.** Evaluated in order. At least one rule must admit someone (see invariant). |
| `sessionDuration` | `*string` | Access session length; empty uses the controller default (`24h`). |

### AccessRule

| Field | Type | Notes |
|-------|------|-------|
| `decision` | `Allow` \| `Deny` \| `Bypass` | Default `Allow`. (`Deny` = Cloudflare "Block".) |
| `emails` | `[]string` | Include these addresses. |
| `emailDomains` | `[]string` | Include addresses in these domains. |
| `everyone` | `*bool` | `true` includes any identity. |
| `serviceTokens` | `[]string` | Include these Access service-token client IDs. |

All selectors within a rule are OR'd (Cloudflare "Include"). Each admitting rule
becomes one Access policy, in `rules` order.

> **Lockout safety:** a spec is rejected (`InvalidRules`) unless at least one rule
> has an admitting decision (`Allow`/`Bypass`) *and* selects someone. An invalid
> **edit** leaves any already-provisioned Access application in place — only
> deleting the AccessPolicy removes protection.

## Status conditions

`Accepted` and `Programmed`, with reasons: `Programmed`, `InvalidRules`,
`TargetNotFound`, `NoServedHostnames`, `Conflicted` (an older AccessPolicy owns a
targeted hostname), `ForeignApplication` (another installation/tool owns the
Cloudflare app).

## Example

```yaml
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: protect-dashboard
  namespace: apps
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: dashboard
  sessionDuration: "8h"
  rules:
    - decision: Allow
      emailDomains: ["example.com"]
```

## Token scope

Cloudflare API token needs **Account → Access: Apps and Policies → Edit** (in
addition to the tunnel/DNS scopes).

## Planned (not yet shipped)

A richer rule model (Require/AND, Exclude/NOT, and selectors for country, IP,
device posture, IdP group, mTLS, login/MFA method, service auth) plus
application/session knobs is designed in
`docs/superpowers/specs/2026-12-04-access-rule-model-v2-design.md` and planned in
`docs/superpowers/plans/2026-12-04-access-rule-model-v2.md`. All additive to
`v1alpha1`.
