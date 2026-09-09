SHELL:=/usr/bin/env bash
RUN_NAMESPACE = metal3
GO_TEST_FLAGS = $(TEST_FLAGS)
DEBUG = --debug
COVER_PROFILE = cover.out
GO := $(shell type -P go)
GO_VERSION ?= 1.26.11

ROOT_DIR := $(shell dirname $(realpath $(firstword $(MAKEFILE_LIST))))

# CRD Generation Options
#
# allowDangerousTypes=true lets use the float64 field for clock speeds
# crdVersions=v1 generates the v1 version of the CRD type
#
# NOTE: Assumes the default is preserveUnknownFields=false with
#       crdVersions=v1, so that the API server discards "extra" data
#       instead of storing it
#
#
BIN_DIR := bin
TOOLS_DIR := hack/tools
TOOLS_BIN_DIR := $(abspath $(TOOLS_DIR)/$(BIN_DIR))

CRD_OPTIONS ?= "crd:allowDangerousTypes=true,crdVersions=v1"
KUSTOMIZE = tools/bin/kustomize
CONTROLLER_GEN = tools/bin/controller-gen
CONVERSION_GEN = $(TOOLS_BIN_DIR)/conversion-gen
GINKGO = tools/bin/ginkgo
DEPLOY_CLI = tools/bin/deploy-cli
CONTAINER_RUNTIME = docker

# See pkg/version.go for details
SOURCE_GIT_COMMIT ?= $(shell git rev-parse --short HEAD)
BUILD_VERSION ?= $(shell git describe --always --abbrev=40 --dirty)
VERSION_URI = "github.com/metal3-io/baremetal-operator/pkg/version"
LDFLAGS = "-X $(VERSION_URI).Raw=${BUILD_VERSION} \
                -X $(VERSION_URI).Commit=${SOURCE_GIT_COMMIT} \
                -X $(VERSION_URI).BuildTime=$(shell date +%Y-%m-%dT%H:%M:%S%z)"

# Lets a plugin be built from any directory. See hack/plugin-build-flags.sh
# and docs/plugin-provisioners.md.
MODULE_VERSION ?= $(BUILD_VERSION)
PLUGIN_BUILD_FLAGS = $$($(ROOT_DIR)/hack/plugin-build-flags.sh $(ROOT_DIR) $(MODULE_VERSION))

# Set some variables the operator expects to have in order to work
# Those need to be the same as in config/default/ironic.env
export OPERATOR_NAME=baremetal-operator
export DEPLOY_KERNEL_URL=http://172.22.0.1:6180/images/ironic-python-agent.kernel
export DEPLOY_RAMDISK_URL=http://172.22.0.1:6180/images/ironic-python-agent.initramfs
export IRONIC_ENDPOINT=http://localhost:6385/v1/
export GO111MODULE=on
export GOFLAGS=

#
# Ginkgo configuration.
#
# We default to fixture tests, since they are fast and require little
# both in terms of resources and tooling.
#
# GINKGO_FOCUS/GINKGO_SKIP are regex-based and kept only for ad-hoc developer
# runs (see test/e2e/README.md). Tier selection (which specs run in a given
# CI job) is controlled exclusively by GINKGO_LABEL_FILTER, a Ginkgo
# label-filter expression. Left empty by default, so that `make test-e2e`
# invoked directly (e.g. for the fixture provider) runs the whole suite.
# Specs that don't make sense without a real Ironic (e.g. automated
# cleaning) skip themselves via DEPLOY_IRONIC checks instead of being
# filtered out here.
GINKGO_FOCUS ?=
GINKGO_SKIP ?=
GINKGO_LABEL_FILTER ?=
GINKGO_NODES ?= 2
GINKGO_TIMEOUT ?= 3h
GINKGO_POLL_PROGRESS_AFTER ?= 60m
GINKGO_POLL_PROGRESS_INTERVAL ?= 5m
E2E_CONF_FILE ?= $(ROOT_DIR)/test/e2e/config/fixture.yaml
E2E_BMCS_CONF_FILE ?= $(ROOT_DIR)/test/e2e/config/bmcs-fixture.yaml
USE_EXISTING_CLUSTER ?= false
SKIP_RESOURCE_CLEANUP ?= false
GINKGO_NOCOLOR ?= false

