# Copyright 2026 Denys Vasyliev.
# SPDX-License-Identifier: Apache-2.0
#
# The laptop spot: the program of ../k8s-spot in host mode, with an installer
# for each system.
.DEFAULT_GOAL := help

GIT_COMMIT ?= $(shell echo "$$(git rev-parse --short HEAD)$$(test -n "$$(git status --porcelain)" && echo -dirty)")
LAST_TAG   ?= $(shell git describe --tags --abbrev=0 --match 'lap-spot/v*' 2>/dev/null)
BASE       := $(if $(LAST_TAG),$(patsubst lap-spot/v%,%,$(LAST_TAG)),3.5.0)
VER        ?= v$(BASE)-$(GIT_COMMIT)
LDFLAGS    := -s -w -X main.version=$(VER) -X main.gitCommit=$(GIT_COMMIT) -X main.buildDate=$(shell date -u '+%Y-%m-%d')
PROGRAM    := ../k8s-spot
OUT        := $(CURDIR)/bin

# The kits a computer installs from: one OCI artifact per system and
# architecture in the public package KITS, tagged <os>-<version>-<arch> and
# <os>-latest-<arch>, each one layer holding the spot and its installer. The
# install commands of the app fetch them with curl or PowerShell alone.
KITS        ?= ghcr.io/triageagent-dev/spot
KIT_TARGETS ?= lin/linux/amd64 lin/linux/arm64 win/windows/amd64 win/windows/arm64 mac/darwin/arm64 mac/darwin/amd64

.PHONY: help
help: ## List the targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

.PHONY: linux windows mac
linux: ## Build the Linux kits
	$(MAKE) kits KIT_TARGETS="lin/linux/amd64 lin/linux/arm64"
windows: ## Build the Windows kits
	$(MAKE) kits KIT_TARGETS="win/windows/amd64 win/windows/arm64"
mac: ## Build the Mac kits (needs a Mac: the key helper is Swift)
	$(MAKE) kits KIT_TARGETS="mac/darwin/arm64 mac/darwin/amd64"

.PHONY: kits
kits: ## Build every kit into bin/<os>-<arch>.tar
	@set -e; for t in $(KIT_TARGETS); do \
	  os=$${t%%/*}; rest=$${t#*/}; goos=$${rest%%/*}; arch=$${rest#*/}; \
	  stage=$(OUT)/$$os-$$arch; rm -rf "$$stage"; mkdir -p "$$stage"; \
	  case $$os in \
	    lin) out=triage-agent; cp linux/*.sh $(PROGRAM)/packaging/systemd/triage-agent.service "$$stage/" ;; \
	    win) out=triage-spot.exe; cp windows/*.ps1 windows/sample-failing.json "$$stage/"; cp docs/windows.md "$$stage/README.md" ;; \
	    mac) out=triage-spot; cp macos/*.sh windows/sample-failing.json "$$stage/"; cp docs/macos.md "$$stage/README.md"; \
	      case $$arch in amd64) sw=x86_64 ;; *) sw=$$arch ;; esac; \
	      swiftc -O -target $$sw-apple-macos11 -o "$$stage/triage-spot-enclave" macos/enclave/main.swift ;; \
	  esac; \
	  (cd $(PROGRAM) && CGO_ENABLED=0 GOOS=$$goos GOARCH=$$arch go build -ldflags "$(LDFLAGS)" -o "$$stage/$$out" ./cmd/triage-agent); \
	  (cd "$$stage" && COPYFILE_DISABLE=1 tar -cf ../$$os-$$arch.tar .); \
	  echo "bin/$$os-$$arch.tar"; \
	done

.PHONY: publish
publish: ## Publish the built kits to KITS under their version tag and as latest
	@set -e; case "$(VER)" in *-dirty) echo "commit first: a kit names its commit"; exit 1 ;; esac; \
	for t in $(KIT_TARGETS); do \
	  os=$${t%%/*}; arch=$${t##*/}; \
	  crane append --oci-empty-base -f bin/$$os-$$arch.tar -t "$(KITS):$$os-$(VER)-$$arch" >/dev/null; \
	  crane tag "$(KITS):$$os-$(VER)-$$arch" "$$os-latest-$$arch"; \
	  echo "$(KITS):$$os-$(VER)-$$arch"; \
	done
