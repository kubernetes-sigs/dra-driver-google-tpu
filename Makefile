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

include $(CURDIR)/common.mk

CMDS := $(patsubst ./cmd/%/,%,$(sort $(dir $(wildcard ./cmd/*/))))
CMD_TARGETS := $(patsubst %,cmd-%, $(CMDS))

CHECK_TARGETS := lint helm-lint
MAKE_TARGETS := binaries build check vendor fmt test test-e2e cmds coverage $(CHECK_TARGETS)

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

# Apply go fmt to the codebase
fmt:
	go list -f '{{.Dir}}' $(MODULE)/... \
		| xargs gofmt -s -l -w

lint:
	golangci-lint run ./...

helm-lint:
	$(HELM) lint --strict deployments/helm/dra-driver-google-tpu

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
