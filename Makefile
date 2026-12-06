# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# terzo.io/terzo-operator-bundle:$VERSION and terzo.io/terzo-operator-catalog:$VERSION.
IMAGE_TAG_BASE ?= ghcr.io/fischerjulian/terzo-operator

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.42.3
# Image URL to use all building/pushing image targets
IMG ?= controller:latest

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: fmt-check
fmt-check: ## Fail when Go source is not formatted.
	@test -z "$$(gofmt -l api cmd internal test)" || { gofmt -l api cmd internal test; exit 1; }

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-controller
test-controller: manifests generate setup-envtest ## Run the controller envtest suite.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./internal/controller -coverprofile cover.out

.PHONY: test-unit
test-unit: ## Run the fast fake-client controller unit suite without envtest etcd.
	go test -v -race -run TestControllerUnitSuite ./internal/controller -coverprofile cover.out

COVERAGE_BASELINE_FILE ?= .datasmith/coverage-baseline.txt

.PHONY: test-race
test-race: manifests generate setup-envtest ## Run tests with the Go race detector enabled.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -race $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: check-coverage
check-coverage: ## Verify controller statement coverage does not regress below .datasmith/coverage-baseline.txt.
	@$(MAKE) test-unit
	@set -e; \
	tmp_cov="$$(mktemp)"; \
	trap 'rm -f "$$tmp_cov"' EXIT; \
	awk 'NR==1 || /\/internal\/controller\//' cover.out > "$$tmp_cov"; \
	actual="$$(go tool cover -func="$$tmp_cov" | awk '/^total:/ {gsub(/%/, "", $$3); print $$3}')"; \
	baseline="$$(awk 'NF && $$1 !~ /^#/ {gsub(/%/, "", $$1); print $$1; exit}' $(COVERAGE_BASELINE_FILE))"; \
	tolerance="$$(awk 'NF && $$1 !~ /^#/ {gsub(/%/, "", $$2); print ($$2 == "" ? "0.0" : $$2); exit}' $(COVERAGE_BASELINE_FILE))"; \
	echo "Controller statement coverage: $${actual}% (baseline: $${baseline}%, tolerance: $${tolerance}%)"; \
	awk -v actual="$$actual" -v baseline="$$baseline" -v tolerance="$$tolerance" 'BEGIN { if ((actual + 0) + (tolerance + 0) < (baseline + 0)) { printf "coverage regression: %s%% + %s%% < %s%%\n", actual, tolerance, baseline; exit 1 } }'

.PHONY: test-all
test-all: test test-e2e test-e2e-ha ## Run default and disposable-cluster suites (single-node + HA/Chaos/PITR).

# The e2e setup assumes Kind is installed and builds and loads the manager image locally.
KIND_CLUSTER ?= terzo-operator-test-e2e
KIND_HA_CLUSTER ?= terzo-operator-ha-e2e
KIND_DR_CLUSTER ?= terzo-operator-dr-e2e
KIND_CLONE_CLUSTER ?= terzo-operator-clone-e2e
KIND_HA_CONFIG ?= test/e2e/kind-ha-multinode.yaml
KIND_NODE_IMAGE ?= kindest/node:v1.33.1@sha256:050072256b9a903bd914c0b2866828150cb229cea0efe5892e2b644d5dd3b34f

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a single-node Kind cluster for lifecycle e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) --image $(KIND_NODE_IMAGE) ;; \
	esac

.PHONY: setup-test-e2e-ha
setup-test-e2e-ha: ## Set up a 4-node Multi-AZ Kind cluster (1 control-plane + 3 zoned workers) for HA/Chaos/PITR e2e tests
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_HA_CLUSTER)"*) \
			echo "Kind HA cluster '$(KIND_HA_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating 4-node Multi-AZ Kind cluster '$(KIND_HA_CLUSTER)' from $(KIND_HA_CONFIG)..."; \
			$(KIND) create cluster --name $(KIND_HA_CLUSTER) --image $(KIND_NODE_IMAGE) --config $(KIND_HA_CONFIG) ;; \
	esac
	@$(KUBECTL) label node $(KIND_HA_CLUSTER)-worker topology.kubernetes.io/zone=zone-a --overwrite
	@$(KUBECTL) label node $(KIND_HA_CLUSTER)-worker2 topology.kubernetes.io/zone=zone-b --overwrite
	@$(KUBECTL) label node $(KIND_HA_CLUSTER)-worker3 topology.kubernetes.io/zone=zone-c --overwrite

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the single-node lifecycle e2e tests in a disposable Kind cluster.
	@set -e; trap '$(MAKE) cleanup-test-e2e' EXIT; \
	KIND_CLUSTER=$(KIND_CLUSTER) go test ./test/e2e/ -v -ginkgo.v -ginkgo.focus="Primary kustomize install"

