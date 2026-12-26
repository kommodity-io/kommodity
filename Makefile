VERSION			?= $(shell git describe --tags --always --match 'v[0-9]*')
export VERSION
TREE_STATE		?= $(shell git describe --always --dirty --exclude='*' | grep -q dirty && echo dirty || echo clean)
export TREE_STATE
COMMIT			?= $(shell git rev-parse HEAD)
export COMMIT
BUILD_DATE		?= $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
# The Kubernetes libraries read the version they emulate from gitVersion, so it must be theirs.
K8S_VERSION		?= $(shell go list -m -f '{{.Version}}' k8s.io/kubernetes)
GO_FLAGS		:= -ldflags "-X 'github.com/kommodity-io/kommodity/pkg/version.Version=$(VERSION)' -X 'k8s.io/component-base/version.gitVersion=$(K8S_VERSION)' -X 'k8s.io/component-base/version.gitTreeState=$(TREE_STATE)' -X 'k8s.io/component-base/version.buildDate=$(BUILD_DATE)' -X 'k8s.io/component-base/version.gitCommit=$(COMMIT)'"
SOURCES			:= $(shell find . -name '*.go')
UPX_FLAGS		?= -qq

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Dependencies

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Set up grpcurl.
GRPCURL := $(GOBIN)/grpcurl

.PHONY: grpcurl
grpcurl: $(GRPCURL) ## Download grpcurl locally if necessary.
$(GRPCURL):
	go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest

# Set up the linter. Version pinned via `tool` directive in go.mod.
LINTER := go tool golangci-lint

##@ Development

# All runtime env vars are set in compose.yml; overrides go on the make command line.

KOMMODITY_PORT     ?= 5000
COMPOSE_PROJECT_NAME ?= kommodity
# Single port knob: Caddy publishes on it and KOMMODITY_BASE_URL is derived from it.
CADDY_HOST_PORT ?= 5443
KOMMODITY_BASE_URL ?= https://localhost:$(CADDY_HOST_PORT)
export CADDY_HOST_PORT
export KOMMODITY_BASE_URL
# One Caddyfile per compose project so parallel stacks never overwrite
# each other's proxy config.
CADDY_DIR := .compose
CADDYFILE := $(CADDY_DIR)/$(COMPOSE_PROJECT_NAME).Caddyfile
export CADDYFILE

generate-caddyfile: # Generate the project's Caddyfile. Caddy listens in-container on
# CADDY_HOST_PORT (same as the published host port).
	mkdir -p $(CADDY_DIR)
	echo "$(KOMMODITY_BASE_URL) {\n  reverse_proxy kommodity:$(KOMMODITY_PORT) {\n    transport http {\n      versions h2c\n    }\n  }\n  tls internal\n}" > $(CADDYFILE)

.PHONY: compose-up
compose-up: generate-caddyfile ## Start the docker compose stack (builds the kommodity image). Optional: COMPOSE_PROJECT_NAME=<name> or make compose-up COMPOSE_PROJECT_NAME=<name>.
	docker compose -p $(COMPOSE_PROJECT_NAME) up -d --build --force-recreate

.PHONY: compose-down
compose-down: ## Shut down the docker compose stack. Optional: COMPOSE_PROJECT_NAME=<name> (same one used for compose-up).
	docker compose -p $(COMPOSE_PROJECT_NAME) down --remove-orphans -v
	rm -f $(CADDYFILE)

.PHONY: compose-down-all
compose-down-all: ## Shut down every compose stack started from this compose.yml.
	for name in $$(docker compose ls --all --format json 2>/dev/null \
		| jq -r '.[] | select(.ConfigFiles | contains("$(CURDIR)/compose.yml")) | .Name'); do \
		docker compose -p $$name down --remove-orphans -v; \
		rm -f $(CADDY_DIR)/$$name.Caddyfile; \
	done

.PHONY: select-in-local-db
select-in-local-db: ## Query the compose stack's kine table via docker exec.
	docker compose -p $(COMPOSE_PROJECT_NAME) exec postgres \
		psql -U kommodity -d kommodity -c "SELECT * FROM kine;"

