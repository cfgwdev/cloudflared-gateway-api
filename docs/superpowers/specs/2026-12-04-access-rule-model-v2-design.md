# AccessPolicy Rule Model v2 — Design

> **Status:** approved direction. This is the design doc a plan is written from
> (see the companion plan `docs/superpowers/plans/2026-12-04-access-rule-model-v2.md`).
> It extends the shipped v1 AccessPolicy (`apis/v1alpha1/accesspolicy_types.go`,
> `pkg/gateway/access.go`, `pkg/gateway/accesspolicy_controller.go`).

## Intent & why

v1 AccessPolicy protects a hostname, but its rule model only produces Cloudflare
Access **Include** terms over four selectors (emails, email-domains, everyone,
service-tokens). Real Access policies are three term lists — **Include (OR)**,
**Exclude (NOT)**, **Require (AND)** — over ~20 identity/device/network
dimensions. Without Require/Exclude and the richer selectors, the policy cannot
express the conditions enterprises actually gate on ("staff of acme.com **AND**
in VN **AND** on a managed device", "everyone in the org **except** contractors",
"members of this Okta group"). v2 closes that gap.

The constraint is the CRD, not Cloudflare: `cloudflare-go`
`CreateAccessPolicyParams` already carries `Include`/`Exclude`/`Require` (all
`[]interface{}`) and ships ~20 typed `AccessGroup*` selector structs; the
application params already carry the session/cookie/CORS/deny-page knobs. v2 is
almost entirely CRD surface + a builder that fills lists we currently leave empty.

## Goals

- `AccessRule` can express **Include**, **Require**, and **Exclude** selector
  groups, mapped to the three Access term lists.
- A single reusable **`AccessSelectors`** type carrying every selector dimension
  that has a typed `AccessGroup*` struct in cloudflare-go v0.119, plus a `raw`
  escape hatch for dimensions without one.
- Decisions extend to **ServiceAuth** (Cloudflare `non_identity`) alongside the
  existing Allow / Deny / Bypass.
- Application- and policy-level **knobs** (allowed IdPs, auto-redirect, binding
  cookie, SameSite/HttpOnly cookie attrs, CORS, custom deny page, app-launcher
  visibility, purpose justification, approval, browser isolation) exposed as
  optional spec fields.
- **Fully additive to `v1alpha1`.** Every v1 AccessPolicy keeps working
  unchanged; new fields are optional; the lockout-safety invariant is preserved
  and extended.

## Non-goals (separate follow-on plans, not this one)

- **Reusable `AccessGroup` CRD** ("Groups / rule groups"). It is an independent
  subsystem — its own CRD, reconciler, finalizer, and orphan sweep that
  provisions reusable Cloudflare Access Groups. v2 can *reference* an existing
  group by ID (`accessGroups: [<id>]` → `AccessGroupAccessGroup`), but managing
  group lifecycle is its own plan.
- **Service-token lifecycle CRD** (create/rotate/refresh). v2 references service
  tokens by client ID only, as v1 does.
- **Path-scoped applications** (protect `/admin` differently). Still one Access
  application per served hostname.
- **cloudflare-go v4 migration.** Stay on v0.119; the four selectors without a
  typed struct use the `raw` escape hatch.
- Admin prerequisites the controller cannot create: IdP connections, device
  posture rules, mTLS root certs, WARP enrollment, Zero-Trust risk scoring. v2
  *references* these by their Cloudflare IDs; configuring them is org/IT setup.

## Anti-goals

- Do **not** break the v1 flat include fields. They remain valid as include
  shorthand (see Approaches) and are never removed in `v1alpha1`.
- Do **not** silently provision a spec that admits no one. The v1 invariant
  (reject deny-only / selector-less specs as `InvalidRules`, keeping any
  already-provisioned protection in place) is preserved and extended to the new
  decisions and selectors.
- Do **not** invent client-side AND/OR by expanding rules into many policies.
  AND maps to `Require`, NOT maps to `Exclude` — one rule stays one Access policy.

## Approaches considered

1. **Reuse the four flat fields only, add `require`/`exclude` as the same four
   fields.** Rejected: can't express geo/IP/posture/group at all, which is the
   whole point.
2. **Introduce `AccessSelectors`; keep v1 flat fields as deprecated include
   shorthand; add `include`/`require`/`exclude *AccessSelectors` to the rule.**
   **(Chosen.)** Backward compatible, every dimension available in all three
   lists, one conversion function. A rule's effective include = (flat fields) ∪
   `include.*`. Validation and the lockout invariant run on the effective include.
3. **Bump to `v1alpha2` and restructure the rule cleanly.** Rejected for now:
   forces a conversion webhook or a storage migration for zero user benefit over
   (2); additive `v1alpha1` is cheaper and the API is still alpha.

## Design sketch

### `AccessSelectors` (new, in `apis/v1alpha1`)

One reusable struct used three times per rule. Every field optional; an empty
struct selects no one. Each typed field maps to one `AccessGroup*` struct:

