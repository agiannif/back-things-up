.DEFAULT_GOAL := help

.PHONY: help build clean require-tools require-it-tools lint test-unit test it-images test-it it-clean test-all dist deploy

DIST_DIR := dist

# Private, gitignored deploy settings: local.mk can set HOST, and config.local.toml,
# if present, is installed as the Pi's first config instead of the example.
-include local.mk
HOST ?= raspberrypi.local
DEPLOY_CONFIG := $(or $(wildcard config.local.toml),deployments/native/config.example.toml)
DEPLOY_DIR := /tmp/back-things-up-deploy

# Tools lint and the unit tests need.
REQUIRED_TOOLS := go restic shellcheck sqlite3

# staticcheck lives in $GOPATH/bin, which isn't on PATH in every shell
STATICCHECK ?= $(shell command -v staticcheck 2>/dev/null || echo $(shell go env GOPATH)/bin/staticcheck)

SHELL_SCRIPTS := $(wildcard deployments/*/*.sh internal/restore/apply.sh e2e/images/*/*.sh)

# Runtime for the integration-test containers; the ITs read it as E2E_CONTAINER_CLI.
CONTAINER_CLI ?= podman

# Tools the container integration tests need on top of REQUIRED_TOOLS.
IT_TOOLS := $(CONTAINER_CLI)

# $(call check_tools,<tools>) fails on the first missing tool and names its brew formula.
check_tools = for tool in $(1); do \
		if ! command -v $$tool >/dev/null 2>&1; then \
			case $$tool in sqlite3) formula=sqlite ;; *) formula=$$tool ;; esac; \
			echo "missing: $$tool (brew install $$formula)"; \
			exit 1; \
		fi; \
	done

# $(call build_linux,<arch>) cross-compiles the release binary for linux/<arch> under
# the asset name install.sh downloads.
build_linux = GOOS=linux GOARCH=$(1) CGO_ENABLED=0 go build -ldflags="-s -w" -o $(DIST_DIR)/btu_linux_$(1) ./cmd/btu

help: ## Show available commands
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-16s %s\n", $$1, $$2}'

build: ## Build local binary
	go build ./cmd/btu

require-tools: ## Check that the tools for lint and unit tests are installed
	@$(call check_tools,$(REQUIRED_TOOLS))

require-it-tools: ## Check that the integration-test container runtime is installed
	@$(call check_tools,$(IT_TOOLS))

lint: require-tools ## Check formatting, vet, staticcheck and shellcheck
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi
	go vet -tags it ./...
	$(STATICCHECK) -tags it ./...
	$(if $(SHELL_SCRIPTS),shellcheck $(SHELL_SCRIPTS))

test-unit: ## Run Go unit tests
	go test ./...

test: lint test-unit ## Run lint then unit tests (what CI runs)

it-images: require-it-tools ## Build the integration-test container images
	$(CONTAINER_CLI) build -t btu-server e2e/images/server
	$(CONTAINER_CLI) build -t btu-pi e2e/images/pi

test-it: require-tools require-it-tools it-images ## Run integration tests in containers (RUN=<regex> to filter)
	E2E_CONTAINER_CLI=$(CONTAINER_CLI) go test -tags it -timeout 30m $(if $(RUN),-run '$(RUN)') ./e2e/...

it-clean: ## Remove btu-* containers, networks and images
	$(CONTAINER_CLI) ps -aq --filter name=^btu- | xargs -r $(CONTAINER_CLI) rm -f -t 0
	$(CONTAINER_CLI) network ls -q --filter name=^btu- | xargs -r $(CONTAINER_CLI) network rm -f
	$(CONTAINER_CLI) images -q --filter reference='btu-*' | sort -u | xargs -r $(CONTAINER_CLI) rmi -f

test-all: test test-it ## Run lint, unit and integration tests

# Linux only: the tool needs systemd, and install.sh supports amd64 and arm64.
dist: ## Cross-compile release binaries for linux amd64 and arm64 (output: dist/)
	@mkdir -p $(DIST_DIR)
	$(call build_linux,amd64)
	$(call build_linux,arm64)

# The Pi has no scp, so files are streamed over ssh.
deploy: ## Build for arm64 and install on the Pi over ssh (HOST=raspberrypi.local)
	@mkdir -p $(DIST_DIR)
	$(call build_linux,arm64)
	ssh $(HOST) 'rm -rf $(DEPLOY_DIR) && mkdir -p $(DEPLOY_DIR)'
	ssh $(HOST) 'cat > $(DEPLOY_DIR)/btu' < $(DIST_DIR)/btu_linux_arm64
	for f in deployments/native/*; do ssh $(HOST) "cat > $(DEPLOY_DIR)/$${f##*/}" < "$$f" || exit 1; done
	ssh $(HOST) 'cat > $(DEPLOY_DIR)/deploy-config.toml' < $(DEPLOY_CONFIG)
	ssh $(HOST) 'sudo BINARY=$(DEPLOY_DIR)/btu CONFIG_EXAMPLE=$(DEPLOY_DIR)/deploy-config.toml UNIT_DIR=$(DEPLOY_DIR) bash $(DEPLOY_DIR)/install.sh; status=$$?; rm -rf $(DEPLOY_DIR); exit $$status'

clean: ## Remove build output
	rm -f btu
	rm -rf dist
