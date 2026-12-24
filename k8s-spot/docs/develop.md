# Development Guide

## Prerequisites

- [Go](https://golang.org/dl/) v1.24+
- [ko](https://ko.build) — container image builds (the only image build path in this repo — no Dockerfile)
- [kubectl](https://kubernetes.io/docs/tasks/tools/) + cluster access (optional, for deploy targets)
- Docker, only for `make ebpf-code`'s codegen step (OBI version bumps), never for building an image

Install build tools:
```bash
make install-tools
```

## Workflow

### Build

```bash
make bin/triage-agent   # binary
make package SPOT=k8s-spot            # OCI image `k8s-spot`, built without OBI (local layout, no push)
make package SPOT=k8s-spot-ebpf         # the image with OBI for the eBPF DaemonSet, to $KO_DOCKER_REPO-ebpf (needs make ebpf-code)
```

There is no Dockerfile in this repo — ko builds every image, always with
`-tags ebpf`, so the controller Deployment and the eBPF DaemonSet run the
same one. The build additionally needs `third_party/obi/pkg/**/*_bpfel.{go,o}`
generated first (Docker, one-time per OBI version bump, via
`make ebpf-code`); see the README of the repository and
[obi-embed.md](todo/obi-embed.md).

### Test (no cluster required)

```bash
make test SPOT=k8s-spot        # unit tests
```

Run a single test:
```bash
go test -v ./push/... -run "TestName"
```

### Code quality

```bash
make fmt         # go fmt
make vet         # go vet
make lint        # golangci-lint
```

## Deploy to cluster

```bash
make deploy
make undeploy
```