.PHONY: setup
setup: generate compose-up

.PHONY: fetch-providers
fetch-providers:
	./scripts/fetch-providers.sh
	./scripts/add-to-scheme-providers.sh
	./scripts/generate-provider-consts.sh

build: bin/kommodity ## Build the application.

build-api: bin/kommodity ## Build the api

bin/kommodity: $(SOURCES) ## Build the application.
	go build $(GO_FLAGS) -o bin/kommodity cmd/kommodity/main.go
ifneq ($(UPX_FLAGS),)
	upx $(UPX_FLAGS) bin/kommodity
endif

.PHONY: clean
clean: ## Clean the build artifacts.
	rm -f bin/kommodity

.PHONY: test
test: ## Run the tests.
	go test -cover -v ./...
	cd apis && go test -cover -v ./...

lint: ## Run the linter.
	$(LINTER) run
	cd pkg/test && go tool -modfile=../../go.mod golangci-lint run
	cd apis && go tool -modfile=../go.mod golangci-lint run

lint-fix: ## Run the linter and fix issues.
	$(LINTER) run --fix
	cd pkg/test && go tool -modfile=../../go.mod golangci-lint run --fix
	cd apis && go tool -modfile=../go.mod golangci-lint run --fix

generate: fetch-providers ## Run code generation.
	go generate ./...

.PHONY: teardown
teardown: compose-down ## Tear down the local development environment.

.PHONY: build-image
build-image: ## Build the Docker image.
	docker buildx build \
	-f Containerfile \
	-t kommodity:latest \
	. \
	--build-arg VERSION=$(VERSION) \
	--build-arg TREE_STATE=$(TREE_STATE) \
	--build-arg COMMIT=$(COMMIT) \
	--load

setup-kind-management-cluster:
	./scripts/setup-kind-management-cluster.sh

delete-kind-management-cluster:
	kind delete cluster --name kind-management

.PHONY: run-scaleway-integration-test
run-scaleway-integration-test: ## Runs Scaleway integration tests (requires Docker)
	cd pkg/test && go test -run TestCreateScalewayCluster -v -timeout 15m

.PHONY: run-hetzner-integration-test
run-hetzner-integration-test: ## Runs Hetzner integration tests (requires make build-image, HCLOUD_TOKEN and a Talos snapshot)
	cd pkg/test && go test -run TestCreateHetznerCluster -v -timeout 30m

.PHONY: run-hetzner-upgrade-test
run-hetzner-upgrade-test: ## Upgrades clusters in place on Hetzner, costs money (requires make build-image and HCLOUD_TOKEN or HCLOUD_CONTEXT of an empty project)
	./scripts/hetzner-upgrade-e2e.sh run

.PHONY: run-hetzner-smoke-test
run-hetzner-smoke-test: ## Upgrades one small cluster on Hetzner in under 20 minutes, costs money (same requirements)
	./scripts/hetzner-upgrade-e2e.sh smoke

.PHONY: run-hetzner-soak-test
run-hetzner-soak-test: ## Random upgrades and faults on Hetzner for SOAK_MINUTES, costs money (same requirements)
	./scripts/hetzner-upgrade-e2e.sh soak

.PHONY: run-hetzner-manual-check
run-hetzner-manual-check: ## Upgrades plain Talos nodes on Hetzner with talosctl, costs money (requires HCLOUD_TOKEN or HCLOUD_CONTEXT of an empty project)
	./scripts/hetzner-upgrade-e2e.sh manual

.PHONY: run-hetzner-script-tests
run-hetzner-script-tests: ## Tests the Hetzner upgrade script against a fake API (requires helm)
	cd pkg/test && go test ./helpers/ ./scripttest/

.PHONY: run-kubevirt-integration-test
run-kubevirt-integration-test: ## Runs KubeVirt integration tests (requires Docker and kubectl)
	cd pkg/test && go test -run TestCreateKubevirtCluster -v -timeout 15m

.PHONY: run-byot-integration-test
run-byot-integration-test: ## Runs BYOT integration tests (requires Docker)
	cd pkg/test && go test -run 'TestByotCluster' -v -timeout 60m -parallel 2