GOLANGCI_LINT_BIN := golangci-lint
GOLANGCI_LINT_VER := v2.10.1
GOLANGCI_LINT := $(abspath $(TOOLS_BIN_DIR)/$(GOLANGCI_LINT_BIN))
GOLANGCI_LINT_PKG := github.com/golangci/golangci-lint/v2/cmd/golangci-lint

# to set multiple ginkgo skip flags, if any
ifneq ($(strip $(GINKGO_SKIP)),)
_SKIP_ARGS := $(foreach arg,$(strip $(GINKGO_SKIP)),-skip="$(arg)")
endif

# single label-filter expression controlling which tier(s) run
ifneq ($(strip $(GINKGO_LABEL_FILTER)),)
_LABEL_FILTER_ARGS := --label-filter="$(GINKGO_LABEL_FILTER)"
endif

.PHONY: help
help:  ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-30s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)
	@echo
	@echo "Variables:"
	@echo "  TEST_NAMESPACE   -- project name to use ($(TEST_NAMESPACE))"
	@echo "  SETUP            -- controls the --no-setup flag ($(SETUP))"
	@echo "  GO_TEST_FLAGS    -- flags to pass to --go-test-flags ($(GO_TEST_FLAGS))"
	@echo "  DEBUG            -- debug flag, if any ($(DEBUG))"

# Image URL to use all building/pushing image targets
REGISTRY ?= quay.io/metal3-io
IMG_NAME ?= baremetal-operator
IMG_TAG ?= latest
IMG ?= $(REGISTRY)/$(IMG_NAME)
ARCH ?= $(shell go env GOARCH)
ALL_ARCH = amd64

# Which configuration to use when deploying (from the config directory)
DEPLOY_CONFIG ?= default

## --------------------------------------
## Test Targets
## --------------------------------------

# Run tests
.PHONY: test
test: generate lint manifests unit fuzz-run ## Run common developer tests

.PHONY: unit
unit: ## Run unit tests
	go test ./... $(GO_TEST_FLAGS) -coverprofile $(COVER_PROFILE)
	cd apis/ && go test ./... $(GO_TEST_FLAGS) -coverprofile $(COVER_PROFILE)
	cd pkg/hardwareutils && go test ./... $(GO_TEST_FLAGS) -coverprofile $(COVER_PROFILE)
	$(MAKE) unit-anaconda

.PHONY: unit-cover
unit-cover: ## Run unit tests with code coverage
	go test -coverprofile=$(COVER_PROFILE) $(GO_TEST_FLAGS) ./...
	go tool cover -func=$(COVER_PROFILE)
	cd apis/ && go test -coverprofile=$(COVER_PROFILE) $(GO_TEST_FLAGS) ./...
	cd apis/ && go tool cover -func=$(COVER_PROFILE)
	cd pkg/hardwareutils/ && go test -coverprofile=$(COVER_PROFILE) $(GO_TEST_FLAGS) ./...
	cd pkg/hardwareutils/ && go tool cover -func=$(COVER_PROFILE)

.PHONY: unit-verbose
unit-verbose: ## Run unit tests with verbose output
	TEST_FLAGS=-v make unit

# No -coverprofile here, it instruments the test binary but not the .so, and
# plugin.Open then fails the package version check.
.PHONY: unit-anaconda
unit-anaconda: ## Run unit tests for the anaconda out-of-tree plugin
	cd test/anaconda && go test ./... $(GO_TEST_FLAGS)

FUZZ_TIME ?= 5s

