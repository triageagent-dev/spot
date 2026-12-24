# Structure

Packages, build and release are in the [README](../README.md).

```
spot/
├── k8s-spot/                  clusters, servers, cloud
│   ├── cmd/triage-agent/      the program: k8s, otlp, ebpf, lin-host
│   ├── cloud/
│   │   ├── gcp/               Google Cloud connector
│   │   └── prometheus/        Prometheus connector
│   ├── charts/k8s-spot/       Helm chart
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
├── docs/spec.md               this page
├── Makefile                   build, test, package, release
└── README.md                  packages
```

## Where to change what

| To change | Go to |
|---|---|
| Kubernetes watching | `k8s-spot/push/` |
| OTLP receiver | `k8s-spot/otlpreceiver/` |
| eBPF | `k8s-spot/redsource/`, `k8s-spot/cmd/triage-agent/ebpf_*.go` |
| Linux server | `k8s-spot/hostunits/`, `k8s-spot/cmd/triage-agent/host*.go` |
| Google Cloud events (Cloud Run, from source) | `k8s-spot/cloud/gcp/` |
| Prometheus alerts (image `k8s-spot-prometheus`) | `k8s-spot/cloud/prometheus/` |
| Laptop installer | `lap-spot/linux/`, `lap-spot/windows/`, `lap-spot/macos/` |
| What a laptop reads: disk, battery, crashes | `k8s-spot/hosthealth/`, `k8s-spot/winlive/` |
| What a laptop sends | `k8s-spot/fleet/` |
| How laptop reports are received | `internal/fleet/` |
| Reflection, reasoning, RSI: the loop | `internal/agent/` |
| Reflection, reasoning, RSI: wake and sleep | `internal/supervisor/` |
| Personal spot | `internal/agyspot/` |

Most laptop code is in `k8s-spot/`, because laptops and clusters run the same
program. `lap-spot/` holds the installers, the gateway files and the guides.

## Read more

- [k8s-spot](../k8s-spot/docs/spec.md): objects, signals, frames, trust, flags.
- [loop-spot](../loop-spot/docs/spec.md): the loop, tools, credentials, spans, flags.
- [lap-spot](../lap-spot/README.md) and [agy-spot](../agy-spot/README.md).
