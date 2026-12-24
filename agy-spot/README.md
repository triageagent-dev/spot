# agy-spot

`agy-spot/cmd/spot-agy` is another program with an image of its own: a personal spot's
sandbox on Agent Substrate that runs Google's Antigravity CLI (`agy`), with its
shell, files, web search and page reading. The core drives it over the part of
the Gemini Interactions API it speaks to a managed agent (`internal/agyspot`) and
answers its functions, which `agy` sees as an MCP server. Each request has an
`agy` of its own, started ahead. It holds no credential, checks no caller (the
platform's router lets the core alone reach an actor) and sends spans without
content.

The image is Docker's public
[sbx/antigravity](https://hub.docker.com/r/sbx/antigravity), which has the CLI and
a shell, with Python, `uv` and `spot-agy` added in
[Dockerfile](Dockerfile), which pins its version. The image starts `spot-agy`, so `agy` runs under this repository's rules.

The image also has [zerostack](https://github.com/gi-dellav/zerostack) (GPL-3.0), a
small engine, built in the [Dockerfile](Dockerfile) from its source at a pinned version with
two changes written there: a function is not cut after 8 seconds, and no configuration is
read from the workspace. It can run in the place of `agy`: `--zerostack=/usr/local/bin/zerostack
--zerostack-for=<spot>,<spot>`. Its web search and its look at pictures are done by
`spot-agy` with Gemini.

A tag `agy-spot/v*` publishes `ghcr.io/triageagent-dev/agy-spot`. The tests in
`.github/workflows/agy-spot.yml` start the built image and use its CLI and tools.
