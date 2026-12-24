<p align="center"><img src="docs/spot.svg" width="96" alt="spot"></p>

# spot

Every spot of the [Triage core](https://triageagent.dev). A spot joins the core,
does its job and reports back.

## Packages

```
SPOT        RELEASE TAG       PACKAGE                          RUNS ON

k8s-spot ── k8s-spot/v* ──┬── k8s-spot            image        cluster: k8s, otlp
                          ├── k8s-spot-ebpf       image        cluster: every node, eBPF
                          ├── charts/k8s-spot     Helm chart   installs both images
                          ├── k8s-spot-prometheus image        cluster: Prometheus alerts
                          └── deb, rpm            GitHub       Linux server

lap-spot ── lap-spot/v* ──┬── spot:lin-*          installer    Linux laptop
                          ├── spot:win-*          installer    Windows laptop
                          └── spot:mac-*          installer    Mac laptop

loop-spot ─ loop-spot/v* ─┬── loop-spot           image        reflection, reasoning, rsi
                          └── charts/loop-spot    Helm chart   installs the image

agy-spot ── no tag ────────── private image                    personal spot
```

Packages are in `ghcr.io/triageagent-dev`. Everything under one tag has the same
version. Both k8s images are the same program; `k8s-spot-ebpf` is built with eBPF, and
the chart installs it when `ebpf.enabled=true`.

## Build and release

```sh
make build   SPOT=k8s-spot            # the program
make test    SPOT=k8s-spot
make package SPOT=k8s-spot            # all its packages, publishes nothing
make release SPOT=k8s-spot V=3.5.0    # pushes the tag, GitHub publishes the packages
```

`SPOT` is `k8s-spot`, `lap-spot`, `loop-spot` or `agy-spot`. A pull request and a
merge only test. Only a tag publishes.

## Find the code

| Spot | Folder | Workflow | Published now |
|---|---|---|---|
| k8s-spot | [k8s-spot](k8s-spot) | [k8s-spot.yml](.github/workflows/k8s-spot.yml) | 3.3.8, as `agent` and `agent-obi` |
| lap-spot | [lap-spot](lap-spot), program in [k8s-spot](k8s-spot) | [lap-spot.yml](.github/workflows/lap-spot.yml) | Linux and Mac 3.4.0, Windows 3.4.1 |
| loop-spot | [loop-spot](loop-spot), [internal](internal) | [loop-spot.yml](.github/workflows/loop-spot.yml) | 0.9.11, as `spot` and `charts/tria-spot` |
| agy-spot | [agy-spot](agy-spot), [internal/agyspot](internal/agyspot) | [agy-spot.yml](.github/workflows/agy-spot.yml) | private |

The first release from this repository publishes the names in the diagram.
[Where to change what](docs/spec.md#where-to-change-what) lists the folders by feature.

[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [License](LICENSE) (Apache 2.0)
