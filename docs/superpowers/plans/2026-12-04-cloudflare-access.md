# Cloudflare Access Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Opt-in Cloudflare Access protection for HTTP routes, declared by a namespaced `AccessPolicy` CRD that attaches to an HTTPRoute via a GEP-713 `targetRef`; the controller provisions a self-hosted Access application + policies per served hostname, tears them down with a finalizer, and sweeps orphans — mirroring the existing tunnel/DNS lifecycle.

**Architecture:** A new `cfgw.dev/v1alpha1` namespaced CRD `AccessPolicy` carries `targetRefs` (to HTTPRoute, same namespace) + a minimal rule set (allow/deny/bypass by emails, email-domains, everyone, service-tokens) + optional session duration. A dedicated `AccessPolicyReconciler` resolves each target's served hostnames (reusing `IntersectingHostnames`), then drives Cloudflare through a widened `CloudflareProvisioner` seam: one self-hosted Access application per hostname, tagged for ownership exactly like managed DNS records are. Teardown and an orphan sweep reuse the tunnel/DNS ownership model so a foreign account's Access apps are never touched.

**Tech Stack:** Go, controller-runtime v0.25.x, k8s.io/api v0.37.x, sigs.k8s.io/gateway-api v1.3.0 (`apis/v1` + `apis/v1alpha2` for `LocalPolicyTargetReference`), cloudflare-go v0.119.0 (`access_application.go`, `access_policy.go`), controller-gen, envtest, httptest.

**Spec:** This plan is the spec — Plan 4 was deferred to be written against the executed code of Plans 1–3. It builds only on shipped code: `pkg/gateway/cloudflare.go` (CloudflareProvisioner), `pkg/gateway/attachment.go` (`IntersectingHostnames`), `pkg/gateway/gateway_controller.go` (finalizer + status pattern), `apis/v1alpha1` (CRD pattern), `cmd/controller/main.go` (reconciler + scheme wiring).

## Global Constraints

- Module path `github.com/cfgwdev/cloudflared-gateway-api`; API group `cfgw.dev`, version `v1alpha1`; controller identity `cfgw.dev/controller`; finalizer `cfgw.dev/finalizer` (reuse the existing `gateway.Finalizer` const — do not invent a second).
- The Cloudflare API token lives only in a Kubernetes Secret, never in a committed manifest or a flag default. Access needs two token permission groups in addition to the Plan 1–3 scopes: `Account → Access: Apps and Policies → Edit`, and `Account → Access: Tags → Edit` (list and create — the controller ensures its ownership tags exist before the application that references them, because Cloudflare rejects an application whose tags were never created, error 12130).
- Every Cloudflare object this controller creates is tagged for ownership; the sweep only ever deletes objects carrying this installation's tag (reuse `TunnelNamePrefix()`/`clusterTag` identity, see `pkg/gateway/naming.go`).
- Access applications are self-hosted type only. `targetRef` is same-namespace by construction (`LocalPolicyTargetReference` has no namespace field) — no ReferenceGrant path.
- TDD, DRY, YAGNI. Reuse `IntersectingHostnames` and the `meta.SetStatusCondition` pattern; do not duplicate hostname logic.
- Regenerate CRDs + deepcopy with `make manifests` / `make generate` (controller-gen) — never hand-edit `zz_generated.deepcopy.go` or the CRD YAML.

## Review Focus

