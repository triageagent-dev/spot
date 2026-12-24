# agy-spot

`agy-spot/cmd/spot-agy` is another program with an image of its own: a personal
spot's sandbox on Agent Substrate that runs
[zerostack](https://github.com/gi-dellav/zerostack), a small open source agent, with
a shell, files and web search. The core drives it over the part of the Gemini
Interactions API it speaks to a managed agent (`internal/agyspot`) and answers its
functions. Each request has a zerostack of its own, started ahead. It holds no
credential, checks no caller (the platform's router lets the core alone reach an
actor) and sends spans without content.

The image is in [Dockerfile](Dockerfile): Debian with QuickJS, `jq`, `sqlite3`,
`curl`, zerostack and `spot-agy`. There is no Python. Searching the web and looking at a picture are done by `spot-agy`
with Gemini. zerostack is unchanged and under GPL-3.0; the Dockerfile pins its
version.

A tag `agy-spot/v*` publishes `ghcr.io/triageagent-dev/agy-spot`. The tests in
`.github/workflows/agy-spot.yml` start the built image and use its tools.