.PHONY: fuzz
fuzz: ## Run fuzz tests with seed corpus (no fuzzing, regression test only)
	cd test/fuzz && go test --race -v ./...

.PHONY: fuzz-run
fuzz-run: ## Run all fuzz tests sequentially with fuzzing enabled (use FUZZ_TIME=duration)
	@echo "Discovering fuzz tests..."
	@cd test/fuzz || exit 1; \
 	go test -run='^Test' || exit 1; \
 	summary="" fail=0; \
	for fuzz_test in $$(go test -list='Fuzz.*' | grep '^Fuzz'); do \
		echo "Running $$fuzz_test for $(FUZZ_TIME)..."; \
		if go test -run="^$$fuzz_test$$" -fuzz="^$$fuzz_test$$" -fuzztime='$(FUZZ_TIME)'; then \
			summary="$$summary\n  PASS  $$fuzz_test"; \
		else \
			summary="$$summary\n  FAIL  $$fuzz_test"; fail=1; \
		fi; \
	done; \
	printf "\n===== Fuzz Test Summary ($(FUZZ_TIME) each) =====\n"; \
	printf "$$summary\n"; \
	if [ "$$fail" -eq 0 ]; then printf "\nAll fuzz tests passed!\n"; else printf "\nSome fuzz tests failed.\n"; exit 1; fi


ARTIFACTS ?= ${ROOT_DIR}/test/e2e/_artifacts

.PHONY: verify-e2e-prerequisites
verify-e2e-prerequisites: ## Check that required tools exist for e2e tests
	@echo "Ensure the local environment is ready for e2e tests..."
	VERIFY_ONLY=1 ./hack/e2e/ensure_e2e_prerequisites.sh

.PHONY: test-e2e
test-e2e: $(GINKGO) ## Run the end-to-end tests
	ginkgo_timeout="$(GINKGO_TIMEOUT)"; \
	if [ -n "$${E2E_JOB_DEADLINE:-}" ]; then \
		remaining_seconds=$$((E2E_JOB_DEADLINE - $$(date +%s) - 300)); \
		if [ "$${remaining_seconds}" -le 0 ]; then \
			echo "No time remains to run E2E tests before the artifact collection window"; \
			exit 1; \
		fi; \
		ginkgo_timeout="$${remaining_seconds}s"; \
	fi; \
	$(GINKGO) -v --trace -poll-progress-after=$(GINKGO_POLL_PROGRESS_AFTER) \
		-poll-progress-interval=$(GINKGO_POLL_PROGRESS_INTERVAL) --tags=e2e,vbmctl --focus="$(GINKGO_FOCUS)" \
		$(_SKIP_ARGS) $(_LABEL_FILTER_ARGS) --nodes=$(GINKGO_NODES) --timeout="$${ginkgo_timeout}" --no-color=$(GINKGO_NOCOLOR) \
		--output-dir="$(ARTIFACTS)" --junit-report="junit.e2e_suite.1.xml" $(GINKGO_ARGS) test/e2e -- \
		-e2e.config="$(E2E_CONF_FILE)" -e2e.bmcsConfig="$(E2E_BMCS_CONF_FILE)" \
		-e2e.use-existing-cluster=$(USE_EXISTING_CLUSTER) \
		-e2e.skip-resource-cleanup=$(SKIP_RESOURCE_CLEANUP) -e2e.artifacts-folder="$(ARTIFACTS)"

## --------------------------------------
## Linter Targets
## --------------------------------------

.PHONY: linters
linters: lint generate-check

$(GOLANGCI_LINT):
	GOBIN=$(TOOLS_BIN_DIR) go install $(GOLANGCI_LINT_PKG)@$(GOLANGCI_LINT_VER)

.PHONY: $(GOLANGCI_LINT_BIN)
$(GOLANGCI_LINT_BIN): $(GOLANGCI_LINT) ## Build a local copy of golangci-lint.

