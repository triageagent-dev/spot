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

## Events

`POST /events` takes something that happened to one of the person's own things, from any
source:

```json
{"id": "7f3a", "subject": "laptop studio", "topic": "disk", "text": "Disk is 97% full, 6 GB left.", "problem": true, "report": true}
```

The spot drops what says nothing new, asks a decision model (`--decisions-url`) whether the
person has to hear of the rest now, and keeps the last state of every subject and topic on its
volume. It is in the spot's instructions, so it knows how things stand when it is asked.

| Answer | Meaning |
|---|---|
| `drop` | nothing new |
| `know` | kept, the person is not told |
| `tell` | kept, and `ask` holds what the caller starts a turn with, so the spot tells the person |

`report` in the answer is for those who look after the subject: that there is a problem or that
it is over, and since when, without the event's text. The end of a problem the person was told
of is told too. One that comes and goes is told once a day. A person can ask the spot to be
quiet about a subject. An event with `"gone": true` and a subject has the spot forget it. One whose `id` came before is answered again, with its `report`, and nobody is told twice. At most 10 messages and 200 questions to the model a day.