- **AccessPolicy with no rules:** an Access app with zero policies admits no one (silent deny-all). The reconciler must reject it: `Accepted=False`, reason `InvalidRules`, and provision nothing. (Task 1 validation test + Task 3 reconcile test.)
- **Two AccessPolicies claiming the same hostname:** an Access app's `Domain` is unique per account; the second claimant must not clobber the first. First-writer-wins by ownership tag; the loser gets `Accepted=False`, reason `Conflicted`. (Task 3 test.)
- **Target HTTPRoute missing or not yet Accepted / has no served hostname:** no app is created; `Accepted=True` but `Programmed=False`, reason `TargetNotFound` or `NoServedHostnames`. (Task 3 tests.)
- **Wildcard served hostname (`*.example.com`):** passed to the Access app `Domain` verbatim (Cloudflare self-hosted apps accept wildcards); covered by a translation test so it is a decision, not an accident. (Task 2 test.)
- **Foreign Access apps (untagged or another installation's tag):** the orphan sweep lists all apps but deletes only ones carrying this installation's tag whose hostname no live AccessPolicy claims. (Task 4 test.)

---

### Task 1: AccessPolicy CRD

**Files:**
- Create: `apis/v1alpha1/accesspolicy_types.go`
- Modify: `apis/v1alpha1/groupversion_info.go` (add to `addKnownTypes`)
- Regenerate: `apis/v1alpha1/zz_generated.deepcopy.go`, `config/crd/**` (via `make generate manifests`)
- Test: `apis/v1alpha1/accesspolicy_types_test.go`

**Interfaces:**
- Produces:
  - `AccessRuleDecision string` with consts `AccessDecisionAllow = "Allow"`, `AccessDecisionDeny = "Deny"`, `AccessDecisionBypass = "Bypass"`.
  - `AccessRule struct { Decision AccessRuleDecision; Emails []string; EmailDomains []string; Everyone *bool; ServiceTokens []string }` (kubebuilder enum on `Decision`, default `Allow`).
  - `AccessPolicySpec struct { TargetRefs []gatewayv1alpha2.LocalPolicyTargetReference; SessionDuration *string; Rules []AccessRule }` (`TargetRefs` MinItems=1; `Rules` MinItems=1).
  - `AccessPolicyStatus struct { Conditions []metav1.Condition }`.
  - `AccessPolicy` / `AccessPolicyList` with `+kubebuilder:object:root=true`, `+kubebuilder:resource:scope=Namespaced`, `+kubebuilder:subresource:status`.
  - `HasRule(spec AccessPolicySpec) bool` — true when at least one rule carries at least one selector (emails/emailDomains/everyone==true/serviceTokens). Consumed by Task 3's validation.

- [ ] **Step 1: Write the failing test**

```go
func TestAccessPolicyRegisteredInScheme(t *testing.T) {
    s := runtime.NewScheme()
    require.NoError(t, AddToScheme(s))
    require.True(t, s.Recognizes(GroupVersion.WithKind("AccessPolicy")))
    require.True(t, s.Recognizes(GroupVersion.WithKind("AccessPolicyList")))
}

func TestHasRuleRejectsEmptySelectors(t *testing.T) {
    require.False(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Decision: AccessDecisionAllow}}}))
    require.True(t, HasRule(AccessPolicySpec{Rules: []AccessRule{{Decision: AccessDecisionAllow, EmailDomains: []string{"example.com"}}}}))
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./apis/v1alpha1/... -run 'TestAccessPolicy|TestHasRule' -v`
Expected: FAIL — `AccessPolicy` undefined.

- [ ] **Step 3: Implement the types and registration**

Write `accesspolicy_types.go` with the structs above and the kubebuilder markers. Add `&AccessPolicy{}, &AccessPolicyList{}` to `addKnownTypes` in `groupversion_info.go`. Implement `HasRule`. Run `make generate` to produce deepcopy methods.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./apis/v1alpha1/... -run 'TestAccessPolicy|TestHasRule' -v`
Expected: PASS

- [ ] **Step 5: Generate CRD manifest and commit**

```bash
make manifests
git add apis/v1alpha1/accesspolicy_types.go apis/v1alpha1/groupversion_info.go apis/v1alpha1/zz_generated.deepcopy.go config/crd
git commit -m "feat(access): add AccessPolicy CRD"
```

---

### Task 2: Cloudflare Access provisioning seam

**Files:**
- Modify: `pkg/gateway/cloudflare.go` (interface + `NoopProvisioner` + `cloudflareProvisioner`)
- Create: `pkg/gateway/access.go` (pure translation helpers)
- Test: `pkg/gateway/access_test.go`

**Interfaces:**
- Consumes: `AccessPolicySpec`, `AccessRule` (Task 1); `clusterTag`/`TunnelNamePrefix()` identity (`naming.go`).
- Produces (added to `CloudflareProvisioner`, `NoopProvisioner` returns zero/nil):
  - `EnsureAccessApp(ctx context.Context, hostname string, spec cfgwv1.AccessPolicySpec) error`
  - `DeleteAccessApp(ctx context.Context, hostname string) error`
  - `SweepOrphanAccessApps(ctx context.Context, liveHostnames []string) error`
- Produces (pure, in `access.go`, unit-tested without network):
  - `AccessOwnershipTags() []string` — `{"cfgw-managed", "cfgw-cluster-" + clusterTag}`.
  - `buildAccessApp(hostname string, spec cfgwv1.AccessPolicySpec) cloudflare.CreateAccessApplicationParams` — self-hosted, `Domain=hostname`, `SessionDuration` from spec (default `"24h"`), `Tags=AccessOwnershipTags()`, `Name="cfgw: "+hostname`.
  - `buildAccessPolicies(spec cfgwv1.AccessPolicySpec) []cloudflare.CreateAccessPolicyParams` — one per rule; `Decision` lower-cased (`Allow→allow`, `Deny→deny`, `Bypass→bypass`); `Include` built from selectors (`cloudflare.AccessGroupEmail`, `AccessGroupEmailDomain`, `AccessGroupEveryone`, `AccessGroupServiceToken`).
  - `ownedByThisInstall(tags []string) bool` — true iff `tags` contains `"cfgw-cluster-" + clusterTag`.

Note for the implementer: wire `EnsureAccessApp` as find-by-domain-among-owned → create or update app, then reconcile its policies; use the account `ResourceContainer` (`cloudflare.AccountIdentifier(accountID)`), per cloudflare-go v0.119 `access_application.go`/`access_policy.go`. The API wiring stays thin; all shaping lives in the tested pure helpers.

- [ ] **Step 1: Write the failing test**

```go
func TestBuildAccessAppSelfHostedTaggedWildcardOK(t *testing.T) {
    SetClusterIdentity("cluster-x")
    app := buildAccessApp("*.team.example.com", cfgwv1.AccessPolicySpec{})
    require.Equal(t, "*.team.example.com", app.Domain)
    require.Equal(t, "24h", app.SessionDuration)
    require.Contains(t, app.Tags, "cfgw-managed")
    require.True(t, ownedByThisInstall(app.Tags))
}

func TestBuildAccessPoliciesMapsSelectorsAndDecision(t *testing.T) {
    pols := buildAccessPolicies(cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{
        {Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}, Emails: []string{"a@x.io"}},
        {Decision: cfgwv1.AccessDecisionBypass, Everyone: ptr.To(true)},
    }})
    require.Len(t, pols, 2)
    require.Equal(t, "allow", pols[0].Decision)
    require.Len(t, pols[0].Include, 2) // email-domain + email
    require.Equal(t, "bypass", pols[1].Decision)
}