.PHONY: lint
lint: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	cd apis; $(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	cd test; $(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	cd test/anaconda; $(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	cd pkg/hardwareutils; $(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	cd hack/tools; $(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS) ./... --timeout=10m
	./hack/check-e2e.sh
	$(MAKE) kube-api-lint

KAL_LINT_BIN := $(TOOLS_BIN_DIR)/golangci-lint-kube-api-linter

# Custom golangci-lint binary with the kube-api-linter plugin, see hack/tools/.custom-gcl.yml
$(KAL_LINT_BIN): $(GOLANGCI_LINT) $(TOOLS_DIR)/.custom-gcl.yml
	cd $(TOOLS_DIR); $(GOLANGCI_LINT) custom -v

.PHONY: kube-api-lint
kube-api-lint: $(KAL_LINT_BIN) ## Lint the v1beta1 API with kube-api-linter
	cd apis; $(KAL_LINT_BIN) run -c .golangci-kal.yaml $(GOLANGCI_LINT_EXTRA_ARGS) ./metal3.io/v1beta1/... --timeout=10m


.PHONY: lint-fix
lint-fix: $(GOLANGCI_LINT) ## Lint the codebase and run auto-fixers if supported by the linter
	GOLANGCI_LINT_EXTRA_ARGS=--fix $(MAKE) lint

.PHONY: manifest-lint
manifest-lint: ## Run manifest validation
	./hack/manifestlint.sh

## --------------------------------------
## Build/Run Targets
## --------------------------------------

.PHONY: build
build: generate manifests manager tools build-e2e ## Build everything

.PHONY: manager
manager: generate ironic-plugin demo-plugin ## Build manager binary and bundled provisioner plugins
	go build $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) -o bin/$(OPERATOR_NAME) main.go

.PHONY: run
run: generate manifests ironic-plugin ## Run against the configured Kubernetes cluster in ~/.kube/config
	PROVISIONER_PLUGIN_DIR=$(BIN_DIR) go run $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) ./main.go -namespace=$(RUN_NAMESPACE) -dev -provisioner=ironic -webhook-port=0 $(RUN_FLAGS)

.PHONY: demo
demo: generate manifests demo-plugin ## Run in demo mode
	PROVISIONER_PLUGIN_DIR=$(BIN_DIR) go run $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) ./main.go -namespace=$(RUN_NAMESPACE) -dev -provisioner=demo -webhook-port=0 $(RUN_FLAGS)

.PHONY: run-test-mode
run-test-mode: generate manifests ## Run against the configured Kubernetes cluster in ~/.kube/config
	go run $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) ./main.go -namespace=$(RUN_NAMESPACE) -dev -provisioner=fixture -webhook-port=0 $(RUN_FLAGS)

.PHONY: install
install: $(KUSTOMIZE) manifests ## Install CRDs into a cluster
	$< build config/base/crds | kubectl apply -f -

.PHONY: uninstall
uninstall: $(KUSTOMIZE) manifests ## Uninstall CRDs from a cluster
	$< build config/base/crds | kubectl delete -f -

.PHONY: deploy
deploy: $(KUSTOMIZE) manifests  ## Deploy controller in the configured Kubernetes cluster in ~/.kube/config
	make set-manifest-image-bmo MANIFEST_IMG=$(IMG_NAME) MANIFEST_TAG=$(IMG_TAG)
	$< build config/$(DEPLOY_CONFIG) | kubectl apply -f -

$(CONTROLLER_GEN): hack/tools/go.mod
	cd hack/tools; go build -o $(abspath $@) sigs.k8s.io/controller-tools/cmd/controller-gen

$(CONVERSION_GEN): $(TOOLS_DIR)/go.mod
	cd hack/tools; go build -o $(abspath $@) k8s.io/code-generator/cmd/conversion-gen

