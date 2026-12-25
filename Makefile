# One Makefile for every spot:
#
#   make build   SPOT=k8s-spot
#   make test    SPOT=k8s-spot
#   make package SPOT=k8s-spot
#   make release SPOT=k8s-spot V=3.5.0
#
SPOTS := k8s-spot lap-spot loop-spot spot
OUT   := $(CURDIR)/bin/$(SPOT)

COMMIT := $(shell git rev-parse --short HEAD)$(shell test -z "$$(git status --porcelain)" || echo -dirty)
TAG    := $(shell git describe --tags --abbrev=0 --match '$(SPOT)/v*' 2>/dev/null)
VER    ?= v$(if $(TAG),$(patsubst $(SPOT)/v%,%,$(TAG)),0.0.0)-$(COMMIT)
DATE   := $(shell date -u '+%Y-%m-%d')
STAMP  := -s -w -X main.version=$(VER) -X main.gitCommit=$(COMMIT) -X main.buildDate=$(DATE)
KO     := VERSION=$(VER) GIT_COMMIT=$(COMMIT) BUILD_DATE=$(DATE) KO_DOCKER_REPO=ko.local

.PHONY: help build test package release
help:
	@echo "make build   SPOT=<spot>              build the program into bin/<spot>/"
	@echo "make test    SPOT=<spot>              test it"
	@echo "make package SPOT=<spot>              build its packages into bin/<spot>/, publish nothing"
	@echo "make release SPOT=<spot> V=<version>  push the tag; GitHub builds and publishes the packages"
	@echo "make release-mac V=<version>          the Mac packages of a released lap-spot, from a Mac"
	@echo
	@echo "spots: $(SPOTS)"

build test package: known-spot
	@$(MAKE) --no-print-directory $@-$(SPOT)

release: known-spot
	@echo "$(V)" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "V=<version> is needed, for example V=3.5.0" >&2; exit 1; }
	@case "$(SPOT)/$(V)" in spot/0.*) echo "spot starts at 1.0.0: its image shares a name with the loop spots up to 0.9.11" >&2; exit 1 ;; esac
	@test -z "$$(git status --porcelain)" || { echo "commit first" >&2; exit 1; }
	@git fetch -q origin main && git merge-base --is-ancestor HEAD origin/main || { echo "release a commit that is on main" >&2; exit 1; }
	@test "$(SPOT)" != loop-spot || test -s "loop-spot/docs/releases/loop-spot-v$(V).md" || { echo "write loop-spot/docs/releases/loop-spot-v$(V).md first" >&2; exit 1; }
	git tag -a "$(SPOT)/v$(V)" -m "$(SPOT) v$(V)"
	git push origin "$(SPOT)/v$(V)"

.PHONY: known-spot
known-spot:
	@test -n "$(filter $(SPOTS),$(SPOT))" || { echo "SPOT=<spot> is needed, one of: $(SPOTS)" >&2; exit 1; }

# ---- k8s-spot: one program, built without eBPF (k8s, otlp) and with it (ebpf, lin-host)

.PHONY: build-k8s-spot test-k8s-spot test-k8s-spot-ebpf package-k8s-spot linux-packages ebpf-code
build-k8s-spot:
	cd k8s-spot && go build -ldflags "$(STAMP)" -o $(OUT)/triage-agent ./cmd/triage-agent

test-k8s-spot:
	cd k8s-spot && go vet ./... && go test ./...
	cd k8s-spot/cloud/gcp && go vet ./... && go test ./...
	cd k8s-spot/cloud/prometheus && go vet ./... && go test ./...

