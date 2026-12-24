# agy-spot

`agy-spot/cmd/spot-agy` is another program with an image of its own: a personal spot's
sandbox on Agent Substrate that runs Google's Antigravity CLI (`agy`), with its
shell, files, web search and page reading. The core drives it over the part of
the Gemini Interactions API it speaks to a managed agent (`internal/agyspot`) and
answers its functions, which `agy` sees as an MCP server. Each request has an
`agy` of its own, started ahead. It holds no credential, checks no caller (the
platform's router lets the core alone reach an actor) and sends spans without
content. `make push-agy-spot IMAGE=<private registry>/<repo>` publishes its image;
`agy` comes with no licence to pass on, so never to a public registry.

Its image is private, so this type has no release tag. Its tests run in
`.github/workflows/agy-spot.yml`.
