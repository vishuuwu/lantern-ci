# Thin wrappers around lantern.sh and the Go toolchain. lantern.sh holds the
# real logic so CI, developers and release builds all run the same steps.
SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := build

GO         ?= go
SHELLCHECK ?= shellcheck
ARCH       ?= $(shell $(GO) env GOARCH 2>/dev/null || echo amd64)
SCRIPTS    := lantern.sh $(wildcard deploy/scripts/*.sh) $(wildcard images/runner/*.sh)

export GO

.PHONY: build image test test-integration e2e vet shellcheck lint dist dist-image clean help

help: ## Show targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{ printf "  %-18s %s\n", $$1, $$2 }'

build: ## Build bin/lanternd and bin/lanternctl with version ldflags
	./lantern.sh build --no-image --arch $(ARCH)

image: ## Build the runner image (lantern-runner:local)
	./lantern.sh build --image-only

test: ## Unit tests with the race detector
	$(GO) test -race -count=1 ./...

test-integration: ## Docker integration tests (labels everything dev.lantern.test=1)
	$(GO) test -race -count=1 -tags integration ./...

e2e: ## End-to-end suite: real docker + lantern-runner:local, fake GitHub (~2-3 min)
	$(GO) test -tags e2e -count=1 -v ./test/e2e/

vet: ## go vet
	$(GO) vet ./...

shellcheck: ## Lint every shell script
	$(SHELLCHECK) -x $(SCRIPTS)

lint: vet shellcheck ## vet + shellcheck

dist: ## Release tarball in dist/ (binaries, scripts, units, docs)
	./lantern.sh dist --arch $(ARCH)

dist-image: ## Release tarball that also embeds the runner image
	./lantern.sh dist --arch $(ARCH) --with-image

clean: ## Remove build outputs
	rm -rf bin dist
