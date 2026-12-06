# AccessPolicy examples

Runnable `AccessPolicy` manifests for the rule model, one capability per file.
They all target the same `HTTPRoute` (`demo/echo`) from
[`../scenarios/`](../scenarios/), so **apply one at a time**:

```bash
kubectl apply -f hack/dev/scenarios/          # namespace, gateway, HTTPRoute
kubectl apply -f hack/dev/accesspolicy/20-require-and.yaml
```

A second `AccessPolicy` targeting a hostname an older one already claims is
reported `Accepted=False`/`Conflicted` and leaves that hostname to its owner —
delete the previous file before applying the next.

| File | Shows |
|------|-------|
| `10-v1-shorthand.yaml` | the four v1 flat include fields, still valid |
| `20-require-and.yaml` | `require` as AND (staff **and** in-country **and** managed device) |
| `30-exclude-not.yaml` | `exclude` as NOT (everyone in the org except contractors) |
| `40-service-auth.yaml` | the `ServiceAuth` decision → Cloudflare `non_identity` |
| `50-raw-escape-hatch.yaml` | `raw` for the dimensions with no typed field (WARP, Gateway, OIDC claim, risk score) |
| `60-application-knobs.yaml` | application-level knobs (IdPs, cookies, CORS, deny page, launcher) |
| `70-policy-knobs.yaml` | policy-level knobs (isolation, purpose justification, approval) |
| `80-mtls-and-network.yaml` | mTLS and network selectors |

Values in angle brackets are Cloudflare-side identifiers the controller cannot
create — see "Prerequisites the controller cannot create" in
[`../../docs/crds/accesspolicy.md`](../../../docs/crds/accesspolicy.md) and the
Access section of
[`../../docs/superpowers/plans/2026-12-04-deploy-and-test.md`](../../../docs/superpowers/plans/2026-12-04-deploy-and-test.md).
