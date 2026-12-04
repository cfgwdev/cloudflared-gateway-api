PROXY_IMAGE ?= ghcr.io/cfgwdev/cfgw-proxy:dev
CONFORMANCE_GATEWAY_CLASS ?= cfgw
CONFORMANCE_REPORT ?= conformance-report.yaml
E2E_CONTROLLER_IMAGE ?= cloudflare-tunnel-ingress-controller:e2e
ENVTEST_K8S_VERSION ?= 1.37.0

.PHONY: setup
setup:
	@command -v prek >/dev/null 2>&1 || { echo "prek not found, install it from https://prek.j178.dev/installation/"; exit 1; }
	prek install

.PHONY: dev
dev: setup
	skaffold dev --namespace cloudflare-tunnel-ingress-controller-dev --cache-artifacts=false

.PHONY: image
image:
	DOCKER_BUILDKIT=1 TARGETARCH=amd64 docker build -t ghcr.io/strrl/cloudflare-tunnel-ingress-controller -f ./image/cloudflare-tunnel-ingress-controller/Dockerfile . 

.PHONY: unit-test
unit-test:
	CGO_ENABLED=1 go test -race ./pkg/... ./cmd/... -coverprofile ./cover.out

# Fetch the envtest assets path in its own shell step, so a failed download
# stops the build instead of running the tests with an empty KUBEBUILDER_ASSETS.
.PHONY: integration-test
integration-test: setup-envtest
	set -e; \
	envtest_assets="$$(setup-envtest use $(ENVTEST_K8S_VERSION) -p path)"; \
	KUBEBUILDER_ASSETS="$$envtest_assets" CGO_ENABLED=1 go test -race -v -coverpkg=./... -coverprofile ./test/integration/cover.out ./test/integration/...

.PHONY: proxy-image
proxy-image:
	DOCKER_BUILDKIT=1 TARGETARCH=amd64 docker build -t $(PROXY_IMAGE) -f ./build/proxy/Dockerfile .

.PHONY: e2e-image
e2e-image:
	DOCKER_BUILDKIT=1 TARGETARCH=amd64 docker build --build-arg COVER=1 --build-arg RUNTIME_BASE=gcr.io/distroless/base-debian12:debug-nonroot -t $(E2E_CONTROLLER_IMAGE) -f ./image/cloudflare-tunnel-ingress-controller/Dockerfile .

.PHONY: conformance-test
conformance-test:
	go test ./test/conformance -timeout 60m -args \
	  --gateway-class=$(CONFORMANCE_GATEWAY_CLASS) --report-output=$(CONFORMANCE_REPORT)

.PHONY: e2e
e2e: e2e-image
	E2E_CONTROLLER_IMAGE=$(E2E_CONTROLLER_IMAGE) bash ./test/e2e/e2e.sh

.PHONY: setup-envtest
setup-envtest:
	bash ./hack/install-setup-envtest.sh

# Regenerate deepcopy code and the CRD, then publish the CRD to the Helm chart.
# Helm installs crds/ before the templates and never upgrades it, so this copy
# is what installs the GatewayClassConfig kind for a chart user.
.PHONY: manifests
manifests:
	controller-gen object paths=./apis/...
	controller-gen crd paths=./apis/... output:crd:artifacts:config=config/crd/bases
	@for crd in config/crd/bases/*.yaml; do \
	  { echo "# Generated from apis/v1alpha1/ by controller-gen; do not edit by hand."; \
	    echo "# Copied from config/crd/bases/ by 'make manifests'. Keep the two in sync."; \
	    cat "$$crd"; } > "helm/cloudflare-tunnel-ingress-controller/crds/$$(basename $$crd)"; \
	done

# Compile the Grafana dashboards from jsonnet sources into plain files
# under mixin/dist. Requires the jsonnet binary.
.PHONY: dashboards
dashboards:
	jsonnet mixin/dashboards/controller.jsonnet > mixin/dist/controller.json
	jsonnet mixin/dashboards/cloudflared.jsonnet > mixin/dist/cloudflared.json
