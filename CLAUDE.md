# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

This is a **Gateway API** controller that integrates with Cloudflare Tunnel to
expose Kubernetes Services to the internet without port forwarding or public IPs.
It watches Gateway API resources (`GatewayClass`, `Gateway`, `HTTPRoute`,
`ReferenceGrant`) plus this project's own `cfgw.dev` CRDs, and for each Gateway
provisions a dedicated in-cluster data plane that routes traffic arriving through
a Cloudflare Tunnel. Its controller name is `cfgw.dev/controller`.

This project is a fork of STRRL's `cloudflare-tunnel-ingress-controller`,
rebranded to `cfgw.dev` (org `cfgwdev`, module `github.com/cfgwdev/cloudflared-gateway-api`).
The original **Ingress** controller has been removed: there is no Ingress watch,
and the `--ingress-class` / `--controller-class` / `--cloudflare-tunnel-name`
flags no longer exist.

## Architecture

Traffic flows **through the Cloudflare edge**: a per-Gateway tunnel is the public
entry (replacing a LoadBalancer + public IP), and an in-cluster reverse-proxy is
the L7 router. Each `Gateway` gets a **dedicated data plane** — a proxy
Deployment + a cloudflared Deployment + a Cloudflare tunnel + a `RouteTable` CR —
while the controller itself is shared.

- **Control plane** — `cmd/controller/`, reconcilers in `pkg/gateway/`:
  - `gatewayclass_controller.go` — accepts GatewayClasses whose `controllerName` is `cfgw.dev/controller` (`ControllerName` constant here).
  - `gateway_controller.go` — provisions/tears down the per-Gateway data plane; finalizer `cfgw.dev/finalizer`.
  - `httproute_controller.go` — attaches routes to listeners and compiles them.
  - `accesspolicy_controller.go` — Cloudflare Access in front of served hostnames.
  - `compile.go` / `listeners.go` / `backends.go` / `attachment.go` — route→listener attachment and compilation into a `RouteTable`.
  - `provision.go` / `proxy.go` — build the per-Gateway proxy + cloudflared workloads.
  - `cloudflare.go` — `CloudflareProvisioner` (tunnels, DNS, Access); `naming.go` — deterministic per-Gateway/per-install names; `orphan_sweep.go` — delete remote objects no live resource claims; `access.go` — Access app/policy builders.
- **Data plane** — `cmd/proxy/`, logic in `pkg/dataplane/` (`router.go`-equivalent in `proxy.go`, `filters.go`, `table.go`, `hardening.go`): watches its `RouteTable` and serves requests.
- **Reused from the fork base** — `pkg/cloudflare-controller/` (tunnel client, DNS ownership) and `pkg/controller/controlled-cloudflared-*.go` (cloudflared Deployment/Secret builders) are invoked **per-Gateway** from the control plane, not as a single global connector.
- **APIs** — `apis/v1alpha1/`: `AccessPolicy`, `GatewayClassConfig`, `RouteTable` (group `cfgw.dev`). See [docs/crds/](docs/crds/).

## CRD changes

**When you add a CRD kind, or change the spec/status/validation of one in
`apis/v1alpha1`, update [`docs/crds/`](docs/crds/) in the same change** (new kind
→ new page + table row; changed kind → update its page), then run
`make manifests generate`. This keeps the human-facing CRD reference, the
generated schema, and the code in sync. See `docs/crds/README.md`.

## Development Commands

```bash
make setup              # install pre-commit hooks (prek) + tooling
make unit-test          # unit tests
go test -run TestName ./pkg/path/...   # a single test
make integration-test   # envtest-based integration tests
make manifests          # regenerate CRD YAML (config/crd/bases + helm crds)
make generate           # regenerate deepcopy
make image              # build container image
make dev                # live-reload dev loop
make conformance-test   # Gateway API GATEWAY-HTTP conformance (needs a real cluster + Cloudflare zone; see test/conformance/README.md)
```

Pre-commit hooks (via [prek](https://prek.j178.dev/), `prek.toml`) run `gofmt`,
`go vet`, `golangci-lint`. Run `make setup` after cloning.

## Configuration

Flags on `cmd/controller` (each has a matching env var):

- **Required:** `--cloudflare-api-token` (Secret only — never hardcode), `--cloudflare-account-id`. The managed DNS zone comes from `GatewayClassConfig.baseDomain`, not a flag.
- **Cloudflared:** `--cloudflared-protocol`, `--cloudflared-image`, `--cloudflared-image-pull-policy`, `--cloudflared-replica-count`, `--cloudflared-extra-args`, `--cloudflared-deployment-config`.
- **Proxy:** `--proxy-image`, `--proxy-replicas`.
- **Other:** `--namespace`, `--cluster-domain`, `--dns-comment-template`, `--cloudflare-dry-run`, `--leader-elect`, `--controller-deployment-name`, `--metrics-bind-address`, `--health-probe-bind-address`, `--log-level` / `-v`.

> The managed cloudflared Deployments still carry legacy annotation keys
> `strrl.dev/cloudflared-config-hash` and `strrl.dev/cloudflare-tunnel-token-secret-version`.
> Renaming them to `cfgw.dev/*` is a deliberate, deferred migration (it changes
> an annotation key, so it is not a pure string swap) — do not rename casually.

## Testing Strategy

- **Unit tests** live beside the code in `pkg/` (e.g. `pkg/gateway/access_test.go`, `pkg/dataplane/proxy_test.go`).
- **Integration tests** in `test/integration/` use Ginkgo/Gomega + envtest (`hack/install-setup-envtest.sh`).
- **Conformance** in `test/conformance/` runs the Gateway API GATEWAY-HTTP profile against the real Cloudflare edge — see its README for prerequisites.
- **E2E** in `test/e2e/` is **Ingress-era and currently stale** (it exercises the removed Ingress annotation model); it needs a rewrite or removal before it is meaningful again.

## Deployment

Helm chart in `helm/cfgw-gateway-controller/`. Example dev configs in `hack/dev/`.

## Planning docs

Specs under `docs/superpowers/specs/`, implementation plans under
`docs/superpowers/plans/`, the feature backlog in `docs/ROADMAP.md`, and design
notes / ADRs in `docs/design/` and `docs/adr/`.
