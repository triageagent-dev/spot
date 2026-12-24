# Specification

One repository, four types of spot. A spot is anything that joins the
[Triage core](https://triageagent.dev), does its job and reports back, with a model
or without one.

## Types

| Type | Sub-type | How it is chosen | Runs on |
|---|---|---|---|
| k8s-spot | k8s | `--mode=controller`, the default | a Deployment |
| | otlp | `--mode=otlp` | a Deployment |
| | ebpf | `--mode=ebpf`, image `k8s-spot-obi` | a DaemonSet |
| | lin-host | `--mode=host` | a Linux server, systemd |
| | cloud/gcp | a module of its own | a Cloud Run function |
| | cloud/prometheus | a module of its own | a Deployment |
| lap-spot | linux, windows, mac | the program of k8s-spot with `--mode=host` | a laptop |
| loop-spot | reflection, reasoning, rsi | the core's policy names the loop | Agent Substrate |
| agy-spot | personal | the core's policy names the people | Agent Substrate |

The program of loop-spot also runs the spots of a workspace with connectors, and
receives laptop reports with `--llm-provider=none`.

## Go modules

| Module | Folders |
|---|---|
| `github.com/triageagent-dev/spot` | loop-spot, agy-spot, lap-spot (tests), internal |
| `.../spot/k8s-spot` | k8s-spot, and the program of lap-spot |
| `.../spot/k8s-spot/cloud/gcp` | deployed from source |
| `.../spot/k8s-spot/cloud/prometheus` | deployed on its own |

The infra program and the agent loop share no code and no dependencies, so a
change to one does not rebuild the other.

## Workflows and releases

| Type | Workflow | Tag |
|---|---|---|
| k8s-spot | `k8s-spot.yml`: the program with and without eBPF, each cloud connector, the chart | `k8s-spot/v*` |
| lap-spot | `lap-spot.yml`: a job on Linux, on Windows and on a Mac | `lap-spot/v*` |
| loop-spot | `loop-spot.yml`: the program, the chart, the linter | `loop-spot/v*` |
| agy-spot | `agy-spot.yml`: the program | none |

A workflow starts on every pull request and runs only the jobs whose files
changed; its last job, named after the type, is the check to require. Only
releases of k8s-spot are marked latest, since the address of the host installer
is that of the latest release.

## Packages

All are in `ghcr.io/triageagent-dev`.

| Type | Package | What it is |
|---|---|---|
| k8s-spot | `k8s-spot` | image: k8s, otlp |
| | `k8s-spot-obi` | image with the eBPF instrumenter |
| | `charts/triage-agent` | Helm chart |
| lap-spot | `spot`, tags `lin-*`, `win-*`, `mac-*` | installer and program |
| loop-spot | `loop-spot` | image |
| | `charts/loop-spot` | Helm chart |
| agy-spot | none here | private registry: the CLI has no licence to pass on |

A package is linked to this repository by the label
`org.opencontainers.image.source` of its images.

## Read more

- [k8s-spot](../k8s-spot/docs/spec.md): objects, signals, frames, trust, flags.
- [loop-spot](../loop-spot/docs/spec.md): the loop, tools, credentials, spans, flags.
- [lap-spot](../lap-spot/README.md) and [agy-spot](../agy-spot/README.md).
