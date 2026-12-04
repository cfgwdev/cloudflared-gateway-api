# RouteTable

**Group/Version/Kind:** `cfgw.dev/v1alpha1`, `RouteTable` · **Scope:** Namespaced
**Source:** `apis/v1alpha1/routetable_types.go`

> **Internal contract — not a user-authored resource.** The control plane
> compiles each Gateway's accepted HTTPRoutes into exactly one RouteTable, which
> the per-Gateway data-plane proxy watches and serves. Users create Gateways and
> HTTPRoutes; the controller owns the RouteTable (finalizer + owner reference).
> It is documented here because it is a shipped CRD, but it is not meant to be
> written by hand.

## Spec

| Field | Type | Notes |
|-------|------|-------|
| `rules` | `[]CompiledRule` | In Gateway API precedence order: first match wins. Each rule is one HTTPRoute match expanded from a route rule, with its compiled match predicate, filters, and weighted backends. |

`CompiledRule` / `CompiledMatch` / `CompiledMatchValue` / `CompiledHeader` /
`CompiledBackend` are the compiled forms the proxy consumes directly — the only
contract between the control plane and the proxy. See the type definitions in
`apis/v1alpha1/routetable_types.go` for the exact shape; they change together
with the proxy's router.

## Lifecycle

One RouteTable per Gateway, named `cfgw-routes-<gateway>` (see
`pkg/gateway/naming.go`), created and reconciled by the Gateway/HTTPRoute
controllers and garbage-collected with its Gateway.
