# The sandbox of a personal spot: zerostack, the tools it works with, and spot-agy,
# which starts it. Built by `make package SPOT=agy-spot`; the context is bin/agy-spot.
FROM ghcr.io/astral-sh/uv:python3.14-bookworm@sha256:8086831b22f375c042af4bfd0463a896512acdcf441cb55aec12d5e7bbdf52e7 AS uv

FROM docker.io/library/debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS zerostack
ADD --checksum=sha256:245b0d8bcaacf137439d452b6daab41bc16c5e794044966fcc0935e95464cfe1 https://github.com/gi-dellav/zerostack/releases/download/v1.8.7/zerostack-x86_64-unknown-linux-musl.tar.gz /z.tar.gz
RUN tar -xzf /z.tar.gz -C /tmp && install -m 0755 /tmp/zerostack-x86_64-unknown-linux-musl /zerostack

FROM docker.io/library/debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git make procps python3 python3-pip python3-venv && rm -rf /var/lib/apt/lists/*
COPY --from=uv /usr/local/bin/uv /usr/local/bin/
COPY --from=zerostack /zerostack /usr/local/bin/zerostack
# zerostack is not ours: its licence, and where its source is.
RUN test -s /usr/share/common-licenses/GPL-3 && mkdir -p /usr/share/doc/zerostack && \
  printf 'zerostack 1.8.7, unchanged, GPL-3.0-only: /usr/share/common-licenses/GPL-3\nSource: https://github.com/gi-dellav/zerostack/tree/v1.8.7\n' > /usr/share/doc/zerostack/copyright
COPY spot-agy /usr/local/bin/spot-agy
ENTRYPOINT ["/usr/local/bin/spot-agy"]
