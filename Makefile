# Copyright The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

CONTAINER_TOOL ?= docker
MKDIR    ?= mkdir
TR       ?= tr
DIST_DIR ?= $(CURDIR)/dist
RELEASE_TAG ?= $(shell git describe --tags --always --dirty)
HELM ?= go run helm.sh/helm/v3/cmd/helm@v3.20.1

# golangci-lint is pinned and installed per version under bin/, so CI and
# local runs use the same release and a bump installs the new binary.
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT_DIR := $(CURDIR)/bin/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOLANGCI_LINT := $(GOLANGCI_LINT_DIR)/golangci-lint

ZIZMOR_VERSION := v1.30.0
ZIZMOR_DIR := $(CURDIR)/bin/zizmor-$(ZIZMOR_VERSION)
ZIZMOR := $(ZIZMOR_DIR)/zizmor
# zizmor runs on the build host, while GOOS defaults to linux here.
ZIZMOR_HOST = $(shell go env GOHOSTOS)/$(shell go env GOHOSTARCH)

include $(CURDIR)/common.mk

CMDS := $(patsubst ./cmd/%/,%,$(sort $(dir $(wildcard ./cmd/*/))))
CMD_TARGETS := $(patsubst %,cmd-%, $(CMDS))

CHECK_TARGETS := lint helm-lint verify-zizmor
MAKE_TARGETS := binaries build check vendor verify-go-modules fmt test test-e2e cmds coverage install.lint install.zizmor $(CHECK_TARGETS)

TARGETS := $(MAKE_TARGETS) $(CMD_TARGETS)

DOCKER_TARGETS := $(patsubst %,docker-%, $(TARGETS))
.PHONY: $(TARGETS) $(DOCKER_TARGETS)

GOOS ?= linux

binaries: cmds
ifneq ($(PREFIX),)
cmd-%: COMMAND_BUILD_OPTIONS = -o $(PREFIX)/$(*)
endif
# Stamp main.version only when VERSION is set, so an unversioned build keeps
# the "unknown" default instead of an empty string.
ifneq ($(VERSION),)
VERSION_LDFLAGS = -X main.version=$(VERSION)
endif
cmds: $(CMD_TARGETS)
$(CMD_TARGETS): cmd-%:
	CGO_LDFLAGS_ALLOW='-Wl,--unresolved-symbols=ignore-in-object-files' GOOS=$(GOOS) \
		go build -ldflags "-s -w $(VERSION_LDFLAGS)" $(COMMAND_BUILD_OPTIONS) $(MODULE)/cmd/$(*)

build:
	GOOS=$(GOOS) go build ./...

# Update the vendor folder
vendor:
	go mod vendor

# Check that go.mod, go.sum and vendor/ are tidy and in sync
verify-go-modules:
	hack/verify-go-modules.sh

# Apply go fmt to the codebase
fmt:
	go list -f '{{.Dir}}' $(MODULE)/... \
		| xargs gofmt -s -l -w

lint: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run --timeout 5m ./...

install.lint: $(GOLANGCI_LINT)

$(GOLANGCI_LINT):
	$(MKDIR) -p $(GOLANGCI_LINT_DIR)
	export \
		VERSION=$(GOLANGCI_LINT_VERSION) \
		URL=https://raw.githubusercontent.com/golangci/golangci-lint \
		BINDIR=$(GOLANGCI_LINT_DIR) && \
	curl -sSfL -o $$BINDIR/install.sh $$URL/$$VERSION/install.sh && \
	sh $$BINDIR/install.sh $$VERSION

helm-lint:
	$(HELM) lint --strict deployments/helm/dra-driver-google-tpu

# Run zizmor on .github/workflows/
verify-zizmor: $(ZIZMOR)
	@if [ -x "$(ZIZMOR)" ]; then \
		$(ZIZMOR) .github/workflows/; \
	else \
		echo "Skipping verify-zizmor: no zizmor binary for $(ZIZMOR_HOST)."; \
	fi

install.zizmor: $(ZIZMOR)

$(ZIZMOR):
	@set -e; \
	case "$(ZIZMOR_HOST)" in \
		linux/amd64)  target=x86_64-unknown-linux-gnu  ;; \
		linux/arm64)  target=aarch64-unknown-linux-gnu ;; \
		darwin/amd64) target=x86_64-apple-darwin       ;; \
		darwin/arm64) target=aarch64-apple-darwin      ;; \
		*) echo "skipping zizmor install: unsupported host $(ZIZMOR_HOST)" >&2; \
		   mkdir -p $(ZIZMOR_DIR); touch $(ZIZMOR); exit 0 ;; \
	esac; \
	tmp=$$(mktemp); \
	trap 'rm -f "$$tmp"' EXIT; \
	curl -sSfL --retry 5 --retry-delay 3 \
		"https://github.com/zizmorcore/zizmor/releases/download/$(ZIZMOR_VERSION)/zizmor-$$target.tar.gz" \
		-o "$$tmp"; \
	mkdir -p $(ZIZMOR_DIR); \
	tar -xzf "$$tmp" -C $(ZIZMOR_DIR) zizmor; \
	chmod +x $(ZIZMOR); \
	touch $(ZIZMOR)

COVERAGE_FILE := coverage.out
test: build cmds
	go test -v -coverprofile=$(COVERAGE_FILE) $(MODULE)/...

# Creates a kind cluster with fake TPU devices, see tests/README.md
test-e2e:
	bats -o _artifacts --print-output-on-failure tests/

coverage: test
	cat $(COVERAGE_FILE) | grep -v "_mock.go" > $(COVERAGE_FILE).no-mocks
	go tool cover -func=$(COVERAGE_FILE).no-mocks

image-build:
	REGISTRY=$(REGISTRY) TAG=$(TAG) demo/scripts/build-driver-image.sh

image-push:
	REGISTRY=$(REGISTRY) TAG=$(TAG) demo/scripts/push-driver-image.sh

release:
	REGISTRY=$(REGISTRY) TAG=$(RELEASE_TAG) MULTI_ARCH=true demo/scripts/build-driver-image.sh
	REGISTRY=$(REGISTRY) TAG=$(RELEASE_TAG) MULTI_ARCH=true demo/scripts/push-driver-image.sh
	REGISTRY=$(REGISTRY) TAG=$(RELEASE_TAG) HELM="$(HELM)"  demo/scripts/push-driver-chart.sh
