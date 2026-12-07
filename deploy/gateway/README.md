# The gateway in front of the spots

One agentgateway serves every spot its MCP tools and the model. A spot holds
no credential of either.

- **An actor** of Agent Substrate holds no token at all (`--actor-identity`).
  Its egress puts the platform's token of the actor on every request to the
  gateway; the gateway checks it and asks the core who the actor is
  (`/v2/messenger/spot/actor`). The core's answer names the workspace, the
  spot, the task and the MCP targets, and on the model's route it carries the
  identity token the core signs for the spot, which the gateway exchanges. The
  egress rule of the gateway's host needs an `Authorization` entry with
  `actorJwt` for the audience `https://spots-gw.<spots-namespace>.svc.cluster.local`,
  and the core's policy the same value in `spots.actorJoin.gatewayAudience`.
- **A spot that is not an actor** shows the identity token the core signs for
  it, which it asks for over its link.

- **MCP.** All MCP servers are targets of one federated endpoint, `/mcp`. A
  server joins by a Service with the label `spots.triageagent.dev/mcp: "true"`,
  a port whose `appProtocol` is `agentgateway.dev/mcp` and the annotation
  `agentgateway.dev/mcp-target-name`. Which spots may use a target is the
  core's policy (`spots.identity.mcp`); the core writes a spot's targets into
  the `mcp` claim of its token and the gateway has one rule that reads it.
- **Model.** `/v1/messages` goes to Anthropic. The gateway exchanges the
  spot's token by Anthropic's workload identity federation; there is no key.
- **Core.** The spot's link to the core (`/v2/messenger/spot`) passes through;
  the core checks the spot itself. The core's MCP endpoint (`/core-mcp`) is an
  MCP route: the spot shows its identity token, the gateway checks it and hands
  it on, the core checks it again. The token's audience is one the core's
  policy names in `spots.identity.audiences` and as
  `spots.identity.coreAudience`.
- **Network.** The gateway takes traffic from the platform's egress and from
  namespaces labelled `spots.triageagent.dev/gateway-client: "true"`; an MCP
  server takes traffic only from the gateway.

The spot's side: `--mcp-gateway-url`, `--mcp-gateway-audience`,
`--llm-auth=gateway`, `--llm-base-url`, and `--core-api-url`, `--core-mcp-url`
pointed at the gateway, with `--core-mcp-audience`; an actor takes `--actor-identity` in place
of the three audiences. An actor then needs to reach the gateway only.

`spots-gw.yaml` is a template: put your own values in place of every `<...>`
(the core's public host and Services, the namespaces, the federation ids, ego,
the platform's issuer and its key set as in the core's `spots.actorJoin`)
before you apply it. The gateway's traces go to ego with a sender token of its
own, in the Secret `spots-gw-ego-token` (key `token`).
