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
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= image-mover-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Helm charts

OPERATOR_CHART_DIR ?= deploy/helm/image-mover-operator
DISTRIBUTION_CHART_DIR ?= deploy/helm/distribution

.PHONY: helm-lint
helm-lint: helm-lint-operator helm-lint-distribution ## Lint every Helm chart in this repo.

.PHONY: helm-lint-operator
helm-lint-operator: ## Lint the image-mover-operator chart.
	helm lint $(OPERATOR_CHART_DIR)

.PHONY: helm-lint-distribution
helm-lint-distribution: ## Lint the distribution registry chart (passes minimum required values).
	helm lint $(DISTRIBUTION_CHART_DIR) \
		--set storage.s3.region=us-west-2 \
		--set storage.s3.bucket=lint-placeholder \
		--set auth.type=none

.PHONY: helm-template
helm-template: helm-template-operator helm-template-distribution ## Render every chart with default values.

.PHONY: helm-template-operator
helm-template-operator: ## Render the operator chart with default values to stdout.
	helm template image-mover-operator $(OPERATOR_CHART_DIR) --namespace image-mover

.PHONY: helm-template-distribution
helm-template-distribution: ## Render the distribution chart with default values to stdout.
	helm template distribution $(DISTRIBUTION_CHART_DIR) --namespace registry \
		--set storage.s3.region=us-west-2 \
		--set storage.s3.bucket=template-placeholder \
		--set auth.type=none

##@ Terraform blueprint

TF_DIR ?= deploy/terraform

.PHONY: tf-fmt
tf-fmt: ## Format every Terraform file in deploy/terraform.
	terraform -chdir=$(TF_DIR) fmt -recursive

.PHONY: tf-fmt-check
tf-fmt-check: ## Check Terraform formatting without modifying files (CI-friendly).
	terraform -chdir=$(TF_DIR) fmt -recursive -check

.PHONY: tf-validate
tf-validate: ## Validate every Terraform module + every example.
	@for d in \
		$(TF_DIR)/modules/operator \
		$(TF_DIR)/modules/destination \
		$(TF_DIR)/modules/distribution-source \
		$(TF_DIR)/examples/single-account \
		$(TF_DIR)/examples/distribution-source; do \
		echo "==> $$d"; \
		terraform -chdir=$$d init -backend=false -input=false >/dev/null && \
		terraform -chdir=$$d validate || exit 1; \
	done

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: build-bulk
build-bulk: fmt vet ## Build the image-mover-bulk CLI.
	go build -o bin/image-mover-bulk ./cmd/bulk

# DASHBOARD_VERSION resolves from the chart's appVersion. Yanked
# from the chart so a bump in one place flows to the binary.
DASHBOARD_VERSION ?= $(shell awk '/^appVersion:/ {gsub(/"/,"",$$2); print $$2}' deploy/helm/image-mover-dashboard/Chart.yaml)

.PHONY: build-dashboard
build-dashboard: fmt vet ## Build the image-mover-dashboard backend binary.
	go build -ldflags "-X main.version=$(DASHBOARD_VERSION)" -o bin/image-mover-dashboard ./dashboard/backend

.PHONY: build-dashboard-frontend
build-dashboard-frontend: ## Build the image-mover-dashboard SPA bundle to dashboard/frontend/dist.
	cd dashboard/frontend && npm install && npm run build

.PHONY: dashboard-frontend-dev
dashboard-frontend-dev: ## Run the Vite dev server (proxies /api to localhost:8080).
	cd dashboard/frontend && npm run dev

# DASHBOARD_IMG defaults to a local-only tag so an unconfigured run
# fails loudly on push but builds fine.
DASHBOARD_IMG ?= image-mover-dashboard:dev

.PHONY: dashboard-docker-build
dashboard-docker-build: ## Build the dashboard image (multi-stage: frontend + backend).
	$(CONTAINER_TOOL) build \
		--build-arg DASHBOARD_VERSION=$(DASHBOARD_VERSION) \
		-t ${DASHBOARD_IMG} -f dashboard/Dockerfile .

