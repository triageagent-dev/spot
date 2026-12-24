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

Packages are in `ghcr.io/triageagent-dev`. The versions are those published on
2026-12-24, some still under the name before this repository; the first release
of a type publishes the package named here.

| Type | Sub-type | Folder | Workflow | Artifact | Package | Current version |
|---|---|---|---|---|---|---|
| k8s-spot | k8s, otlp | `k8s-spot/cmd/triage-agent` | `k8s-spot.yml` | image | `k8s-spot` | 3.3.8, as `agent` |
| k8s-spot | ebpf | `k8s-spot/cmd/triage-agent`, `k8s-spot/redsource` | `k8s-spot.yml` | image with eBPF | `k8s-spot-obi` | 3.3.8, as `agent-obi` |
| k8s-spot | k8s, otlp, ebpf | `k8s-spot/charts/triage-agent` | `k8s-spot.yml` | Helm chart | `charts/triage-agent` | 3.3.8 |
| k8s-spot | lin-host | `k8s-spot/packaging` | `k8s-spot.yml` | deb, rpm, install.sh | GitHub release | 3.3.8, in `agent` |
| k8s-spot | cloud/gcp | `k8s-spot/cloud/gcp` | `k8s-spot.yml`, tests only | Cloud Run function | none, deployed from source | no version |
| k8s-spot | cloud/prometheus | `k8s-spot/cloud/prometheus` | `k8s-spot.yml`, tests only | image, built by hand | `promevents` | no version |
| lap-spot | linux | `lap-spot/linux` | `lap-spot.yml` | installer and program | `spot`, tags `lin-*` | 3.4.0 |
| lap-spot | windows | `lap-spot/windows` | `lap-spot.yml` | installer and program | `spot`, tags `win-*` | 3.4.1 |
| lap-spot | mac | `lap-spot/macos` | `lap-spot.yml` | installer and program | `spot`, tags `mac-*` | 3.4.0 |
| loop-spot | reflection, reasoning, rsi | `loop-spot/cmd/loop-spot`, `internal/agent` | `loop-spot.yml` | image | `loop-spot` | 0.9.11-56, as `spot` |
| loop-spot | reflection, reasoning, rsi | `loop-spot/charts/loop-spot` | `loop-spot.yml` | Helm chart | `charts/loop-spot` | 0.9.11, as `charts/tria-spot` |
| agy-spot | personal | `agy-spot/cmd/spot-agy`, `internal/agyspot` | `agy-spot.yml`, tests only | image, built by hand | private registry | 0.9.11-52 |

The program of k8s-spot is built twice from the same code. `k8s-spot` has no
eBPF; `k8s-spot-obi` is built with `-tags obi`. One tag publishes both with the same
version, and the chart adds the second when `ebpf.enabled=true`.

| When | What happens |
|---|---|
| Pull request | Tests of the folders that changed |
| Merge to `main` | The same tests, nothing is published |
| Tag `<type>/v<version>` | The packages of that type are published |

A package is linked to this repository by the label
`org.opencontainers.image.source` of its images.

## Read more

- [k8s-spot](../k8s-spot/docs/spec.md): objects, signals, frames, trust, flags.
- [loop-spot](../loop-spot/docs/spec.md): the loop, tools, credentials, spans, flags.
- [lap-spot](../lap-spot/README.md) and [agy-spot](../agy-spot/README.md).