| CRD field | Type | Maps to (`cloudflare-go`) |
|-----------|------|---------------------------|
| `emails` | `[]string` | `AccessGroupEmail` |
| `emailDomains` | `[]string` | `AccessGroupEmailDomain` |
| `everyone` | `*bool` | `AccessGroupEveryone` |
| `serviceTokens` | `[]string` (client IDs) | `AccessGroupServiceToken` |
| `anyValidServiceToken` | `*bool` | `AccessGroupAnyValidServiceToken` |
| `ipRanges` | `[]string` (CIDR) | `AccessGroupIP{IP.IP}` |
| `countries` | `[]string` (ISO-3166-1 α2) | `AccessGroupGeo{Geo.CountryCode}` |
| `loginMethods` | `[]string` (IdP IDs) | `AccessGroupLoginMethod{LoginMethod.ID}` |
| `authMethod` | `*string` (e.g. `"mfa"`) | `AccessGroupAuthMethod{AuthMethod.AuthMethod}` |
| `devicePostures` | `[]string` (integration UIDs) | `AccessGroupDevicePosture{DevicePosture.ID}` |
| `validCertificate` | `*bool` | `AccessGroupCertificate` |
| `certificateCommonNames` | `[]string` | `AccessGroupCertificateCommonName{CommonName.CommonName}` |
| `githubOrgs` | `[]GitHubOrgRef{org, team?, idpID}` | `AccessGroupGitHub{GitHubOrganization}` |
| `accessGroups` | `[]string` (CF group IDs) | `AccessGroupAccessGroup{Group.ID}` |
| `raw` | `[]apiextensionsv1.JSON` | passed verbatim into the term list |

`raw` is the escape hatch for the four dimensions without a typed struct in
v0.119 — **WARP, Gateway, OIDC claim, User Risk Score** — and any future one. A
raw entry is an object literal (e.g. `{"gateway":{"id":"..."}}`) marshalled
straight into the `[]interface{}` list. Documented as advanced/unstable.

> IdP-group selectors other than GitHub (Okta/Azure/GSuite/generic SAML) have
> typed structs too (`AccessGroupOkta/Azure/GSuite/SAML`) but each needs
> provider-specific fields. v2 ships **GitHub** typed (most common) and leaves
> the rest to `raw` for now; adding typed sugar for them is mechanical follow-up,
> noted in the plan's Review Focus, not a blocker.

### `AccessRule` changes (additive)

```
type AccessRule struct {
    Decision      AccessRuleDecision  // + ServiceAuth; default Allow (unchanged)
    // v1 flat include shorthand — DEPRECATED but still honored, merged into include
    Emails, EmailDomains, ServiceTokens []string
    Everyone *bool
    // v2:
    Include  *AccessSelectors   // optional; OR
    Require  *AccessSelectors   // optional; AND
    Exclude  *AccessSelectors   // optional; NOT
}
```

Effective include of a rule = flat-field selectors ∪ `include.*`. `Require` and
`Exclude` only exist in v2 form.

### Decision enum

Add `ServiceAuth` → Cloudflare `non_identity`. `Deny` is the UI's "Block".

```
Allow → "allow"   Deny → "deny"   Bypass → "bypass"   ServiceAuth → "non_identity"
```

### `AccessPolicySpec` knobs (all optional, additive)

Mapped to the right layer (application vs policy) in the builder:

- **Application-level** (`CreateAccessApplicationParams`): `allowedIdPs []string`,
  `autoRedirectToIdentity *bool`, `enableBindingCookie *bool`,
  `httpOnlyCookieAttribute *bool`, `sameSiteCookieAttribute *string`,
  `cors *AccessCORS`, `customDenyMessage/customDenyURL *string`,
  `appLauncherVisible *bool`, `skipInterstitial *bool`.
- **Policy-level** (per `CreateAccessPolicyParams`, set on each generated policy):
  `isolationRequired *bool`, `purposeJustificationRequired *bool` +
  `purposeJustificationPrompt *string`, `approvalRequired *bool` +
  `approvalGroups`. `sessionDuration` stays where v1 has it.

### Builder behavior (`pkg/gateway/access.go`)

- `accessSelectors(sel *AccessSelectors) []interface{}` — the single converter;
  trims/ skips blanks exactly as v1 `accessInclude` does; appends `raw` verbatim.
- `buildAccessPolicies` sets `Include` (from flat ∪ include), `Require`, `Exclude`
  per rule, plus the policy-level knobs. A rule whose effective include is empty
  still emits no policy (unchanged). Require/Exclude without any include is invalid
  (a policy that requires but admits no one) — caught by the invariant below.
- `buildAccessApp` sets the application-level knobs in addition to today's
  Domain/Name/Type/SessionDuration/Tags.

### Lockout-safety invariant (extended `HasRule`)

`HasRule` stays the admission/edit gate and keeps its v1 behavior: a spec must
have ≥1 rule whose **decision admits** (Allow/Bypass/**ServiceAuth**) and whose
**effective include selects someone**. Deny-only / selector-less specs stay
`InvalidRules`, and an invalid edit keeps previously-provisioned apps in place
(the existing fail-safe). `Require`/`Exclude` terms do not count toward "admits
someone" — a rule that requires but includes no one admits no one.

### Lifecycle — unchanged

Ownership tags, finalizer teardown, orphan sweep, conflict resolution, foreign-app
guard, served-hostname resolution: all v1 machinery is untouched. `EnsureAccessApp`
keeps its signature `(ctx, hostname, spec)` — the spec simply carries more, so no
reconciler control-flow changes. The only reconciler-visible change is that the
`InvalidRules` check now runs the extended `HasRule`.

## What's left to the builder (the plan pins this)

- Exact Go field names, `+kubebuilder` validation/default markers, `GitHubOrgRef`
  shape, `AccessCORS`/`ApprovalGroups` field mapping, `apiextensionsv1.JSON` import.
- `zz_generated.deepcopy.go` + CRD manifest regeneration (`make manifests`).
- Test matrix: each selector dimension → expected term JSON; Require=AND and
  Exclude=NOT round-trips; ServiceAuth decision; extended `HasRule` truth table
  (require-only/exclude-only ⇒ InvalidRules); v1 flat-field spec still produces
  identical terms (regression).
- Edge/runbook update: which knobs need which token scope or Zero-Trust tier.
