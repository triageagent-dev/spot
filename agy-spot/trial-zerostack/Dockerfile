# A trial: the same sandbox tools with zerostack (GPL-3.0, github.com/gi-dellav/zerostack)
# in place of the Antigravity CLI.
FROM ghcr.io/astral-sh/uv:python3.14-bookworm@sha256:8086831b22f375c042af4bfd0463a896512acdcf441cb55aec12d5e7bbdf52e7 AS uv
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git python3 python3-pip python3-venv && rm -rf /var/lib/apt/lists/*
COPY --from=uv /usr/local/bin/uv /usr/local/bin/
COPY zerostack /usr/local/bin/zerostack
COPY config.toml /root/.config/zerostack/config.toml
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/zerostack"]
