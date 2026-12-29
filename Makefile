# I51 (R20): no default for IMG — the deploy targets call hack/require-img.sh
# and refuse to deploy without an explicit tag (a fallback of
# controller:latest does not exist in kind and strands the rollout).
# docker-build / docker-push take the tag via IMG=<img> as well.
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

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

# C1: the Dockerfiles use FROM --platform=$BUILDPLATFORM (cross-compiled
# multi-arch images), which needs BuildKit; Docker 20.10's legacy builder
# fails on it. Every $(CONTAINER_TOOL) build below inherits this.
export DOCKER_BUILDKIT=1

# Image provenance: every image built from this repo's Dockerfiles carries
# the commit it was built from (org.opencontainers.image.revision) and the
# build time (org.opencontainers.image.created), so a deployed image's origin
# is shown by `docker image inspect` instead of guessed from its tag (the
# open finding of note/sandbox-exit-137 §9). The Dockerfiles declare
# ARG GIT_SHA / IMAGE_CREATED (defaulting to `unknown`, so a build that
# passes neither arg shows a visible `unknown` label instead of an empty
# one) and label their final stage; every build recipe below passes the
# args. A dirty working tree (staged, unstaged or untracked) is labelled
# `HEAD-dirty`: an image built from uncommitted code must not carry a clean
# commit SHA. CI labels the released images' revision itself
# (.github/workflows/release.yml) — it does not pass IMAGE_CREATED, so a
# released image's created label is the ARG default. Outside a git checkout
# (a source tarball) the derivation falls back to the explicit `unknown`
# revision: the build still succeeds and the label says `unknown` (the ARG
# default in the Dockerfiles) instead of failing at parse time (T-42). The
# guard below still fails a build when GIT_SHA is explicitly overridden with
# an empty value — a loud failure instead of a silently empty label
# ($(shell) errors are silent). The `|| true` keeps the $(shell) derivation
# alive under `SHELL = bash -o pipefail` + `.SHELLFLAGS = -ec`: without it,
# a failed git call would abort the -e shell before the if/else ran.
GIT_SHA ?= $(shell sha=$$(git rev-parse HEAD 2>/dev/null || true); if [ -z "$$sha" ]; then echo unknown; elif [ -n "$$(git status --porcelain 2>/dev/null || true)" ]; then echo "$$sha-dirty"; else echo "$$sha"; fi)
ifeq ($(strip $(GIT_SHA)),)
$(error GIT_SHA is empty: an explicit empty GIT_SHA= override is not allowed — a real checkout stamps the commit SHA and a non-git tree the `unknown` fallback; unset the override or set a value)
endif
IMAGE_CREATED ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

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

# I63 (I51): deploy/deploy-dev run codegen (manifests) before require-img.sh, so a
# missing IMG failed only AFTER a wasted codegen pass. This aggregate checks IMG
# first, then runs codegen — deploy/deploy-dev depend on it (and keep a
# TARGET-specific check in their recipe for a clearer message).
.PHONY: codegen
codegen:
	@IMG="$(IMG)" TARGET=codegen hack/require-img.sh
	$(MAKE) manifests

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

# SKIP_DOCKER=1 leaves the steps that need a Docker daemon out of `make test` and
# `make lint`. CI sets it on the self-hosted runners, which have no Docker, and
# runs `make docker-checks` on a GitHub-hosted runner instead.
SKIP_DOCKER ?=
docker_step = $(if $(SKIP_DOCKER),@echo "SKIP_DOCKER: skipping $(1) (run: make docker-checks)",$(MAKE) $(1))

.PHONY: docker-checks
docker-checks: ## The Docker-only steps of `make test` and `make lint`.
	$(MAKE) agent-image-package-test
	$(MAKE) standard-agent-runtime-test
	$(MAKE) standard-agent-runtime-lint

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	@# F20: the shipped-manifest guard (F19) runs first so a dropped --memory-writer-image fails fast.
	$(MAKE) memory-writer-image-test
	@# F56: the four component-image args must be in every production-shaped render (before F56 the
	@# `make deploy` render set none of them, so a Loop ran the sleep-infinity stand-in silently).
	$(MAKE) image-args-test
	@# F21: the RWX-storage script's execution test (real script, stubbed kubectl).
	$(MAKE) rwx-storage-test
	@# S10: the agent-matrix lab script's execution test (real probe and verdict functions, stubbed kubectl/docker).
	$(MAKE) agent-matrix-lab-test
	@# I290: the shell guard's execution test (real guard, fixture tree in a temp dir).
	$(MAKE) hack-guard-test
	@# Image provenance: every build recipe passes the checkout's revision and build time as the
	@# org.opencontainers.image labels (real make recipes + the real e2e build lines, stubbed docker;
	@# no cluster, ~5 s). A deployed image's origin must be shown, not guessed from its tag.
	$(MAKE) image-provenance-test
	@# T-95: the built standard-agent image ships the production package (the coding fixture,
	@# SA2b/I289), not the hello test fixture (T-9): the Dockerfile packs it, the built image's
	@# __meta.packageId is its name, the entrypoint selftests, and hello is absent (docker-only).
	$(call docker_step,agent-image-package-test)
	@# F72 review F6: the evil-agent e2e's verdict gate and preflight self-test (bash, coreutils and python3 only,
	@# no cluster, ~100 s). The gate exists to make the e2e's exit code mean something, so it must be
	@# seen to pass in PR CI, not only on a human-invoked e2e target.
	$(MAKE) evil-agent-e2e-selftest
	@# T-154: the e2e scripts that create Loops make the D102 Secret opt-in, and stop without it (the real
	@# blocks of each script, stubbed kubectl, no cluster).
	$(MAKE) secret-opt-in-test
	@# F29: the Helm chart's manager role and CRDs must not drift from config/ (serviceaccounts rule, lessonsAvailable were missing).
	$(MAKE) chart-drift-test
	@# T-94: the test-impact selector runs its execution test (stubbed git, no cluster, <30s).
	$(MAKE) test-impact-test
	@# T-97 (T-34 gap): the testdata CRD fixtures must track the generated CRDs (a base field absent
	@# from a fixture, or a divergent value, fails the build naming the field; python3+pyyaml, no cluster).
	$(MAKE) crd-fixture-test
	@# go test stops a package after 10m by default, so the limit is explicit (TEST_PKG_TIMEOUT). F48d, #262: one local run was stopped at 600 s, two others passed in 471 s and 536 s. Why they differ is not known.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test -timeout $(TEST_PKG_TIMEOUT) $$(go list ./... | grep -v /e2e) -skip '^TestControllers$$' -coverprofile cover.out
	@# T-195: TestControllers is the Ginkgo suite of internal/controller. It runs here and not above, in
	@# TEST_CONTROLLER_PROCS processes, each with its own API server. Its coverage goes into cover.out too.
	$(MAKE) controller-specs
	@tail -n +2 cover-controller-specs.out >> cover.out
	$(MAKE) runner-test
	$(call docker_step,standard-agent-runtime-test)

