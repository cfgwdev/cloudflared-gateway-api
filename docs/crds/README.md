# CRD Reference

Human-facing reference for every Custom Resource Definition this project ships.
All are in the API group **`cfgw.dev`**, version **`v1alpha1`**, defined in
`apis/v1alpha1/*_types.go` and generated into `config/crd/bases/` and
`helm/cfgw-gateway-controller/crds/`.

| Kind | Scope | Purpose | Page |
|------|-------|---------|------|
| `AccessPolicy` | Namespaced | Put Cloudflare Access (Zero Trust identity) in front of the hostnames an HTTPRoute serves | [accesspolicy.md](accesspolicy.md) |
| `GatewayClassConfig` | Cluster | Controller-specific config for a GatewayClass (base DNS zone, proxy image/replicas) | [gatewayclassconfig.md](gatewayclassconfig.md) |
| `RouteTable` | Namespaced | Compiled routing table the control plane hands the per-Gateway proxy (internal contract) | [routetable.md](routetable.md) |

> Gateway API's own CRDs (`GatewayClass`, `Gateway`, `HTTPRoute`,
> `ReferenceGrant`, …) are upstream and installed separately — they are not
> documented here.

## Maintenance contract

**When you add a CRD kind, or change the spec/status/validation of an existing
one in `apis/v1alpha1`, update this folder in the same change** — a new kind gets
a new page and a row in the table above; a changed kind gets its page updated.

This is enforced as a rule in `CLAUDE.md` ("CRD changes") so it is not forgotten.

These pages are maintained by hand and are the source of truth for *intent*; the
generated `config/crd/bases/*.yaml` is the source of truth for the exact schema.
If the two disagree, the generated schema wins and this page is stale — fix it.
(A future option is to auto-generate this reference with `crd-ref-docs`; until
then it is hand-maintained.)