# On Linux only.
test-k8s-spot-ebpf: ebpf-code
	cd k8s-spot && go vet -tags ebpf ./cmd/triage-agent
	@cd k8s-spot; tests="$$(grep -l '^//go:build ebpf' cmd/triage-agent/*_test.go | xargs grep -ho '^func Test[A-Za-z0-9_]*' | sed 's/func //' | paste -sd'|' -)"; \
	  test -n "$$tests" || { echo "no eBPF test found" >&2; exit 1; }; \
	  echo "go test -race -tags ebpf -run $$tests"; go test -v -race -tags ebpf ./cmd/triage-agent -run "^($$tests)$$"

package-k8s-spot: ebpf-code linux-packages
	cd k8s-spot && $(KO) ko build --push=false --oci-layout-path=$(OUT)/k8s-spot ./cmd/triage-agent
	cd k8s-spot && $(KO) KO_CONFIG_PATH=hack/ko-ebpf ko build --push=false --oci-layout-path=$(OUT)/k8s-spot-ebpf ./cmd/triage-agent
	cd k8s-spot/cloud/prometheus && $(KO) ko build --push=false --oci-layout-path=$(OUT)/k8s-spot-prometheus .
	helm package k8s-spot/charts/k8s-spot -d $(OUT)
	cp k8s-spot/dist/*.deb k8s-spot/dist/*.rpm $(OUT)/

# The deb and rpm of a Linux server. Needs nfpm.
linux-packages: ebpf-code
	@command -v nfpm >/dev/null || { echo "go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.41.3" >&2; exit 1; }
	@set -e; cd k8s-spot; mkdir -p dist; for arch in amd64 arm64; do \
	  CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -tags ebpf -ldflags "$(STAMP)" -o dist/triage-agent_linux_$$arch ./cmd/triage-agent; \
	  for kind in deb rpm; do ARCH=$$arch VERSION=$(patsubst v%,%,$(VER)) BINARY=dist/triage-agent_linux_$$arch \
	    nfpm package --config packaging/nfpm.yaml --packager $$kind --target dist/; done; done

# The eBPF code is generated once, in Docker.
ebpf-code:
	@k8s-spot/hack/obi-checksum.sh
	@find k8s-spot/third_party/obi/pkg -name '*_bpfel.go' | grep -q . || $(MAKE) -C k8s-spot/third_party/obi docker-generate

# ---- lap-spot: the k8s-spot program with an installer for each system

KITS   ?= lin/linux/amd64 lin/linux/arm64 win/windows/amd64 win/windows/arm64 mac/darwin/arm64 mac/darwin/amd64
LAPPKG ?= ghcr.io/triageagent-dev/spot

.PHONY: build-lap-spot test-lap-spot package-lap-spot publish-lap-spot release-mac
build-lap-spot:
	cd k8s-spot && go build -ldflags "$(STAMP)" -o $(OUT)/triage-spot ./cmd/triage-agent

test-lap-spot:
	go test ./lap-spot
	cd k8s-spot && go test ./hosthealth ./servicetable ./winlive ./fleet ./cmd/triage-agent
	@test "$$(uname)" != Darwin || { set -e; t=$$(mktemp -d); (cd k8s-spot && go build -o $$t/triage-spot ./cmd/triage-agent); \
	  $$t/triage-spot --mode=host --host-health-check > $$t/check.json 2> $$t/log || { cat $$t/log >&2; exit 1; }; \
	  jq -e '.reading.volumes | length > 0' $$t/check.json > /dev/null; rm -r $$t; echo "the built spot reads this Mac"; }

# On a Mac: its key helper is Swift.
package-lap-spot:
	@set -e; for k in $(KITS); do \
	  os=$${k%%/*}; arch=$${k##*/}; goos=$${k#*/}; goos=$${goos%/*}; d=$(OUT)/$$os-$$arch; rm -rf $$d; mkdir -p $$d; \
	  case $$os in \
	    lin) bin=triage-agent; cp lap-spot/linux/*.sh k8s-spot/packaging/systemd/triage-agent.service $$d/ ;; \
	    win) bin=triage-spot.exe; cp lap-spot/windows/*.ps1 lap-spot/windows/sample-failing.json $$d/; cp lap-spot/docs/windows.md $$d/README.md ;; \
	    mac) bin=triage-spot; cp lap-spot/macos/*.sh lap-spot/windows/sample-failing.json $$d/; cp lap-spot/docs/macos.md $$d/README.md; \
	      swiftc -O -target $$(echo $$arch | sed 's/amd64/x86_64/')-apple-macos11 -o $$d/triage-spot-enclave lap-spot/macos/enclave/main.swift ;; \
	  esac; \
	  (cd k8s-spot && CGO_ENABLED=0 GOOS=$$goos GOARCH=$$arch go build -ldflags "$(STAMP)" -o $$d/$$bin ./cmd/triage-agent); \
	  (cd $$d && COPYFILE_DISABLE=1 tar -cf ../$$os-$$arch.tar .); echo "bin/lap-spot/$$os-$$arch.tar"; done

# The Mac packages of a released version, tested, built and published from this Mac.
MACKITS := mac/darwin/arm64 mac/darwin/amd64
release-mac: SPOT := lap-spot
release-mac:
	@test "$$(uname)" = Darwin || { echo "run this on a Mac" >&2; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "commit first" >&2; exit 1; }
	@test -n "$(V)" && test "$$(git rev-parse HEAD)" = "$$(git rev-parse -q --verify 'lap-spot/v$(V)^{commit}')" || { echo "check out the released version first: git checkout lap-spot/v<version>, then make release-mac V=<version>" >&2; exit 1; }
	@$(MAKE) test SPOT=lap-spot
	@$(MAKE) package SPOT=lap-spot VER=v$(V) KITS="$(MACKITS)"
	@$(MAKE) publish-lap-spot SPOT=lap-spot VER=v$(V) KITS="$(MACKITS)"

# Run by the release workflow and by release-mac. "latest" moves once every package
# of the run is up.
publish-lap-spot: SHELL := /bin/bash
publish-lap-spot:
	@set -e; . .github/retry.sh; \
	for k in $(KITS); do os=$${k%%/*}; arch=$${k##*/}; \
	  retry crane append --oci-empty-base -f bin/lap-spot/$$os-$$arch.tar -t $(LAPPKG):$$os-$(VER)-$$arch; done; \
	for k in $(KITS); do os=$${k%%/*}; arch=$${k##*/}; \
	  retry crane tag $(LAPPKG):$$os-$(VER)-$$arch $$os-latest-$$arch; done

