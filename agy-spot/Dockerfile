# Docker's public image of the Antigravity CLI, with the tools an agent works with
# and spot-agy, which starts the CLI under this repository's rules.
# Built by `make package SPOT=agy-spot`; the context is bin/agy-spot.
FROM ghcr.io/astral-sh/uv:python3.14-bookworm@sha256:8086831b22f375c042af4bfd0463a896512acdcf441cb55aec12d5e7bbdf52e7 AS uv

# zerostack, the second engine, built here from its source (GPL-3.0,
# github.com/gi-dellav/zerostack at this version) with the parts a spot uses and two changes:
# a function may take as long as tool_timeout_secs says, not 8 seconds, and no
# configuration is read from the workspace, where any command can write one.
FROM docker.io/library/rust:1.97.1-alpine@sha256:3c38f3f82c2f3d73da3b38e18d279393a04cb43ddded0e35088a8c3324d40900 AS zerostack
RUN apk add --no-cache build-base cmake perl linux-headers
ADD --checksum=sha256:6f91c766881c3417e69b02f4448113231a7699e8e6b86b27131e33f707a21fa8 https://github.com/gi-dellav/zerostack/archive/refs/tags/v1.8.7.tar.gz /z.tar.gz
RUN mkdir /src && tar -xzf /z.tar.gz -C /src --strip-components=1 && cd /src && rm -f rust-toolchain.toml \
 && [ "$(grep -c '\.timeout(Duration::from_secs(8))' src/extras/mcp/client.rs)" = 1 ] && sed -i '/\.timeout(Duration::from_secs(8))/d' src/extras/mcp/client.rs \
 && [ "$(grep -c '^    apply_local_override(&mut cfg);$' src/config/load.rs)" = 1 ] && sed -i '/^    apply_local_override(&mut cfg);$/d' src/config/load.rs \
 && cargo build --release --locked --no-default-features --features acp,mcp,logging && install -m 0755 target/release/zerostack /zerostack \
 && ls LICENSE* && cat LICENSE* > /LICENSE.zerostack

FROM docker.io/sbx/antigravity:1.6.4@sha256:fc5dc1192c8f2a25162213ef30e45fe78366b88305e18c44529a77cee9d0283a
USER 0
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-pip python3-venv && rm -rf /var/lib/apt/lists/*
COPY --from=uv /usr/local/bin/uv /usr/local/bin/
COPY --from=zerostack /zerostack /usr/local/bin/zerostack
COPY --from=zerostack /LICENSE.zerostack /usr/share/doc/zerostack/LICENSE
COPY spot-agy /usr/local/bin/spot-agy
WORKDIR /
ENTRYPOINT ["/usr/local/bin/spot-agy"]
CMD []