.PHONY: test-e2e-ha
test-e2e-ha: setup-test-e2e-ha manifests generate fmt vet ## Run the Multi-AZ HA, Flight SQL, Network-Partition, Node-Loss & Live S3 PITR e2e suite (UC-CHA/UC-PITR) in a disposable 4-node Kind cluster.
	@set -e; trap '$(MAKE) KIND_CLUSTER=$(KIND_HA_CLUSTER) cleanup-test-e2e' EXIT; \
	KIND_CLUSTER=$(KIND_HA_CLUSTER) go test ./test/e2e/ -v -timeout 25m -ginkgo.v -ginkgo.focus="HA, Fault-Injection & PITR"

.PHONY: test-e2e-cluster-loss
test-e2e-cluster-loss: manifests generate fmt vet ## Run the DS-33 two-cluster Kind Cluster-Loss Recovery Drill, DS-38 idempotency & live SRT suite.
	TERZO_E2E_SELF_MANAGED_CLUSTERS=1 go test ./test/e2e/ -v -timeout 20m -ginkgo.v -ginkgo.focus="DS-33 Cluster-Loss Recovery Drill"

.PHONY: test-e2e-binding
test-e2e-binding: manifests generate fmt vet ## Run the live UC-CSB / UC-DSB Service Binding E2E suite in a disposable Kind cluster.
	TERZO_E2E_SELF_MANAGED_CLUSTERS=1 go test ./test/e2e/ -v -timeout 15m -ginkgo.v -ginkgo.focus="UC-CSB & UC-DSB Live Service Binding"

.PHONY: test-e2e-scheduled-backup
test-e2e-scheduled-backup: manifests generate fmt vet ## Run the live UC-SBK Scheduled Backup E2E suite in a disposable Kind cluster.
	TERZO_E2E_SELF_MANAGED_CLUSTERS=1 go test ./test/e2e/ -v -timeout 15m -ginkgo.v -ginkgo.focus="UC-SBK Live Scheduled Backup"

.PHONY: test-e2e-maintenance
test-e2e-maintenance: manifests generate fmt vet ## Run the live UC-MWM Maintenance Window E2E suite in a disposable Kind cluster.
	TERZO_E2E_SELF_MANAGED_CLUSTERS=1 go test ./test/e2e/ -v -timeout 15m -ginkgo.v -ginkgo.focus="UC-MWM Live Maintenance Window"

.PHONY: test-e2e-dr
test-e2e-dr: manifests generate fmt vet ## Run the live UC-DR & DS-24 Disaster Recovery E2E suite in a disposable Kind cluster.
	@set -e; trap '$(MAKE) KIND_CLUSTER=$(KIND_DR_CLUSTER) cleanup-test-e2e' EXIT; \
	$(MAKE) KIND_CLUSTER=$(KIND_DR_CLUSTER) setup-test-e2e; \
	KIND_CLUSTER=$(KIND_DR_CLUSTER) go test ./test/e2e/ -v -timeout 15m -ginkgo.v -ginkgo.focus="UC-DR & DS-24 Live Disaster Recovery"

.PHONY: test-e2e-clone
test-e2e-clone: manifests generate fmt vet ## Run the live UC-FCM Fork, Clone & Migration E2E suite in a disposable Kind cluster.
	@set -e; trap '$(MAKE) KIND_CLUSTER=$(KIND_CLONE_CLUSTER) cleanup-test-e2e' EXIT; \
	$(MAKE) KIND_CLUSTER=$(KIND_CLONE_CLUSTER) setup-test-e2e; \
	KIND_CLUSTER=$(KIND_CLONE_CLUSTER) go test ./test/e2e/ -v -timeout 15m -ginkgo.v -ginkgo.focus="UC-FCM Live Fork, Clone & Migration"

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name terzo-operator-builder
	$(CONTAINER_TOOL) buildx use terzo-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile .
	- $(CONTAINER_TOOL) buildx rm terzo-operator-builder

