# The version of oapi-codegen that internal/contabo/api.gen.go was written
# with. Raising it can rename generated types, so regenerate and run the tests.
OAPI_CODEGEN = github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.9.0

# The Kubernetes API server the tests start (internal/kubetest). Take the minor
# version of k8s.io/client-go in go.mod.
ENVTEST = sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3
ENVTEST_KUBERNETES = 1.38.0

KUBECONFORM = v0.8.0
# The schemas `make chart` compares with, stored so that a failed download cannot stop a
# release. After raising ENVTEST_KUBERNETES, or when the chart has a new kind of object,
# change the names or the commits here and run `make chart-schemas`.
SCHEMAS = test/schemas
KUBERNETES_SCHEMAS = https://raw.githubusercontent.com/yannh/kubernetes-json-schema/d1c4696e4196b30341bd6831f1eaead0585ce936
KUBERNETES_KINDS = clusterrole-rbac-v1 clusterrolebinding-rbac-v1 configmap-v1 deployment-apps-v1 \
  role-rbac-v1 rolebinding-rbac-v1 service-v1 serviceaccount-v1
CRD_SCHEMAS = https://raw.githubusercontent.com/datreeio/CRDs-catalog/949aa8790a8382b195262b7b0655f7c91989fb62
CRD_KINDS = monitoring.coreos.com/prometheusrule_v1 monitoring.coreos.com/servicemonitor_v1

CHART = charts/contabo-cloud-controller-manager
IMAGE = contabo-cloud-controller-manager:dev

.PHONY: build test e2e envtest lint chart chart-schemas image generate update-api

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

# Checks the chart and compares every object it makes with the stored schemas of
# Kubernetes and the Prometheus operator. Needs helm, and the network the first time.
chart: build/kubeconform-$(KUBECONFORM)/kubeconform
	helm lint --strict $(CHART) --values $(CHART)/ci/test-values.yaml
	helm template test $(CHART) --namespace kube-system --values $(CHART)/ci/test-values.yaml > build/chart.yaml
	$< -strict -summary -kubernetes-version $(ENVTEST_KUBERNETES) \
	  -schema-location '$(SCHEMAS)/{{.NormalizedKubernetesVersion}}-standalone{{.StrictSuffix}}/{{.ResourceKind}}{{.KindSuffix}}.json' \
	  -schema-location '$(SCHEMAS)/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
	  build/chart.yaml \
	  || { echo 'If it "could not find schema": name the kind in the Makefile and run make chart-schemas.' >&2; exit 1; }

build/kubeconform-$(KUBECONFORM)/kubeconform:
	mkdir -p build
	GOBIN='$(CURDIR)/$(@D)' go install github.com/yannh/kubeconform/cmd/kubeconform@$(KUBECONFORM)

# Fetches the stored schemas anew, all or none.
chart-schemas:
	rm -rf build/schemas
	mkdir -p build
	set -e; fetch() { curl -fsSL --create-dirs -o "build/schemas/$$2" "$$1"; }; \
	fetch $(KUBERNETES_SCHEMAS)/LICENSE LICENSE.kubernetes-json-schema; \
	fetch $(CRD_SCHEMAS)/LICENSE LICENSE.CRDs-catalog; \
	for kind in $(KUBERNETES_KINDS); do \
	  file=v$(ENVTEST_KUBERNETES)-standalone-strict/$$kind.json; fetch $(KUBERNETES_SCHEMAS)/$$file $$file; \
	done; \
	for kind in $(CRD_KINDS); do fetch $(CRD_SCHEMAS)/$$kind.json $$kind.json; done
	rm -rf $(SCHEMAS)
	mv build/schemas $(SCHEMAS)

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