func TestOwnedByThisInstallRejectsForeignTag(t *testing.T) {
    SetClusterIdentity("cluster-x")
    require.False(t, ownedByThisInstall([]string{"cfgw-managed", "cfgw-cluster-deadbeef"}))
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./pkg/gateway/... -run 'TestBuildAccess|TestOwnedBy' -v`
Expected: FAIL — `buildAccessApp` undefined.

- [ ] **Step 3: Implement the helpers and widen the interface**

Add the three interface methods (+ `NoopProvisioner` no-op impls + `cloudflareProvisioner` real impls). Implement the pure helpers in `access.go`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./pkg/gateway/... -run 'TestBuildAccess|TestOwnedBy' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/gateway/cloudflare.go pkg/gateway/access.go pkg/gateway/access_test.go
git commit -m "feat(access): add Cloudflare Access provisioning seam"
```

---

### Task 3: AccessPolicy reconciler

**Files:**
- Create: `pkg/gateway/accesspolicy_controller.go`
- Modify: `pkg/gateway/attachment.go` (export served-hostname helper if not already reusable)
- Test: `pkg/gateway/accesspolicy_controller_test.go`

**Interfaces:**
- Consumes: `CloudflareProvisioner` Access methods (Task 2); `HasRule` (Task 1); `IntersectingHostnames` (`attachment.go`); `Finalizer` (`gateway_controller.go`).
- Produces:
  - `AccessPolicyReconciler struct { client.Client; Provisioner CloudflareProvisioner }`.
  - `RouteServedHostnames(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute) ([]string, error)` — the deduped, sorted served hostnames of an HTTPRoute across its parent Gateways' listeners, reusing `IntersectingHostnames`.
  - Condition reasons: `AccessReasonInvalidRules`, `AccessReasonTargetNotFound`, `AccessReasonNoServedHostnames`, `AccessReasonConflicted`, `AccessReasonProgrammed`.

**Behavior:** deletion → `DeleteAccessApp` for every hostname the policy last served, then remove finalizer. Live → validate (`HasRule`; else `Accepted=False/InvalidRules`, provision nothing), add finalizer, resolve each `targetRef` to an HTTPRoute in the same namespace, compute served hostnames, `EnsureAccessApp` per hostname, set `Accepted`/`Programmed`. A hostname already owned by a different AccessPolicy → `Accepted=False/Conflicted` (skip it).

- [ ] **Step 1: Write the failing test**

```go
func TestReconcileProvisionsAccessAppForTargetRouteHostnames(t *testing.T) {
    // AccessPolicy targets route "web" (hostnames app.example.com) with one allow rule.
    // Fake provisioner records EnsureAccessApp calls.
    // Assert: EnsureAccessApp called with "app.example.com" and the spec;
    //         Accepted=True, Programmed=True.
}

func TestReconcileRejectsEmptyRules(t *testing.T) {
    // Rules present but no selectors.
    // Assert: no EnsureAccessApp call; Accepted=False, reason InvalidRules.
}

func TestReconcileTargetMissingIsNotProgrammed(t *testing.T) {
    // targetRef points at a non-existent HTTPRoute.
    // Assert: Accepted=True, Programmed=False, reason TargetNotFound; no app created.
}

func TestReconcileDeletionTearsDownAndReleases(t *testing.T) {
    // AccessPolicy with finalizer + deletionTimestamp.
    // Assert: DeleteAccessApp called for each served hostname; finalizer removed.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./pkg/gateway/... -run 'TestReconcile.*Access|TestReconcile.*Rules|TestReconcile.*Target|TestReconcile.*Deletion' -v`
Expected: FAIL — `AccessPolicyReconciler` undefined.

- [ ] **Step 3: Implement the reconciler**

Model `Reconcile` on `GatewayReconciler` (deletion-before-claim finalizer flow, `meta.SetStatusCondition`). Implement `RouteServedHostnames`. `SetupWithManager`: `For(&cfgwv1.AccessPolicy{}).Watches(&gatewayv1.HTTPRoute{}, enqueue AccessPolicies whose targetRef names the route)`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./pkg/gateway/... -run 'Access' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/gateway/accesspolicy_controller.go pkg/gateway/attachment.go pkg/gateway/accesspolicy_controller_test.go
git commit -m "feat(access): reconcile AccessPolicy into Cloudflare Access apps"
```

---

### Task 4: Orphan sweep, RBAC, and main wiring

**Files:**
- Modify: `pkg/gateway/orphan_sweep.go` (sweep owned Access apps with no live claimant)
- Modify: `cmd/controller/main.go` (register `AccessPolicyReconciler`)
- Modify: controller ClusterRole (RBAC for `accesspolicies` + `accesspolicies/status`) — same file the Plan 1–3 RBAC lives in
- Test: `pkg/gateway/orphan_sweep_test.go`, `pkg/gateway/rbac_test.go`

**Interfaces:**
- Consumes: `SweepOrphanAccessApps` (Task 2); `AccessPolicyReconciler` (Task 3).
- Produces: the sweep collects every served hostname of every live `AccessPolicy` into `liveHostnames` and calls `SweepOrphanAccessApps`, alongside the existing DNS sweep.

- [ ] **Step 1: Write the failing test**

```go
func TestSweepDeletesOwnedAccessAppWithoutClaimant(t *testing.T) {
    // Fake provisioner holds owned apps for h1 (claimed) and h2 (orphan) + a foreign app h3.
    // After sweep: SweepOrphanAccessApps received liveHostnames=[h1]; implementation
    // (tested in Task 2 via owned filter) must leave h3 untouched.
}

func TestClusterRoleGrantsAccessPolicy(t *testing.T) {
    // Assert the generated/declared ClusterRole includes verbs for
    // group cfgw.dev resource "accesspolicies" and "accesspolicies/status".
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./pkg/gateway/... -run 'TestSweep.*Access|TestClusterRole.*Access' -v`
Expected: FAIL.

- [ ] **Step 3: Implement sweep + RBAC + registration**

Extend the orphan sweep to gather live AccessPolicy hostnames and call `SweepOrphanAccessApps`. Add the `+kubebuilder:rbac` marker for `accesspolicies`/`accesspolicies/status` and run `make manifests`. Register `&gateway.AccessPolicyReconciler{Client: mgr.GetClient(), Provisioner: provisioner}` in `main.go` next to the other reconcilers.

- [ ] **Step 4: Run tests + full build**

Run: `go test ./... && go build ./...`
Expected: PASS / builds.

- [ ] **Step 5: Commit**

```bash
git add pkg/gateway/orphan_sweep.go pkg/gateway/orphan_sweep_test.go pkg/gateway/rbac_test.go cmd/controller/main.go config
git commit -m "feat(access): sweep orphan access apps, wire reconciler + RBAC"
```

---

### Task 5: End-to-end verification + runbook

**Files:**
- Modify: `docs/superpowers/plans/2026-12-04-deploy-and-test.md` (add an Access section)
- Create: `hack/dev/smoke-access.sh` (optional helper)

**Interfaces:**
- Consumes: a deployed controller with the Access token permission.

- [ ] **Step 1: Document the token permission delta**

Add to the runbook Prereqs: Access needs `Account → Access: Apps and Policies → Edit` and `Account → Access: Tags → Edit` on the API token (on top of Tunnel + DNS + Zone:Read). Token stays Secret-only. Record the two failure strings as well, so an operator can tell the scopes apart: a missing Tags scope fails before any application exists, with `list access tags: ... forbidden` (`403`), because `ensureAccessTags` runs first in `EnsureAccessApp`; a missing Apps scope, with Tags present, fails one step later with `list access applications: ... forbidden`.

- [ ] **Step 2: Add the manual verification steps**

Append to the runbook: apply an `AccessPolicy` targeting a working HTTPRoute (one allow rule, `emailDomains`), confirm `Accepted=True`/`Programmed=True`, then `curl -sI https://<hostname>` from outside → expect a `302` to the Cloudflare Access login (`/cdn-cgi/access/login`). Delete the AccessPolicy → confirm the Access app is gone and `curl` returns the app response again. Confirm destructive steps with the user first (real Access app create/delete).

- [ ] **Step 3: Commit**

```bash
git add docs/superpowers/plans/2026-12-04-deploy-and-test.md hack/dev/smoke-access.sh
git commit -m "docs(access): add Access bring-up and verification to runbook"
```

---

## Non-goals (v1)

- **Gateway-level targetRef.** v1 targets HTTPRoute only. Protecting every hostname of a Gateway via one AccessPolicy is a later extension (same CRD, add Gateway to the allowed `targetRef` kinds).
- **Rich policy model.** Only emails / email-domains / everyone / service-tokens as `Include`. Groups, IdP-specific rules, `Require`/`Exclude`, custom pages, and non-identity decisions are future additions.
- **Routes without explicit served hostnames** surface `Programmed=False/NoServedHostnames` rather than inheriting and expanding wildcard listener hostnames.