$(KUSTOMIZE): hack/tools/go.mod
	cd hack/tools; go build -o $(abspath $@) sigs.k8s.io/kustomize/kustomize/v5

.PHONY: deploy-cli
deploy-cli:
	cd hack/tools/deploy-cli; go build -o $(abspath $(DEPLOY_CLI))

.PHONY: build-e2e
build-e2e:
	cd test; go build --tags=e2e ./...

# output path and ldflags for vbmctl binary. Overridable so the release
# build can retarget the output (see release-vbmctl)
VBMCTL_OUT ?= $(abspath $(BIN_DIR)/vbmctl)
VBMCTL_LDFLAGS ?= "-X github.com/metal3-io/baremetal-operator/test/vbmctl/pkg/config.Version=${BUILD_VERSION}"

.PHONY: build-vbmctl
build-vbmctl:
	cd test; CGO_ENABLED=1 go build --tags=e2e,vbmctl -ldflags $(VBMCTL_LDFLAGS) -o $(VBMCTL_OUT) ./vbmctl/cmd/vbmctl

.PHONY: unit-vbmctl
unit-vbmctl: # Run unit tests for vbmctl
	cd test && go test --tags=e2e,vbmctl $(GO_TEST_FLAGS) ./vbmctl/...

.PHONY: manifests
manifests: manifests-generate manifests-kustomize ## Generate manifests e.g. CRD, RBAC etc.

.PHONY: manifests-generate
manifests-generate: $(CONTROLLER_GEN)
	cd apis; $(abspath $<) $(CRD_OPTIONS) paths="./..." output:crd:artifacts:config=../config/base/crds/bases
	cd internal/webhooks; $(abspath $<) rbac:roleName=manager-role webhook paths="./..." output:webhook:dir=../../config/base/webhook/
	$< rbac:roleName=manager-role paths="./..." output:rbac:artifacts:config=config/base/rbac

.PHONY: manifests-kustomize
manifests-kustomize: $(KUSTOMIZE)
	$< build config/default > config/render/capm3.yaml

.PHONY: set-manifest-pull-policy
set-manifest-pull-policy:
	$(info Updating kustomize pull policy file for manager resource)
	sed -i'' -e 's@imagePullPolicy: .*@imagePullPolicy: '"$(PULL_POLICY)"'@' ./config/base/manager.yaml

.PHONY: set-manifest-image-bmo
set-manifest-image-bmo: $(KUSTOMIZE) manifests
	$(info Updating container image for BMO to use ${MANIFEST_IMG}:${MANIFEST_TAG})
	sed -i'' -e 's@image: .*@image: \"'"${MANIFEST_IMG}:$(MANIFEST_TAG)"'\"@' ./config/base/manager.yaml

.PHONY: set-manifest-image-ironic
set-manifest-image-ironic: $(KUSTOMIZE) manifests
	$(info Updating container image for Ironic to use ${MANIFEST_IMG}:${MANIFEST_TAG})
	cd ironic-deployment/base && $(abspath $(KUSTOMIZE)) edit set image quay.io/metal3-io/ironic=${MANIFEST_IMG}:${MANIFEST_TAG}

.PHONY: set-manifest-image-keepalived
set-manifest-image-keepalived: $(KUSTOMIZE) manifests
	$(info Updating container image for keepalived to use ${MANIFEST_IMG}:${MANIFEST_TAG})
	cd ironic-deployment/components/keepalived && $(abspath $(KUSTOMIZE)) edit set image quay.io/metal3-io/keepalived=${MANIFEST_IMG}:${MANIFEST_TAG}

.PHONY: set-manifest-image-ipa-downloader
set-manifest-image-ipa-downloader: $(KUSTOMIZE) manifests
	$(info Updating container image for IPA downloader to use ${MANIFEST_IMG}:${MANIFEST_TAG})
	cd ironic-deployment/base && $(abspath $(KUSTOMIZE)) edit set image quay.io/metal3-io/ironic-ipa-downloader=${MANIFEST_IMG}:${MANIFEST_TAG}