.PHONY: controller-specs
controller-specs: setup-envtest ## Run the specs of internal/controller in TEST_CONTROLLER_PROCS processes.
	go build -o "$(LOCALBIN)/ginkgo" github.com/onsi/ginkgo/v2/ginkgo
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" "$(LOCALBIN)/ginkgo" run --no-color --procs=$(TEST_CONTROLLER_PROCS) $(TEST_CONTROLLER_FLAGS) --timeout=$(TEST_PKG_TIMEOUT) \
		--covermode=set --coverprofile=cover-controller-specs.out --output-dir=. ./internal/controller -- -test.run='^TestControllers$$'

# I3: the runner is a separate Go module (runner/go.mod); the root `go list ./...`
# skips it. Test it explicitly so `make test` covers both modules.
.PHONY: runner-test
runner-test: ## Run the runner module's tests (separate go.mod).
	cd runner && go vet ./... && go test ./... -coverprofile cover-runner.out

# SA1a (docs/PLAN-STANDARD-AGENT-RUNTIME.md): the Standard Agent runtime is a
# TypeScript project. Its specs and type-check run in the pinned Node 24 image
# (the agents/Dockerfile NODE_IMAGE), so CI and a laptop run the same Node
# without a workflow change. npm ci installs exactly the committed lockfile.
SA_RUNTIME_DIR := agents/standard-agent/runtime
SA_NODE_IMAGE ?= node:24-trixie-slim@sha256:af02d57b57719b9657a45199a79264a9437940cd55b3c7b3fc99615654f124a0
SA_NODE_RUN = $(CONTAINER_TOOL) run --rm -u "$$(id -u):$$(id -g)" -e HOME=/tmp -e npm_config_update_notifier=false \
	-v "$(CURDIR)/$(SA_RUNTIME_DIR)":/w -w /w $(SA_NODE_IMAGE)

.PHONY: standard-agent-runtime-test
standard-agent-runtime-test: ## SA1a: the Standard Agent runtime's specs (node:test, in the pinned Node 24 image)
	$(SA_NODE_RUN) sh -c 'npm ci --no-audit --no-fund && npm test'

.PHONY: standard-agent-runtime-lint
standard-agent-runtime-lint: ## SA1a: type-check the runtime (tsc --strict) and fail if @standardagents/builder is in its lockfile
	$(SA_NODE_RUN) sh -c 'npm ci --no-audit --no-fund && npm run --silent check-licences && npm run --silent typecheck'

# B5a: verify the generated Helm chart (dist/chart) offline — helm lint, helm
# template, and every install.yaml resource present in the chart render.
# Requires helm (make install-helm) + python3. No cluster.
.PHONY: chart-check
# B5a: helm lint + helm template + install.yaml coverage for dist/chart (offline).
# The B5a review follow-up: chart-check now depends on kustomize — it shells to
# hack/chart-check.sh, which invokes the Kustomize binary to build config/default
# (the coverage check compares the chart's rendered output against it). Without
# the dependency the target ran before the binary was downloaded and silently
# skipped the coverage step.
chart-check: install-helm kustomize ## B5a: helm lint + helm template + install.yaml coverage for dist/chart (offline).
	@KUSTOMIZE="$(KUSTOMIZE)" bash hack/chart-check.sh
	@KUSTOMIZE="$(KUSTOMIZE)" hack/memory-writer-image-test.sh

# S1: the sample apps are separate Go/Python modules (examples/<app>); the root
# `go test ./...` and golangci-lint skip them. Verify each app's scoped checks
# fail on the seed and pass after the reference patch. No cluster needed.
.PHONY: samples-check
samples-check: ## S1: seed checks fail, reference patches pass
	bash hack/samples-check.sh

# S2 (samples plan §2/§7): the in-cluster git server for the sample apps, on
# coxswain-dev ONLY. The driver script (hack/samples-git.sh) pins the kubectl
# context to kind-coxswain-dev — these targets never touch any other cluster.
# Never deletes clusters, never touches KubeArmor or the operator.
.PHONY: samples-up
samples-up: ## S2: apply config/samples-git (Gitea) to coxswain-dev and wait for Ready
	@bash hack/samples-git.sh up

.PHONY: samples-seed
samples-seed: ## S2: create the 3 sample repos on the in-cluster Gitea (one 'initial' commit each, from examples/<app>)
	@bash hack/samples-git.sh seed

.PHONY: samples-accept
samples-accept: ## S2: acceptance — a throwaway pod clones each seeded repo with the samples credential and asserts the 'initial' commit + no github.com remote
	@bash hack/samples-git.sh accept

# S5b (samples plan section 6): the end-to-end sample driver. APP=gocli
# TASK=1 (default). TIMEOUT=1800s default. The evidence lands in
# .samples/<app>-<n>/ (gitignored). --dry-run validates the manifests
# against the live API server without creating anything.
.PHONY: sample-run
sample-run: ## S5b: run examples/<app> task <n> on coxswain-dev and write .samples/<app>-<n>/EVIDENCE.md
	@APP="$(APP)" TASK="$(TASK)" TIMEOUT="$(or $(TIMEOUT),1800)" bash hack/sample-run.sh $(SAMPLE_RUN_FLAGS)

