# Mnemon build and verification entry points (v2.0 converged 3-binary OSS layout).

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
	./pkg/index \
	./internal/horizon/... \
	./internal/localrpc \
	./internal/memory/... \
	./web

.PHONY: deps build build-horizon build-index build-all install uninstall test clean help

.DEFAULT_GOAL := help

deps: ## Download Go dependencies
	go mod download

build: ## Build the classic mnemon memory binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(MNEMON_LDFLAGS)" -o $(MNEMON) .

build-horizon: ## Build the standalone mnemon-horizon memory kernel binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "-s -w -X main.version=$(VERSION)" -o $(MNEMON_HORIZON) ./cmd/mnemon-horizon

build-index: ## Build the standalone mnemon-index session index & sqlguard binary
	@mkdir -p $(BIN_DIR)
	go build -ldflags "-s -w -X main.version=$(VERSION)" -o $(MNEMON_INDEX) ./cmd/mnemon-index

build-all: build build-horizon build-index ## Build all 3 OSS binaries

install: build-all ## Install mnemon, mnemon-horizon, and mnemon-index to GOBIN
	@mkdir -p $(GOBIN)
	cp $(MNEMON) $(GOBIN)/mnemon
	cp $(MNEMON_HORIZON) $(GOBIN)/mnemon-horizon
	cp $(MNEMON_INDEX) $(GOBIN)/mnemon-index
	@echo "Installed: mnemon, mnemon-horizon, mnemon-index -> $(GOBIN)"

uninstall: ## Remove installed binaries from GOBIN
	rm -f $(GOBIN)/mnemon $(GOBIN)/mnemon-horizon $(GOBIN)/mnemon-index
	@echo "Removed binaries from $(GOBIN)"

test: ## Run the deterministic CI suite
	go vet ./...
	go test $(DETERMINISTIC_PKGS) -count=1

clean: ## Remove build artifacts and test data
	rm -f mnemon
	rm -f $(BIN_DIR)/mnemon $(BIN_DIR)/mnemon-horizon $(BIN_DIR)/mnemon-index
	rm -rf .testdata

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'
