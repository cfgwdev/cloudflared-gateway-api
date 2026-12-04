# GATEWAY-HTTP conformance, through a real edge

The suite drives the Gateway API conformance profile against a Gateway this
controller provisioned: the request leaves the test process, resolves in DNS,
enters Cloudflare, comes down the tunnel, reaches cloudflared, the proxy, and the
demo backend.

## Prerequisites

- A cluster with the controller installed and a `GatewayClass` this controller
  accepted (`controllerName: cfgw.dev/controller`).
- The Gateway API CRDs at the version pinned in `go.mod` — the suite fails on a
  mismatch unless `--allow-crds-mismatch` is passed.
- A Cloudflare zone the API token can edit. **Turn off "Always Use HTTPS" and
  "Automatic HTTPS Rewrites"** for the run: both rewrite the scheme mid-request
  and the redirect assertions compare the exact `Location`.
- The Gateway API conformance manifests create their own Gateways and HTTPRoutes,
  so the operator's `GatewayClassConfig.baseDomain` must be a zone the controller
  publishes into.

## Running

```bash
make conformance-test
# or, against a single test while iterating:
go test ./test/conformance -timeout 60m -args \
  --gateway-class=<class> --run-test=HTTPRouteSimpleSameNamespace --debug
```

`CONFORMANCE_GATEWAY_CLASS` and `CONFORMANCE_REPORT` select the class and the
report path; the report is a YAML conformance summary suitable for CI artifacts.

## What is skipped, and why

`skip.go` records every skipped test with its reason. All of them drive a `Host`
in a foreign domain (`example.com`, `bar.com`, `*.wildcard.io`, ...), which no
record in the operator's zone resolves, so the request never reaches the tunnel.
That is a property of running through a public edge rather than of the
implementation: the same behaviours are covered in `test/integration/gateway`
against a real API server.