.PHONY: test-lifecycle
test-lifecycle: ## Verify DS-31/DS-32 kind: lifecycle executable asset contract and staged parity.
	@set -e; \
	./scripts/test-lifecycle.sh; \
	test -f dist/lifecycle.sh && diff -u scripts/lifecycle.sh dist/lifecycle.sh

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate consolidated dist/install.yaml, dist/lifecycle.sh, and digest image-pin.
	mkdir -p dist
	@set -e; \
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R config "$$tmp_dir/config"; \
	cd "$$tmp_dir/config/manager"; \
	$(KUSTOMIZE) edit set image controller=${IMG}; \
	cd - >/dev/null; \
	$(KUSTOMIZE) build "$$tmp_dir/config/default" > dist/install.yaml; \
	cp scripts/lifecycle.sh dist/lifecycle.sh; \
	chmod +x dist/lifecycle.sh; \
	case "${IMG}" in \
		*@sha256:????????????????????????????????????????????????????????????????) \
			printf '%s\n' "${IMG}" > dist/image-pin.terzo-operator.txt ;; \
	esac

PIN_REF_OVERRIDE ?=
PIN_COMMIT_EXPECTED ?= c8790f4725b6b70a0102614071b304eb070f3d4b
GITMODULES_FILE ?= .gitmodules
PIN_SURFACES ?= AGENTS.md README.md .datasmith/repo-layout.yaml .datasmith/layout.yaml .datasmith/use-case-tree.yaml .datasmith/test-manifest.yaml .datasmith/upstream-events.yaml docs/testing.md docs/decision-log.md handoffs/slice-33__po-to-devctl.yaml

.PHONY: verify-pin-integrity
verify-pin-integrity: ## Verify .datasmithos gitlink, .gitmodules, and canon pin agreement across repo surfaces.
	@set -e; \
	pin_ref="$(PIN_REF_OVERRIDE)"; \
	if [ -z "$$pin_ref" ]; then \
		pin_ref="$$(awk '/^[[:space:]]*pin_ref:/ {print $$2; exit}' .datasmith/repo-layout.yaml)"; \
	fi; \
	case "$$pin_ref" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "invalid canon pin_ref: $$pin_ref"; exit 1 ;; esac; \
	gitlink="$$(git ls-files -s .datasmithos | awk '{print $$2}')"; \
	if [ -e .datasmithos/.git ]; then \
		expected="$$(git -C .datasmithos rev-parse "$${pin_ref}^{commit}")"; \
	else \
		expected="$(PIN_COMMIT_EXPECTED)"; \
	fi; \
	test -n "$$gitlink" && test "$$gitlink" = "$$expected" || { echo ".datasmithos gitlink ($$gitlink) does not match $$pin_ref ($$expected)"; exit 1; }; \
	test -f "$(GITMODULES_FILE)" || { echo "missing gitmodules file: $(GITMODULES_FILE)"; exit 1; }; \
	test "$$(git config -f "$(GITMODULES_FILE)" --get 'submodule..datasmithos.path' 2>/dev/null)" = ".datasmithos" || { echo "$(GITMODULES_FILE) must declare submodule..datasmithos.path = .datasmithos"; exit 1; }; \
	test -n "$$(git config -f "$(GITMODULES_FILE)" --get 'submodule..datasmithos.url' 2>/dev/null)" || { echo "$(GITMODULES_FILE) must declare a non-empty submodule..datasmithos.url"; exit 1; }; \
	! git config -f "$(GITMODULES_FILE)" --get-regexp '^submodule\..*\.branch$$' >/dev/null 2>&1 || { echo "$(GITMODULES_FILE) must not declare a submodule branch key"; exit 1; }; \
	test -n "$(strip $(PIN_SURFACES))" || { echo "PIN_SURFACES must not be empty"; exit 1; }; \
	python3 -c 'import pathlib, re, sys; pin_ref = sys.argv[1]; surfaces = sys.argv[2:]; assert surfaces, "PIN_SURFACES must not be empty"; sfx = r"(?:\.[0-9A-Za-z_+-]+|-[0-9A-Za-z_.+-]+|\+[0-9A-Za-z_.+-]+|[0-9A-Za-z_+]+)"; tok = r"v?[0-9]+\.[0-9]+\.[0-9]+" + sfx + r"*"; exact_re = re.compile(r"(?<![0-9A-Za-z_.+-])" + re.escape(pin_ref) + r"(?!" + sfx + r")"); [sys.exit(f"missing surface file: {s}") for s in surfaces if not pathlib.Path(s).is_file()]; [(lambda txt, s: (exact_re.search(txt) or sys.exit(f"{s} is missing exact canon pin {pin_ref}"), (lambda bad: bad and sys.exit(f"{s} contains non-matching canon pin(s): {bad} (expected {pin_ref})"))(sorted(({m.group(1) for m in re.finditer(r"(?<![0-9A-Za-z_.+-])(v0\.[1-9][0-9]+\.[0-9]+" + sfx + r"*)", txt)} | {m.group(1) for m in re.finditer(r"(?:applies_to_canon_version|pin_ref|release_ref):\s*[`\"\x27]?(" + tok + r")", txt)} | {m.group(1) for m in re.finditer(r"DataSmithOS(?:\s+canon|\s+operator\s+stack\s+pinned\s+at|\s+release|\s+is)?\s+[`\"\x27]?(" + tok + r")", txt)}) - {pin_ref}))))(pathlib.Path(s).read_text(), s) for s in surfaces]' "$$pin_ref" $(PIN_SURFACES)

