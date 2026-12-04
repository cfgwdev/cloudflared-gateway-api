# Manual Deploy & Test Runbook (Plan D) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to work through this runbook task-by-task. Steps use checkbox (`- [ ]`) syntax. **This is an operational bring-up + validation plan, not a TDD code plan** — each "verify" step is a `kubectl`/`curl` assertion with an expected result, not a unit test. Run it **after Plan 3 is executed** (it assumes the controller image, the proxy image, the `RouteTable` CRD, and the proxy all exist and work).

**Goal:** Stand up the controller by hand (no Helm) on a real cluster, then validate the whole system — control-plane status, Cloudflare infra, cluster-local data plane, real-edge traffic, the routing/match/filter matrix, and lifecycle teardown.

**Architecture:** Deploy raw manifests (`hack/dev/*` + `config/crd/bases` + generated RBAC), run the controller with Cloudflare credentials, then exercise `GatewayClass`/`Gateway`/`HTTPRoute` against a demo backend and assert behavior at each hop: K8s status → Cloudflare API state → in-cluster pods → cluster-local curl → edge curl.

**Tech Stack:** kind (local) or any k8s ≥1.29, `kubectl`, `cloudflared` (managed by the controller), a Cloudflare account + a zone you control, `curl`.

**Spec:** `docs/design/gateway-api-controller.md`. Prior plans: foundation, provisioning, httproute-control-plane, data-plane-proxy (`docs/superpowers/plans/`).

## Prerequisites (gather before Task 1)

- A **Cloudflare account** and a **zone you own** = `baseDomain` (e.g. `lab.example.com`). The zone's **"Always Use HTTPS"** and **automatic HTTPS rewrites** must be **OFF** (otherwise redirect tests see edge redirects they didn't ask for).
- A Cloudflare **API token** with: `Zone:Zone:Read`, `Zone:DNS:Edit`, `Account:Cloudflare Tunnel:Edit`. And the **account ID**.
- A cluster: `kind` for local/cluster-local tests; the same manifests work on a real cluster for edge tests. Know your cluster's `--cluster-domain` (default `cluster.local`).
- Images built from this branch: controller (`make image`) and proxy (`make proxy-image`).

> **Secrets hygiene:** put the API token only in a Kubernetes `Secret` (Task 2), never in a committed manifest or a flag in `deployment.yaml`. `hack/dev/cloudflare-api.example.yaml` is the template; copy it to an un-tracked file.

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

## Notes

- **No Helm here by design** — raw manifests keep the bring-up transparent while the chart still carries upstream Ingress leftovers. A chart cleanup is a separate, later task; nothing below depends on it.
- **If you later add Plan 4 (Access):** re-run Task 5 with a protected route — an unauthenticated request should be bounced at the edge and, direct-to-proxy, rejected by the proxy's JWT re-validation.
- Keep every manifest you apply under `hack/dev/` (gitignore the one holding the real token) so the whole bring-up is reproducible.
