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

# IMAGE_TAG_BASE defines the quay.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# opendatahub.io/data-science-pipelines-operator-bundle:$VERSION and opendatahub.io/data-science-pipelines-operator-catalog:$VERSION.
IMAGE_TAG_BASE ?= opendatahub.io/data-science-pipelines-operator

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

# Image URL to use all building/pushing image targets
IMG ?= quay.io/opendatahub/data-science-pipelines-operator:odh-main

# TARGETARCH specifies the target architecture for the binary (amd64 or arm64).
# Default is amd64.
TARGETARCH ?= amd64

# BUILDER_ARCH selects the builder stage platform in the Dockerfile (multiarch or arm64).
# Default is multiarch for production builds on Linux.
# Mac users must set BUILDER_ARCH=arm64 for local development because the
# multiarch image segfaults under QEMU emulation on Apple Silicon.
BUILDER_ARCH ?= multiarch


# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.34.0
# Namespace to deploy the operator
OPERATOR_NS ?= opendatahub
# Namespace where the webhook and related resources live
DSPO_NAMESPACE ?= $(OPERATOR_NS)
# Namespace to deploy v2 infrastructure
V2INFRA_NS ?= openshift-pipelines
# Namespace to deploy argo infrastructure
ARGO_NS ?= opendatahub

# Integration Test ENVvars
KUBECONFIGPATH ?= $(HOME)/.kube/config
K8SAPISERVERHOST ?= http://localhost:6443
DSPANAMESPACE ?= default
DSPAPATH ?= resources/dspa-lite.yaml
ENDPOINT_TYPE ?= service
# Legacy alias for external object storage.
MINIONAMESPACE ?= default
OBJECTSTORAGENAMESPACE ?= $(MINIONAMESPACE)

# Integration Testing EnvVars
INTTEST_VERIFY_KIND_WEBHOOK_TLS ?= false
INTTEST_SKIP_DEPLOY ?= false
INTTEST_SKIP_CLEANUP ?= false
INTTEST_AWF_MANAGEMENT_STATE ?= Managed

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

ROOT_DIR:=$(shell dirname $(realpath $(firstword $(MAKEFILE_LIST))))

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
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

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest ## Run tests.
	export SSL_CERT_FILE=${ROOT_DIR}/controllers/testdata/tls/ca-bundle.crt && export DSPO_NAMESPACE=$(DSPO_NAMESPACE) && KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./... --tags=test_all -coverprofile cover.out

.PHONY: unittest
unittest: manifests generate fmt vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./... -v --tags=test_unit -coverprofile cover.out

.PHONY: prometheus-rules-test
prometheus-rules-test: kustomize ## Generate and test RHOAI Prometheus alert rules (requires yq and promtool).
	@trap 'rm -f config/prometheus/datasciencepipelines-alerting.rules.yaml' EXIT; \
		$(KUSTOMIZE) build config/overlays/rhoai | \
		yq 'select(.kind == "PrometheusRule") | .spec' \
			> config/prometheus/datasciencepipelines-alerting.rules.yaml; \
		cd config/prometheus && promtool test rules datasciencepipelines-alerting.unit-tests.yaml

.PHONY: functest
functest: manifests generate fmt vet envtest ## Run tests.
	export SSL_CERT_FILE=${ROOT_DIR}/controllers/testdata/tls/ca-bundle.crt && export DSPO_NAMESPACE=$(DSPO_NAMESPACE) && KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./... --tags=test_functional -coverprofile cover.out

.PHONY: integrationtest
integrationtest: ## Run integration tests
	cd tests && \
	go test . --tags=test_integration -v -timeout=20m -kubeconfig="${KUBECONFIGPATH}" -k8sApiServerHost="${K8SAPISERVERHOST}" -operatorNamespace="$(OPERATOR_NS)" -verifyKindWebhookTLS="$(INTTEST_VERIFY_KIND_WEBHOOK_TLS)" -DSPANamespace="${DSPANAMESPACE}" -DSPAPath="${DSPAPATH}" -endpointType="${ENDPOINT_TYPE}" -ObjectStorageNamespace="${OBJECTSTORAGENAMESPACE}" -ArgoWorkflowsControllersManagementState="$(INTTEST_AWF_MANAGEMENT_STATE)" -skipDeploy="$(INTTEST_SKIP_DEPLOY)" -skipCleanup="$(INTTEST_SKIP_CLEANUP)"

.PHONY: aipipelines-e2e-test
aipipelines-e2e-test: ## Test module/operand lifecycle on a dedicated cluster with a test-labeled module fixture.
	go test ./tests/aipipelines -tags=test_integration -run '^TestAIPipelinesLifecycle$$' -count=1 -v -timeout=45m

##@ Chaos Testing

CHAOS_RESOLVED_DIR ?= $(shell pwd)/tmp/chaos-resolved

export DSPA_NAME ?= test-dspa
export DSPA_NAMESPACE ?= test-dspa
export OPERATOR_NAMESPACE ?= opendatahub
export OPERATOR_DEPLOYMENT_NAME ?= data-science-pipelines-operator-controller-manager

