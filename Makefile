# DRA GPU Portal build and verification entry points. Run `make help`.

MODULE := github.com/fwissem/dra-gpu-portal

STATICCHECK_VERSION ?= v0.8.2
GOVULNCHECK_VERSION ?= v1.10.0
SETUP_ENVTEST_VERSION ?= v0.24.1
ENVTEST_K8S_VERSION ?= 1.36.2

GOEXE := $(shell go env GOEXE)
GOOS := $(shell go env GOOS)
LOCALBIN ?= $(CURDIR)/bin

STATICCHECK := $(LOCALBIN)/staticcheck$(GOEXE)
GOVULNCHECK := $(LOCALBIN)/govulncheck$(GOEXE)
SETUP_ENVTEST := $(LOCALBIN)/setup-envtest$(GOEXE)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT)

# The race detector needs cgo, which is not available on a plain Windows setup.
ifeq ($(GOOS),windows)
RACE :=
else
RACE := -race
endif

# Dependencies are vendored. Only the tools and vendor targets override this.
export GOFLAGS := -mod=vendor

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help.
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-16s %s\n", $$1, $$2}'

.PHONY: verify
verify: fmt-check vet staticcheck govulncheck test-unit test-envtest ## Run every check (needs make tools first).

.PHONY: fmt-check
fmt-check: ## Fail if gofmt would change any file.
	@out="$$(gofmt -l cmd internal test)"; \
	if [ -n "$$out" ]; then echo "gofmt needed for:"; echo "$$out"; exit 1; fi

.PHONY: vet
vet: ## Run go vet, including the e2e package.
	go vet ./...
	go vet -tags e2e ./test/e2e/...

.PHONY: staticcheck
staticcheck: ## Run staticcheck.
	$(STATICCHECK) ./...
	$(STATICCHECK) -tags e2e ./test/e2e/...

.PHONY: govulncheck
govulncheck: ## Scan dependencies and code for known vulnerabilities.
	$(GOVULNCHECK) ./...

.PHONY: test-unit
test-unit: ## Run unit tests (envtest and e2e packages are excluded).
ifeq ($(GOOS),windows)
	@echo "notice: GOOS=windows, running without -race (needs cgo)"
endif
	go test $(RACE) -count=1 $$(go list ./... | grep -v -e /test/e2e -e /internal/controller)

.PHONY: test-envtest
test-envtest: ## Run the envtest suite against a local kube-apiserver and etcd.
ifeq ($(GOOS),windows)
	@echo "notice: GOOS=windows, running without -race (needs cgo)"
endif
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/k8s -p path)" \
		go test $(RACE) -count=1 ./internal/controller/...

.PHONY: e2e
e2e: ## Run end-to-end tests against the cluster in KUBECONFIG.
	go test -tags e2e -count=1 -v ./test/e2e/... -timeout 30m

.PHONY: build
build: ## Build the controller and portal binaries into bin/.
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/controller$(GOEXE) ./cmd/controller
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/portal$(GOEXE) ./cmd/portal

.PHONY: tools
tools: ## Install pinned developer tools into ./bin.
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)

.PHONY: vendor
vendor: ## Tidy go.mod and refresh vendor/.
	GOFLAGS=-mod=mod go mod tidy
	GOFLAGS=-mod=mod go mod vendor

.PHONY: secret-scan
secret-scan: ## Scan the working tree with gitleaks if installed.
	@if command -v gitleaks >/dev/null 2>&1; then \
		gitleaks detect --no-git --redact -v --source .; \
	else \
		echo "gitleaks not installed, skipping (CI runs it through its action)"; \
	fi
