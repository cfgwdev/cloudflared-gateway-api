# Manual Deploy & Test Runbook (Plan D) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to work through this runbook task-by-task. Steps use checkbox (`- [ ]`) syntax. **This is an operational bring-up + validation plan, not a TDD code plan** — each "verify" step is a `kubectl`/`curl` assertion with an expected result, not a unit test. Run it **after Plan 3 is executed** (it assumes the controller image, the proxy image, the `RouteTable` CRD, and the proxy all exist and work).

**Goal:** Stand up the controller by hand (no Helm) on a real cluster, then validate the whole system — control-plane status, Cloudflare infra, cluster-local data plane, real-edge traffic, the routing/match/filter matrix, and lifecycle teardown.

**Architecture:** Deploy raw manifests (`hack/dev/*` + `config/crd/bases` + generated RBAC), run the controller with Cloudflare credentials, then exercise `GatewayClass`/`Gateway`/`HTTPRoute` against a demo backend and assert behavior at each hop: K8s status → Cloudflare API state → in-cluster pods → cluster-local curl → edge curl.

**Tech Stack:** kind (local) or any k8s ≥1.29, `kubectl`, `cloudflared` (managed by the controller), a Cloudflare account + a zone you control, `curl`.

**Spec:** `docs/design/gateway-api-controller.md`. Prior plans: foundation, provisioning, httproute-control-plane, data-plane-proxy (`docs/superpowers/plans/`).

## Prerequisites (gather before Task 1)

- A **Cloudflare account** and a **zone you own** = `baseDomain` (e.g. `lab.example.com`). The zone's **"Always Use HTTPS"** and **automatic HTTPS rewrites** must be **OFF** (otherwise redirect tests see edge redirects they didn't ask for).
- A Cloudflare **API token** with: `Zone:Zone:Read`, `Zone:DNS:Edit`, `Account:Cloudflare Tunnel:Edit`. And the **account ID**. The Cloudflare Access section at the end needs two more scopes on the same token: `Account → Access: Apps and Policies → Edit` (create, update and delete self-hosted applications and their policies) and `Account → Access: Tags → Edit` (list and create the ownership tags an application references — Access tags are their own permission group in the token editor, listed separately from Apps and Policies).
- A cluster: `kind` for local/cluster-local tests; the same manifests work on a real cluster for edge tests. Know your cluster's `--cluster-domain` (default `cluster.local`).
- Images built from this branch: controller (`make image`) and proxy (`make proxy-image`).

