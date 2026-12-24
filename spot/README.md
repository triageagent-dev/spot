# spot

`spot/cmd/spot` is another program with an image of its own: a personal
spot's sandbox on Agent Substrate that runs
[zerostack](https://github.com/gi-dellav/zerostack), a small open source agent, with
a shell, files and web search. The core drives it over the part of the Gemini
Interactions API it speaks to a managed agent (`internal/personal`) and answers its
functions. Each request has a zerostack of its own, started ahead. It holds no
credential, checks no caller (the platform's router lets the core alone reach an
actor) and sends spans without content.

The image is in [Dockerfile](Dockerfile): Debian with QuickJS, `jq`, `sqlite3`,
`curl`, zerostack and `spot`. There is no Python and no package to install, so the
sandbox needs no package site. Searching the web and looking at a picture are done by
`spot` with Gemini. zerostack is unchanged and under GPL-3.0; the Dockerfile pins its
version.

A tag `spot/v*` publishes `ghcr.io/triageagent-dev/spot`. The tests in
`.github/workflows/spot.yml` start the built image and use its tools.

[codetest](codetest) gives a running spot coding tasks with the real model and checks
the work with tests the spot does not see. It needs Docker and an identity that may
call Vertex AI, so it runs in Google Cloud and not on GitHub.