.PHONY: verify-generated
verify-generated: ## Fail when generated Go, CRDs, or RBAC differ from checked-in artifacts.
	@set -e; \
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp api/v1alpha1/zz_generated.deepcopy.go "$$tmp_dir/deepcopy.go"; \
	cp -R config/crd/bases "$$tmp_dir/crd-bases"; \
	cp config/rbac/role.yaml "$$tmp_dir/role.yaml"; \
	$(MAKE) generate manifests >/dev/null; \
	diff -u "$$tmp_dir/deepcopy.go" api/v1alpha1/zz_generated.deepcopy.go; \
	diff -ru "$$tmp_dir/crd-bases" config/crd/bases; \
	diff -u "$$tmp_dir/role.yaml" config/rbac/role.yaml; \
	$(MAKE) test-lifecycle; \
	$(MAKE) verify-pin-integrity

.PHONY: security
security: gosec ## Run source-level security analysis.
	$(GOSEC) -exclude-generated ./...

.PHONY: vulncheck
vulncheck: govulncheck ## Check dependencies for reachable known vulnerabilities.
	GOTOOLCHAIN=go1.26.11 $(GOVULNCHECK) ./...

.PHONY: upstream-check
upstream-check: ## Validate UC-URR dependency inventory, pin alignment, and upstream event ledger.
	go run ./hack/upstream-watch -repo .

.PHONY: upstream-check-live
upstream-check-live: ## Validate UC-URR inventory/ledger and poll live upstream DataSmithOS canon tags.
	go run ./hack/upstream-watch -repo . -live

.PHONY: sbom
sbom: ## Generate deterministic pure-Go SPDX 2.3 JSON SBOM at dist/sbom.spdx.json.
	go run ./hack/gen-sbom -repo . -out "$(SBOM_ASSET)"

.PHONY: release-candidate
release-candidate: ## Test and render dist/install.yaml using a digest-pinned IMG.
	@case "$(IMG)" in *@sha256:????????????????????????????????????????????????????????????????) ;; *) echo "IMG must be pinned by sha256 digest"; exit 1 ;; esac
	$(MAKE) test lint security vulncheck verify-generated build-installer IMG=$(IMG)

INSTALL_YAML ?= dist/install.yaml
LIFECYCLE_ASSET ?= dist/lifecycle.sh
IMAGE_PIN_ASSET ?= dist/image-pin.terzo-operator.txt
SBOM_ASSET ?= dist/sbom.spdx.json
EVIDENCE_BUNDLE ?= evidence/slice-33/bundle.yaml
RELEASE_MANIFEST ?= release-manifest.yaml

