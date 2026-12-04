# AccessPolicy Rule Model v2 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Extend the shipped v1 AccessPolicy so a rule can express Cloudflare Access Include (OR), Require (AND) and Exclude (NOT) over the full set of typed selector dimensions, add the ServiceAuth decision and the application/policy knobs, all additively on `v1alpha1`.

**Architecture:** One reusable `AccessSelectors` type is referenced three ways per rule and converted by a single function into the three `[]interface{}` term lists cloudflare-go already exposes. The reconciler, ownership, finalizer, sweep and `EnsureAccessApp` signature are untouched — the spec simply carries more. The only behavior changes live in the CRD types, the builder (`access.go`), and the provisioner's application-update path.

**Tech Stack:** Go, controller-runtime, `sigs.k8s.io/gateway-api` v1alpha2 (LocalPolicyTargetReference, unchanged), `cloudflare-go` v0.119.0, controller-gen, testify, envtest-free unit tests + the existing local-API-server harness in `cloudflare_access_test.go`.

**Spec:** `docs/superpowers/specs/2026-12-04-access-rule-model-v2-design.md`

## Global Constraints

- **Additive to `apis/v1alpha1` only.** No new API version, no conversion webhook. Every new field is optional; no existing field changes type, name or semantics.
- **v1 flat include fields (`Emails`, `EmailDomains`, `Everyone`, `ServiceTokens`) stay valid** as deprecated include shorthand, merged into the effective include. A v1 spec must produce byte-identical Cloudflare terms after this change.
- **cloudflare-go stays v0.119.0.** The four dimensions without a typed struct (WARP, Gateway, OIDC claim, User Risk Score) are expressed only via the `raw []apiextensionsv1.JSON` escape hatch.
- **Lockout-safety invariant preserved.** `HasRule` stays the admission/edit gate; a spec admits someone only via a rule whose decision is Allow/Bypass/ServiceAuth **and** whose effective include selects someone. `Require`/`Exclude` never count toward admitting.
- **Lifecycle machinery untouched:** ownership tags, finalizer teardown, orphan sweep, conflict resolution, foreign-app guard, served-hostname resolution. `EnsureAccessApp(ctx, hostname, spec)` keeps its signature.
- Selector values are trimmed and blank values skipped, exactly as v1 `accessInclude` does today.

## Review Focus

- **Application-update path drops new knobs.** `EnsureAccessApp` builds `UpdateAccessApplicationParams` by hand from a subset of fields (`cloudflare.go:257`); any app-level knob added to `buildAccessApp` but not copied there is silently lost whenever the app already exists. → Task 3.
- **Require-only / Exclude-only rule admits no one.** A rule with `require`/`exclude` but an empty effective include must be `InvalidRules`, never silently provisioned as a lockout. → Task 1.
- **v1 flat-field regression.** A spec using only the four legacy fields must yield the same include terms, names and precedence as before v2. → Task 2.
- **Flat ∪ include.* duplication.** The same email present in both a legacy field and `include.emails` must emit one include term, not two. → Task 2.
- **Malformed `raw` term.** An unparseable or empty `raw` entry must surface as a create error, not be silently dropped (a dropped term could widen access). → Task 2.

---

### Task 1: CRD types — `AccessSelectors`, rule/spec extension, extended `HasRule`

**Files:**
- Modify: `apis/v1alpha1/accesspolicy_types.go`
- Modify (generated): `apis/v1alpha1/zz_generated.deepcopy.go` (via `make generate`)
- Test: `apis/v1alpha1/accesspolicy_types_test.go` (create if absent)

**Interfaces:**
- Produces:
  - `type AccessSelectors struct{ Emails, EmailDomains, ServiceTokens, IPRanges, Countries, LoginMethods, DevicePostures, CertificateCommonNames, AccessGroups []string; Everyone, AnyValidServiceToken, ValidCertificate *bool; AuthMethod *string; GitHubOrgs []GitHubOrgRef; Raw []apiextensionsv1.JSON }`
  - `type GitHubOrgRef struct{ Org string; Team string; IdentityProviderID string }`
  - `AccessRule` gains `Include, Require, Exclude *AccessSelectors`
  - `AccessRuleDecision` gains `AccessDecisionServiceAuth = "ServiceAuth"`; enum marker updated to `Allow;Deny;Bypass;ServiceAuth`
  - `AccessPolicySpec` gains the optional app/policy knob fields named in the spec's "knobs" section
  - `func HasRule(spec AccessPolicySpec) bool` — unchanged signature, extended semantics
  - `func effectiveInclude(rule AccessRule) *AccessSelectors` (or equivalent helper) merging flat fields with `Include`