.PHONY: run-migration-test
run-migration-test: ## Seeds a database with the previous release and boots this tree on it (requires Docker, helm, jq, kubectl and python3)
	./hack/migration-test/run.sh

.PHONY: run-inplace-contract-test
run-inplace-contract-test: ## Upgrades fake Talos clusters in place with the real binary on SQLite (requires port 9443 to be free)
	$(MAKE) bin/kommodity UPX_FLAGS=
	KOMMODITY_TEST_CONTRACT_BINARY=$(CURDIR)/bin/kommodity \
	go test -race -run TestContract -v -timeout 120m -parallel 16 ./pkg/inplace

# INPLACE_SEED=<seed> runs the random part of a failed run again. SIMULATION_SEED=<seed> SIMULATION_SEEDS=1 with
# go test -v -run TestSimulatedUpgrades ./pkg/inplace repeats one simulation.
# About 1 random simulation in 60 fails on a limit that the runbook accepts:
# "replaced" for the only worker of a waiting pool that a user deletes (seed 512640261), and
# "silent" while a broken installer is retried (seed 512640281). Any other failure is new.
ifndef INPLACE_SEED
INPLACE_SEED := $(shell date +%s)
endif
# How long the long run fuzzes each target, and how many simulations and charts it runs.
INPLACE_FUZZ_TIME ?= 5m
INPLACE_SIMULATIONS ?= 400
INPLACE_CHARTS ?= 1000
INPLACE_FUZZ_TARGETS = $(shell grep -oh '^func Fuzz[A-Za-z]*' pkg/inplace/fuzz_test.go | cut -c6-)

.PHONY: run-inplace-fuzz-test
run-inplace-fuzz-test: ## Simulates in-place upgrades with faults and renders random chart values, fixed and random seeds (requires helm)
	@echo "random part: INPLACE_SEED=$(INPLACE_SEED)"
	SIMULATION_SEED=1 SIMULATION_SEEDS=12 CHART_SEED=1 CHART_RUNS=30 \
	go test ./pkg/inplace -timeout 30m -run '^(Fuzz.*|TestSimulatedUpgrades|TestUpgrade.*|TestTwoControllers|TestChart)$$'
	SIMULATION_SEED=$(INPLACE_SEED) SIMULATION_SEEDS=6 CHART_SEED=$(INPLACE_SEED) CHART_RUNS=30 \
	go test ./pkg/inplace -timeout 30m -run '^(TestSimulatedUpgrades|TestChart)$$'

.PHONY: run-inplace-fuzz-long
run-inplace-fuzz-long: $(INPLACE_FUZZ_TARGETS) ## The same for hours, with native fuzzing and mistakes that the simulation has to find
	@echo "INPLACE_SEED=$(INPLACE_SEED)"
	SIMULATION_MUTATIONS=1 SIMULATION_SEEDS=1 \
	go test ./pkg/inplace -v -timeout 600m -run '^(TestSimulationFindsMistakes|TestTwoControllers)$$'
	SIMULATION_SEED=$(INPLACE_SEED) SIMULATION_SEEDS=$(INPLACE_SIMULATIONS) \
	CHART_SEED=$(INPLACE_SEED) CHART_RUNS=$(INPLACE_CHARTS) \
	go test ./pkg/inplace -v -timeout 600m -run '^(TestSimulatedUpgrades|TestUpgrade.*|TestTwoControllers|TestChart)$$'

.PHONY: $(INPLACE_FUZZ_TARGETS)
$(INPLACE_FUZZ_TARGETS):
	go test ./pkg/inplace -run '^$$' -fuzz '^$@$$' -fuzztime $(INPLACE_FUZZ_TIME)

.PHONY: run-helm-unit-tests
run-helm-unit-tests:
	helm unittest charts/*

.PHONY: terraform-docs
terraform-docs: ## Regenerate README.md for all Terraform modules.
	@for module in terraform/modules/*/; do \
		echo "Generating docs for $$module"; \
		terraform-docs markdown table --output-file README.md $$module; \
	done
