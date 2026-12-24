<p align="center"><img src="docs/spot.svg" width="96" alt="spot"></p>

# spot

Every spot of the [Triage core](https://triageagent.dev) in one repository. A
spot joins the core, does its job and reports back.

| Type | Sub-types | Folder | Release tag |
|---|---|---|---|
| **k8s-spot** | k8s, otlp, ebpf, lin-host, cloud (gcp, prometheus) | [k8s-spot](k8s-spot) | `k8s-spot/v*` |
| **lap-spot** | linux, windows, mac | [lap-spot](lap-spot) | `lap-spot/v*` |
| **loop-spot** | reflection, reasoning, rsi | [loop-spot](loop-spot) | `loop-spot/v*` |
| **agy-spot** | personal | [agy-spot](agy-spot) | none, built by hand |

Each type has a workflow of its own in `.github/workflows` and runs only when its
code changes. `lap-spot` is the program of `k8s-spot` in host mode with an
installer for each system. `loop-spot` and `agy-spot` share `internal/`.

# loop-spot

An always-on teammate for one workspace of the [Triage core](https://triageagent.dev).

The spot runs in a pod, wakes when the core reports something or someone
writes to it, investigates through read-only connectors, and says what it
found in the workspace's chat and on the issue. It calls Claude or Gemini and
works only through tools. It has no shell, no filesystem and no cluster RBAC.

## Install

```sh
helm install my-spot oci://ghcr.io/triageagent-dev/loop-spot/charts/loop-spot \
  --namespace spots --create-namespace --values values.yaml
```

```yaml
spot:
  enabled: true
  tenant: <workspace id>
  name: my-spot
core:
  mcpUrl: http://<core-mcp-service>.<core-namespace>.svc:8083/mcp
  apiUrl: http://<core-api-service>.<core-namespace>.svc:8080
  identity: certificate
  caFingerprint: SHA256:<64 lowercase hex>      # the core's CA
  enrollKeySecret: {name: my-spot-enroll-key}   # the one-time key the core minted for my-spot
llm:
  provider: anthropic           # or gemini
  auth: key                     # key | federation | vertex
  keySecret: {name: my-spot-model-key}
networkPolicy:
  core:
    namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: <core-namespace>}}
    ports: [8083, 8080]
```

The spot joins the core by certificate: a workspace admin mints a one-time
spot key in the core (label `my-spot`), you put it in the Secret
`my-spot-enroll-key` (key `key`), and the spot keeps its own key and certificate
in `/state`. The core's `spot-instruction` cell must exist first (`make
prompt-cell`). Every other credential is a file from a Secret. Egress is an
allow list. Each
setting is explained in [values.yaml](loop-spot/charts/loop-spot/values.yaml).

## Schedule

The core keeps the spot's schedule (the core's ADR-106). The spot reports its
plan, the next wake and the wake it promised a person, with every wake, and the
core sends the wake when it is due. The pod runs the turns, the two lanes and
the tasks, and wakes itself only when the core has sent nothing for `--max-wake`.
The Temporal engine is gone: a release whose values still set `engine.type:
temporal` fails to render. See the specification.

## Run as an actor of Agent Substrate

`--runtime substrate` (the core's ADR-107) runs the spot as an actor: it is
suspended while it is idle and holds no credential of any kind. The model auth
is `injected` (the spot sends a placeholder key and the egress policy puts the real one on the request from a Secret), the core identity is the
certificate, and the install is the two manifests in `loop-spot/deploy/substrate/` (an
ActorTemplate and an EgressPolicy) applied with the substrate CLI; the Helm
chart installs the deployment runtime only. The spot serves `/readyz` and
`/frame` on port 80, talks to the core in requests and reports when it is idle.
See the specification.

## A personal spot with the Antigravity CLI

`agy-spot/cmd/spot-agy` is another program with an image of its own: a personal spot's
sandbox on Agent Substrate that runs Google's Antigravity CLI (`agy`), with its
shell, files, web search and page reading. The core drives it over the part of
the Gemini Interactions API it speaks to a managed agent (`internal/agyspot`) and
answers its functions, which `agy` sees as an MCP server. Each request has an
`agy` of its own, started ahead. It holds no credential, checks no caller (the
platform's router lets the core alone reach an actor) and sends spans without
content. `make push-agy AGY_IMAGE=<private registry>/<repo>` publishes its image;
`agy` comes with no licence to pass on, so never to a public registry.

## Read more

- [Specification](https://triageagent.dev/spot/spec.html): the loop, tools, credentials, spans, spend, flags.
- [ADR-098](docs/adr/098-spot-on-tria-runtime.md): why the spot is its own agent loop.
- [Contributing](CONTRIBUTING.md), [Security](SECURITY.md), [License](LICENSE) (Apache 2.0).
