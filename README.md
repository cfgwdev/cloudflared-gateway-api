# cloudflared-gateway-api

A Kubernetes **Gateway API** controller that exposes Services to the internet
through **Cloudflare Tunnel** — no port forwarding, no public IPs, no
LoadBalancer. It implements the Gateway API HTTP profile (`GatewayClass`,
`Gateway`, `HTTPRoute`, `ReferenceGrant`) and adds Cloudflare-native extensions
(e.g. `AccessPolicy` for Zero Trust identity) as `cfgw.dev` CRDs.

Each `Gateway` gets a dedicated in-cluster data plane (a reverse-proxy + a
cloudflared connector + a Cloudflare tunnel); the tunnel is the public entry and
the proxy is the L7 router. Traffic flows through the Cloudflare edge.

> **Status:** Gateway API HTTP core profile works; Cloudflare Access is
> implemented; GATEWAY-HTTP conformance is being confirmed. See
> [`docs/ROADMAP.md`](docs/ROADMAP.md).
>
> This project is a fork of STRRL's `cloudflare-tunnel-ingress-controller`,
> rebranded to `cfgw.dev`. The original Ingress controller has been removed — this
> is Gateway API only.

## Prerequisites

- A Cloudflare account and a domain (DNS zone) on Cloudflare.
- A Cloudflare API token (provide it via a Kubernetes Secret only) with:
  `Zone:Zone:Read`, `Zone:DNS:Edit`, `Account:Cloudflare Tunnel:Edit`, and
  `Account:Access: Apps and Policies:Edit` (for `AccessPolicy`).
- Your Cloudflare Account ID.
- A Kubernetes cluster with public internet access, and the upstream Gateway API
  CRDs installed.

## Install

Install the controller with Helm from the chart in this repository:

```bash
helm upgrade --install --wait \
  cfgw-gateway-controller ./helm/cfgw-gateway-controller \
  --namespace cfgw-gateway-controller \
  --create-namespace \
  --set cloudflare.apiToken="<CLOUDFLARE_API_TOKEN>" \
  --set cloudflare.accountId="<CLOUDFLARE_ACCOUNT_ID>"
```

Then create a `GatewayClassConfig` (declaring your base DNS zone), a
`GatewayClass` with `controllerName: cfgw.dev/controller`, a `Gateway`, and your
`HTTPRoute`s. See [`docs/crds/`](docs/crds/) for the CRD reference and examples.

## Configuration

The controller is configured by CLI flags with matching environment variables
(required: `--cloudflare-api-token`, `--cloudflare-account-id`; the managed DNS
zone comes from `GatewayClassConfig.baseDomain`). The full flag list is in
[`CLAUDE.md`](CLAUDE.md#configuration).

## Monitoring

Ready-made Grafana dashboards are available for the controller
([25659](https://grafana.com/grafana/dashboards/25659)) and cloudflared traffic
([25660](https://grafana.com/grafana/dashboards/25660)); source and setup live in
[`mixin/`](mixin/).

![Grafana dashboard for the controller](./docs/assets/grafana-dashboard-controller.png)

![Grafana dashboard for cloudflared traffic](./docs/assets/grafana-dashboard-cloudflared.png)

## Local development with Skaffold

Install [Skaffold](https://skaffold.dev), then:

```bash
skaffold dev
```

The controller pod expects a Kubernetes `Secret` named `cloudflare-api` with
Cloudflare credentials; without it the pod fails with
`CreateContainerConfigError: secret "cloudflare-api" not found`. Provide it by
copying [`hack/dev/cloudflare-api.example.yaml`](./hack/dev/cloudflare-api.example.yaml)
to `hack/dev/cloudflare-api.yaml` (git-ignored) and filling in your credentials,
or by creating the secret manually:

```bash
kubectl create secret generic cloudflare-api \
  -n cfgw-gateway-controller-dev \
  --from-literal=api-token='your_api_token' \
  --from-literal=cloudflare-account-id='your_account_id'
```

See [`CLAUDE.md`](CLAUDE.md) for the build/test commands and architecture
orientation.

## Alternative

See also [adyanth/cloudflare-operator](https://github.com/adyanth/cloudflare-operator),
which integrates with Cloudflare Tunnel as a CRD.

## License

MIT. This fork preserves the original copyright and adds the fork's. See
[`LICENSE`](LICENSE).
