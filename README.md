<p align="center"><img src="docs/spot.svg" width="96" alt="spot"></p>

# spot

Every spot of the [Triage core](https://triageagent.dev) in one repository. A
spot joins the core, does its job and reports back.

| Type | Sub-types | What it does |
|---|---|---|
| [k8s-spot](k8s-spot) | k8s, otlp, ebpf, lin-host, cloud/gcp, cloud/prometheus | Watches clusters, servers and cloud events |
| [lap-spot](lap-spot) | linux, windows, mac | Watches a laptop |
| [loop-spot](loop-spot) | reflection, reasoning, rsi | Runs the loops of a workspace on our own agent loop |
| [agy-spot](agy-spot) | personal | A person's own spot, on the Antigravity CLI |

```
k8s-spot/    the infra program, its chart, the cloud connectors
lap-spot/    installers and packages for Linux, Windows and Mac
loop-spot/   the agent loop's program, chart, prompt and manifests
agy-spot/    the program in front of the Antigravity CLI
internal/    what loop-spot and agy-spot share
docs/        the specification of the whole
```

Each type has its own workflow, README and release tag.

- [Where to change what](docs/spec.md#where-to-change-what)
- [Type, folder, workflow, package, version](docs/spec.md#packages)
- [Specification](docs/spec.md)

[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [License](LICENSE) (Apache 2.0)