.PHONY: dashboard-docker-push
dashboard-docker-push: ## Push the dashboard image.
	$(CONTAINER_TOOL) push ${DASHBOARD_IMG}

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
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	# Per-target builder name so two `make docker-buildx*` invocations
	# can run in parallel without tearing down each other's builder
	# mid-build. Use --builder rather than `buildx use` so we don't
	# mutate the daemon-global current-builder pointer either.
	- $(CONTAINER_TOOL) buildx create --name image-mover-operator-buildx
	- $(CONTAINER_TOOL) buildx build --push --builder image-mover-operator-buildx --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm image-mover-operator-buildx
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Smoke (live AWS + cluster)
#
# These targets exercise the deployed operator end-to-end. They require:
#   - kubectl pointed at a cluster running the operator + Distribution.
#   - AWS creds with access to the smoke account (default 820537372947).
#   - crane, curl, lsof, jq, awscli locally; cosign for the referrers scenario.
# Override env at the command line (e.g. AWS_ACCOUNT, AWS_REGION).

SMOKE_DIR ?= hack/smoke

.PHONY: smoke
smoke: ## Run every smoke scenario (cleanup → seed → bulk → referrers → resumability → cleanup).
	$(SMOKE_DIR)/all.sh

.PHONY: smoke-keep
smoke-keep: ## Like 'smoke' but skip the trailing cleanup so resources stick around.
	$(SMOKE_DIR)/all.sh --keep

.PHONY: smoke-seed
smoke-seed: ## Seed Distribution with the test image set (idempotent).
	$(SMOKE_DIR)/seed.sh

.PHONY: smoke-bulk
smoke-bulk: ## Run the bulk happy-path scenario only (assumes seed already pushed).
	$(SMOKE_DIR)/run-bulk.sh smoke-bulk-$$(date +%s)

.PHONY: smoke-referrers
smoke-referrers: ## Run the cosign-referrer scenario only.
	$(SMOKE_DIR)/scenario-referrers.sh

.PHONY: smoke-resumability
smoke-resumability: ## Run the resumability (kill-pod-mid-run) scenario only.
	$(SMOKE_DIR)/scenario-resumability.sh

.PHONY: smoke-comprehensive
smoke-comprehensive: ## Cross-sample run: multi-arch (alpine) + cosign signatures + oras SBOMs + a multi-tag/backdated repo, exercised through tag/age/repo/min-pull filters, plus a sustained tail. Pre-cleans ECR+DDB so it copies for real. Needs cosign + oras installed.
	$(SMOKE_DIR)/scenario-comprehensive.sh

.PHONY: smoke-longrun
smoke-longrun: ## Submit one long, paced migration (default 120 synthetic images) for watching live dashboard metrics. Pre-cleans ECR+DDB. Override LONGRUN_IMAGE_COUNT.
	$(SMOKE_DIR)/scenario-longrun.sh

.PHONY: smoke-cleanup
smoke-cleanup: ## Tear down the smoke RESULTS: ECR repos, DynamoDB rows, MigrationRun CRs + worker Jobs, S3 summaries (under the smoke/ prefix). LEAVES the seeded source images in Distribution so re-runs skip re-seeding; pass WIPE_SOURCE=1 to also delete those.
	$(SMOKE_DIR)/cleanup.sh

##@ ECR push (operator image)

# Defaults target the smoke-test account documented in
# config/samples/imagemover_v1alpha1_migrationrun.yaml. Override at the
# command line for any other destination.
ECR_ACCOUNT ?= 820537372947
ECR_REGION  ?= us-east-2
ECR_REPO    ?= image-mover-operator
ECR_TAG     ?= v0.2.0
ECR_PLATFORM ?= linux/amd64

# GOPROXY for the in-container Go build (docker-buildx-ecr path).
# Defaults to `direct` because this environment's network blocks the
# public module proxy. `direct` git-clones each dependency from source,
# which is slow/can stall on a cold cache — so the FAST path is
# `make docker-prebuilt-ecr` / `dashboard-prebuilt-ecr`, which build the
# binaries on the host (warm cache) and just COPY them into the image,
# sidestepping the in-container download entirely.
GOPROXY ?= direct

ECR_REGISTRY ?= $(ECR_ACCOUNT).dkr.ecr.$(ECR_REGION).amazonaws.com
ECR_IMAGE    ?= $(ECR_REGISTRY)/$(ECR_REPO):$(ECR_TAG)

