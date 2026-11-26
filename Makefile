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
HELM ?= go run helm.sh/helm/v3/cmd/helm@v3.20.1
BUILD_BIN_PATH ?= $(CURDIR)/bin
REPO_INFRA_VERSION ?= v0.2.6
VERIFY_BOILERPLATE := $(BUILD_BIN_PATH)/verify_boilerplate-$(REPO_INFRA_VERSION).py

# golangci-lint is pinned and installed per version under bin/, so CI and
# local runs use the same release and a bump installs the new binary.
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT_DIR := $(CURDIR)/bin/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOLANGCI_LINT := $(GOLANGCI_LINT_DIR)/golangci-lint

ZIZMOR_VERSION := v1.30.0
ZIZMOR_DIR := $(CURDIR)/bin/zizmor-$(ZIZMOR_VERSION)
ZIZMOR := $(ZIZMOR_DIR)/zizmor

include $(CURDIR)/common.mk

CMDS := $(patsubst ./cmd/%/,%,$(sort $(dir $(wildcard ./cmd/*/))))
CMD_TARGETS := $(patsubst %,cmd-%, $(CMDS))

CHECK_TARGETS := lint helm-lint verify-boilerplate verify-zizmor
MAKE_TARGETS := binaries build check vendor verify-go-modules fmt test test-e2e cmds coverage install.lint install.zizmor $(CHECK_TARGETS)

TARGETS := $(MAKE_TARGETS) $(CMD_TARGETS)

DOCKER_TARGETS := $(patsubst %,docker-%, $(TARGETS))
.PHONY: $(TARGETS) $(DOCKER_TARGETS)

GOOS ?= linux

binaries: cmds
ifneq ($(PREFIX),)
cmd-%: COMMAND_BUILD_OPTIONS = -o $(PREFIX)/$(*)
endif
# Stamp main.version only when VERSION is non-empty so an unversioned build keeps
# the "unknown" default; validate VERSION so it cannot inject Go -ldflags flags.
# Keep override and export separate for GNU Make 3.81 compatibility.
override VERSION := $(value VERSION)
export VERSION
cmds: $(CMD_TARGETS)
$(CMD_TARGETS): cmd-%:
	@if [ -n "$${VERSION:-}" ]; then \
		LC_ALL=C; export LC_ALL; \
		case "$${VERSION}" in \
			-*|*[![:alnum:]._+-]*) printf 'error: invalid VERSION: %s\n' "$${VERSION}" >&2; exit 1 ;; \
		esac; \
	fi
	CGO_LDFLAGS_ALLOW='-Wl,--unresolved-symbols=ignore-in-object-files' GOOS=$(GOOS) \
		go build -ldflags "-s -w$${VERSION:+ -X main.version=$${VERSION}}" $(COMMAND_BUILD_OPTIONS) $(MODULE)/cmd/$(*)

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

# Checks license headers against hack/boilerplate/boilerplate.<ext>.txt.
# The script skips .git, vendor and _output by default; the paths below are
# local build output and downloaded test helpers.
verify-boilerplate: $(VERIFY_BOILERPLATE)
	python3 $(VERIFY_BOILERPLATE) --boilerplate-dir hack/boilerplate \
		--skip $(DIST_DIR) --skip $(BUILD_BIN_PATH) \
		--skip $(CURDIR)/_artifacts --skip $(CURDIR)/tests/test_helper

$(VERIFY_BOILERPLATE):
	$(MKDIR) -p $(BUILD_BIN_PATH)
	curl -fsSL -o $@.tmp https://raw.githubusercontent.com/kubernetes/repo-infra/$(REPO_INFRA_VERSION)/hack/verify_boilerplate.py
	mv $@.tmp $@

# Run zizmor on .github/workflows/
verify-zizmor: $(ZIZMOR)
	$(ZIZMOR) .github/workflows/

install.zizmor: $(ZIZMOR)

# zizmor runs on the build host (GOOS defaults to linux here), so the host is
# detected with uname. An unsupported host is an error: a skipped security
# check must not look like a passing one.
$(ZIZMOR):
	@set -e; \
	host="$$(uname -s)/$$(uname -m)"; \
	case "$$host" in \
		Linux/x86_64)               target=x86_64-unknown-linux-gnu  ;; \
		Linux/aarch64|Linux/arm64)  target=aarch64-unknown-linux-gnu ;; \
		Darwin/x86_64)              target=x86_64-apple-darwin       ;; \
		Darwin/arm64)               target=aarch64-apple-darwin      ;; \
		*) echo "no zizmor $(ZIZMOR_VERSION) binary for host $$host" >&2; exit 1 ;; \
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

.PHONY: image-build image-push release
image-build:
	demo/scripts/build-driver-image.sh

image-push:
	demo/scripts/push-driver-image.sh

# Export HELM to push-driver-chart.sh for this target only;
# $(value HELM) avoids recursive Make expansion if HELM is set via env.
release: export HELM := $(value HELM)
release:
	@set -eu; \
	tag="$${RELEASE_TAG:-$$(git describe --tags --always --dirty)}"; \
	TAG="$${tag}" VERSION="$${tag}" MULTI_ARCH=true demo/scripts/build-driver-image.sh; \
	TAG="$${tag}" MULTI_ARCH=true demo/scripts/push-driver-image.sh; \
	TAG="$${tag}" demo/scripts/push-driver-chart.sh
