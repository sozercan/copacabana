CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
# The API server that tests install config/ in.
SETUP_ENVTEST ?= go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.2
ENVTEST_K8S_VERSION ?= 1.37.0
# Copa release in the worker image. Update the checksums, from the release's copacetic_checksums.txt, with the version.
COPA_VERSION ?= 0.16.0
COPA_SHA256_amd64 ?= 49fcebeaf5456b7aaaf9f9d2d03d89601e87138107d6567dd1e7b19ad81fa196
COPA_SHA256_arm64 ?= e19d15468226f26c651b34c66a51a941c6edf691261d7022ff55b23677c2cdf6
# Set to a Copa checkout to build that instead of using the release.
COPA_SRC ?=
GOARCH ?= $(shell go env GOARCH)
# Where `make images` pushes, and the same registry as nodes and pods reach it.
IMAGE_REGISTRY ?= localhost:5001
IN_CLUSTER_REGISTRY ?= kind-registry:5000
TAG ?= dev
KCTX ?= kind-copa

.PHONY: all
all: generate build test

.PHONY: generate
generate: ## Generate deepcopy code and CRDs.
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=config/crd

.PHONY: build
build:
	go build -o bin/copa-rollout-controller ./cmd/controller
	go build -o bin/copa-worker ./cmd/worker

.PHONY: check
check: generate lint build test ## Run everything CI runs.
	git ls-files -z '*.sh' hack/kubectl-copa | grep -zv demo-magic.sh | xargs -0 shellcheck -S error

.PHONY: test
test: ## Run the unit tests, and the manifests in config/ against a real API server.
	assets=$$($(SETUP_ENVTEST) use -p path $(ENVTEST_K8S_VERSION)) && KUBEBUILDER_ASSETS=$$assets go test -race ./...

.PHONY: lint
lint: ## Run the lint gates in .golangci.yml.
	golangci-lint fmt --diff ./...
	golangci-lint run ./...

.PHONY: copa
copa: ## Put the Copa binary for the worker image in bin/linux.
	mkdir -p bin/linux
ifeq ($(COPA_SRC),)
	curl -fsSL -o bin/copa.tar.gz https://github.com/project-copacetic/copacetic/releases/download/v$(COPA_VERSION)/copa_$(COPA_VERSION)_linux_$(GOARCH).tar.gz
	echo "$(COPA_SHA256_$(GOARCH))  bin/copa.tar.gz" | sha256sum -c -
	tar -xzf bin/copa.tar.gz -C bin/linux copa
	rm bin/copa.tar.gz
else
	cd $(COPA_SRC) && CGO_ENABLED=0 GOOS=linux go build -o $(CURDIR)/bin/linux/copa .
endif

.PHONY: images
images: copa ## Build controller and worker images and push them to the local registry.
	CGO_ENABLED=0 GOOS=linux go build -o bin/linux/copa-rollout-controller ./cmd/controller
	CGO_ENABLED=0 GOOS=linux go build -o bin/linux/copa-worker ./cmd/worker
	docker build -q -f Dockerfile.controller -t $(IMAGE_REGISTRY)/copa/copa-rollout-controller:$(TAG) bin/linux
	docker build -q -f Dockerfile.worker -t $(IMAGE_REGISTRY)/copa/copa-worker:$(TAG) bin/linux
	docker push -q $(IMAGE_REGISTRY)/copa/copa-rollout-controller:$(TAG)
	docker push -q $(IMAGE_REGISTRY)/copa/copa-worker:$(TAG)

.PHONY: kind
kind: ## Create the kind cluster and local registry.
	./hack/kind-up.sh

.PHONY: deploy
deploy: ## Install CRDs, admission policies and the controller into the kind cluster.
	KCTX=$(KCTX) IMAGE_REGISTRY=$(IMAGE_REGISTRY) IN_CLUSTER_REGISTRY=$(IN_CLUSTER_REGISTRY) TAG=$(TAG) ./hack/deploy.sh

.PHONY: demo
demo:
	./hack/demo.sh