.PHONY: ecr-login
ecr-login: ## Log Docker into the destination ECR registry. Requires AWS creds in the environment.
	@# Serialize concurrent `docker login` calls. macOS keychain
	@# returns -25299 ("item already exists") if two logins write at
	@# the same instant, which makes parallel builds flaky. mkdir is
	@# atomic; whoever creates /tmp/image-mover-ecr-login.lock first
	@# does the login, the other waits up to 60s for the lockholder
	@# to finish.
	@LOCK=/tmp/image-mover-ecr-login-$(ECR_REGISTRY).lock; \
	for i in $$(seq 1 60); do \
	  if mkdir "$$LOCK" 2>/dev/null; then \
	    trap "rmdir $$LOCK 2>/dev/null || true" EXIT; \
	    aws ecr get-login-password --region $(ECR_REGION) \
	      | $(CONTAINER_TOOL) login --username AWS --password-stdin $(ECR_REGISTRY); \
	    exit $$?; \
	  fi; \
	  sleep 1; \
	done; \
	echo "ecr-login: timed out waiting for $$LOCK"; exit 1

.PHONY: ecr-create-repo
ecr-create-repo: ## Create the ECR repo (idempotent — succeeds if it already exists).
	aws ecr describe-repositories --region $(ECR_REGION) --repository-names $(ECR_REPO) >/dev/null 2>&1 \
		|| aws ecr create-repository --region $(ECR_REGION) --repository-name $(ECR_REPO) \
			--image-scanning-configuration scanOnPush=true \
			--image-tag-mutability MUTABLE

.PHONY: docker-prebuilt-ecr
docker-prebuilt-ecr: ecr-login ecr-create-repo ## FAST operator build: cross-compile binaries on the host, COPY into a distroless image, push. ~45s vs minutes — no in-container go build, no GOPROXY=direct git-clone stall, no amd64 QEMU emulation. Override ECR_TAG.
	@echo "==> Cross-compiling operator binaries on host for linux/amd64"
	mkdir -p bin/amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/amd64/manager cmd/main.go
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/amd64/worker cmd/worker/main.go
	@echo "==> Building + pushing $(ECR_IMAGE) (COPY-only)"
	- $(CONTAINER_TOOL) buildx create --name image-mover-operator-buildx
	$(CONTAINER_TOOL) buildx build --push \
		--builder image-mover-operator-buildx \
		--platform=linux/amd64 \
		--tag $(ECR_IMAGE) \
		-f Dockerfile.prebuilt .
	@echo "==> Pushed $(ECR_IMAGE)"

.PHONY: docker-buildx-ecr
docker-buildx-ecr: ecr-login ecr-create-repo ## Build & push the operator image to ECR (in-container build). NOTE: slow/can stall under GOPROXY=direct on a cold cache — prefer `docker-prebuilt-ecr`. Override ECR_ACCOUNT/REGION/REPO/TAG/PLATFORM/GOPROXY as needed.
	@echo "==> Building $(ECR_IMAGE) for $(ECR_PLATFORM) (GOPROXY=$(GOPROXY))"
	# Insert FROM --platform=$BUILDPLATFORM so cross-builds pick the right base.
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	# Per-target builder so this can run in parallel with
	# `make dashboard-docker-buildx-ecr`. Older code shared the
	# builder name "image-mover-builder" across both targets and
	# the second invocation's `buildx create` tore down the first
	# mid-build. Use --builder rather than `buildx use` so the
	# daemon-global current-builder pointer is also untouched.
	#
	# The builder is PERSISTENT (created if missing, never rm'd): the
	# Dockerfile's --mount=type=cache module/build caches live INSIDE
	# this builder instance, so tearing it down after each build would
	# wipe the cache and force a cold rebuild every time. Keeping it
	# means build N+1 reuses build N's cached modules + compiled
	# packages — the whole point of the cache mounts. Run
	# `docker buildx rm image-mover-operator-buildx` by hand to reclaim
	# the disk if needed.
	- $(CONTAINER_TOOL) buildx create --name image-mover-operator-buildx
	$(CONTAINER_TOOL) buildx build --push \
		--builder image-mover-operator-buildx \
		--platform=$(ECR_PLATFORM) \
		--build-arg GOPROXY=$(GOPROXY) \
		--tag $(ECR_IMAGE) \
		-f Dockerfile.cross .
	rm Dockerfile.cross
	@echo "==> Pushed $(ECR_IMAGE)"
	@echo "    Helm install / upgrade with:"
	@echo "      --set image.repository=$(ECR_REGISTRY)/$(ECR_REPO) --set image.tag=$(ECR_TAG)"

