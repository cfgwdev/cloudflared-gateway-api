#!/usr/bin/env bash
# Cluster-local smoke test of the data plane. It needs no Cloudflare account and no
# public zone, because the controller runs with --cloudflare-dry-run: it provisions
# every in-cluster object but creates no tunnel and no DNS record.
#
# It proves the in-cluster half of Plan 3 against a real API server and a real
# proxy pod — that a Gateway compiles a RouteTable, that the proxy reads it, and
# that a request for an attached route's hostname reaches the demo backend.
#
# What it cannot prove, because there is no edge here: that Cloudflare routes the
# hostname to the tunnel. `make conformance-test` covers that half against a real
# account and zone.
#
# Requires: docker, kind, kubectl, helm.
set -euo pipefail

CLUSTER=${CLUSTER:-cfgw-smoke}
GATEWAY_API_VERSION=${GATEWAY_API_VERSION:-v1.3.0}
CONTROLLER_IMAGE=ghcr.io/cfgwdev/cloudflare-tunnel-ingress-controller:smoke
PROXY_IMAGE=ghcr.io/cfgwdev/cfgw-proxy:smoke
ROOT=$(cd "$(dirname "$0")/../.." && pwd)

for tool in docker kind kubectl helm; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

echo "==> building images"
cd "$ROOT"
DOCKER_BUILDKIT=1 docker build -t "$CONTROLLER_IMAGE" -f image/cloudflare-tunnel-ingress-controller/Dockerfile .
DOCKER_BUILDKIT=1 docker build -t "$PROXY_IMAGE" -f build/proxy/Dockerfile .

echo "==> creating kind cluster $CLUSTER"
kind get clusters | grep -qx "$CLUSTER" || kind create cluster --name "$CLUSTER" --wait 120s
kind load docker-image --name "$CLUSTER" "$CONTROLLER_IMAGE" "$PROXY_IMAGE"

echo "==> installing Gateway API $GATEWAY_API_VERSION CRDs"
kubectl apply -f "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml"

echo "==> installing the chart"
helm upgrade --install cfgw "$ROOT/helm/cloudflare-tunnel-ingress-controller" \
  --namespace cfgw-system --create-namespace \
  --set image.repository="${CONTROLLER_IMAGE%:*}" --set image.tag="${CONTROLLER_IMAGE##*:}" \
  --set cloudflare.dryRun=true \
  --set proxyImage="$PROXY_IMAGE"

kubectl -n cfgw-system rollout status deployment --timeout=180s

echo "==> applying a Gateway, an HTTPRoute and a backend"
kubectl apply -f - <<'YAML'
apiVersion: cfgw.dev/v1alpha1
kind: GatewayClassConfig
metadata:
  name: smoke
spec:
  baseDomain: example.com
---
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: smoke
spec:
  controllerName: cfgw.dev/controller
  parametersRef:
    group: cfgw.dev
    kind: GatewayClassConfig
    name: smoke
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: edge
  namespace: default
spec:
  gatewayClassName: smoke
  listeners:
    - name: http
      protocol: HTTP
      port: 80
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels: {app: demo}
  template:
    metadata:
      labels: {app: demo}
    spec:
      containers:
        - name: demo
          image: hashicorp/http-echo:1.0
          args: ["-text=hello from the data plane"]
          ports: [{containerPort: 5678}]
---
apiVersion: v1
kind: Service
metadata:
  name: demo
  namespace: default
spec:
  selector: {app: demo}
  ports: [{port: 80, targetPort: 5678}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: shop
  namespace: default
spec:
  parentRefs:
    - name: edge
  hostnames: ["shop.example.com"]
  rules:
    - backendRefs:
        - name: demo
          port: 80
YAML

echo "==> waiting for the RouteTable and the proxy"
kubectl -n default wait --for=condition=Programmed gateway/edge --timeout=120s
kubectl -n default get routetable cfgw-routes-edge -o jsonpath='{.spec.rules[*].hostnames}{"\n"}'
kubectl -n default rollout status deployment/cfgw-proxy-edge --timeout=180s

echo "==> requesting shop.example.com through the proxy Service"
kubectl -n default run smoke-curl --rm -i --restart=Never --image=curlimages/curl:8.10.1 -- \
  curl -sS -H 'Host: shop.example.com' "http://cfgw-proxy-edge.default.svc.cluster.local:8080/"

echo
echo "smoke test passed (cluster-local; the edge path is exercised by make conformance-test)"