.PHONY: generate
generate: generate-controller-gen generate-conversion-gen ## Generate all code

generate-controller-gen:  $(CONTROLLER_GEN) ## Generate code
	cd apis; $(abspath $<) object:headerFile="../hack/boilerplate.go.txt" paths="./..."
	$< object:headerFile="hack/boilerplate.go.txt" paths="./..."


generate-conversion-gen: $(CONVERSION_GEN) ## Generate conversion code
	cd apis; $(abspath $<) \
		--go-header-file ../hack/boilerplate.go.txt \
		--output-file zz_generated.conversion.go \
		./metal3.io/v1alpha1

## --------------------------------------
## Docker Targets
## --------------------------------------

.PHONY: docker
docker: docker-build ## Alias for docker-build (for backwards compatibility)
docker-build: generate manifests ## Build the docker image for controller-manager
	$(CONTAINER_RUNTIME) build --platform=linux/$(ARCH) \
	--build-arg ARCH=$(ARCH) \
	--build-arg MODULE_VERSION=$(MODULE_VERSION) \
	--build-arg http_proxy=$(http_proxy) \
	--build-arg https_proxy=$(https_proxy) \
	. -t ${IMG}-$(ARCH):${IMG_TAG}
	@# Tag with base image name for backward compatibility (amd64 is the default)
	@if [ "$(ARCH)" = "amd64" ]; then \
		$(CONTAINER_RUNTIME) tag ${IMG}-$(ARCH):${IMG_TAG} ${IMG}:${IMG_TAG}; \
	fi

.PHONY: docker-debug
docker-debug: generate manifests ## Build the docker image with debug info
	$(CONTAINER_RUNTIME) build --platform=linux/$(ARCH) \
	--build-arg ARCH=$(ARCH) \
	--build-arg MODULE_VERSION= \
	--build-arg http_proxy=$(http_proxy) \
	--build-arg https_proxy=$(https_proxy) \
	--build-arg LDFLAGS="" \
	. -t ${IMG}-$(ARCH):${IMG_TAG}

## --------------------------------------
## Plugin / SDK Targets
## --------------------------------------

IRONIC_PLUGIN_DIR = pkg/provisioner/ironic/plugin
IRONIC_PLUGIN_SO = bin/ironic-provisioner.so
DEMO_PLUGIN_DIR = pkg/provisioner/demo/plugin
DEMO_PLUGIN_SO = bin/demo-provisioner.so
# Out-of-tree exemplar in its own module, so its gofish dependency stays out
# of BMO's graph. Built from this checkout so the .so matches the manager.
ANACONDA_PLUGIN_DIR = test/anaconda
ANACONDA_PLUGIN_SO = $(abspath bin/anaconda-provisioner.so)

.PHONY: ironic-plugin
ironic-plugin: ## Build the ironic provisioner plugin .so locally
	CGO_ENABLED=1 go build -buildmode=plugin $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) -o $(IRONIC_PLUGIN_SO) ./$(IRONIC_PLUGIN_DIR)/

.PHONY: demo-plugin
demo-plugin: ## Build the demo provisioner plugin .so locally
	CGO_ENABLED=1 go build -buildmode=plugin $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) -o $(DEMO_PLUGIN_SO) ./$(DEMO_PLUGIN_DIR)/

.PHONY: anaconda-plugin
anaconda-plugin: ## Build the anaconda out-of-tree provisioner plugin .so locally
	cd $(ANACONDA_PLUGIN_DIR); CGO_ENABLED=1 go build -buildmode=plugin $(PLUGIN_BUILD_FLAGS) -ldflags $(LDFLAGS) -o $(ANACONDA_PLUGIN_SO) ./plugin/

