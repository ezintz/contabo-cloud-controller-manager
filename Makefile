# The version of oapi-codegen that internal/contabo/api.gen.go was written
# with. Raising it can rename generated types, so regenerate and run the tests.
OAPI_CODEGEN = github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.9.0

# The Kubernetes API server the tests start (internal/kubetest). Take the minor
# version of k8s.io/client-go in go.mod.
ENVTEST = sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3
ENVTEST_KUBERNETES = 1.37.0

KUBECONFORM = github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0
CHART = charts/contabo-cloud-controller-manager
IMAGE = contabo-cloud-controller-manager:dev

.PHONY: build test e2e envtest lint chart image generate update-api

build:
	go build ./...

# Runs everything against the stand-in for Contabo and an API server without
# nodes. Needs no account and no cluster, and switches nothing off.
test: envtest
	go test ./... -race -count=1

# Loses nodes of a real Kubernetes in local containers and measures how the pods
# move. Needs Docker, helm and kubectl, and nearly two hours; removes everything
# afterwards but its result in build/e2e. Some cases only:
#   make e2e ARGS="-cases cut-off,leader"
e2e:
	go run ./test/e2e $(ARGS)

# Downloads that API server and its etcd into build/, once.
envtest:
	go run $(ENVTEST) use $(ENVTEST_KUBERNETES) --bin-dir build/envtest

lint:
	golangci-lint run

# Checks the chart and compares every object it makes with Kubernetes' own
# schemas and those of the Prometheus operator, which it downloads. Needs helm.
chart:
	mkdir -p build
	helm lint --strict $(CHART) --values $(CHART)/ci/test-values.yaml
	helm template test $(CHART) --namespace kube-system --values $(CHART)/ci/test-values.yaml > build/chart.yaml
	go run $(KUBECONFORM) -strict -summary -kubernetes-version $(ENVTEST_KUBERNETES) \
	  -schema-location default \
	  -schema-location 'https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
	  build/chart.yaml

# Builds the image into the local Docker, for this computer's processor.
image:
	docker build --tag $(IMAGE) .

# Rewrites the client from the stored API description, corrected where the
# real API was seen to answer differently (api/corrections.go).
generate:
	mkdir -p build
	go run ./internal/tools/corrected > build/contabo-v1.corrected.yaml
	go run $(OAPI_CODEGEN) -config api/oapi-codegen.yaml build/contabo-v1.corrected.yaml

# Fetches Contabo's current API description and regenerates the client. Read
# `git diff api` afterwards: Contabo changes its API without announcing it.
update-api:
	mkdir -p build
	curl -fsSL -o build/contabo-v1.new.yaml https://api.contabo.com/api-v1.yaml
	cp build/contabo-v1.new.yaml api/contabo-v1.yaml
	$(MAKE) generate