# Dashboard ECR push targets — parallel to the operator's, but
# pointed at a separate ECR repo and Dockerfile. The chart's
# appVersion drives the default tag so a `helm upgrade` after
# this build picks up the matching binary version.
DASHBOARD_ECR_REPO ?= image-mover-dashboard
DASHBOARD_ECR_TAG  ?= v$(DASHBOARD_VERSION)
DASHBOARD_ECR_IMAGE ?= $(ECR_REGISTRY)/$(DASHBOARD_ECR_REPO):$(DASHBOARD_ECR_TAG)

.PHONY: dashboard-ecr-create-repo
dashboard-ecr-create-repo: ## Create the dashboard ECR repo (idempotent).
	aws ecr describe-repositories --region $(ECR_REGION) --repository-names $(DASHBOARD_ECR_REPO) >/dev/null 2>&1 \
		|| aws ecr create-repository --region $(ECR_REGION) --repository-name $(DASHBOARD_ECR_REPO) \
			--image-scanning-configuration scanOnPush=true \
			--image-tag-mutability MUTABLE

.PHONY: dashboard-prebuilt-ecr
dashboard-prebuilt-ecr: ecr-login dashboard-ecr-create-repo ## FAST dashboard build: host-build the frontend bundle + cross-compile the backend, COPY into distroless, push. ~30s vs minutes — no in-container npm ci / go build, no GOPROXY=direct stall, no QEMU. Override DASHBOARD_ECR_TAG.
	@echo "==> Building dashboard frontend bundle on host"
	cd dashboard/frontend && npm run build
	@echo "==> Cross-compiling dashboard backend on host for linux/amd64"
	mkdir -p bin/amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
		-ldflags "-X main.version=$(DASHBOARD_ECR_TAG)" \
		-o bin/amd64/dashboard-server ./dashboard/backend
	@echo "==> Building + pushing $(DASHBOARD_ECR_IMAGE) (COPY-only)"
	- $(CONTAINER_TOOL) buildx create --name image-mover-dashboard-buildx
	$(CONTAINER_TOOL) buildx build --push \
		--builder image-mover-dashboard-buildx \
		--platform=linux/amd64 \
		--tag $(DASHBOARD_ECR_IMAGE) \
		-f dashboard/Dockerfile.prebuilt .
	@echo "==> Pushed $(DASHBOARD_ECR_IMAGE)"
	@echo "    Helm upgrade with: --set image.tag=$(DASHBOARD_ECR_TAG)"

.PHONY: dashboard-docker-buildx-ecr
dashboard-docker-buildx-ecr: ecr-login dashboard-ecr-create-repo ## Build & push the dashboard image to ECR (in-container build). NOTE: slow/can stall under GOPROXY=direct — prefer `dashboard-prebuilt-ecr`. Set DASHBOARD_NO_CACHE=1 to bypass buildx cache.
	@echo "==> Building $(DASHBOARD_ECR_IMAGE) for $(ECR_PLATFORM) (GOPROXY=$(GOPROXY))"
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' dashboard/Dockerfile > dashboard/Dockerfile.cross
	# Per-target builder name so this is safe to run in parallel
	# with `make docker-buildx-ecr` (operator). See the operator
	# target's note for context. PERSISTENT (never rm'd) so the
	# Dockerfile's --mount=type=cache module/build/npm caches survive
	# between builds — tearing it down would wipe them.
	- $(CONTAINER_TOOL) buildx create --name image-mover-dashboard-buildx
	$(CONTAINER_TOOL) buildx build --push \
		--builder image-mover-dashboard-buildx \
		$(if $(DASHBOARD_NO_CACHE),--no-cache,) \
		--platform=$(ECR_PLATFORM) \
		--build-arg GOPROXY=$(GOPROXY) \
		--build-arg DASHBOARD_VERSION=$(DASHBOARD_VERSION) \
		--tag $(DASHBOARD_ECR_IMAGE) \
		-f dashboard/Dockerfile.cross .
	rm dashboard/Dockerfile.cross
	@echo "==> Pushed $(DASHBOARD_ECR_IMAGE)"
	@echo "    Helm install / upgrade with:"
	@echo "      --set image.repository=$(ECR_REGISTRY)/$(DASHBOARD_ECR_REPO) --set image.tag=$(DASHBOARD_ECR_TAG)"

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.7.1
CONTROLLER_TOOLS_VERSION ?= v0.20.0

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.7.2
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
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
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

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