- [ ] **Step 1: Write the failing tests** in `accesspolicy_types_test.go`:

```go
// admit semantics
func TestHasRuleServiceAuthWithSelectorAdmits(t *testing.T)      // ServiceAuth + anyValidServiceToken ⇒ true
func TestHasRuleRequireOnlyRuleAdmitsNoOne(t *testing.T)         // rule with only Require set ⇒ false
func TestHasRuleExcludeOnlyRuleAdmitsNoOne(t *testing.T)         // rule with only Exclude set ⇒ false
func TestHasRuleFlatIncludeStillAdmits(t *testing.T)             // v1 Emails-only rule ⇒ true
func TestHasRuleV2IncludeSelectorAdmits(t *testing.T)            // Include{Countries:["VN"]} Allow ⇒ true
func TestHasRuleDenyOnlyStillRejected(t *testing.T)              // only Deny rules ⇒ false
```

- [ ] **Step 2: Run to verify they fail** — `go test ./apis/v1alpha1/ -run TestHasRule -v` — expect compile failure / FAIL.

- [ ] **Step 3: Add the types and extend `HasRule`.** Add `AccessSelectors`, `GitHubOrgRef`, the new `AccessRule`/`AccessPolicySpec` fields, the `ServiceAuth` decision + enum marker, and `apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"` import. Extend `ruleAdmits` to accept `AccessDecisionServiceAuth` and to test the *effective include* (flat ∪ `Include`) via `ruleSelectsSomeone`, which gains the new selector dimensions. `Require`/`Exclude` are not consulted by `ruleAdmits`.

- [ ] **Step 4: Regenerate deepcopy** — `make generate` — expect `zz_generated.deepcopy.go` updated and `go build ./...` clean.

- [ ] **Step 5: Run tests** — `go test ./apis/v1alpha1/ -v` — expect PASS.

- [ ] **Step 6: Commit** — `feat(access): v2 rule model types — selectors, require/exclude, ServiceAuth`

---

### Task 2: Builder — selector converter, Include/Require/Exclude, decision + app knobs

**Files:**
- Modify: `pkg/gateway/access.go`
- Test: `pkg/gateway/access_test.go` (extend)

**Interfaces:**
- Consumes: Task 1's `AccessSelectors`, `GitHubOrgRef`, extended `AccessRule`/`AccessPolicySpec`, `AccessDecisionServiceAuth`.
- Produces:
  - `func accessSelectors(sel *cfgwv1.AccessSelectors) ([]interface{}, error)` — nil ⇒ empty; trims/skips blanks; each dimension → its `AccessGroup*` struct per the spec's mapping table; `Raw` entries unmarshalled into `interface{}` and appended, returning an error on a malformed entry.
  - `buildAccessPolicies` now sets `Include` (from effective include), `Require`, `Exclude` and the policy-level knobs; `accessDecision` maps `ServiceAuth → "non_identity"`.
  - `buildAccessApp` now sets the application-level knobs in `CreateAccessApplicationParams`.
  - `buildAccessPolicies` signature may change to `([]cloudflare.CreateAccessPolicyParams, error)` so a malformed `raw` fails the reconcile; update callers in `cloudflare.go` accordingly.

- [ ] **Step 1: Write the failing tests:**