.PHONY: chaos-resolve
chaos-resolve: ## Resolve chaos YAML templates with environment variables.
	@rm -rf $(CHAOS_RESOLVED_DIR)
	@for f in $$(find chaos/ -name '*.yaml' -type f); do \
		resolved="$(CHAOS_RESOLVED_DIR)/$${f#chaos/}"; \
		mkdir -p "$$(dirname "$$resolved")"; \
		envsubst '$$DSPA_NAME $$DSPA_NAMESPACE $$OPERATOR_NAMESPACE $$OPERATOR_DEPLOYMENT_NAME' < "$$f" > "$$resolved"; \
	done
	@echo "Resolved chaos YAMLs to $(CHAOS_RESOLVED_DIR) with DSPA_NAME=$(DSPA_NAME) DSPA_NAMESPACE=$(DSPA_NAMESPACE) OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE)"

.PHONY: chaos-validate
chaos-validate: chaos-resolve ## Validate chaos knowledge models and experiment YAMLs (offline, no cluster needed).
	go tool operator-chaos validate --knowledge $(CHAOS_RESOLVED_DIR)/knowledge/dspo-default.yaml
	@for f in $$(find $(CHAOS_RESOLVED_DIR)/experiments -name '*.yaml' -type f); do \
		echo "Validating $$f..."; \
		go tool operator-chaos validate "$$f" || exit 1; \
	done

.PHONY: test-chaos
test-chaos: envtest ## Run SDK chaos tests (envtest, no cluster needed).
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test ./controllers/ -v --tags=test_chaos -count=1

##@ Build

.PHONY: build
build: generate fmt vet ## Build manager binary.
	go build -o bin/manager .

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run .

.PHONY: podman-build
podman-build: ## Build container image with the manager.
	podman build --platform linux/$(TARGETARCH) \
		--build-arg "TARGETARCH=$(TARGETARCH)" \
		--build-arg "BUILDER_ARCH=$(BUILDER_ARCH)" \
		-t "$(IMG)" .

.PHONY: podman-push
podman-push: ## Push container image with the manager.
	podman push ${IMG}

.PHONY: podman-build-mlmd-maintenance
podman-build-mlmd-maintenance: ## Build the MLMD maintenance image from a digest-pinned MySQL client image.
	@test -n "$(MLMD_MAINTENANCE_IMG)" || { echo 'Set MLMD_MAINTENANCE_IMG'; exit 1; }
	@printf '%s\n' "$(MLMD_MYSQL_CLIENT_IMAGE)" | grep -Eq '^.+@sha256:[a-f0-9]{64}$$' || { echo 'Pin MLMD_MYSQL_CLIENT_IMAGE by digest'; exit 1; }
	mkdir -p "$(LOCALBIN)/mlmd-maintenance-image"
	CGO_ENABLED=0 GOOS=linux GOARCH=$(TARGETARCH) GOFIPS140=v1.0.0 go build -o "$(LOCALBIN)/mlmd-maintenance-image/mlmd-maintenance" ./cmd/mlmd-maintenance
	podman build --platform linux/$(TARGETARCH) --file Dockerfile.mlmd-maintenance \
		--build-arg "MYSQL_CLIENT_IMAGE=$(MLMD_MYSQL_CLIENT_IMAGE)" \
		-t "$(MLMD_MAINTENANCE_IMG)" "$(LOCALBIN)/mlmd-maintenance-image"

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/overlays/make-deploy \
		&& $(KUSTOMIZE) edit set image controller=${IMG} \
		&& $(KUSTOMIZE) edit set namespace ${OPERATOR_NS}
	$(KUSTOMIZE) build config/overlays/make-deploy | kubectl apply -f -

.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	cd config/overlays/make-deploy && $(KUSTOMIZE) edit set namespace ${OPERATOR_NS}
	$(KUSTOMIZE) build config/overlays/make-deploy | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy-kind
deploy-kind: manifests kustomize
	cd config/overlays/kind-tests \
		&& $(KUSTOMIZE) edit set image controller=${IMG} \
		&& $(KUSTOMIZE) edit set namespace ${OPERATOR_NS}
	$(KUSTOMIZE) build config/overlays/kind-tests | kubectl apply -f -

.PHONY: undeploy-kind
undeploy-kind: manifests kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	cd config/overlays/kind-tests \
		&& $(KUSTOMIZE) edit set namespace ${OPERATOR_NS}
	$(KUSTOMIZE) build config/overlays/kind-tests | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

##@ Build Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest

## Tool Versions
arch:= $(shell uname -m)

KUSTOMIZE_VERSION ?= v5.7.0
CONTROLLER_TOOLS_VERSION ?= v0.16.5

KUSTOMIZE_INSTALL_SCRIPT ?= "https://raw.githubusercontent.com/kubernetes-sigs/kustomize/master/hack/install_kustomize.sh"
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	test -s $(LOCALBIN)/kustomize || { curl -Ss $(KUSTOMIZE_INSTALL_SCRIPT) | bash -s -- $(subst v,,$(KUSTOMIZE_VERSION)) $(LOCALBIN); }

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	test -s $(LOCALBIN)/controller-gen || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.23

.PHONY: bundle
bundle: manifests kustomize ## Generate bundle manifests and metadata, then validate generated files.
	operator-sdk generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/manifests | operator-sdk generate bundle $(BUNDLE_GEN_FLAGS)
	operator-sdk bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	podman build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) podman-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = ./bin/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.23.0/$${OS}-$${ARCH}-opm ;\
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
	$(OPM) index add --container-tool podman --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) podman-push IMG=$(CATALOG_IMG)