.PHONY: verify-release
verify-release: kustomize ## Verify rendered DataSmithOS v0.123.0 release artifacts without PyYAML; requires TAG=vX.Y.Z[-rc.N].
	@case "$(TAG)" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "TAG must look like vX.Y.Z or vX.Y.Z-rc.N"; exit 1 ;; esac
	@test -s "$(INSTALL_YAML)"
	@test -s "$(LIFECYCLE_ASSET)"
	@test -s "$(IMAGE_PIN_ASSET)"
	@test -s "$(EVIDENCE_BUNDLE)"
	@test -s "$(RELEASE_MANIFEST)"
	@grep -Eq 'image: .+@sha256:[a-f0-9]{64}' "$(INSTALL_YAML)" || { echo "$(INSTALL_YAML) has no digest-pinned manager image"; exit 1; }
	@sh -n "$(LIFECYCLE_ASSET)"
	@head -n 1 "$(LIFECYCLE_ASSET)" | grep -Eq '^#!/' || { echo "$(LIFECYCLE_ASSET) missing shebang line (DS-32)"; exit 1; }
	@set -e; \
	pinned_img="$$(awk '/image: .+@sha256:[a-f0-9]{64}/ {print $$2; exit}' "$(INSTALL_YAML)")"; \
	go run ./hack/verify-release \
		-manifest "$(RELEASE_MANIFEST)" \
		-tag "$(TAG)" \
		-install "$(INSTALL_YAML)" \
		-lifecycle "$(LIFECYCLE_ASSET)" \
		-image-pin "$(IMAGE_PIN_ASSET)" \
		-evidence "$(EVIDENCE_BUNDLE)" \
		-sbom "$(SBOM_ASSET)" \
		-pinned-image "$$pinned_img"; \
	if [ -z "$(SKIP_KUSTOMIZE_PARITY)" ]; then \
		tmp_dir="$$(mktemp -d)"; \
		trap 'rm -rf "$$tmp_dir"' EXIT; \
		cp -R config "$$tmp_dir/config"; \
		cd "$$tmp_dir/config/manager"; \
		$(KUSTOMIZE) edit set image controller="$$pinned_img"; \
		cd - >/dev/null; \
		$(KUSTOMIZE) build "$$tmp_dir/config/default" > "$$tmp_dir/install.yaml"; \
		diff -u "$$tmp_dir/install.yaml" "$(INSTALL_YAML)"; \
	fi; \
	if $(KUBECTL) version --request-timeout=2s >/dev/null 2>&1; then \
		$(KUBECTL) apply --dry-run=client -f "$(INSTALL_YAML)" >/dev/null; \
	fi

.PHONY: tryout-up
tryout-up: ## Create the disposable Kind sandbox and install the current operator.
	bash tryout/tryout-up.sh

.PHONY: tryout-test
tryout-test: ## Run the provisioning smoke; set TERZO_IMAGE to exercise an operand.
	bash tryout/tryout-test.sh

.PHONY: tryout-down
tryout-down: ## Delete the disposable Kind sandbox.
	bash tryout/tryout-down.sh

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	@tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R config "$$tmp_dir/config"; \
	cd "$$tmp_dir/config/manager"; \
	$(KUSTOMIZE) edit set image controller=${IMG}; \
	cd - >/dev/null; \
	$(KUSTOMIZE) build "$$tmp_dir/config/default" | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GOSEC ?= $(LOCALBIN)/gosec
GOVULNCHECK ?= $(LOCALBIN)/govulncheck

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
GOLANGCI_LINT_VERSION ?= v2.15.0
GOSEC_VERSION ?= v2.30.0
GOVULNCHECK_VERSION ?= v1.9.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: gosec
gosec: $(GOSEC) ## Download gosec locally if necessary.
$(GOSEC): $(LOCALBIN)
	$(call go-install-tool,$(GOSEC),github.com/securego/gosec/v2/cmd/gosec,$(GOSEC_VERSION))

.PHONY: govulncheck
govulncheck: $(GOVULNCHECK) ## Download govulncheck locally if necessary.
$(GOVULNCHECK): $(LOCALBIN)
	$(call go-install-tool,$(GOVULNCHECK),golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	$(OPERATOR_SDK) generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/manifests | $(OPERATOR_SDK) generate bundle $(BUNDLE_GEN_FLAGS)
	$(OPERATOR_SDK) bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	$(CONTAINER_TOOL) build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.55.0/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool $(CONTAINER_TOOL) --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)
