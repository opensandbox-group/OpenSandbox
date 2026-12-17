.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: vet ## Run tests
	go test -v -coverpkg=./... ./...

##@ Linter

# Go installs tools in GOBIN, or in the first GOPATH entry's bin directory.
# Pin a v1 release matching the v1 .golangci.yml schema even when a v2 binary exists on PATH.
GOLANGCI_LINT_VERSION ?= v1.64.8
GO_BIN = $(or $(shell go env GOBIN),$(shell go env GOPATH | cut -d: -f1)/bin)
SYSTEM_GOLANGCI_LINT = $(shell for bin in "$$(command -v golangci-lint 2>/dev/null)" "$(GO_BIN)/golangci-lint" "$(GO_BIN)/golangci-lint-v1"; do if [ -n "$$bin" ] && [ -x "$$bin" ] && "$$bin" --version 2>/dev/null | grep -Eq 'version v?1\.'; then printf '%s' "$$bin"; break; fi; done)
GOLANGCI_LINT ?= $(or $(SYSTEM_GOLANGCI_LINT),$(GO_BIN)/golangci-lint-v1)

.PHONY: install-golint
install-golint:
	@if [ ! -x "$(GOLANGCI_LINT)" ] || ! "$(GOLANGCI_LINT)" --version 2>/dev/null | grep -Eq 'version v?1\.'; then \
		echo "installing golangci-lint $(GOLANGCI_LINT_VERSION)..."; \
		tmp_bin="$$(mktemp -d)" && GOBIN="$$tmp_bin" go install github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) && mkdir -p "$$(dirname "$(GOLANGCI_LINT)")" && mv "$$tmp_bin/golangci-lint" "$(GOLANGCI_LINT)" && rmdir "$$tmp_bin"; \
	else \
		echo "golangci-lint v1 already installed ($(GOLANGCI_LINT))"; \
	fi

.PHONY: golint
golint: install-golint
	"$(GOLANGCI_LINT)" run -v ./...

.PHONY: golint-fix
golint-fix: fmt install-golint
	"$(GOLANGCI_LINT)" run -v --fix ./...

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_TIME ?= $(shell if [ -n "$$SOURCE_DATE_EPOCH" ]; then date -u -d "@$$SOURCE_DATE_EPOCH" +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null || date -u -r "$$SOURCE_DATE_EPOCH" +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null; else date -u +"%Y-%m-%dT%H:%M:%SZ"; fi)
PROJECT_GOFLAGS := -trimpath -buildvcs=false
PROJECT_LDFLAGS := -buildid= -B none -X 'github.com/alibaba/opensandbox/internal/version.Version=$(VERSION)' \
	-X 'github.com/alibaba/opensandbox/internal/version.BuildTime=$(BUILD_TIME)' \
	-X 'github.com/alibaba/opensandbox/internal/version.GitCommit=$(GIT_COMMIT)'
GO_BUILD_FLAGS := $(strip $(GOFLAGS) $(PROJECT_GOFLAGS))
GO_LDFLAGS := $(strip $(LDFLAGS) $(PROJECT_LDFLAGS))

.PHONY: build
build: vet ## Build the binary.
	@mkdir -p bin
	go build $(GO_BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -o bin/router main.go

.PHONY: clean
clean: ## Clean build artifacts.
	rm -rf bin/ vendor/
