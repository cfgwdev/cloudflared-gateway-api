# Manual Deploy & Test Runbook (Plan D) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to work through this runbook task-by-task. Steps use checkbox (`- [ ]`) syntax. **This is an operational bring-up + validation plan, not a TDD code plan** — each "verify" step is a `kubectl`/`curl` assertion with an expected result, not a unit test. Run it **after Plan 3 is executed** (it assumes the controller image, the proxy image, the `RouteTable` CRD, and the proxy all exist and work).

**Goal:** Stand up the controller by hand (no Helm) on a real cluster, then validate the whole system — control-plane status, Cloudflare infra, cluster-local data plane, real-edge traffic, the routing/match/filter matrix, and lifecycle teardown.

**Architecture:** Deploy raw manifests (`hack/dev/*` + `config/crd/bases` + generated RBAC), run the controller with Cloudflare credentials, then exercise `GatewayClass`/`Gateway`/`HTTPRoute` against a demo backend and assert behavior at each hop: K8s status → Cloudflare API state → in-cluster pods → cluster-local curl → edge curl.

**Tech Stack:** kind (local) or any k8s ≥1.29, `kubectl`, `cloudflared` (managed by the controller), a Cloudflare account + a zone you control, `curl`.

**Spec:** `docs/design/gateway-api-controller.md`. Prior plans: foundation, provisioning, httproute-control-plane, data-plane-proxy (`docs/superpowers/plans/`).

## Prerequisites (gather before Task 1)

- A **Cloudflare account** and a **zone you own** = `baseDomain` (e.g. `lab.example.com`). The zone's **"Always Use HTTPS"** and **automatic HTTPS rewrites** must be **OFF** (otherwise redirect tests see edge redirects they didn't ask for).
- A Cloudflare **API token** with: `Zone:Zone:Read`, `Zone:DNS:Edit`, `Account:Cloudflare Tunnel:Edit`. And the **account ID**. The Cloudflare Access section at the end needs one more scope on the same token: `Account → Access: Apps and Policies → Edit`.
- A cluster: `kind` for local/cluster-local tests; the same manifests work on a real cluster for edge tests. Know your cluster's `--cluster-domain` (default `cluster.local`).
- Images built from this branch: controller (`make image`) and proxy (`make proxy-image`).

