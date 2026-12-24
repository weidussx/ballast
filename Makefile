# Ballast developer targets. Helper scripts read tool versions pinned below,
# so a version bump here updates local and automated checks together.

# Tool versions (scripts/lib.sh `makefile_var` reads these lines; keep the
# "NAME ?= value" form).
GOLANGCI_LINT_VERSION ?= v2.15.0
SETUP_ENVTEST_VERSION ?= release-0.25
ENVTEST_K8S_VERSION ?= 1.36.2

LOCALBIN := $(CURDIR)/bin
ENVTEST_BIN_DIR := $(LOCALBIN)/envtest
SETUP_ENVTEST := $(LOCALBIN)/setup-envtest
GOLANGCI_LINT := $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)

VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
VERSION_PKG := github.com/weidussx/ballast/internal/version
LDFLAGS := -s -w -X $(VERSION_PKG).Version=$(VERSION) -X $(VERSION_PKG).Commit=$(COMMIT)

IMAGE ?= ballast:$(VERSION)
# One platform by default so --load works with any Docker image store.
PLATFORMS ?= linux/$(shell go env GOARCH)
.DEFAULT_GOAL := build

.PHONY: help
help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

.PHONY: build
build: ## Build bin/ballast for this machine
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/ballast ./cmd/ballast

.PHONY: release-binaries
release-binaries: ## Cross-compile dist/linux-{amd64,arm64}/ballast
	sh scripts/build-release-binaries.sh $(VERSION) $(COMMIT)

.PHONY: test
test: $(SETUP_ENVTEST) ## Unit + envtest suites with coverage (coverage.out)
	@assets="$$(SETUP_ENVTEST=$(SETUP_ENVTEST) ENVTEST_BIN_DIR=$(ENVTEST_BIN_DIR) ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) sh scripts/envtest-assets.sh)" && \
	echo "KUBEBUILDER_ASSETS=$$assets" && \
	KUBEBUILDER_ASSETS="$$assets" BALLAST_REQUIRE_ENVTEST=1 \
		go test ./... -coverprofile=coverage.out -covermode=atomic

.PHONY: envtest-assets
envtest-assets: $(SETUP_ENVTEST) ## Download envtest binaries; prints the KUBEBUILDER_ASSETS export
	@assets="$$(SETUP_ENVTEST=$(SETUP_ENVTEST) ENVTEST_BIN_DIR=$(ENVTEST_BIN_DIR) ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) sh scripts/envtest-assets.sh)" && \
	echo "export KUBEBUILDER_ASSETS=$$assets"

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: lint
lint: $(GOLANGCI_LINT) ## golangci-lint (.golangci.yml)
	$(GOLANGCI_LINT) run ./...

.PHONY: fmt
fmt: $(GOLANGCI_LINT) ## Apply gofmt/goimports fixes
	$(GOLANGCI_LINT) fmt ./...

.PHONY: image-pins
image-pins: ## Check Dockerfile and BuildKit image digest pins
	sh scripts/check-image-pins.sh

.PHONY: helm-lint
helm-lint: ## helm lint + template charts/ballast with 1, 2 and 3 replicas
	sh scripts/helm-check.sh

.PHONY: image
image: ## Build the image locally from Dockerfile (IMAGE, PLATFORMS, VERSION)
	docker buildx build \
		--platform $(PLATFORMS) \
		--file Dockerfile \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--tag $(IMAGE) \
		--load \
		.

.PHONY: clean
clean: ## Remove build and test output (keeps downloaded tools in bin/)
	rm -rf $(LOCALBIN)/ballast dist coverage.out helm-rendered

.PHONY: clean-tools
clean-tools: ## Remove bin/ entirely (tools and envtest binaries)
	rm -rf $(LOCALBIN)

$(SETUP_ENVTEST):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)

# Versioned file name, so changing GOLANGCI_LINT_VERSION installs the new one.
$(GOLANGCI_LINT):
	GOBIN=$(LOCALBIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(LOCALBIN)/golangci-lint $@