# ---- loop-spot

.PHONY: build-loop-spot test-loop-spot package-loop-spot
build-loop-spot:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(STAMP)" -o $(OUT)/loop-spot ./loop-spot/cmd/loop-spot

test-loop-spot:
	@test -z "$$(gofmt -l loop-spot internal)" || { gofmt -l loop-spot internal; echo "run gofmt" >&2; exit 1; }
	go vet ./loop-spot/... ./internal/... && go test -race ./loop-spot/... ./internal/...
	loop-spot/charts/test.sh

package-loop-spot:
	$(KO) ko build --push=false --oci-layout-path=$(OUT)/image ./loop-spot/cmd/loop-spot
	helm package loop-spot/charts/loop-spot -d $(OUT)

# ---- spot, the personal one: zerostack, its tools and our program (spot/Dockerfile)

SPOT_IMAGE ?= spot:$(VER)

.PHONY: build-spot test-spot package-spot
build-spot:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(STAMP)" -o $(OUT)/spot ./spot/cmd/spot

test-spot:
	go vet ./spot/... ./internal/personal && go test -race ./spot/... ./internal/personal

# Needs Docker.
package-spot: export GOOS := linux
package-spot: export GOARCH := amd64
package-spot: build-spot
	docker build --platform linux/amd64 --label org.opencontainers.image.source=https://github.com/triageagent-dev/spot \
	  -t $(SPOT_IMAGE) -f spot/Dockerfile $(OUT)