```go
func TestAccessSelectorsMapEveryTypedDimension(t *testing.T)   // one Include with country/ip/posture/loginMethod/authMethod/cert-CN/github/group ⇒ expected term JSON each
func TestBuildAccessPoliciesSetsRequireAsAnd(t *testing.T)     // rule.Require ⇒ params.Require populated, Include separate
func TestBuildAccessPoliciesSetsExcludeAsNot(t *testing.T)     // rule.Exclude ⇒ params.Exclude populated
func TestAccessDecisionServiceAuthMapsToNonIdentity(t *testing.T)
func TestFlatIncludeUnionedWithV2IncludeDedups(t *testing.T)   // same email in Emails and Include.Emails ⇒ one term
func TestV1FlatSpecProducesIdenticalTerms(t *testing.T)        // golden: a v1 spec ⇒ exactly today's []CreateAccessPolicyParams
func TestAccessRawTermIsPassedThrough(t *testing.T)            // Raw:[{"gateway":{"id":"g1"}}] ⇒ that object in Include
func TestAccessRawMalformedTermErrors(t *testing.T)            // Raw:[`{`] ⇒ error, no partial policy
func TestBuildAccessAppSetsApplicationKnobs(t *testing.T)      // AllowedIdPs/cookie/CORS/customDeny ⇒ set on params
```

- [ ] **Step 2: Run to verify they fail** — `go test ./pkg/gateway/ -run 'TestAccess|TestBuildAccess|TestFlat|TestV1Flat' -v` — expect FAIL.

- [ ] **Step 3: Implement.** Write `accessSelectors` (reusing the trim/skip logic of today's `accessInclude`, which it replaces for the include list). In `buildAccessPolicies`, compute the effective include (flat ∪ `rule.Include`), and set `Include`/`Require`/`Exclude` and the policy-level knobs; keep the "empty include ⇒ emit no policy" rule and stable index-based names/precedence. In `buildAccessApp`, set the application-level knobs. Thread the new `error` return up through `EnsureAccessApp` in `cloudflare.go`.

- [ ] **Step 4: Run tests** — `go test ./pkg/gateway/ -run 'TestAccess|TestBuildAccess|TestFlat|TestV1Flat' -v` — expect PASS.

- [ ] **Step 5: Full package** — `go test ./pkg/gateway/...` — expect PASS (regression on existing Access + reconciler tests).

- [ ] **Step 6: Commit** — `feat(access): build Include/Require/Exclude terms and application knobs`

---

### Task 3: Provisioner — application-update path parity

**Files:**
- Modify: `pkg/gateway/cloudflare.go` (the `UpdateAccessApplicationParams` construction in `EnsureAccessApp`, ~`cloudflare.go:257`)
- Test: `pkg/gateway/cloudflare_access_test.go` (extend)

**Interfaces:**
- Consumes: Task 2's `buildAccessApp` (now carrying app-level knobs) and the possibly-errorful `buildAccessPolicies`.
- Produces: an update that replays every field `buildAccessApp` set, so updating an existing application never drops a knob.

- [ ] **Step 1: Write the failing test** against the local API server harness already in this file:

```go
func TestEnsureAccessAppUpdateReplaysApplicationKnobs(t *testing.T)
// pre-create an owned app; call EnsureAccessApp with a spec carrying AllowedIdPs +
// SameSiteCookieAttribute + CustomDenyMessage; assert the captured
// UpdateAccessApplicationParams carries them (not just Domain/Name/Type/Session/Tags).
```

- [ ] **Step 2: Run to verify it fails** — `go test ./pkg/gateway/ -run TestEnsureAccessAppUpdateReplaysApplicationKnobs -v` — expect FAIL (knobs dropped).

- [ ] **Step 3: Implement.** Build `UpdateAccessApplicationParams` from the full `buildAccessApp` result (copy the new app-level fields alongside the existing ones). Prefer deriving the update from `params` so a future knob added to `buildAccessApp` is a one-line addition, not a silent drop.

- [ ] **Step 4: Run tests** — `go test ./pkg/gateway/ -run TestEnsureAccessApp -v` — expect PASS.

- [ ] **Step 5: Commit** — `fix(access): replay application knobs on update, not just create`

---

### Task 4: Generated CRD manifest, RBAC check, docs & runbook

**Files:**
- Modify (generated): the AccessPolicy CRD YAML under `config/crd/` and/or `helm/.../crds/` (whatever `make manifests` writes)
- Modify: the Access runbook under `docs/` (the one Plan 4 produced)
- Verify: `cmd/controller/main.go` RBAC markers (no change expected — same resource)

- [ ] **Step 1: Regenerate manifests** — `make manifests` — expect the AccessPolicy CRD to gain the new optional fields and the `ServiceAuth` enum value; `git diff` shows only additive schema changes.

- [ ] **Step 2: Verify the CRD applies** — `kubectl apply --dry-run=server -f <crd>` against any reachable cluster, or `--dry-run=client` offline — expect no schema errors (notably the `raw` field as `x-kubernetes-preserve-unknown-fields` / JSON).

- [ ] **Step 3: Update the runbook** — document, per new capability: which token scope / Zero-Trust tier each knob needs (device posture, risk score, mTLS, IdP groups are admin prerequisites), and a worked "staff AND in-country AND managed-device" example.

- [ ] **Step 4: Full build + test + vet** — `make unit-test && go vet ./...` — expect green.

- [ ] **Step 5: Commit** — `docs(access): regenerate v2 CRD and document rule-model v2`
