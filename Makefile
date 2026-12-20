# Mnemon build and verification entry points (3-binary OSS layout).

VERSION ?= dev
GOBIN   := $(shell go env GOBIN)
ifeq ($(GOBIN),)
  GOBIN := $(shell go env GOPATH)/bin
endif

BIN_DIR        := bin
MNEMON         := $(BIN_DIR)/mnemon
MNEMON_HORIZON := $(BIN_DIR)/mnemon-horizon
MNEMON_INDEX   := $(BIN_DIR)/mnemon-index
MNEMON_LDFLAGS := -s -w -X github.com/mnemon-dev/mnemon/cmd.version=$(VERSION)

DETERMINISTIC_PKGS := \
	. \
	./cmd \
	./cmd/horizon \
	./cmd/mnemon-horizon \
	./cmd/mnemon-index \
	./cmd/memory \
	./pkg/sessioninput \
	./pkg/internal/... \
	./pkg/index \
	./internal/horizon/... \
	./internal/localrpc \
	./internal/memory/... \
	./web

.PHONY: deps build build-horizon build-index build-all install uninstall test test-integration
.PHONY: docker-build docker-run compose-up compose-down compose-dev release-snapshot clean help

.DEFAULT_GOAL := help

deps: ## Download Go dependencies
	go mod download

build: ## Build the classic mnemon memory binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(MNEMON_LDFLAGS)" -o $(MNEMON) .

build-horizon: ## Build the standalone mnemon-horizon structured memory database binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "-s -w -X main.version=$(VERSION)" -o $(MNEMON_HORIZON) ./cmd/mnemon-horizon

build-index: ## Build the standalone mnemon-index session & document index database binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "-s -w -X main.version=$(VERSION)" -o $(MNEMON_INDEX) ./cmd/mnemon-index

build-all: build build-horizon build-index ## Build all 3 OSS binaries

install: build-all ## Install mnemon, mnemon-index, and mnemon-horizon to GOBIN
	@mkdir -p $(GOBIN)
	cp $(MNEMON) $(GOBIN)/mnemon
	cp $(MNEMON_INDEX) $(GOBIN)/mnemon-index
	cp $(MNEMON_HORIZON) $(GOBIN)/mnemon-horizon
	@echo "Installed: mnemon, mnemon-index, mnemon-horizon -> $(GOBIN)"

uninstall: ## Remove installed binaries from GOBIN
	rm -f $(GOBIN)/mnemon $(GOBIN)/mnemon-index $(GOBIN)/mnemon-horizon
	@echo "Removed binaries from $(GOBIN)"

test: ## Run the deterministic CI suite
	go vet ./...
	go test $(DETERMINISTIC_PKGS) -count=1

test-integration: ## Run opt-in CLI E2E, runtime hook, and race suites
	bash scripts/e2e_test.sh
	go test -p 1 ./... -count=1
	go test -race -p 1 ./cmd/... ./pkg/... ./internal/localrpc ./internal/memory/... ./internal/horizon/... -count=1

docker-build: ## Build the runtime Docker image
	docker build --target runtime --build-arg VERSION=$(VERSION) -t mnemon-dev/mnemon:$(VERSION) .

docker-run: ## Run mnemon status in Docker with local .env
	docker run --rm --env-file .env -v mnemon-data:/mnemon mnemon-dev/mnemon:$(VERSION) status

compose-up: ## Start the Mnemon container
	docker compose up -d mnemon

compose-down: ## Stop Docker Compose services
	docker compose down

compose-dev: ## Open a development shell in Docker Compose
	docker compose --profile dev run --rm mnemon-dev

release-snapshot: ## Build local GoReleaser snapshot artifacts
	goreleaser release --snapshot --clean

clean: ## Remove build artifacts and test data
	rm -f mnemon
	rm -f $(BIN_DIR)/mnemon $(BIN_DIR)/mnemon-index $(BIN_DIR)/mnemon-horizon
	rm -rf .testdata

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'