> **Secrets hygiene:** put the API token only in a Kubernetes `Secret` (Task 2), never in a committed manifest or a flag in `deployment.yaml`. `hack/dev/cloudflare-api.example.yaml` is the template; copy it to an un-tracked file.
>
> Concretely: the dev install keeps it in the Secret `gateway/cloudflare-api`, keys `api-token` and `cloudflare-account-id` (the example file ships under a `cfgw-gateway-controller-dev` namespace and also carries an unused `cloudflare-tunnel-name` key — set the namespace to the controller's when you copy it), and the Deployment reads it through `secretKeyRef`. The token must never appear in a manifest, as a flag default, or pasted into a shell command. Add the Access scopes in the Cloudflare dashboard, not in the repo.
>
> The Access scopes are additive: a token without them keeps the tunnel, DNS and data plane working, because none of them call the Access API, and a policy that hits a missing scope never reaches `Programmed=True`. Both failures surface at the first `EnsureAccessApp`, before any application is created, and the error string says which scope is absent — that is the whole reason the tag check exists:
>
> - **Tags scope missing** — no application is attempted. The reconcile error reads `ensure access application <hostname>: list access tags: ... forbidden` (HTTP `403`). The tags are listed first, so this is the failure you see when both scopes are absent.
> - **Apps scope missing, Tags present** — the tag list succeeds and the ownership tags get created, then the error reads `ensure access application <hostname>: list access applications: ... forbidden`.
>
> Either way, look at the token before touching the manifests: an `AccessPolicy` with no conditions and one of those strings in the log is not a controller bug.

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
kubectl get ns gateway >/dev/null 2>&1 || kubectl create namespace gateway   # the live dev namespace
cp hack/dev/cloudflare-api.example.yaml /tmp/cf.yaml   # edit: token + account id + metadata.namespace: gateway, DO NOT commit
kubectl apply -f /tmp/cf.yaml
```

`hack/dev/ns.yaml` and the example Secret both name `cfgw-gateway-controller-dev`, while `hack/dev/deployment.gateway.yaml` and every later step here use `gateway`. Pick one namespace and put all three in it: the Deployment reads the token by name from its own namespace, so a Secret left behind in another namespace is simply not found, and the Access steps' `kubectl auth can-i` names `system:serviceaccount:gateway:...`.

- [ ] **Step 2: Controller ServiceAccount + RBAC**

Apply the controller SA + ClusterRole/Binding (from `config/rbac` if generated; else hand-write a ClusterRole granting: gateway-api `gatewayclasses,gateways,httproutes,referencegrants` + `*/status` + `gateways/finalizers`; `cfgw.dev` `gatewayclassconfigs,routetables,accesspolicies` + `accesspolicies/status`; core `services,secrets,serviceaccounts,namespaces`; `apps/deployments`; `rbac.authorization.k8s.io/rolebindings`). Leave the `accesspolicies` verbs out and the Access section's Step 2 fails with a message that looks unrelated to RBAC.

- [ ] **Step 3: Controller Deployment**

Apply `hack/dev/deployment.gateway.yaml`: it is the live dev manifest, in namespace `gateway`, with the removed Ingress flags already gone and `--cluster-domain`, `--proxy-image`, both probes and the `ghcr-pull` image pull secret in place. `hack/dev/deployment.yaml` holds the same objects in `cfgw-gateway-controller-dev` without `--cluster-domain`/`--proxy-image`; the two are not interchangeable, and every later step here assumes `gateway`. Point the image args at the tags you built, then apply.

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

An `AccessPolicy` names `HTTPRoute`s in its own namespace; for every hostname those routes serve through a Gateway this controller owns, it creates one self-hosted Cloudflare Access application. Turning it on is per hostname — no policy, no Access, and nothing above this section changes. Run these steps after Task 4, against a route that already answers through the edge, and keep the order: the teardown, conflict and lockout steps deliberately change who protects the hostname or leave it unprotected, so a skipped step makes the next one's expected result wrong.

The commands below use the dev install's names (`demo` namespace, HTTPRoute `echo`, hostname `echo.0xk3m.dev`, controller namespace `gateway`). Substitute yours; if you save the manifests as files instead of piping them, keep them under `hack/dev/`. `0xk3m.dev` is the author's dev zone — use a zone you control, since the commands create and delete records in it.

> **Keep the hostname one label below the apex.** Universal SSL covers `example.com` and `*.example.com` only. A deeper name such as `echo.demo.0xk3m.dev` is outside that certificate and fails at the TLS handshake — `curl: (35) ... sslv3 alert handshake failure` — long before Access is involved. Either stay one label deep or upload a certificate that covers the deeper name. The first live run hit exactly this: `access.demo.0xk3m.dev` never connected, and `access-lab.0xk3m.dev` did.

> **These steps create and delete a real Access application on the account.** Steps 4, 8 and 9 each provision one, Step 7 deletes one, and Step 10 deletes the last. On a shared account, pick a hostname nobody else depends on, and read the expected result before running each command — a skipped teardown leaves the hostname requiring login, and a half-run Step 10 leaves it protected.

- [ ] **Step 1: Install the AccessPolicy CRD**

```bash
kubectl apply -f config/crd/bases/          # now also accesspolicies.cfgw.dev
kubectl wait --for=condition=Established crd/accesspolicies.cfgw.dev --timeout=60s
```

Expected: `customresourcedefinition.apiextensions.k8s.io/accesspolicies.cfgw.dev created`, then `condition met`. The chart ships the same file at `helm/cfgw-gateway-controller/crds/cfgw.dev_accesspolicies.yaml` if you install from the chart instead. `Error from server (NotFound)` on the `wait` means the tree you applied predates Plan 4.

- [ ] **Step 2: Confirm the controller may write AccessPolicy status**

The controller reconciles `accesspolicies` and writes their status. Both rules — `accesspolicies` (`get`, `list`, `watch`, `update`, `patch`) and `accesspolicies/status` (`update`, `patch`) — ship in `hack/dev/deployment.gateway.yaml` as of `531d224`, and the chart carries the same ones in `helm/cfgw-gateway-controller/templates/clusterrole.yaml`. Nothing to paste: the manifest you applied in Task 2 already has them. An install older than `531d224` is the exception — re-apply the file from this branch before going further.

Confirm with the service account the Deployment actually runs as:

```bash
SA=system:serviceaccount:gateway:cfgw-gateway-controller
for verb in list update; do
  kubectl auth can-i "$verb" accesspolicies.cfgw.dev --as="$SA" -n demo
done
kubectl auth can-i update accesspolicies.cfgw.dev/status --as="$SA" -n demo
```

Expected: `yes` three times — `list` and `update` on `accesspolicies`, and `update` on `accesspolicies/status`. If any is `no`, no `AccessPolicy` ever reconciles and the controller log shows a `forbidden` / `cannot list resource` error naming `accesspolicies` (the API server wraps the message, so read the resource it names rather than matching the wording). The tunnel and routes keep working either way, which is what makes it easy to miss.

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
| `TargetNotFound` | A `targetRef` names no `HTTPRoute` in this namespace. Normal when the policy is applied before its route — the policy keeps its finalizer from the first reconcile, so it is not stuck and needs no re-apply; it provisions as soon as the route appears. |
| `NoServedHostnames` | The route exists but serves no hostname through a Gateway this controller owns — not `Accepted` on it, or its listener does not intersect its hostnames (Task 3). |
| `InvalidRules` | No rule admits anyone — no selector at all, or only `Deny` rules. See Step 9. |
| `Conflicted` | Another, older `AccessPolicy` owns the hostname — see Step 8. |
| `ForeignApplication` | Another installation (or another tool) already protects the hostname with an application tagged for a different cluster. It is never modified or deleted, and the policy keeps retrying with the error in the log. Delete that application, or target a hostname this installation owns. |

No conditions at all, plus an `ensure access application ...` error in the log, is a missing token scope — Prerequisites says which string means which of the two. Nothing was created, so fixing the token and letting the policy reconcile again is enough.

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

with the app's own headers, and `curl -s https://echo.0xk3m.dev/` printing `hello from echo`. That means the edge served the application without Access: the policy is not `Programmed` (Step 5), the hostname is not one the Access app covers (compare the `hostname` key the controller logged — the field Cloudflare calls `domain`), or the app was never created. Read the policy status and the controller log before changing anything.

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

The hostname is unprotected again, which is the point of the check: the app is gone, not merely detached. The first live run saw one more `302` for a few seconds after the delete before the `200` settled — edge propagation, not a leftover app; re-run the `curl` rather than re-creating anything.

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

- [ ] **Step 9: A lockout is rejected, and an edit down to one keeps the app**

An Access application with zero admitting policies admits no one, so a spec whose rules admit nobody — no selector at all, or only `Deny` rules — is refused rather than created:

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
Accepted=False InvalidRules: no rule admits anyone; add an Allow, Bypass or ServiceAuth rule that selects someone — the previously provisioned Access applications are left in place, and deleting the policy removes them
Programmed=False InvalidRules: no rule admits anyone
```

and nothing is created — `echo-other` still owns the hostname, so `curl` still returns `302`. A rule with `everyone: false` admits no one either, and a deny-only spec (`- decision: Deny` with `everyone: true`) is rejected the same way: v1 has no deny-list modelling, and an application nobody can pass is a lockout, not a policy. An empty `rules:` list never reaches the controller: the CRD requires at least one rule and the API server rejects the apply.

Editing a live policy down to that state is different and worth seeing, because it looks like a way to turn protection off — and is not:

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

Expected: `Accepted=False InvalidRules`, `Programmed=False InvalidRules`, and `302` — the application keeps the rules it had, so the hostname never becomes public. An invalid edit fails closed: it reports that nothing is programmed and leaves the previous protection in place, and the message says the application is removed only when the policy is deleted. Restoring an admitting rule reports `Programmed=True` again: the application is updated in place with the new rules, so there is no unprotected window, but it is not left untouched.

- [ ] **Step 10: Leave the cluster as you found it**

```bash
kubectl -n demo delete accesspolicy echo-other deny-all
curl -sS -o /dev/null -w '%{http_code}\n' https://echo.0xk3m.dev/   # 200
```

Both objects may already have nothing to delete. `echo-other`'s application is still in place from Step 9 and is removed now, by the policy deletion; `deny-all` never had one. The finalizers release as soon as the deletion is confirmed. `hack/dev/smoke-access.sh <hostname> <namespace>` runs the read-only half of Steps 5–6 (conditions plus the `302` assertion) without creating or deleting anything.

### What the first live run showed

The steps above were run end to end against a real zone (the author's `0xk3m.dev`, controller namespace `gateway`, `demo/echo`). What matched, recorded so a later run knows what correct looks like at the edge rather than only in the cluster:

| Check | Observed |
|---|---|
| Baseline before any policy (Step 3) | `200` — the application answering |
| Protected `curl` (Step 6) | `HTTP/2 302`, `location: https://<team>.cloudflareaccess.com/cdn-cgi/access/login/access-lab.0xk3m.dev?...` |
| Application in the account | name `cfgw: access-lab.0xk3m.dev`, type `self_hosted`, `session_duration` `24h`, tags `[cfgw-managed, cfgw-cluster-<id>]` |
| Policy on that application | name `cfgw: allow 0`, `decision` `allow`, `precedence` `1`, `include` `[{"email_domain":{"domain":"0xk3m.dev"}}]` |
| After deleting the policy (Step 7) | one transient `302`, then `200` once the edge caught up |
| After deleting the Gateway | `530`, no tunnel in the account, no `_cfgw_managed` DNS record left |

Two findings that cost time on that run and are not visible from the source alone:

- **The proxy image has to be pullable by the cluster, not just by your machine.** The per-Gateway proxy Deployment is built without `imagePullSecrets` (`pkg/gateway/proxy.go`), and only the controller Deployment carries one (`hack/dev/deployment.gateway.yaml`). Point `--proxy-image` at a private registry and the proxy pod sits in `ErrImagePull` / `ImagePullBackOff` with `failed to authorize: failed to fetch anonymous token ... 401 Unauthorized`, while the hostname answers `502` because the connector has no proxied backend. Workaround for a dev install, until the proxy learns to carry a secret: copy the registry pull secret into the Gateway's namespace, add it to `imagePullSecrets` on the per-Gateway ServiceAccount so the pods inherit it, and delete the stuck pod to let the Deployment recreate it. This is a known gap, not a misconfiguration to hunt.
- **Access ownership tags are account-level and outlive the application.** `EnsureAccessApp` lists the account's Access tags and creates `cfgw-managed` and `cfgw-cluster-<id>` before it creates the app, because Cloudflare rejects a create whose tags do not exist yet (`12130`). So teardown removes the application but leaves the two tags behind with `app_count` 0; that is intended — the next policy reuses them — but "nothing left in Cloudflare" holds for tunnels, DNS and applications, not for these tags. It is also why the token needs the tags scope before any application exists (see Prerequisites).

### v2 rule model: prerequisites, failure signatures, one verification

The v2 rule model (`include`/`require`/`exclude`, `ServiceAuth`, the selector
dimensions and the app/policy knobs) is documented field by field in
[`docs/crds/accesspolicy.md`](../../crds/accesspolicy.md). What follows is only
the operational part: what must already exist before a spec can use a selector,
how each failure looks, and one end-to-end check.

**Admin prerequisites the controller cannot create.** Every selector is a
*reference* to something on the account. A spec naming an ID that does not exist
is accepted by the API server and then fails at Cloudflare, or — worse for
posture and certificate terms — matches nobody, which the lockout invariant
cannot detect because the include is non-empty.

| Selector / knob | What must exist first | Where it comes from |
|---|---|---|
| `devicePostures` | A device posture **integration UID**: WARP enrolled on the fleet **and** a posture check producing that integration | Zero Trust → Reusable components → Posture checks |
| `validCertificate`, `certificateCommonNames` | A **root CA uploaded to the account *and* associated with the protected hostname(s)** — Access only matches the FQDNs a root CA is associated with, so an upload alone silently denies everyone — plus the client certificates that CA issues | Zero Trust → Access controls → Service credentials → Mutual TLS → **Associated hostnames** |
| `accessGroups` | An existing **Cloudflare Access rule-group ID**. v2 references groups; it does not manage their lifecycle | Zero Trust → Access controls → Policies → **Rule groups** tab |
| `githubOrgs` | A **GitHub IdP connection**; `identityProviderId` is that connection's ID, and `org`/`team` must be visible to it | Zero Trust → Integrations → Identity providers |
| `loginMethods`, `allowedIdPs` | **IdP connection IDs** from the same list | Zero Trust → Integrations → Identity providers |
| `serviceTokens`, `anyValidServiceToken` | Service tokens already created; v2 references them by **client ID** and does not create or rotate them | Zero Trust → Access controls → Service credentials → Service Tokens |
| `approvalGroups[].emailListUUID` | An existing Access **email list**, or use `emailAddresses` instead | Zero Trust → Reusable components → Lists |
| User Risk Score | **Risk scoring enabled** on the account; no typed struct in cloudflare-go v0.119, so it is reachable only through `raw` | Zero Trust → Teams & Resources → Users → Risk score |
| Gateway / WARP selectors | A Gateway rule / WARP configuration to reference; also `raw`-only | Zero Trust → Gateway |
| `emails`, `emailDomains`, `everyone`, `countries`, `ipRanges`, `authMethod` | Nothing beyond the two Access token scopes | — |

Three consequences worth stating plainly:

- **Plan tier is an account question, not a controller one.** Posture checks,
  Gateway rules, risk scoring and mTLS are Zero Trust features whose availability
  depends on the account's plan. The controller never checks the plan or the
  feature: if the dashboard does not offer the feature, the ID a spec needs simply
  does not exist, and the policy fails or matches nobody. Settle that on the
  account before writing the spec.
- **Browser Isolation is plan-gated but not ID-carrying.** `isolationRequired` is a
  plain boolean sent as `isolation_required` on each generated policy, not a
  reference: there is no ID to obtain, so there is nothing that can go stale. It is
  still plan-gated — Cloudflare documents isolation as requiring the Browser
  Isolation add-on — but the failure has no single shape: either Cloudflare accepts
  the policy and leaves the knob inert, or it rejects the policy and the reconcile
  reports that API error. Nothing in the CRD or the status tells you which, so
  verify by watching a session open in the remote browser. Most of the other
  features named in the bullet above take an ID from that table and fail the way a
  stale reference does; two do not, because they carry a bare value rather than a
  reference — `validCertificate` (`true`/`false`) and User Risk Score (a numeric
  score) — and for those the failure is the silent no-match described below, not a
  rejected ID.
- **Posture and certificate terms are silent when wrong.** A geo or email term is
  obviously wrong at the login page; a posture UID no enrolled device satisfies
  looks like a working policy that refuses everyone. Enroll one test device and
  confirm it passes before rolling the term out.

**Removing a knob does not clear it.** The application knobs (`cors`, the cookie
and launcher booleans, `allowedIdPs`, the deny-page strings) are applied by an
update that omits whatever the spec leaves unset, so Cloudflare keeps the value
the application already holds. Editing a spec to drop `cors`, or to drop
`allowedIdPs`, leaves the previous cross-origin policy or IdP list in place — an
absent field is not a request to reset it. Booleans can be relaxed in place by
setting them to `false`, and `cors: {}` sends an empty cross-origin object instead
of omitting the field; `allowedIdPs` and the deny-page strings are dropped when
empty, so they cannot be cleared in place at all. For those, delete the
AccessPolicy — teardown removes the application — and apply it again so a new
application is created with only the knobs the spec now sets.

**Policy-level knobs go on every policy, `deny` rules included.** `isolationRequired`,
`purposeJustificationRequired`, `purposeJustificationPrompt`, `approvalRequired` and
`approvalGroups` are properties of the Access policy, not of one rule, so the
builder sets them on every policy the spec generates — a `Deny` policy carries them
too. They also converge: policies are replaced on every reconcile rather than
updated, so removing one from the spec clears it from the new policies without any
teardown. Whether Cloudflare accepts, for instance, `approval_required` on a `deny`
policy is not visible from here; a spec that mixes a `deny` rule with one of those
knobs may fail the whole policy rewrite. If you need both, keep the denying rule in
a separate AccessPolicy.

**Token scopes are unchanged by v2.** Still exactly **Account → Access: Apps and
Policies → Edit** (create/update the application and replace its policies) and
**Account → Access: Tags → Edit** (list and create the ownership tags). v2 adds
no scope: `include`/`require`/`exclude` and every knob travel in the same
application and policy payloads v1 already used, and the CRD is still
`cfgw.dev/v1alpha1` `accesspolicies`, so the RBAC in Task 2 Step 2 needs no change
either. The token still lives **only** in the Kubernetes Secret from Task 2 —
never in a committed manifest, an argument, or a flag default.

**Telling the three failures apart.** They are all "the policy does not work", and
they are told apart by where the error appears, not by re-reading the spec:

| Failure | Where it appears | Signature | Was anything written? |
|---|---|---|---|
| Malformed `raw` term | controller **log/error only** — status conditions do not change | `ensure access application <hostname>: build access policies for <hostname>: access rule <i> require: raw term <n>: must be a non-empty JSON object` — the only `raw` rejection reachable in practice: `null`, `123`, `"x"`, `[]` and `{}` all parse, and each `raw` item is stored as a JSON value, so a syntax error cannot arrive through the API server | **No.** Policies are shaped before any Cloudflare call, so there is no `list access tags` / `create access application` line and the hostname keeps the policies it had |
| Spec admits no one | **status** on the AccessPolicy | `Accepted=False InvalidRules` and `Programmed=False InvalidRules`, message `no rule admits anyone; add an Allow, Bypass or ServiceAuth rule that selects someone …` | No; an already-provisioned application keeps its previous policies |
| Token scope missing | controller **log/error only**, no conditions at all | `ensure access application <hostname>: list access tags: … forbidden` (Tags absent, checked first) or `… list access applications: … forbidden` (Tags present, Apps absent), HTTP `403` | No application is attempted |

Two of those three leave the status untouched, so read the error string, not the
conditions: a `build access policies` segment means the spec is at fault, and it
is emitted before the tag list is touched, so a `raw` typo can never be a token
problem; a `list access tags` / `list access applications` segment means the
token. Conditions appear only in the second row, and only after the API server
accepted the object: the CRD carries no cross-field validation rules (no
`x-kubernetes-validations`) and the controller has no webhook, so a lockout spec
applies cleanly — it satisfies every structural constraint the schema states — and
is rejected afterwards by the controller's lockout invariant, which writes
`InvalidRules` to the status. An apply that succeeded therefore says nothing about
whether the spec admits anyone — read the status for that, and the log for the
other two.

**A fourth failure worth knowing: a rejected term leaves the hostname closed.**
Several v2 selectors are *references* to something on the account — a posture
integration UID, an Access group ID, a GitHub IdP ID, a login-method ID, an
approval email-list UUID, a service-token client ID — and Cloudflare validates each
one while the policies are being written. The rewrite deletes the application's
current policies first and then creates the new ones one at a time, so a stale ID
fails after the delete has already happened: `ensure access application
<hostname>: create access policy "cfgw: allow 0": …` in the log, with the
application left holding only the policies created before the failure — none, for
the common one-rule spec. The hostname stays closed (every request is still
redirected to the login page, then refused) until the reference is corrected and
the spec re-applied. Nothing about this is visible in the status: no condition
changes, and `Programmed` stays `True` from the last successful reconcile, so check
the log rather than the conditions, and re-check the reference against the table
above.

`InvalidRules` now also catches the v2 shapes: a rule with only `require`, only
`exclude`, every selector `false` or blank, or only `Deny` rules. `ServiceAuth`
satisfies the invariant too — it admits service tokens, not an end-user identity —
so a service-token-only policy is accepted, and the message names it alongside
Allow and Bypass.

**Verify a v2 policy.** Against the route from Task 4 (hostname `echo.0xk3m.dev`
here), replace the Step 4 policy with the worked example — staff of the domain AND
in one country AND on a managed device. **Substitute your own values**: `VN` is
the author's country and `<posture-integration-uid>` is a placeholder for the
integration you created above; leave either as-is and the policy will admit nobody
or fewer people than you meant:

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
      include:
        emailDomains: ["0xk3m.dev"]
      require:
        countries: ["VN"]
        devicePostures: ["<posture-integration-uid>"]
YAML

kubectl -n demo get accesspolicy echo -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
curl -sS -o /dev/null -D - https://echo.0xk3m.dev/ | grep -iE '^(HTTP|location)'
```

Expected: `Accepted=True Programmed` and `Programmed=True Programmed`. Those two
prove the spec compiled and was written; they say nothing about who gets in, and
**neither does the `302`**. Any hostname that already has an Access application
redirects to `/cdn-cgi/access/login/...` whether its policies admit your address
or admit nobody, because the policy is evaluated after you authenticate — a
require term no identity satisfies looks identical from the outside. A request
alone cannot tell "admits staff" from "admits nobody".

Confirm the **shape** in the dashboard; that is the discriminating check, because
AND and NOT are only visible there: Zero Trust → Access controls → Applications →
`cfgw: echo.0xk3m.dev` → Policies shows **one** policy, `cfgw: allow 0`, precedence
`1`. Edit it: *Include* holds one `email_domain` term, *Require* holds a `geo` term
and a `device_posture` term — that is the difference the `302` cannot show. Then
prove the outcome with one real login from an admitted identity: a browser that
satisfies the terms reaches the application, and an admitted address from outside
the country you named reaches the deny page instead, because the require list is
AND-ed onto the include. One rule is one policy — three rules show three policies,
never a cartesian expansion — and a rule whose effective include is empty produces
no policy at all, so its precedence number is absent from the sequence.

To check an `exclude`, add `exclude: {emails: ["someone@0xk3m.dev"]}` to the same
rule and expect the policy to gain an *Exclude* list while remaining a single
policy. `hack/dev/smoke-access.sh <hostname> <namespace>` still covers the
read-only half — the conditions and the `302` — for any v2 policy.

[`hack/dev/accesspolicy/`](../../../hack/dev/accesspolicy/) carries one runnable
manifest per capability — v1 shorthand, require/AND, exclude/NOT, ServiceAuth,
`raw`, application knobs, policy knobs, mTLS/network — all targeting this
runbook's `demo/echo` HTTPRoute. Apply them one at a time: a second AccessPolicy
targeting a hostname an older one claims is reported `Conflicted` and leaves that
hostname to its owner. What the rule model cannot do yet is listed under "Not
supported (yet)" in [`docs/crds/accesspolicy.md`](../../crds/accesspolicy.md).

---

## Notes

- **No Helm here by design** — raw manifests keep the bring-up transparent while the chart still carries upstream Ingress leftovers. A chart cleanup is a separate, later task; nothing below depends on it.
- **Cloudflare Access (Plan 4)** is opt-in and enforced at the edge, not in the data plane: see [Cloudflare Access (opt-in)](#cloudflare-access-opt-in). Delete the `AccessPolicy` to put a hostname back the way it was.
- Keep every manifest you apply under `hack/dev/` (gitignore the one holding the real token) so the whole bring-up is reproducible.