# The e2e image plus the anaconda plugin. Kept separate so a release image never
# carries a test exemplar. Needs $(IMG):e2e to exist, see make docker.
ANACONDA_E2E_IMG ?= ${IMG}:e2e-anaconda

.PHONY: docker-build-anaconda-e2e
docker-build-anaconda-e2e: ## Layer the anaconda plugin onto the e2e image
	$(CONTAINER_RUNTIME) build --platform=linux/$(ARCH) \
	--build-arg ARCH=$(ARCH) \
	--build-arg http_proxy=$(http_proxy) \
	--build-arg https_proxy=$(https_proxy) \
	-f Dockerfile.anaconda-e2e \
	. -t $(ANACONDA_E2E_IMG)

.PHONY: docker-build-sdk
docker-build-sdk: ## Build the BMO SDK image for authoring custom provisioner plugins
	$(CONTAINER_RUNTIME) build --platform=linux/$(ARCH) \
	--build-arg ARCH=$(ARCH) \
	--build-arg MODULE_VERSION=$(MODULE_VERSION) \
	--build-arg http_proxy=$(http_proxy) \
	--build-arg https_proxy=$(https_proxy) \
	--target sdk \
	. -t ${IMG}-sdk-$(ARCH):${IMG_TAG}

.PHONY: docker-build-plugin-test
docker-build-plugin-test: ## Build the out-of-tree plugin compatibility test image
	$(CONTAINER_RUNTIME) build --platform=linux/$(ARCH) \
	--build-arg ARCH=$(ARCH) \
	--build-arg MODULE_VERSION=$(MODULE_VERSION) \
	--build-arg http_proxy=$(http_proxy) \
	--build-arg https_proxy=$(https_proxy) \
	-f Dockerfile.plugin-test \
	. -t ${IMG}-plugin-test-$(ARCH):${IMG_TAG}

.PHONY: docker-build-sdk-all
docker-build-sdk-all: $(addprefix docker-build-sdk-,$(ALL_ARCH)) ## Build the SDK image for all architectures

docker-build-sdk-%:
	$(MAKE) ARCH=$* docker-build-sdk

## --------------------------------------
## Docker — All ARCH
## --------------------------------------

.PHONY: docker-build-all
docker-build-all: $(addprefix docker-build-,$(ALL_ARCH)) ## Build all the architecture docker images

docker-build-%:
	$(MAKE) ARCH=$* docker-build

## --------------------------------------
## CI Targets
## --------------------------------------

.PHONY: generate-check
generate-check:
	./hack/generate.sh

.PHONY: generate-check-local
generate-check-local:
	IS_CONTAINER=local ./hack/generate.sh

## --------------------------------------
## Documentation
## --------------------------------------

