# AccessPolicy

**Group/Version/Kind:** `cfgw.dev/v1alpha1`, `AccessPolicy` · **Scope:** Namespaced
**Source:** `apis/v1alpha1/accesspolicy_types.go` · **Controller:** `pkg/gateway/accesspolicy_controller.go`

Opts the hostnames served by its target HTTPRoutes into **Cloudflare Access**
(Zero Trust identity) protection. For each served hostname the controller
provisions a self-hosted Access application and its policies, owner-tagged so the
installation only ever manages its own, with finalizer teardown and an orphan
sweep.

## Spec

| Field | Type | Layer | Notes |
|-------|------|-------|-------|
| `targetRefs` | `[]LocalPolicyTargetReference` | — | **Required, ≥1.** HTTPRoutes in this namespace to protect. v1 targets `HTTPRoute` only. |
| `rules` | `[]AccessRule` | — | **Required, ≥1.** Evaluated in order. At least one rule must admit someone (see invariant). |
| `sessionDuration` | `*string` | application | Access session length; empty uses the controller default (`24h`). |
| `allowedIdPs` | `[]string` | application | Cloudflare Access IdP IDs the login page offers. Empty offers every IdP on the account. |
| `autoRedirectToIdentity` | `*bool` | application | Skip the Access login page, go straight to the IdP. |
| `enableBindingCookie` | `*bool` | application | Bind the session cookie to the client connection. |
| `httpOnlyCookieAttribute` | `*bool` | application | Hide the session cookie from page scripts. |
| `sameSiteCookieAttribute` | `*string` | application | `strict`, `lax` or `none`. Sent only when set. |
| `cors` | `*AccessCORS` | application | Cross-origin policy. Omitting it sends nothing; see [Removing a knob](#removing-a-knob). |
| `customDenyMessage` | `*string` | application | Message on the Access deny page. Sent only when set. |
| `customDenyURL` | `*string` | application | Send denied requests here instead of the deny page. Sent only when set. |
| `appLauncherVisible` | `*bool` | application | List the app in the Access app launcher. |
| `skipInterstitial` | `*bool` | application | Skip the "you are about to visit" interstitial. |
| `isolationRequired` | `*bool` | policy | Browser isolation for every session. Copied onto each generated policy. |
| `purposeJustificationRequired` | `*bool` | policy | Visitor must justify access. Copied onto each generated policy. |
| `purposeJustificationPrompt` | `*string` | policy | The question asked. Copied onto each generated policy. |
| `approvalRequired` | `*bool` | policy | An approver must sign off. Copied onto each generated policy. |
| `approvalGroups` | `[]ApprovalGroup` | policy | Who can approve. Copied onto each generated policy. |

**Layer** is where the knob acts, not a grouping of the YAML: *application* fields
are sent on the Access application (once per hostname), *policy* fields are set on
every policy the spec generates (the Cloudflare API carries them per policy, so
one value applies to all of them). Every knob is optional and additive; a spec
that sets none behaves exactly as v1 did.

The policy fields are not filtered by decision: a `Deny` rule's policy carries
`isolationRequired`, `purposeJustificationRequired`, `purposeJustificationPrompt`,
`approvalRequired` and `approvalGroups` just like an `Allow` one. A spec that pairs
a `deny` rule with one of them may therefore be rejected when its policies are
written.

The pointer-typed booleans pass through instead of being dereferenced: for the
cookie, interstitial, launcher and isolation knobs an explicit `false` and an
absent field mean different things to Cloudflare. The three string knobs that the
API takes as plain values (`sameSiteCookieAttribute`, `customDenyMessage`,
`customDenyURL`) are sent only when set.

### Removing a knob

Removing a knob from a spec that is already applied **does not clear it** on the
existing Access application: an unset knob is dropped from the update payload, and
Cloudflare leaves the value it already holds. A field missing from the spec is not
a request to reset it to a default.

To relax a knob on an existing hostname, set it explicitly or start over:

- Booleans can be relaxed in place: an explicit `false` (`appLauncherVisible:
  false`) is sent in the payload instead of being omitted, so the change reaches
  Cloudflare.
- `cors: {}` sends an empty cross-origin object rather than omitting the field, so
  it is the one in-place way to drop the origins a previous spec allowed. Confirm
  the result in the dashboard.
- `allowedIdPs` and the three plain-value strings lose an empty value on the way
  out — the encoder drops an empty list, and `""` is omitted exactly like an unset
  field — so setting one to `[]` or `""` does not reach Cloudflare and the previous
  value stays. Delete the AccessPolicy (teardown removes the application) and apply
  it again to get a new application carrying only the knobs the spec now sets.

Policy-level knobs do converge, because policies are replaced rather than updated:
every reconcile deletes the policies this spec owns and creates the new set from the
spec, so `isolationRequired`, `purposeJustificationRequired`,
`purposeJustificationPrompt`, `approvalRequired` and `approvalGroups` are gone from
the new policies as soon as you remove them from the spec — no teardown needed.

### AccessCORS

The value of `cors`. Every field is a plain value rather than a pointer, and the
builder forwards the object whole; the API payload omits empty values, so an
unset field — and an explicit `false`, which is the same value — is not sent.
Leaving `cors` out of a spec sends nothing at all, which on an application that
already has a cross-origin policy leaves that policy in place — see
[Removing a knob](#removing-a-knob).

| Field | Type | Notes |
|-------|------|-------|
| `allowedMethods` | `[]string` | Methods a cross-origin request may use. Items `MinLength=1`. |
| `allowedOrigins` | `[]string` | Origins a cross-origin request may come from. Items `MinLength=1`. |
| `allowedHeaders` | `[]string` | Headers a cross-origin request may send. Items `MinLength=1`. |
| `allowAllMethods` | `bool` | Any method. |
| `allowAllHeaders` | `bool` | Any header. |
| `allowAllOrigins` | `bool` | Any origin. |
| `allowCredentials` | `bool` | A cross-origin request may carry credentials. |
| `maxAge` | `int` | Seconds a browser may cache the preflight response. `Minimum=0`; `0` is omitted. |

### ApprovalGroup

The value of `approvalGroups[]`, read only when `approvalRequired` is `true`. No
CRD defaults. An omitted `approvalsNeeded` is `0`, which the builder forwards as
"unset" — the field is omitted from the API payload — so Cloudflare applies its
own default. `emailListUUID` has no `MinLength`: leaving it empty is exactly how a
group names its approvers directly through `emailAddresses`. A group that names
neither is operator error, and Cloudflare rejects it loudly rather than the
controller dropping an approver the operator named.

| Field | Type | Notes |
|-------|------|-------|
| `emailListUUID` | `string` | Cloudflare Access email list holding the approvers. Empty when `emailAddresses` is used. |
| `emailAddresses` | `[]string` | Approvers by address. Items `MinLength=1`. |
| `approvalsNeeded` | `int` | How many of the group must approve. `Minimum=1`; unset (`0`) lets Cloudflare apply its default. |

### AccessRule

| Field | Type | Notes |
|-------|------|-------|
| `decision` | `Allow` \| `Deny` \| `Bypass` \| `ServiceAuth` | Default `Allow`. See [Decisions](#decisions). |
| `emails` | `[]string` | **v1 include shorthand.** Merged into the effective include. |
| `emailDomains` | `[]string` | **v1 include shorthand.** Merged into the effective include. |
| `everyone` | `*bool` | **v1 include shorthand.** `true` includes any identity. |
| `serviceTokens` | `[]string` | **v1 include shorthand.** Access service-token client IDs. |
| `include` | `*AccessSelectors` | Who the rule applies to, **OR**-ed. Merged with the flat fields above. |
| `require` | `*AccessSelectors` | Narrowing conditions, **AND**-ed. Every term must also hold. |
| `exclude` | `*AccessSelectors` | Identities to refuse, **NOT**-ed, even when the include selected them. |

The three lists map one-to-one onto Cloudflare's `include`, `require` and
`exclude` term lists. **One rule is one Access policy.** AND is *not* expanded
into extra policies and neither is NOT: `require` becomes the policy's require
list, `exclude` its exclude list, and Cloudflare evaluates them as
`include AND (all requires) AND NOT (any exclude)`.

| List | Logic | On its own |
|------|-------|------------|
| `include` (+ v1 flat fields) | OR — any term admits | admits the named identities |
| `require` | AND — every term must hold | **admits no one** |
| `exclude` | NOT — any term refuses | **admits no one** |

A rule whose effective include selects nobody emits no policy at all (Cloudflare
rejects an empty include). That cannot leave a hostname unprotected, because
[the invariant](#lockout-safety) already rejects a spec whose every rule is
selector-less.

### AccessSelectors

One reusable type, used by `include`, `require` and `exclude` alike. Every field
is optional and an empty struct selects nobody. Each typed field maps to one
`AccessGroup*` selector in the Cloudflare Access API. The JSON keys are the
library's own struct tags — that is the term Cloudflare receives — so a `raw` term
meant to stand in for a typed selector can be copied from this column:

| Field | Type | Maps to (`cloudflare-go` v0.119) |
|-------|------|----------------------------------|
| `emails` | `[]string` | `AccessGroupEmail` — `{"email":{"email":…}}` |
| `emailDomains` | `[]string` | `AccessGroupEmailDomain` — `{"email_domain":{"domain":…}}` |
| `everyone` | `*bool` | `AccessGroupEveryone` — `{"everyone":{}}` |
| `serviceTokens` | `[]string` (client IDs) | `AccessGroupServiceToken` — `{"service_token":{"token_id":…}}` |
| `anyValidServiceToken` | `*bool` | `AccessGroupAnyValidServiceToken` — `{"any_valid_service_token":{}}` |
| `ipRanges` | `[]string` (CIDR) | `AccessGroupIP` — `{"ip":{"ip":…}}` |
| `countries` | `[]string` (ISO-3166-1 alpha-2) | `AccessGroupGeo` — `{"geo":{"country_code":…}}` |
| `loginMethods` | `[]string` (IdP IDs) | `AccessGroupLoginMethod` — `{"login_method":{"id":…}}` |
| `authMethod` | `*string` (e.g. `mfa`) | `AccessGroupAuthMethod` — `{"auth_method":{"auth_method":…}}` |
| `devicePostures` | `[]string` (integration UIDs) | `AccessGroupDevicePosture` — `{"device_posture":{"integration_uid":…}}` |
| `validCertificate` | `*bool` | `AccessGroupCertificate` — `{"certificate":{}}` |
| `certificateCommonNames` | `[]string` | `AccessGroupCertificateCommonName` — `{"common_name":{"common_name":…}}` |
| `githubOrgs` | `[]GitHubOrgRef` (`org`, `team?`, `identityProviderId`) | `AccessGroupGitHub` — `{"github-organization":{"name":…,"team":…,"identity_provider_id":…}}` |
| `accessGroups` | `[]string` (Cloudflare Access group IDs) | `AccessGroupAccessGroup` — `{"group":{"id":…}}` |
| `raw` | `[]apiextensionsv1.JSON` | appended verbatim to the term list — see [raw](#raw-escape-hatch) |

One caveat when copying the `githubOrgs` term by hand: `team` is `omitempty` in the
library, so a rule that names no team sends only `name` and `identity_provider_id`
— do not hand-build it with an empty `"team":""`, which is not the term the builder
produces.

Boolean selectors emit a term only when `true`; `false` and an absent field
select nobody. String values are trimmed and a blank value is skipped. For the
`[]string` fields, `MinLength=1` on the items already refuses an empty string at
admission, which leaves only a whitespace-only value for that skip to catch.
`authMethod` and `githubOrgs[].team` carry no `MinLength`, and they behave
differently: a blank `authMethod` emits no term and so adds no condition, while a
blank `team` still emits its `github-organization` term with `team` omitted —
which widens that term to the whole organization, exactly as the caveat above
says. Only a blank `org` drops the term.

```yaml
# everyone in the org except contractors
- decision: Allow
  include: {everyone: true}
  exclude: {emails: ["contractor@acme.com"]}
```

### Effective include and the v1 flat fields

The four v1 rule fields (`emails`, `emailDomains`, `everyone`, `serviceTokens`)
still work and are never removed in `v1alpha1`. They are **include shorthand**:
the rule's *effective include* is the flat fields ∪ `include.*`, and both the
lockout invariant and the builder read that one merged value, so a rule can never
pass admission and then compile into a policy with no include term. `include` is
the preferred spelling for new policies.

Merged terms keep a deterministic order — flat values first, in field order. A
value named by both a flat field and `include` collapses into one term; a value
duplicated inside a single field is still sent twice, which is the bytes a v1-only
spec has always sent.

## Decisions

| Decision | Cloudflare term-list decision | Meaning |
|----------|-------------------------------|---------|
| `Allow` (default) | `allow` | Admit the matched identities, subject to Access. |
| `Deny` | `deny` | Reject them. The Cloudflare UI calls this *Block*. |
| `Bypass` | `bypass` | Let them through with no login. |
| `ServiceAuth` | `non_identity` | Admit the matched **service tokens** without an end-user identity. Pair it with `serviceTokens` or `anyValidServiceToken` in the include. |

An unset `decision` is the CRD default `Allow`.

## Lockout safety

An Access application whose policies admit no one is a lockout, not a policy, so
a spec is rejected as `InvalidRules` unless **at least one rule** satisfies both:

- its decision admits — `Allow`, `Bypass` or `ServiceAuth` (an unset decision
  counts, since the CRD defaults it to `Allow`); and
- its **effective include** selects at least one identity.

`require` and `exclude` never count as admitting: they narrow an identity that was
already admitted, so a rule that only requires conditions, or only excludes
people, admits no one. Deny-only specs are rejected the same way.

An invalid **edit** fails closed: the hostname keeps the policies it already had
and is never made public, and only deleting the AccessPolicy removes protection.

## Status conditions

`Accepted` and `Programmed`, with reasons: `Programmed`, `InvalidRules`,
`TargetNotFound`, `NoServedHostnames`, `Conflicted` (an older AccessPolicy owns a
targeted hostname), `ForeignApplication` (another installation/tool owns the
Cloudflare app).

Every one of these is written by the controller **after the API server accepted
the object**: the CRD carries no `x-kubernetes-validations` rules and this project
ships no validating webhook, so a successful `kubectl apply` is not evidence that
the policy admits anyone or will provision. `InvalidRules` in particular is the
controller's own lockout invariant firing on a spec the API server took happily —
no Cloudflare call is made for it, and an already-provisioned application keeps its
previous policies. Read the status (and, for Cloudflare-side failures, the log).

## `raw` escape hatch

`raw` is for selector dimensions Cloudflare supports but this API does not model
yet. In cloudflare-go v0.119 four of them have no typed `AccessGroup*` struct, so
they are reachable only through `raw`: **WARP**, **Gateway**, **OIDC claim** and
**User Risk Score**. IdP-group selectors other than GitHub (Okta, Azure, GSuite,
generic SAML) have typed structs upstream but no CRD field yet; they also go
through `raw` for now.

Each entry must be a **non-empty JSON object** and is appended verbatim to the
term list, e.g. `{"gateway":{"id":"<gateway-rule-id>"}}`. Numbers keep their
literal text, so a large value is not rewritten by a float round-trip.

```yaml
- decision: Allow
  include:
    emailDomains: ["acme.com"]
  require:
    raw:
      - {"gateway": {"id": "<gateway-rule-id>"}}
```

A `raw` entry that is unparseable, empty, `null`, a scalar or an array **fails the
reconcile**; it is never silently dropped. The policies are shaped before anything
is written to Cloudflare, so a bad term leaves the hostname on the policies it
already had. Admission is looser than the builder: any non-blank entry counts as a
selector, so `raw: [{}]` passes the invariant and then fails at the builder — by
design, because a term Cloudflare rejects would otherwise take the whole policy
rewrite down after the previous policies were deleted.

`raw` is **advanced and unstable**: it is the untyped pass-through, it is not
validated against Cloudflare's schema here, and the shape of the object is
whatever the Cloudflare API accepts.

## Example

### v1 (still valid)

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

### v2: staff of acme.com AND in VN AND on a managed device

One rule becomes one Access policy: an include list of one email domain, a require
list of two terms.

```yaml
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: protect-internal
  namespace: apps
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: internal
  allowedIdPs: ["<idp-id>"]
  enableBindingCookie: true
  rules:
    - decision: Allow
      include:
        emailDomains: ["acme.com"]
      require:
        countries: ["VN"]
        devicePostures: ["<posture-integration-uid>"]
```

Cloudflare ends up with **one** policy whose `include` is
`[{"email_domain":{"domain":"acme.com"}}]` and whose `require` is
`[{"geo":{"country_code":"VN"}},{"device_posture":{"integration_uid":"…"}}]`.
The posture integration UID is not something the controller can create — see the
deploy runbook's Access v2 section.

## Runnable examples

[`hack/dev/accesspolicy/`](../../hack/dev/accesspolicy/) holds one manifest per
capability — v1 shorthand, `require`/AND, `exclude`/NOT, `ServiceAuth`, `raw`,
application knobs, policy knobs, mTLS/network — all targeting the `demo/echo`
HTTPRoute from [`hack/dev/scenarios/`](../../hack/dev/scenarios/). Apply them one
at a time: a second AccessPolicy targeting a hostname an older one claims is
reported `Conflicted` and leaves that hostname to its owner.

## Not supported (yet)

These are deliberate gaps, not bugs. Each needs a separate change, and none can be
worked around from an `AccessPolicy`:

- **Path-scoped protection** (gating `/admin` differently from `/`) — one Access
  application per served hostname, whatever the HTTPRoute's path matches are.
- **Reusable Access groups as a managed resource** — `accessGroups` *references* a
  Cloudflare group ID. Creating, updating and sweeping those groups is not
  modelled, so a group must exist in the account before a spec names it.
- **Service-token lifecycle** — `serviceTokens` references client IDs. The
  controller does not create, rotate or revoke tokens.
- **Typed selectors for most IdPs** — GitHub has a typed field (`githubOrgs`);
  Okta, Azure AD, GSuite and generic SAML group selectors have no CRD field and go
  through `raw`, even though cloudflare-go carries structs for them.
- **Clearing an application-level knob in place** — see
  [Removing a knob](#removing-a-knob): unset fields are omitted from the update, so
  a removed knob keeps its previous value until the application is recreated.
- **Atomic policy replacement** — policies are deleted and recreated per
  reconcile, so a spec that fails halfway leaves a partial policy set. It fails
  closed, never open.

## Token scope

Cloudflare API token needs **Account → Access: Apps and Policies → Edit** and
**Account → Access: Tags → Edit** (in addition to the tunnel/DNS scopes). The
token belongs in a Kubernetes Secret, never in a manifest or a flag default.