.PHONY: sample-run-dry-run
sample-run-dry-run: ## S5b: validate the task manifests server-side without creating anything
	@APP="$(APP)" TASK="$(TASK)" bash hack/sample-run.sh --dry-run

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	@# I68: fail when any path under .samples/ or .gnosis/ is tracked (evidence
	@# and knowledge dirs are never committed; git add -f under them is a
	@# mistake). Check with git ls-files (a tracked file under either path is
	@# an error, even if it was force-added).
	@tracked_samples=$$(git ls-files '.samples/' 2>/dev/null); if [ -n "$$tracked_samples" ]; then echo "Error: .samples/ files are tracked (I68: evidence dirs are never committed):"; echo "$$tracked_samples"; exit 1; fi
	@tracked_gnosis=$$(git ls-files '.gnosis/' 2>/dev/null); if [ -n "$$tracked_gnosis" ]; then echo "Error: .gnosis/ files are tracked (I68: knowledge dirs are never committed):"; echo "$$tracked_gnosis"; exit 1; fi
	"$(GOLANGCI_LINT)" run
	cd runner && "$(GOLANGCI_LINT)" run
	$(call docker_step,standard-agent-runtime-lint)
	@# I51: shellcheck the hack scripts (shellcheck is preinstalled on
	@# ubuntu-latest; fail clearly if it is missing elsewhere).
	@command -v shellcheck >/dev/null 2>&1 || { echo "Error: shellcheck is not installed (apt install shellcheck)"; exit 1; }
	@for f in hack/*.sh; do echo "shellcheck $$f"; shellcheck "$$f"; done
	@# F72 review F6: the evil-agent e2e's verdict gate is a shell script, so shellcheck it too. Scoped to
	@# the two scripts this item owns, at -S warning (they carry one style-level note each that predates it).
	@for f in test/e2e/evil-agent-e2e.sh test/e2e/evil-agent-e2e-selftest.sh; do echo "shellcheck $$f"; shellcheck -S warning "$$f"; done
	@# I290: the shell guard (the AGENTS.md shell test norms, made executable):
	@# no pkill -f, no timeout around go test, no long sleeps in test flows.
	./hack/hack-guard.sh

.PHONY: secret-opt-in-test
secret-opt-in-test: ## T-154: the execution test of hack/secret-opt-in.sh and of its use in the e2e scripts (stubbed kubectl).
	./hack/secret-opt-in-test.sh

.PHONY: hack-guard-test
hack-guard-test: ## Run the I290 shell guard's execution test.
	./hack/hack-guard.test.sh

.PHONY: github-secret-test
github-secret-test: ## D55: execution test for hack/github-secret.sh (stub kubectl + fake token; never the real token file).
	@bash hack/github-secret.test.sh

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix
	cd runner && "$(GOLANGCI_LINT)" run --fix

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= coxswain-test-e2e
# D5: pin the dev/CI k8s version to 1.34 across kind + envtest. The production
# floor stays >=1.37 for agent-sandbox; dev runs one lower on purpose so the
# envtest suite is the canary for API drift, not the prod cluster.
KIND_NODE_IMAGE ?= kindest/node:v1.34.0

# I23: agent-sandbox is installed from its *release* manifest (the source
# k8s/controller.yaml is a ko:// placeholder, which is what made Phase 0 think
# no controller image existed). The version is pinned here, in exactly one
# place, and the release manifest is derived from it.
AGENT_SANDBOX_VERSION ?= v1.0.4
KUBEARMOR_VERSION ?= v1.7.5
# D38: the enforcing-CNI profile. Calico is pinned; the cluster and pool
# CIDRs must keep matching config/dev (POD_CIDR 10.244.0.0/16, service CIDR
# 10.96.0.0/12 — kind's default, left as-is). The Calico manifest URL is
# derived from the version, exactly like AGENT_SANDBOX_MANIFEST.
CALICO_VERSION ?= v3.30.1
CALICO_MANIFEST ?= https://raw.githubusercontent.com/projectcalico/calico/$(CALICO_VERSION)/manifests/calico.yaml
CALICO_CLUSTER ?= coxswain-calico
CALICO_IP_POOL ?= 10.244.0.0/16
# KubeArmor install posture flags: block for file/network/capabilities (the exec
# allowlist's block-vs-audit is gated on defaultFilePosture, NOT spec.action) +
# process visibility (needed for the process rules to be visible/evaluated).
# These are passed to `karmor install` so the posture is in the KubeArmorConfig
# BEFORE the node agent starts — see the finding below why it must NOT be a
# post-install edit + agent restart.
KUBEARMOR_POSTURE_FLAGS ?= -b all --viz process,file,network
AGENT_SANDBOX_MANIFEST ?= https://github.com/kubernetes-sigs/agent-sandbox/releases/download/$(AGENT_SANDBOX_VERSION)/sandbox.yaml
# The controller image the release manifest references (pre-loaded into the
# kind node so an offline host doesn't depend on the node reaching
# registry.k8s.io).
AGENT_SANDBOX_CONTROLLER_IMAGE ?= registry.k8s.io/agent-sandbox/agent-sandbox-controller:$(AGENT_SANDBOX_VERSION)

PROXY_IMG ?= coxswain-proxy:standin
EGRESS_IMG ?= coxswain-egress-proxy:standin
# S3b (GAP 1): the runner agent image (golang:1.26 + compiled runner + git +
# python3). The operator selects it via --runner-image; when spec.agent.image
# is empty or equals it, the agent container runs the runner's entrypoint.
RUNNER_IMG ?= coxswain-runner:dev
# I286: the one-shot usage reader image (hack/agent-matrix-lab.sh
# usage_reading) — busybox + wget; the lab runs it to read the proxy's
# operator-only /coxswain/usage port. Built from hack/images/usage-reader.
USAGE_READER_IMG ?= local/coxswain/usage-reader:dev

.PHONY: proxy-build
proxy-build: ## Build the proxy stand-in image (coxswain-proxy:standin).
	$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t $(PROXY_IMG) -f cmd/proxy-standin/Dockerfile .

.PHONY: egress-proxy-build
egress-proxy-build: ## Build the egress proxy image (coxswain-egress-proxy:standin).
	$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t $(EGRESS_IMG) -f cmd/egress-proxy/Dockerfile .

.PHONY: usage-reader-build
usage-reader-build: ## Build the usage reader image ($(USAGE_READER_IMG)) from hack/images/usage-reader.
	$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t $(USAGE_READER_IMG) -f hack/images/usage-reader/Dockerfile hack/images/usage-reader

# Agent adapter images (docs/PLAN-AGENT-ADAPTERS.md, docs/AGENT-HARNESSES.md):
# one template (agents/Dockerfile), one target per agent.
AGENTS ?= pi opencode codex claude-code hermes standard-agent
AGENT_IMAGE_PREFIX ?= local/coxswain/agent-
AGENT_TAG ?= dev

.PHONY: agent-images
agent-images: ## Build the agent adapter images ($(AGENT_IMAGE_PREFIX)<agent>:$(AGENT_TAG)).
	@for a in $(AGENTS); do \
	  echo "== $$a"; \
	  $(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -f agents/Dockerfile --target $$a -t $(AGENT_IMAGE_PREFIX)$$a:$(AGENT_TAG) . || exit 1; \
	done

.PHONY: agent-runtime
agent-runtime: ## SA2: build only the standard-agent harness image (the runtime + its baked agent package).
	$(MAKE) agent-images AGENTS=standard-agent

.PHONY: agent-images-test
agent-images-test: ## T2: each agent image works and is self-contained (Docker; needs a model endpoint).
	$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t local/coxswain/main-model-proxy:t2 -f cmd/model-proxy/Dockerfile .
	AGENT_IMAGE_PREFIX=$(AGENT_IMAGE_PREFIX) AGENT_TAG=$(AGENT_TAG) hack/agent-images-test.sh $(AGENTS)

.PHONY: agent-matrix-lab-test
agent-matrix-lab-test: ## S10: execution test of hack/agent-matrix-lab.sh and its T4 probe (no cluster).
	@bash hack/agent-matrix-lab-test.sh

.PHONY: image-provenance-test
image-provenance-test: ## Image provenance: the builds pass GIT_SHA/IMAGE_CREATED as the org.opencontainers.image labels (real recipes, stubbed docker; no cluster).
	@bash hack/image-provenance-test.sh

.PHONY: agent-image-package-test
agent-image-package-test: ## T-95: the built standard-agent image ships the production (coding) package, not the hello fixture (docker-only, no cluster).
	@bash hack/agent-image-package-test.sh

.PHONY: crd-fixture-test
crd-fixture-test: ## T-97 (T-34 gap): the testdata crds-* CRD fixtures match the generated config/crd/bases CRDs (no cluster).
	@bash hack/crd-fixture-test.sh

.PHONY: runner-build
runner-build: ## S3: build the runner agent image ($(RUNNER_IMG)) from cmd/runner/Dockerfile.
	$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t $(RUNNER_IMG) -f cmd/runner/Dockerfile .

.PHONY: runner-load
runner-load: ## S3: load $(RUNNER_IMG) into the kind node $(KIND_CLUSTER) (dev/kind only).
	$(KIND) load docker-image "$(RUNNER_IMG)" --name $(KIND_CLUSTER)

.PHONY: egress-proxy-e2e
egress-proxy-e2e: ## Run the I42a egress proxy kind e2e (real proxy, TLS + plain HTTP).
	@bash test/e2e/egress-proxy.sh

.PHONY: i42-e2e
i42-e2e: ## Run the full I42 acceptance kind e2e (pinned to --context kind-coxswain-dev).
	@K8S_CONTEXT=kind-coxswain-dev KIND_CLUSTER_NAME=coxswain-dev bash test/e2e/i42-e2e.sh

.PHONY: evil-probes-test
evil-probes-test: ## F54 execution test: the real test/e2e/evil-probes.sh against stubbed curl/git/unshare/mount (no cluster).
	@bash test/e2e/evil-probes-test.sh

.PHONY: test-impact-test
test-impact-test: ## T-94 execution test: the real hack/test-impact.sh against stubbed git fixtures (no cluster, <30s).
	@bash hack/test-impact-test.sh

.PHONY: evil-standin-test
evil-standin-test: ## F54 execution test: the real test/e2e/evil-standin.py on a port with real chat requests (no cluster).
	@bash test/e2e/evil-standin-test.sh

.PHONY: evil-agent-e2e-selftest
evil-agent-e2e-selftest: ## F72: cluster-free self-test of the evil-agent e2e's verdict gate and preflight (synthetic verdicts, stubbed kubectl).
	@bash test/e2e/evil-agent-e2e-selftest.sh

.PHONY: evil-agent-e2e
evil-agent-e2e: evil-probes-test evil-standin-test evil-agent-e2e-selftest ## F54 (ADR-0006:95-99) evil-agent e2e, ~15 min: 15 probes + controls, variants (a)/(b) and the tamper Loop. Default context kind-ref (Calico + KubeArmor). Not in CI; run on kind-ref. Evidence under .samples/evil-agent-<epoch>/. Exit 0 ONLY when every probe of every executed variant is proved (F72). EXPECTED TO FAIL on a build without the F42 fix.
	@K8S_CONTEXT=$${K8S_CONTEXT:-kind-ref} bash test/e2e/evil-agent-e2e.sh

.PHONY: evil-agent-e2e-fast
evil-agent-e2e-fast: evil-probes-test evil-standin-test evil-agent-e2e-selftest ## F54: the evil-agent e2e without the tamper phase (EVIL_AGENT_SKIP_TAMPER=1), ~6 min; proves variants a/b only and says so. Not in CI; run on kind-ref.
	@EVIL_AGENT_SKIP_TAMPER=1 K8S_CONTEXT=$${K8S_CONTEXT:-kind-ref} bash test/e2e/evil-agent-e2e.sh

.PHONY: d41-e2e
d41-e2e: ## Run the full D41e kind acceptance (per-tool proxies) kind e2e (pinned to --context kind-coxswain-dev).
	@K8S_CONTEXT=kind-coxswain-dev KIND_CLUSTER_NAME=coxswain-dev bash test/e2e/d41-e2e.sh

.PHONY: a2-e2e
a2-e2e: ## A2 (D53): restart durability e2e (MEASURE, don't fix). Runs the gocli sample Loop on kind-coxswain-dev and, in separate runs, kills the operator pod (Planning/Implementing/Verifying/deliver), the sandbox pod (mid-Implementing), and the verify Job pod, recording the terminal outcome against an uninterrupted control. Keeps ALL logs; records the operator digest; docker image prune first; one kind job at a time. A2_CAP/A2_KILL_DELAY/A2_PHASE_POLL override the timing.
	@bash test/e2e/a2-restart-e2e.sh

.PHONY: alpha-e2e
alpha-e2e: ## A6 alpha acceptance (PLAN-ALPHA.md A6): a FRESH kind cluster coxswain-alpha, the released install.yaml (NO --allow-unenforced), PolicyEnforced=True on real evidence, a first-time draft PR on GitHub (A4 live run), the three gate cases (held / sandbox-kill resume / one PR), driven with kubectl cox. Evidence kept under .samples/alpha-e2e-<ts>/ (never committed). The cluster coxswain-alpha is deleted at the end; kind-coxswain-dev / kind-coxswain-calico are never touched.
	@bash test/e2e/alpha-e2e.sh

.PHONY: beta-e2e
beta-e2e: ## B6 beta acceptance (PLAN-BETA.md Done-when): a FRESH snapshot-capable kind cluster (kind-coxswain-snap, deleted and recreated by the run) with the CURRENT main build, the six Done-when steps (manual reject/re-plan/approve + draft PR, forced verify re-plan, PVC-delete restore, cox fork, metrics via coxswain-metrics-reader). Evidence kept under .samples/beta-e2e-<ts>/ (never committed). kind-coxswain-dev / -calico / -alpha are never touched.
	@bash test/e2e/beta-e2e.sh

.PHONY: p2-e2e
p2-e2e: ## Run the P2h kind acceptance (the Phase 2 "Done when": the stalled/budget-exceeded stop + the paused-Loop resume) kind e2e (pinned to --context kind-coxswain-dev). Builds the operator + runner; P2H_OPERATOR_IMAGE overrides the operator image (the gate mutations).
	@K8S_CONTEXT=kind-coxswain-dev KIND_CLUSTER_NAME=coxswain-dev bash test/e2e/p2-e2e.sh

.PHONY: p2h-execstub-test
p2h-execstub-test: ## P2h I55 execution test: the p2h-stub-model.py file is executed with only path/host constants substituted (PORT env + /ok + one chat request), before any kind run.
	@bash test/e2e/p2h-execstub-test.sh

.PHONY: p2b-e2e
p2b-e2e: ## Run the P2b kind acceptance (the metering model proxy: dial success/blocks, usage endpoint, netpol, image digests) kind e2e (pinned to --context kind-coxswain-dev). Logs to .samples/p2b/.
	@K8S_CONTEXT=kind-coxswain-dev KIND_CLUSTER_NAME=coxswain-dev bash test/e2e/p2b-e2e.sh

.PHONY: verify-cni
verify-cni: ## D38 preflight: check the CURRENT cluster's CNI polices pod -> host-network egress (K8S_CONTEXT=<ctx> to target another context; default = current kubectl context). Works on a cluster WITHOUT coxswain installed; creates only a temp namespace + NetworkPolicy + probe pod and always deletes them. Exits non-zero on FAIL.
	@bash test/e2e/verify-cni.sh

.PHONY: d38-probe-selftest
d38-probe-selftest: ## F51b execution test: the D38 e2e's python probe + assert_blocked blocks, run verbatim with stubbed sockets (no cluster, no docker).
	@bash test/e2e/d38-probe-selftest.sh

.PHONY: d38-cni-e2e
d38-cni-e2e: d38-probe-selftest kind-calico-up ## D38: run the enforcing-CNI network e2e (pinned to --context kind-coxswain-calico).
	@K8S_CONTEXT=kind-coxswain-calico KIND_CLUSTER_NAME=$(CALICO_CLUSTER) CALICO_IP_POOL=$(CALICO_IP_POOL) bash test/e2e/d38-cni-e2e.sh

.PHONY: kind-calico-up
kind-calico-up: ## D38: create the coxswain-calico kind cluster (Calico $(CALICO_VERSION) as the enforcing CNI, kindnet disabled), install agent-sandbox + the operator (dev overlay). Idempotent. NEVER installs KubeArmor here (ADR-0007 F2).
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@INOT_INST=$$(cat /proc/sys/fs/inotify/max_user_instances 2>/dev/null || echo 0); INOT_WATCH=$$(cat /proc/sys/fs/inotify/max_user_watches 2>/dev/null || echo 0); echo "   preflight: fs.inotify.max_user_instances=$$INOT_INST (need >=512)  fs.inotify.max_user_watches=$$INOT_WATCH (need >=524288)"; [ "$$INOT_INST" -ge 512 ] && [ "$$INOT_WATCH" -ge 524288 ] || { echo "FATAL: host fs.inotify limits too low for a second kind cluster (instances=$$INOT_INST, watches=$$INOT_WATCH). Run: sudo sysctl -w fs.inotify.max_user_instances=1024 fs.inotify.max_user_watches=524288 (persist in /etc/sysctl.d/99-kind-inotify.conf)"; exit 1; }
	@echo "=== D38 enforcing-CNI profile: cluster $(CALICO_CLUSTER), Calico $(CALICO_VERSION), pool $(CALICO_IP_POOL) ==="
	@echo "NOTE: KubeArmor is deliberately NOT installed on $(CALICO_CLUSTER) (ADR-0007 F2: a second BPF-LSM agent on this host's kernel risks wedging the BPF subsystem; coxswain-dev already carries the BPF-LSM load). coxswain-dev is never touched."
	@if $(KIND) get clusters | grep -qxF "$(CALICO_CLUSTER)"; then \
		echo "Kind cluster '$(CALICO_CLUSTER)' already exists. Skipping creation."; \
		else \
			echo "Creating Kind cluster '$(CALICO_CLUSTER)' on $(KIND_NODE_IMAGE) with hack/kind-calico.yaml (kindnet disabled)..."; \
			$(KIND) create cluster --name $(CALICO_CLUSTER) --image $(KIND_NODE_IMAGE) --config hack/kind-calico.yaml || \
			{ echo "FATAL: cluster creation failed (partial state left; delete with: kind delete cluster --name $(CALICO_CLUSTER))"; exit 1; }; \
		fi
	@CTX=kind-$(CALICO_CLUSTER); \
		if kubectl --context $$CTX get nodes >/dev/null 2>&1; then \
			KINDNET=$$(kubectl --context $$CTX -n kube-system get pod -l k8s-app=kindnet --no-headers 2>/dev/null | wc -l | tr -d ' '); \
			if [ "$$KINDNET" != "0" ]; then echo "FATAL: cluster $(CALICO_CLUSTER) is running kindnet — it is NOT the enforcing-CNI profile (disableDefaultCNI). Delete it (kind delete cluster --name $(CALICO_CLUSTER)) and rerun with the hack/kind-calico.yaml profile."; exit 1; fi; \
			echo "   profile verified (no kindnet pods; kindnet is disabled via networking.disableDefaultCNI)."; \
		fi
	@echo "Installing Calico $(CALICO_VERSION) (enforcing CNI; kindnet is disabled so Calico is the only CNI)"
	@curl -fsSL "$(CALICO_MANIFEST)" -o /tmp/calico-$(CALICO_VERSION).yaml
	@kubectl --context kind-$(CALICO_CLUSTER) apply -f /tmp/calico-$(CALICO_VERSION).yaml
	@echo "Waiting for the Calico nodes (calico-node) to be Ready..."
	@for i in $$(seq 1 30); do \
		n=$$(kubectl --context kind-$(CALICO_CLUSTER) -n kube-system get pod -l k8s-app=calico-node --no-headers 2>/dev/null | grep -c ' 1/1 ' || true); \
		[ "$$n" -ge 1 ] && break; \
		sleep 5; \
	done
	@kubectl --context kind-$(CALICO_CLUSTER) -n kube-system get pod -l k8s-app=calico-node || { echo "FATAL: calico-node not Ready after 150s"; exit 1; }
	@echo "Verifying the Calico IP pool CIDR matches config/dev POD_CIDR ($(CALICO_IP_POOL))..."
	@POOL_CIDR=$$(kubectl --context kind-$(CALICO_CLUSTER) get ippool -o json 2>/dev/null | python3 -c "import sys,yaml,json; d=json.load(sys.stdin); print(d['items'][0]['spec']['cidr'])" 2>/dev/null); \
		echo "   default-ipv4-ippool CIDR=$$POOL_CIDR (expected prefix $(CALICO_IP_POOL))"; \
		case "$$POOL_CIDR" in $(CALICO_IP_POOL)*) : ;; *) echo "WARNING: pool CIDR $$POOL_CIDR does not match $(CALICO_IP_POOL); the dev overlay's POD_CIDR carve-outs may not match. (Calico auto-creates default-ipv4-ippool at 10.244.0.0/16 by default, which is what config/dev expects.)";; esac
	@echo "Installing agent-sandbox $(AGENT_SANDBOX_VERSION) from the release manifest..."
	@curl -fsSL "$(AGENT_SANDBOX_MANIFEST)" | kubectl --context kind-$(CALICO_CLUSTER) apply -f -
	@echo "Waiting for the agent-sandbox controller to be ready..."
	@kubectl --context kind-$(CALICO_CLUSTER) rollout status deploy/agent-sandbox-controller -n agent-sandbox-system --timeout=180s
	@echo "Deploying the operator (config/calico profile: --allow-unenforced ONLY; the D38 gate is LIVE, no --allow-unenforced-network) plus the config/cni-probe ns+RBAC on $(CALICO_CLUSTER)..."
	@echo "   Building the controller image coxswain-controller:d38 and the egress/proxy stand-ins..."
	@$(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t coxswain-controller:d38 -f Dockerfile . || { echo "FATAL: controller docker-build failed"; exit 1; }
	@$(MAKE) egress-proxy-build
	@$(MAKE) proxy-build
	@echo "   Loading images into the kind node $(CALICO_CLUSTER)..."
	# golang:1.26 = the e2e agent image; busybox:1.36 = the i42-e2e throwaway
	# pod; python:3.13-alpine = the operator's CNI self-test probe pod
	# (--cni-probe-image default; the operator pulls it by name, so it must be
	# pre-loaded for offline hosts). F65: the probe image is DIGEST-pinned in
	# cmd/main.go, and `kind load` matches on the TAG, so this preload line must
	# carry the same tag as the pin (python:3.13-alpine) or the node pulls the
	# digest over the network mid-probe. Pull the third-party images first so a
	# fresh host does not fail the kind load with `image ... not present
	# locally`; the locally built images (coxswain-controller:d38, $(EGRESS_IMG),
	# $(PROXY_IMG)) are never pulled.
	@for img in golang:1.26 busybox:1.36 python:3.13-alpine; do \
		$(CONTAINER_TOOL) image inspect "$$img" >/dev/null 2>&1 || $(CONTAINER_TOOL) pull "$$img" || { echo "FATAL: pull $$img failed"; exit 1; }; \
	done
	@for img in coxswain-controller:d38 $(EGRESS_IMG) $(PROXY_IMG) golang:1.26 busybox:1.36 python:3.13-alpine; do \
		echo "     kind load: $$img"; \
		$(KIND) load docker-image "$$img" --name $(CALICO_CLUSTER) || { echo "FATAL: kind load $$img failed"; exit 1; }; \
	done
	# D38: the enforcing-CNI profile deploys the config/calico overlay
	# (config/default + --allow-unenforced ONLY; the D38 network gate is
	# LIVE — no --allow-unenforced-network). --allow-unenforced bypasses
	# the D30 KubeArmor gate, which on this cluster (Calico, no KubeArmor,
	# ADR-0007 F2) would otherwise hold every Loop Suspended regardless of
	# D38 (Loops run with PolicyEnforced=False/EnforcementDisabled). The
	# config/cni-probe ns+RBAC is standalone (see
	# config/cni-probe/kustomization.yaml) and must be applied separately
	# so the operator's CNI self-test probe can run.
	# I85: the admission (VAP + binding) is a standalone kustomization
	# (not under config/calico — the namespace transform would break the
	# cluster-scoped VAP). Applied separately, like cni-probe.
	# The whole block below is ONE shell command: every line ends with a
	# backslash continuation and no bare comment line splits the block
	# (41635e9/I85 regression: a comment without a trailing backslash
	# ended the shell, so the admission/cni-probe applies ran in a fresh
	# shell where TMP_OVERLAY was empty — `cd: null directory`). The trap
	# removes TMP_OVERLAY on every exit path, replacing the old separate
	# rm line that ran in its own shell after the block had already ended.
	@CTX=kind-$(CALICO_CLUSTER); \
		$(MAKE) kustomize >/dev/null 2>&1; \
		TMP_OVERLAY=$$(mktemp -d); \
		trap 'rm -rf "$$TMP_OVERLAY"' EXIT; \
		cp -r config "$$TMP_OVERLAY/config"; \
		(cd "$$TMP_OVERLAY/config/manager" && "$(LOCALBIN)/kustomize" edit set image controller=coxswain-controller:d38); \
		(cd "$$TMP_OVERLAY" && "$(LOCALBIN)/kustomize" build config/calico | kubectl --context $$CTX apply -f -) || { echo "FATAL: controller deploy failed"; exit 1; }; \
		(cd "$$TMP_OVERLAY" && "$(LOCALBIN)/kustomize" build config/admission | kubectl --context $$CTX apply -f -) || { echo "FATAL: admission deploy failed"; exit 1; }; \
		(cd "$$TMP_OVERLAY" && "$(LOCALBIN)/kustomize" build config/cni-probe | kubectl --context $$CTX apply -f -) || { echo "FATAL: cni-probe ns/RBAC deploy failed"; exit 1; }
	@echo "kind-calico-up complete (cluster ready, images loaded; make d38-cni-e2e runs the assertions)."


.PHONY: kind-up
kind-up: ## Create the kind cluster (if needed) and install agent-sandbox $(AGENT_SANDBOX_VERSION)
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)*") \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)' on $(KIND_NODE_IMAGE)..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) --image $(KIND_NODE_IMAGE) ;; \
	esac
	@echo "Installing agent-sandbox $(AGENT_SANDBOX_VERSION) from the release manifest..."
	curl -fsSL "$(AGENT_SANDBOX_MANIFEST)" | kubectl apply -f -
	@echo "Pre-loading the controller image into the kind node (offline-host fallback)"
	@docker pull "$(AGENT_SANDBOX_CONTROLLER_IMAGE)" >/dev/null 2>&1 \
		&& $(KIND) load docker-image "$(AGENT_SANDBOX_CONTROLLER_IMAGE)" --name $(KIND_CLUSTER) \
		|| echo "(could not pre-load $(AGENT_SANDBOX_CONTROLLER_IMAGE); the node will pull it)"
	@echo "Waiting for the agent-sandbox controller to be ready..."
	kubectl rollout status deploy/agent-sandbox-controller -n agent-sandbox-system --timeout=120s
	@echo "Installing KubeArmor $(KUBEARMOR_VERSION) via the pinned karmor CLI..."
	@mkdir -p bin
	@command -v bin/karmor >/dev/null 2>&1 || \
		curl -sfL "https://github.com/kubearmor/kubearmor-client/releases/download/v1.4.9/karmor_1.4.9_linux_amd64.tar.gz" \
		| tar xz -C bin
	@bin/karmor install $(KUBEARMOR_POSTURE_FLAGS) --tag $(KUBEARMOR_VERSION) || \
		{ echo "KubeArmor install failed (needs --tag $(KUBEARMOR_VERSION), the v-prefix is mandatory for Docker Hub tags)"; exit 1; }
	@echo "KubeArmor $(KUBEARMOR_VERSION) installed (BPF-LSM enforcer)."
	@echo "Verifying the KubeArmor default posture is block (BPF-LSM exec/whitelist enforcement)."
	@echo "The posture is set via karmor install flags ($(KUBEARMOR_POSTURE_FLAGS)), NOT by editing the config + restarting the agent: KubeArmor v1.7.5 gates the exec allowlist's block-vs-audit on defaultFilePosture (NOT spec.action), so block must be in place before the agent first starts. A post-install config edit + agent rollout-restart is also host-disruptive: on kernel 6.1 a BPF-LSM agent stop can hang in bpf_trampoline teardown and wedge the node's BPF subsystem (see ADR-0007, findings)." \
		&& KA_NS=$$(kubectl get configmap -A --no-headers 2>/dev/null | awk '$$2=="kubearmor-config"{print $$1; exit}') \
		&& [ -n "$$KA_NS" ] \
		&& FP=$$(kubectl -n "$$KA_NS" get configmap kubearmor-config -o jsonpath='{.data.defaultFilePosture}' 2>/dev/null) \
		&& VP=$$(kubectl -n "$$KA_NS" get configmap kubearmor-config -o jsonpath='{.data.visibility}' 2>/dev/null) \
		&& echo "   defaultFilePosture=$$FP visibility=$$VP" \
		&& [ "$$FP" = "block" ] \
		&& case "$$VP" in *process*) true;; *) echo "process visibility missing"; false;; esac \
		|| { echo "Posture is not block (defaultFilePosture=$$FP): a disallowed exec would be logged but allowed. Check KUBEARMOR_POSTURE_FLAGS."; exit 1; }
	@echo "Building the proxy stand-in image and loading it into the kind node..."
	$(MAKE) proxy-build
	$(KIND) load docker-image "$(PROXY_IMG)" --name $(KIND_CLUSTER)

.PHONY: kind-smoke
kind-smoke: ## Rerun D22's evidence: create a bare Sandbox and wait for Ready=True
	@kubectl create namespace d22-smoke --dry-run=client -o yaml | kubectl apply -f - >/dev/null
	@echo "Creating a bare Sandbox in ns d22-smoke and waiting for Ready=True..."
	@printf '%s\n' 'apiVersion: agents.x-k8s.io/v1beta1' 'kind: Sandbox' 'metadata:' '  name: d22-smoke' '  namespace: d22-smoke' 'spec:' '  podTemplate:' '    spec:' '      containers:' '        - name: agent' '          image: docker.io/library/busybox:latest' '          command: ["sh", "-c", "sleep 3600"]' | kubectl apply -f -
	@for i in $$(seq 1 48); do \
		r=$$(kubectl get sandbox d22-smoke -n d22-smoke -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null); \
		if [ "$$r" = "True" ]; then echo "Sandbox d22-smoke is Ready (D22 reproduced)."; break; fi; \
		if [ $$i -eq 48 ]; then echo "Sandbox d22-smoke did not reach Ready in 240s"; exit 1; fi; \
		sleep 5; \
	done

.PHONY: crd-drift-check
crd-drift-check: ## Fail if the vendored agent-sandbox CRD drifts from the release manifest
	@echo "Checking vendored CRD against the agent-sandbox $(AGENT_SANDBOX_VERSION) release manifest..."
	@curl -fsSL "$(AGENT_SANDBOX_MANIFEST)" > /tmp/cox-agent-sandbox.yaml
	@python3 -c "import yaml,sys; rel=[d for d in yaml.safe_load_all(open('/tmp/cox-agent-sandbox.yaml')) if d and d.get('kind')=='CustomResourceDefinition' and 'sandboxes.agents.x-k8s.io' in d['metadata']['name']][0]; vend=yaml.safe_load(open('config/crd/external/agents.x-k8s.io_sandboxes.yaml')); ks=lambda d: sorted(d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']['spec']['properties'].keys()); r,v=ks(rel),ks(vend); sys.exit(1) if r!=v else print('Vendored agent-sandbox CRD matches the release manifest.')"
	@rm -f /tmp/cox-agent-sandbox.yaml

.PHONY: setup-test-e2e
setup-test-e2e: kind-up crd-drift-check ## Set up a Kind cluster for e2e tests (with agent-sandbox installed)

# C6b exec-block e2e: install KubeArmor (pinned) and prove a disallowed exec in
# the agent container is blocked by the operator's KubeArmorPolicy. Requires the
# kind cluster + operator (make deploy with --allow-unenforced) already running.
kubearmor-e2e:
	@KUBEARMOR_VERSION=$(KUBEARMOR_VERSION) bash test/e2e/kubearmor-exec-block.sh

.PHONY: test-e2e
test-e2e: evil-probes-test evil-standin-test evil-agent-e2e-selftest setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager ./cmd

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host. Requires IMG = the operator image (--memory-writer-image; the operator now refuses to start without it, D154 review P2-1).
	@IMG="$(IMG)" TARGET=run hack/require-img.sh
	go run ./cmd --memory-writer-image=$(IMG)

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# Override BASE_IMAGE to build from another registry, e.g.
# make docker-build IMG=<img> BASE_IMAGE=docker.io/library/golang:1.26
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	@IMG="$(IMG)" TARGET=docker-build hack/require-img.sh
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	@IMG="$(IMG)" TARGET=docker-push hack/require-img.sh
	$(CONTAINER_TOOL) push ${IMG}

# T-78: the verify-go check image (Dockerfile.verify; its files in images/verify-go): the default Go verify
# image plus the project's custom golangci-lint (built by `make golangci-lint`
# inside the image) and warm caches, for the dogfood Loops' declared lint
# checks (docs/QUICKSTART.md). BuildKit reads Dockerfile.verify.dockerignore.
VERIFY_GO_IMG ?= coxswain-verify-go:dev
.PHONY: docker-build-verify-go
docker-build-verify-go: ## Build the verify-go check image (pinned golangci-lint + warm caches).
	DOCKER_BUILDKIT=1 $(CONTAINER_TOOL) build --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) -f Dockerfile.verify -t $(VERIFY_GO_IMG) .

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
	- $(CONTAINER_TOOL) buildx create --name coxswain-builder
	$(CONTAINER_TOOL) buildx use coxswain-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --build-arg GIT_SHA=$(GIT_SHA) --build-arg IMAGE_CREATED=$(IMAGE_CREATED) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm coxswain-builder
	rm Dockerfile.cross

# F22: optional RWX StorageClass for the memory PVC (e.g. local-shared from
# hack/rwx-storage.sh); rendered as --memory-storage-class=<value>.
MEMORY_STORAGE_CLASS ?=
# F22: other manager flags to append, space-separated (e.g. --allow-unenforced).
MANAGER_EXTRA_ARGS ?=
.PHONY: build-installer
build-installer: manifests generate kustomize ## A5: render dist/install.yaml with ALL coxswain ghcr images tagged from IMG (see hack/build-installer.sh).
	IMG="$(IMG)" TARGET=build-installer hack/require-img.sh
	KUSTOMIZE="$(KUSTOMIZE)" IMG="$(IMG)" MEMORY_STORAGE_CLASS="$(MEMORY_STORAGE_CLASS)" MANAGER_EXTRA_ARGS="$(MANAGER_EXTRA_ARGS)" hack/build-installer.sh

.PHONY: chart-drift-test
chart-drift-test: install-helm kustomize ## F29/F87: chart manager role covers config/rbac/role.yaml, chart CRDs equal config/crd/bases, the render has one effective VAP binding at any release name, and the NOTES RBAC text is right; each guard fails on a mutated chart.
	@hack/chart-rbac-check.sh
	@hack/chart-crd-check.sh
	@hack/chart-drift-check-test.sh
	@# F87: the F45 non-default-release render guard (chart-check.sh) and the new chart
	@# NOTES RBAC guard had no caller: a chart or a NOTES regression was only caught by
	@# hand. Both run here so `make test` (what CI runs) proves them.
	@KUSTOMIZE="$(KUSTOMIZE)" bash hack/chart-check.sh
	@hack/chart-notes-check.sh

.PHONY: memory-writer-image-test
memory-writer-image-test: kustomize install-helm ## F19: every shipped manifest passes --memory-writer-image = the operator's own image.
	@KUSTOMIZE="$(KUSTOMIZE)" hack/memory-writer-image-test.sh

.PHONY: image-args-test
image-args-test: kustomize install-helm ## F56: every production-shaped render passes all five image args, derived port-safely.
	@KUSTOMIZE="$(KUSTOMIZE)" bash hack/image-args-test.sh

.PHONY: rwx-storage-test
rwx-storage-test: ## F21: execution test of hack/rwx-storage.sh against a stubbed kubectl.
	@hack/rwx-storage-test.sh

.PHONY: build-installer-test
build-installer-test: kustomize ## A5: test that build-installer tags every coxswain image in install.yaml (see hack/build-installer-test.sh).
	@KUSTOMIZE="$(KUSTOMIZE)" hack/build-installer-test.sh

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

# deploy = the base install (fail-closed: no --allow-unenforced). The D30 gate
# holds the sandbox Suspended until the eBPF engine proves enforcement (the I32
# relay, not yet wired). This is what a production install (dist/install.yaml)
# ships.
#
# deploy-dev = base + --allow-unenforced, via the config/dev kustomize overlay.
# For local kind dev only, so Loops run before the enforcement-evidence seam is
# wired (they run with PolicyEnforced=False reason EnforcementDisabled, loudly).
# Never use for production.

.PHONY: deploy
deploy: codegen kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config (fail-closed; no --allow-unenforced).
	@# I51/I63: IMG was already checked first (codegen prerequisite); this TARGET-specific check is a clearer message.
	@IMG="$(IMG)" TARGET=deploy hack/require-img.sh
	@# F56: render through hack/render-deploy.sh so the four component-image args
	# (--runner-image, --proxy-image, --tool-proxy-image, --egress-proxy-image)
	# are set from IMG, in a temp overlay (the tree stays clean). Before F56 this
	# target set none of them: a deployed Loop ran the operator's
	# 'sleep infinity' stand-in instead of the runner, and the proxy pods pulled
	# :standin tags that were never pushed.
	IMG="$(IMG)" KUSTOMIZE="$(KUSTOMIZE)" hack/render-deploy.sh | "$(KUBECTL)" apply -f -
	# I85: the admission (VAP + binding) is a standalone kustomization (not
	# under config/default — the namespace transform would break the
	# cluster-scoped VAP). Applied separately, like cni-probe.
	"$(KUSTOMIZE)" build config/admission | "$(KUBECTL)" apply -f -
	"$(KUSTOMIZE)" build config/cni-probe | "$(KUBECTL)" apply -f -

.PHONY: deploy-dev
deploy-dev: codegen kustomize ## Dev/kind only: deploy the controller with --allow-unenforced (Loops run before the I32 enforcement-evidence relay is wired). Not for production.
	@# I51/I63: IMG was already checked first (codegen prerequisite); this TARGET-specific check is a clearer message.
	@IMG="$(IMG)" TARGET=deploy-dev hack/require-img.sh
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/dev | "$(KUBECTL)" apply -f -
	# I85: the admission is a standalone kustomization (see deploy target).
	"$(KUSTOMIZE)" build config/admission | "$(KUBECTL)" apply -f -
	"$(KUSTOMIZE)" build config/cni-probe | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -
	# I85: the admission is a standalone kustomization (see deploy target).
	"$(KUSTOMIZE)" build config/admission | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -
	"$(KUSTOMIZE)" build config/cni-probe | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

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
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

 #ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST
 # binaries (i.e. 1.31). Pinned explicitly (D5) so envtest does not silently track
 # the k8s.io/* client-lib version in go.mod (which would drift the apiserver).
ENVTEST_K8S_VERSION ?= 1.34.0

# The time limit of go test for one package in `make test`. It was 20m until T-169,
# and a good commit can need more. Times of internal/controller, December 2026:
#   - 30 CI jobs that passed: 546 to 643 s;
#   - one good commit, with `aw run` on the node cox1: 1223 s;
#   - 15 saved logs of CI jobs that the 20m limit stopped: no failed spec in any.
# Why some runs are so much slower is not known. The product-owner decided on 40m
# (824ecd4d87), which replaces the ruling c57bb4f947 (T-99). So this limit no longer
# shows that the suite gets slower: devops checks its time in each full test of main.
# For another limit: TEST_PKG_TIMEOUT=60m make test
TEST_PKG_TIMEOUT ?= 40m

# The number of processes for the specs of internal/controller (T-195). Each one starts
# its own API server and etcd. Specs in different processes share nothing, but the order
# of the specs changes: a spec must not need another one to run first.
# For another number: TEST_CONTROLLER_PROCS=1 make test
TEST_CONTROLLER_PROCS ?= 4
# More flags for ginkgo, for example: TEST_CONTROLLER_FLAGS="--randomize-all --seed=7"
TEST_CONTROLLER_FLAGS ?=

GOLANGCI_LINT_VERSION ?= v2.16.0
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
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --version $(GOLANGCI_LINT_VERSION) --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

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

##@ Helm Deployment

## Helm binary to use for deploying the chart
HELM ?= helm
## Namespace to deploy the Helm release
HELM_NAMESPACE ?= coxswain-system
## Name of the Helm release
HELM_RELEASE ?= coxswain
## Path to the Helm chart directory
HELM_CHART_DIR ?= dist/chart
## Additional arguments to pass to helm commands
HELM_EXTRA_ARGS ?=

.PHONY: install-helm
install-helm: ## Install the latest version of Helm.
	@command -v $(HELM) >/dev/null 2>&1 || { \
		echo "Installing Helm..." && \
		curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-4 | bash; \
	}

.PHONY: helm-deploy
helm-deploy: install-helm ## Deploy manager to the K8s cluster via Helm. Specify an image with IMG.
	IMG="$(IMG)"; $(HELM) upgrade --install $(HELM_RELEASE) $(HELM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) \
		--create-namespace \
		--set manager.image.repository=$${IMG%:*} \
		--set manager.image.tag=$${IMG##*:} \
		--wait \
		--timeout 5m \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-uninstall
helm-uninstall: ## Uninstall the Helm release from the K8s cluster.
	$(HELM) uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-status
helm-status: ## Show Helm release status.
	$(HELM) status $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-history
helm-history: ## Show Helm release history.
	$(HELM) history $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-rollback
helm-rollback: ## Rollback to previous Helm release.
	$(HELM) rollback $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)