> **Secrets hygiene:** put the API token only in a Kubernetes `Secret` (Task 2), never in a committed manifest or a flag in `deployment.yaml`. `hack/dev/cloudflare-api.example.yaml` is the template; copy it to an un-tracked file.
>
> Concretely: the dev install keeps it in the Secret `gateway/cloudflare-api`, keys `api-token` and `cloudflare-account-id` (the example file ships under a `cfgw-gateway-controller-dev` namespace and also carries an unused `cloudflare-tunnel-name` key — set the namespace to the controller's when you copy it), and the Deployment reads it through `secretKeyRef`. The token must never appear in a manifest, as a flag default, or pasted into a shell command. Add the Access scope in the Cloudflare dashboard, not in the repo.
>
> The Access scope is additive: a token without `Account → Access: Apps and Policies → Edit` keeps the tunnel, DNS and data plane working, because none of them call the Access API. It fails at the first `EnsureAccessApp` — the controller's first Access call, which lists the account's applications before it creates one — with a Cloudflare permission/`403` error, so the policy never reaches `Programmed=True` and nothing else is affected.

## Review Focus (what to watch for while validating)

- **Status must converge, not flap.** `Programmed`/`Accepted` should reach `True` and stay; a condition that oscillates means a reconcile loop (idempotency bug). *(Task 3.)*
- **Cloudflare state matches cluster state exactly.** Every live Gateway ⇒ one tunnel; every served hostname ⇒ one proxied CNAME + one `_cfgw_managed` TXT; no extras. *(Task 3 & 6.)*
- **Teardown leaves nothing remote.** After deleting the Gateway, the tunnel and all DNS records are gone from Cloudflare — a leak burns quota and is the whole reason the finalizer exists. *(Task 6.)*
- **Host isolation.** An unknown `Host` to the proxy returns `404`, not a default backend. *(Task 5.)*
- **Edge vs cluster-local parity.** A route that works cluster-local but not via the edge points at DNS/zone/edge config, not the proxy — isolate before debugging the proxy. *(Task 4.)*

---

### Task 1: Build images, create the cluster, install CRDs + RBAC

- [ ] **Step 1: Build and load images**

```bash
make image            # controller image, note the tag it prints
make proxy-image      # proxy image, note the tag
kind create cluster --name cfgw
kind load docker-image <controller-image:tag> <proxy-image:tag> --name cfgw
```

- [ ] **Step 2: Install the Gateway API standard bundle (v1.3.0 — must match `go.mod`)**

```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.3.0/standard-install.yaml
```
Verify: `kubectl get crd | grep gateway.networking.k8s.io` shows `gatewayclasses`, `gateways`, `httproutes`, `referencegrants`.

- [ ] **Step 3: Install this project's CRDs + RBAC**

```bash
kubectl apply -f config/crd/bases/            # gatewayclassconfigs, routetables
make manifests                                # (re)generate RBAC from kubebuilder markers
kubectl apply -f config/rbac/ 2>/dev/null || echo "no config/rbac — hand-write a ClusterRole (see Task 2)"
```
Verify: `kubectl get crd cfgw.dev` entries exist and are `Established`.

- [ ] **Step 4: Confirm the proxy ClusterRole exists** (Plan 3 Task 4 ships `cfgw-proxy` granting `get/list/watch` on `cfgw.dev/routetables`). `kubectl get clusterrole cfgw-proxy`. If absent, Plan 3 isn't fully applied — stop and finish it.

---

### Task 2: Deploy the controller

- [ ] **Step 1: Namespace + Cloudflare Secret**

```bash
kubectl apply -f hack/dev/ns.yaml             # the controller namespace
cp hack/dev/cloudflare-api.example.yaml /tmp/cf.yaml   # edit: token + account id, DO NOT commit
kubectl apply -f /tmp/cf.yaml
```

- [ ] **Step 2: Controller ServiceAccount + RBAC**

Apply the controller SA + ClusterRole/Binding (from `config/rbac` if generated; else hand-write a ClusterRole granting: gateway-api `gatewayclasses,gateways,httproutes,referencegrants` + `*/status` + `gateways/finalizers`; `cfgw.dev` `gatewayclassconfigs,routetables`; core `services,secrets,serviceaccounts,namespaces`; `apps/deployments`; `rbac.authorization.k8s.io/rolebindings`).

- [ ] **Step 3: Controller Deployment**

Update `hack/dev/deployment.yaml` (it's inherited from upstream — remove any `--ingress-class`/`--controller-class`/`--cloudflare-tunnel-name` flags, set the image, and wire the flags below), then apply.

```yaml
# container args (values are examples)
- --cloudflare-api-token=$(CF_API_TOKEN)   # from the Secret via env/secretKeyRef
- --cloudflare-account-id=<account-id>
- --proxy-image=<proxy-image:tag>
- --cluster-domain=cluster.local
- --namespace=<controller-ns>
- -v=1
```
Verify: `kubectl -n <ns> rollout status deploy/<controller>`; logs show the manager started and the gatewayclass/gateway/httproute controllers registered, no CrashLoop.

---

### Task 3: Control-plane bring-up + infra verification

- [ ] **Step 1: GatewayClassConfig + GatewayClass**

```yaml
apiVersion: cfgw.dev/v1alpha1
kind: GatewayClassConfig
metadata: { name: default }
spec: { baseDomain: lab.example.com }        # your zone
---
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: { name: cloudflare-tunnel }
spec:
  controllerName: cfgw.dev/controller
  parametersRef: { group: cfgw.dev, kind: GatewayClassConfig, name: default }
```
Verify: `kubectl get gatewayclass cloudflare-tunnel -o jsonpath='{.status.conditions[?(@.type=="Accepted")].status}'` → `True`.

- [ ] **Step 2: Gateway + demo backend + HTTPRoute**

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: { name: edge, namespace: demo }
spec:
  gatewayClassName: cloudflare-tunnel
  listeners: [{ name: http, protocol: HTTP, port: 80, allowedRoutes: { namespaces: { from: Same } } }]
---
# demo backend: any image serving HTTP (e.g. a hashicorp/http-echo or nginx) as Service "echo:80" in ns demo
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: echo, namespace: demo }
spec:
  parentRefs: [{ name: edge }]
  hostnames: ["echo.lab.example.com"]
  rules: [{ matches: [{ path: { type: PathPrefix, value: / } }], backendRefs: [{ name: echo, port: 80 }] }]
```
Verify, in order:
- Gateway `Programmed=True` and `status.addresses[0].value == edge-demo.lab.example.com`.
- HTTPRoute parent (ours) `Accepted=True` and `ResolvedRefs=True`.
- `kubectl get routetable -n demo` shows a CR for the Gateway with a rule for `echo.lab.example.com`.
- cloudflared pod + proxy pod in `demo` are `Running`/`Ready`.
- In Cloudflare: a tunnel `cfgw-gw-demo-edge` exists; proxied CNAMEs for `edge-demo.lab.example.com` and `echo.lab.example.com` + their `_cfgw_managed` TXT records exist.

---

### Task 4: Data-plane verification — cluster-local, then edge

- [ ] **Step 1: Cluster-local (no edge)**

```bash
kubectl -n demo run curl --image=curlimages/curl --restart=Never -it --rm -- \
  curl -s -H 'Host: echo.lab.example.com' http://<ProxyService>.demo.svc.cluster.local
```
Expected: the demo backend's response body. (This proves compile → RouteTable → proxy → backend, independent of Cloudflare.) `hack/dev/smoke-dataplane.sh` automates this.

- [ ] **Step 2: Real edge**

```bash
curl -sv https://echo.lab.example.com/
```
Expected: same backend body, HTTP 200, served through edge → tunnel → cloudflared → proxy → backend. If cluster-local worked but this doesn't: check DNS propagation (`dig echo.lab.example.com`), the zone's Always-Use-HTTPS setting, and the cloudflared pod's connection logs — not the proxy.

---

### Task 5: Routing / match / filter matrix

Apply each as an HTTPRoute (or rule) and `curl` the expected result. Keep them in `hack/dev/scenarios/`.

- [ ] **Path matching:** `Exact /a` vs `PathPrefix /a` vs `PathPrefix /` — requests to `/a`, `/a/b`, `/ab` land on the expected backend per precedence (`/ab` must NOT match prefix `/a`).
- [ ] **Method / header / query:** rules gated by `method: POST`, `headers: [{name: x-env, value: canary}]`, `queryParams: [{name: v, value: 2}]` — only matching requests hit the gated backend.
- [ ] **RequestRedirect:** a redirect filter → `curl -s -o /dev/null -w '%{http_code} %{redirect_url}'` shows the configured 3xx + `Location` (scheme/host/port honored).
- [ ] **RequestHeaderModifier:** backend echoes headers; confirm Set/Add/Remove applied.
- [ ] **URLRewrite (ReplacePrefixMatch):** prefix `/api` → `/`; request `/api/x` → backend sees `/x`.
- [ ] **Weighted backends:** two backends `{A:3, B:1}`; 100 requests split ~75/25.
- [ ] **Two routes, one hostname, different paths:** both attach; `attachedRoutes` on the listener == 2; each path routes correctly.
- [ ] **Cross-namespace backend + ReferenceGrant:** backend in `demo-backends`; without a `ReferenceGrant` the route is `ResolvedRefs=False RefNotPermitted` and its hostname gets **no** CNAME; add the grant → flips to `True` and DNS appears.
- [ ] **Negatives:** unknown `Host` → `404`; a route in a namespace the listener disallows → `Accepted=False NotAllowedByListeners`, not counted/served; an HTTPS listener with `tls.mode: Passthrough` → listener `Accepted=False`.

---

### Task 6: Lifecycle & teardown

- [ ] **Delete one HTTPRoute:** its hostname's CNAME + TXT disappear from Cloudflare, the `RouteTable` rule is removed, `curl` of that hostname → `404`; other routes unaffected.
- [ ] **Delete the Gateway:** it must not get stuck in `Terminating`. After the finalizer runs, confirm in Cloudflare that the tunnel `cfgw-gw-demo-edge` and all its DNS records are **gone**, and that the cloudflared/proxy Deployments, token Secret, proxy SA/RoleBinding are GC'd (owner ref).
- [ ] **Orphan sweep (optional):** manually create a stray `cfgw-gw-ghost` tunnel (or delete a Gateway while the controller is down), restart the controller, and confirm the periodic sweep deletes the orphan but never touches non-`cfgw-gw-` tunnels.

---

### Task 7 (optional): Conformance through the edge

- [ ] Run the `GATEWAY-HTTP` suite (Plan 3 Task 5): populate `.env.e2e` (`CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_ACCOUNT_ID`, `E2E_BASE_DOMAIN`), then `make conformance-test` (or the `go test ./test/conformance -args --gateway-class=cloudflare-tunnel --run-test=HTTPRouteSimpleSameNamespace --debug` loop). Expected: the setup gate + targeted tests green; foreign-`Host` tests skipped with the recorded reason.

---

## Cloudflare Access (opt-in)

An `AccessPolicy` names `HTTPRoute`s in its own namespace; for every hostname those routes serve through a Gateway this controller owns, it creates one self-hosted Cloudflare Access application. Turning it on is per hostname — no policy, no Access, and nothing above this section changes. Run these steps after Task 4, against a route that already answers through the edge, and keep the order: the teardown, conflict and deny-all steps deliberately leave the hostname unprotected or re-protected, so a skipped step makes the next one's expected result wrong.

The commands below use the dev install's names (`demo` namespace, HTTPRoute `echo`, hostname `echo.0xk3m.dev`, controller namespace `gateway`). Substitute yours; if you save the manifests as files instead of piping them, keep them under `hack/dev/`.

> **These steps create and delete a real Access application on the account.** Steps 4, 8 and 9 each provision one, Step 7 deletes one, and Step 9 ends with the hostname unprotected. On a shared account, pick a hostname nobody else depends on, and read the expected result before running each command — a skipped teardown leaves the hostname requiring login, and a half-run Step 9 leaves it open.

- [ ] **Step 1: Install the AccessPolicy CRD**

```bash
kubectl apply -f config/crd/bases/          # now also accesspolicies.cfgw.dev
kubectl wait --for=condition=Established crd/accesspolicies.cfgw.dev --timeout=60s
```

Expected: `customresourcedefinition.apiextensions.k8s.io/accesspolicies.cfgw.dev created`, then `condition met`. The chart ships the same file at `helm/cfgw-gateway-controller/crds/cfgw.dev_accesspolicies.yaml` if you install from the chart instead. `Error from server (NotFound)` on the `wait` means the tree you applied predates Plan 4.

- [ ] **Step 2: Widen the controller ClusterRole**

The controller now reconciles `accesspolicies` and writes their status. The chart's `helm/cfgw-gateway-controller/templates/clusterrole.yaml` already carries the rules; the raw manifest this runbook applies, `hack/dev/deployment.gateway.yaml`, predates Plan 4. Add these two entries under `rules:` of its ClusterRole:

```yaml
  - apiGroups:
      - cfgw.dev
    resources:
      - accesspolicies
    verbs:
      - get
      - list
      - watch
      - update
      - patch
  - apiGroups:
      - cfgw.dev
    resources:
      - accesspolicies/status
    verbs:
      - update
      - patch
```

then `kubectl apply -f hack/dev/deployment.gateway.yaml`. That re-applies the Deployment too, at the image pinned in the file — if you moved the image with `kubectl set image` in Task 1, point it back afterwards.

Verify:

```bash
kubectl auth can-i list accesspolicies.cfgw.dev \
  --as=system:serviceaccount:gateway:cfgw-gateway-controller -n demo
```

Expected: `yes`. If you skip this step, no `AccessPolicy` ever reconciles and the controller log repeats `cannot list resource "accesspolicies"` / `is forbidden` — the tunnel and routes keep working, which is what makes it easy to miss.

- [ ] **Step 3: Record the unprotected baseline**

```bash
curl -sS -o /dev/null -w '%{http_code}\n' https://echo.0xk3m.dev/
```

Expected: `200` (or whatever the backend itself returns) — this is the app answering. If this is not a success, fix Tasks 3–4 first: protecting a route that serves nothing yields `Programmed=False` and protects nothing.

- [ ] **Step 4: Apply a policy**

```bash
kubectl -n demo apply -f - <<'YAML'
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: echo
  namespace: demo
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: echo
  rules:
    - decision: Allow
      emailDomains: ["0xk3m.dev"]
YAML
```

`targetRefs` is a list (at least one) and every ref must name a resource in the policy's own namespace; v1 targets `HTTPRoute` only. `emailDomains` admits every address at that domain — use `emails` for individual accounts — and pick a domain you can actually receive mail at, or you lock yourself (and everyone else) out of the hostname.

- [ ] **Step 5: Expect `Programmed`**

```bash
kubectl -n demo get accesspolicy echo -o yaml | sed -n '/^status:/,$p'
```

Expected: both conditions `True`, both with reason `Programmed`.

```yaml
status:
  conditions:
    - lastTransitionTime: "..."
      message: policy accepted
      observedGeneration: 1
      reason: Programmed
      status: "True"
      type: Accepted
    - lastTransitionTime: "..."
      message: access applications programmed
      observedGeneration: 1
      reason: Programmed
      status: "True"
      type: Programmed
```

The controller log names the app it created: `kubectl -n gateway logs deploy/cfgw-gateway-controller | grep 'created access application'` → `"hostname"="echo.0xk3m.dev" "application-id"=...`.

Anything else is a real failure, and the reason says which:

| `Programmed=False` reason | What is wrong |
|---|---|
| `TargetNotFound` | A `targetRef` names no `HTTPRoute` in this namespace. |
| `NoServedHostnames` | The route exists but serves no hostname through a Gateway this controller owns — not `Accepted` on it, or its listener does not intersect its hostnames (Task 3). |
| `InvalidRules` | No rule selects anyone — see Step 9. |
| `Conflicted` | Another, older `AccessPolicy` owns the hostname — see Step 8. |

No conditions at all, plus an `ensure access application ...` error in the log, is the token scope from Prerequisites.

- [ ] **Step 6: Check from outside the cluster**

```bash
curl -sS -o /dev/null -D - https://echo.0xk3m.dev/ | grep -iE '^(HTTP|location)'
```

Expected:

```
HTTP/2 302
location: https://<your-team>.cloudflareaccess.com/cdn-cgi/access/login/echo.0xk3m.dev?...
```

The `location` varies by account — it may point at the team domain or back at the hostname — but it always contains `/cdn-cgi/access/login`, and a plain `curl` to the hostname gets it; no header or cookie is needed. In a browser the same URL now shows the Access login page instead of the echo, and only an address the rule admits gets through.

A **failure** looks like this instead:

```
HTTP/2 200
```

with the app's own headers, and `curl -s https://echo.0xk3m.dev/` printing `hello from echo`. That means the edge served the application without Access: the policy is not `Programmed` (Step 5), the hostname is not one the Access app covers (check the `Domain` the controller logged), or the app was never created. Read the policy status and the controller log before changing anything.

Access is enforced at the Cloudflare edge, not in the data plane. A request sent straight to the proxy Service (Task 4 Step 1, with `Host: echo.0xk3m.dev`) still reaches the backend unauthenticated — so keep the proxy Service cluster-internal and never treat an in-cluster `curl` as proof that a hostname is protected.

- [ ] **Step 7: Teardown removes the Access application**

```bash
kubectl -n demo delete accesspolicy echo
```

Expected: the command waits, then `accesspolicy.cfgw.dev "echo" deleted`. The wait is the `cfgw.dev/finalizer` finalizer: the object stays `Terminating` until the Cloudflare application is gone, and only then is the policy released. The log shows `deleted access application` with the hostname.

Verify:

```bash
kubectl -n demo get accesspolicy echo               # Error from server (NotFound)
curl -sS -o /dev/null -w '%{http_code}\n' https://echo.0xk3m.dev/   # 200
curl -s https://echo.0xk3m.dev/                     # hello from echo
```

The hostname is unprotected again, which is the point of the check: the app is gone, not merely detached.

If the policy stays `Terminating`, `DeleteAccessApp` is failing and the finalizer is doing its job — the log reads `teardown access policy ... delete access application <hostname>`; fix the Cloudflare error (usually the token scope) and it completes on the next reconcile. Do not remove the finalizer by hand; that orphans the application.

If the target `HTTPRoute` was deleted before the policy, the policy has no hostnames left to compute: its finalizer is released without deleting anything, the application survives, and the orphan sweep removes it within one sweep interval (10 minutes). The sweep only deletes applications tagged for this installation whose hostname no live policy claims, so another cluster's application on the same account is never touched.

- [ ] **Step 8: Conflict — a second policy on the same hostname**

Protection is per hostname, and a hostname has exactly one owner. Re-apply the Step 4 manifest (the teardown in Step 7 removed it), then add a second policy for the same route:

```bash
kubectl -n demo apply -f - <<'YAML'
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: echo-other
  namespace: demo
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: echo
  rules:
    - decision: Allow
      emails: ["someone@example.com"]
YAML

kubectl -n demo get accesspolicy echo-other -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Expected:

```
Accepted=False Conflicted: hostnames already claimed by another AccessPolicy: echo.0xk3m.dev
Programmed=False Conflicted: hostnames already claimed by another AccessPolicy: echo.0xk3m.dev
```

Nothing is provisioned for that hostname: the application keeps the owner's rules, and `curl` still returns `302` to the login page, which admits `0xk3m.dev` addresses and not `someone@example.com`. Ownership is the earliest live policy by creation time, then namespace, then name — computed from the cluster, so it is deterministic and holds while Cloudflare is unreachable.

Deleting the owner transfers the protection instead of ending it:

```bash
curl -sS -o /dev/null -D - https://echo.0xk3m.dev/ | sed -n '1p'   # HTTP/2 302, the gap check
kubectl -n demo delete accesspolicy echo
kubectl -n demo get accesspolicy echo-other -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
curl -sS -o /dev/null -D - https://echo.0xk3m.dev/ | sed -n '1p'   # still HTTP/2 302
```

Expected: `Accepted=True Programmed`, `Programmed=True Programmed`, and `302` before and after. There is no unprotected window because the leaver's teardown skips any hostname a live valid policy still claims, and the survivor updates the same application in place — the app is never deleted and recreated. `echo-other` is now the owner.

- [ ] **Step 9: Deny-all rules are rejected, and an edit down to them tears the app down**

An Access application with zero policies admits no one, so a policy whose rules select nobody is refused rather than created:

```bash
kubectl -n demo apply -f - <<'YAML'
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: deny-all
  namespace: demo
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: echo
  rules:
    - decision: Allow
YAML

kubectl -n demo get accesspolicy deny-all -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Expected:

```
Accepted=False InvalidRules: no rule selects anyone; an Access application with no policy admits no one
Programmed=False InvalidRules: no rule selects anyone
```

and nothing is created — `echo-other` still owns the hostname, so `curl` still returns `302`. (A rule with `everyone: false` selects no one too. An empty `rules:` list never reaches the controller: the CRD requires at least one rule and the API server rejects the apply.)

Editing a live policy down to that state is different and worth seeing, because it turns protection **off**:

```bash
kubectl -n demo apply -f - <<'YAML'
apiVersion: cfgw.dev/v1alpha1
kind: AccessPolicy
metadata:
  name: echo-other
  namespace: demo
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: echo
  rules:
    - decision: Allow
YAML

kubectl -n demo get accesspolicy echo-other -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
curl -sS -o /dev/null -w '%{http_code}\n' https://echo.0xk3m.dev/
```

Expected: `Accepted=False InvalidRules`, `Programmed=False InvalidRules`, and `200` — the policy's application is torn down, so the hostname stops being protected. It does not keep the previous permissive rules behind a status that says nothing is provisioned. Restoring a selector reprovisions the same application.

- [ ] **Step 10: Leave the cluster as you found it**

```bash
kubectl -n demo delete accesspolicy echo-other deny-all
curl -sS -o /dev/null -w '%{http_code}\n' https://echo.0xk3m.dev/   # 200
```

Both objects may already have nothing to delete. `echo-other`'s application went in Step 9, and `deny-all` never had one; the finalizers release as soon as that is confirmed. `hack/dev/smoke-access.sh <hostname> <namespace>` runs the read-only half of Steps 5–6 (conditions plus the `302` assertion) without creating or deleting anything.

---

## Notes

- **No Helm here by design** — raw manifests keep the bring-up transparent while the chart still carries upstream Ingress leftovers. A chart cleanup is a separate, later task; nothing below depends on it.
- **Cloudflare Access (Plan 4)** is opt-in and enforced at the edge, not in the data plane: see [Cloudflare Access (opt-in)](#cloudflare-access-opt-in). Delete the `AccessPolicy` to put a hostname back the way it was.
- Keep every manifest you apply under `hack/dev/` (gitignore the one holding the real token) so the whole bring-up is reproducible.