.PHONY: docs
docs: $(patsubst %.dot,%.png,$(wildcard docs/*.dot))

%.png: %.dot
	dot -Tpng $< >$@

## --------------------------------------
## Tool apps
## --------------------------------------

.PHONY: tools
tools:
	go build -o bin/get-hardware-details cmd/get-hardware-details/main.go
	go build -o bin/make-bm-worker cmd/make-bm-worker/main.go
	go build -o bin/make-virt-host cmd/make-virt-host/main.go

$(GINKGO): ## Install ginkgo in tools/bin. Take ginkgo version from `test/go.mod`.
	cd test; GOBIN=$(abspath tools/bin) go install github.com/onsi/ginkgo/v2/ginkgo

## --------------------------------------
## Tilt / Kind
## --------------------------------------

.PHONY: kind-create
kind-create: ## create bmo kind cluster if needed
	./hack/kind_with_registry.sh

.PHONY: tilt-up
tilt-up: $(KUSTOMIZE) kind-create ## start tilt and build kind cluster if needed
	tilt up

.PHONY: kind-reset
kind-reset: ## Destroys the "bmo" kind cluster.
	kind delete cluster --name=bmo || true

## --------------------------------------
## Go module Targets
## --------------------------------------

.PHONY: mod
mod: ## Clean up go module settings
	go mod tidy
	go mod verify
	cd apis; go mod tidy
	cd apis; go mod verify
	cd pkg/hardwareutils; go mod tidy
	cd pkg/hardwareutils; go mod verify
	cd hack/tools; go mod tidy
	cd hack/tools; go mod verify
	cd test; go mod tidy
	cd test; go mod verify
	cd test/anaconda; go mod tidy
	cd test/anaconda; go mod verify

## --------------------------------------
## Release
## --------------------------------------
RELEASE_TAG ?= $(shell git describe --abbrev=0 2>/dev/null)
ifneq (,$(findstring -,$(RELEASE_TAG)))
    PRE_RELEASE=true
endif
# the previous release tag, e.g., v1.7.0, excluding pre-release tags
PREVIOUS_TAG ?= $(shell git tag -l | grep -E "^v[0-9]+\.[0-9]+\.[0-9]+" | sort -V | grep -B1 $(RELEASE_TAG) | grep -E "^v[0-9]+\.[0-9]+\.[0-9]+$$" | head -n 1 2>/dev/null)
RELEASE_DIR := out
RELEASE_NOTES_DIR := releasenotes

$(RELEASE_DIR):
	mkdir -p $(RELEASE_DIR)/

$(RELEASE_NOTES_DIR):
	mkdir -p $(RELEASE_NOTES_DIR)/

.PHONY: release-notes
release-notes: $(RELEASE_NOTES_DIR) $(TOOLS_DIR)/go.mod ## Generates release notes for the given tag
	@echo "Generating release notes for $(RELEASE_TAG)..."
	@cd $(TOOLS_DIR) && $(GO) build -tags=tools -o $(BIN_DIR)/release ./release
	@$(TOOLS_BIN_DIR)/release --releaseTag="$(RELEASE_TAG)" --githubToken="$${GITHUB_TOKEN}" > $(RELEASE_NOTES_DIR)/$(RELEASE_TAG).md
	@echo "Release notes written to $(realpath $(RELEASE_NOTES_DIR))/$(RELEASE_TAG).md"

.PHONY: release-manifests
release-manifests: $(KUSTOMIZE) $(RELEASE_DIR) ## Builds the manifests to publish with a release
	$(KUSTOMIZE) build config > $(RELEASE_DIR)/baremetal-operator.yaml

.PHONY: release-vbmctl
release-vbmctl: $(RELEASE_DIR) ## Build vbmctl for the release into out/
	$(MAKE) build-vbmctl VBMCTL_OUT=$(abspath $(RELEASE_DIR))/vbmctl-$(shell go env GOOS)-$(shell go env GOARCH)

.PHONY: release
release:
	@if [ -z "${RELEASE_TAG}" ]; then echo "RELEASE_TAG is not set"; exit 1; fi
	@if ! [ -z "$$(git status --porcelain)" ]; then echo "You have uncommitted changes"; exit 1; fi
	git checkout "${RELEASE_TAG}"
	MANIFEST_IMG=$(IMG) MANIFEST_TAG=$(RELEASE_TAG) $(MAKE) set-manifest-image-bmo
	PULL_POLICY=IfNotPresent $(MAKE) set-manifest-pull-policy
	$(MAKE) release-manifests
	$(MAKE) release-vbmctl BUILD_VERSION=${RELEASE_TAG}

go-version: ## Print the go version we use to compile our binaries and images
	@echo $(GO_VERSION)

## --------------------------------------
## Clean
## --------------------------------------

.PHONY: clean
clean: ## Remove all temporary files, directories and tools
	rm -rf ironic-deployment/overlays/temp
	rm -rf config/overlays/temp
	rm -rf $(TOOLS_BIN_DIR)
	rm -rf tools/bin

.PHONY: clean-e2e
clean-e2e: ## Remove everything related to e2e tests
	./hack/clean-e2e.sh
