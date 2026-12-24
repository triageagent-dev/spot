# Docker's public image of the Antigravity CLI, with the tools an agent works with
# and spot-agy, which starts the CLI under this repository's rules.
# Built by `make package SPOT=agy-spot`; the context is bin/agy-spot.
FROM ghcr.io/astral-sh/uv:python3.14-bookworm@sha256:8086831b22f375c042af4bfd0463a896512acdcf441cb55aec12d5e7bbdf52e7 AS uv

# zerostack, the second engine: GPL-3.0, its source is github.com/gi-dellav/zerostack at this version.
FROM docker.io/library/debian:trixie-slim AS zerostack
ADD --checksum=sha256:245b0d8bcaacf137439d452b6daab41bc16c5e794044966fcc0935e95464cfe1 https://github.com/gi-dellav/zerostack/releases/download/v1.8.7/zerostack-x86_64-unknown-linux-musl.tar.gz /z.tar.gz
RUN tar -xzf /z.tar.gz -C /tmp && install -m 0755 /tmp/zerostack-x86_64-unknown-linux-musl /zerostack

FROM docker.io/sbx/antigravity:1.6.4@sha256:fc5dc1192c8f2a25162213ef30e45fe78366b88305e18c44529a77cee9d0283a
USER 0
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-pip python3-venv && rm -rf /var/lib/apt/lists/*
COPY --from=uv /usr/local/bin/uv /usr/local/bin/
COPY --from=zerostack /zerostack /usr/local/bin/zerostack
COPY spot-agy /usr/local/bin/spot-agy
WORKDIR /
ENTRYPOINT ["/usr/local/bin/spot-agy"]
CMD []
