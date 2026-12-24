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

## Structure

```
spot/
├── k8s-spot/                  clusters, servers, cloud
│   ├── cmd/triage-agent/      the program: k8s, otlp, ebpf, lin-host
│   ├── cloud/
│   │   ├── gcp/               Google Cloud connector
│   │   └── prometheus/        Prometheus connector
│   ├── charts/triage-agent/   Helm chart
│   ├── packaging/             Linux server installer, deb, rpm
│   ├── third_party/obi/       bundled eBPF code
│   └── docs/
├── lap-spot/                  laptops
│   ├── linux/                 installer
│   ├── windows/               installer
│   ├── macos/                 installer and key helper
│   ├── deploy/                gateway for laptop reports
│   └── docs/
├── loop-spot/                 reflection, reasoning, rsi
│   ├── cmd/loop-spot/         the program
│   ├── charts/loop-spot/      Helm chart
│   ├── prompts/               system prompt
│   ├── deploy/                gateway, substrate
│   └── docs/
├── agy-spot/                  personal
│   └── cmd/spot-agy/          the program
├── internal/                  code of loop-spot and agy-spot
├── .github/workflows/
│   ├── k8s-spot.yml
│   ├── lap-spot.yml
│   ├── loop-spot.yml
│   └── agy-spot.yml
├── docs/spec.md               spec of the whole repository
└── README.md
```

## Where to change what

| To change | Go to |
|---|---|
| Kubernetes watching | `k8s-spot/push/` |
| OTLP receiver | `k8s-spot/otlpreceiver/` |
| eBPF | `k8s-spot/redsource/`, `k8s-spot/cmd/triage-agent/ebpf_*.go` |
| Linux server | `k8s-spot/hostunits/`, `k8s-spot/cmd/triage-agent/host*.go` |
| Google Cloud events | `k8s-spot/cloud/gcp/` |
| Prometheus alerts | `k8s-spot/cloud/prometheus/` |
| Laptop installer | `lap-spot/linux/`, `lap-spot/windows/`, `lap-spot/macos/` |
| What a laptop reads: disk, battery, crashes | `k8s-spot/hosthealth/`, `k8s-spot/winlive/` |
| What a laptop sends | `k8s-spot/fleet/` |
| How laptop reports are received | `internal/fleet/` |
| Reflection, reasoning, RSI: the loop | `internal/agent/` |
| Reflection, reasoning, RSI: wake and sleep | `internal/supervisor/` |
| Personal spot | `internal/agyspot/` |

Most laptop code is in `k8s-spot/`, because laptops and clusters run the same
program. `lap-spot/` holds the installers, the gateway files and the guides.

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
