# syntax=docker/dockerfile:1
FROM rust:1 AS build
RUN <<EOF
FROM nothing
EOF
RUN cargo build \
  FROM-ish
from scratch
COPY --from=build /x.wasm /app.wasm

FROM public.ecr.aws/docker/library/alpine:3.22 AS cargoforge-wasmtime
RUN apk add --no-cache libgcc
RUN set -e; \
    case "$(uname -m)" in \
      x86_64) sum=50fc09d7356bd368635c4a07d709ff2fa74f0d8bae941c1cd5ef1a15005b71f4 ;; \
      aarch64) sum=108963c89c36b3a96909d08b6b04f987c36b58230d9cce4110cf3c6a1470f1cd ;; \
      *) echo "no Wasmtime for $(uname -m)"; exit 1 ;; \
    esac; \
    name="wasmtime-v48.0.12-$(uname -m)-musl"; \
    wget -q -O /tmp/wasmtime.tar.xz \
      "https://github.com/bytecodealliance/wasmtime/releases/download/v48.0.12/$name.tar.xz"; \
    echo "$sum  /tmp/wasmtime.tar.xz" | sha256sum -c -; \
    tar -xJf /tmp/wasmtime.tar.xz -C /tmp; \
    mv "/tmp/$name/wasmtime" /usr/local/bin/wasmtime
COPY --from=1 /app.wasm /tmp/component.wasm
RUN set -e; \
    if [ "$(od -An -tx1 -N8 /tmp/component.wasm | tr -d ' \n')" != 0061736d0d000100 ]; then \
      echo "/app.wasm isn't a WebAssembly component: build it for wasm32-wasip2"; exit 1; \
    fi; \
    wasmtime compile -W epoch-interruption=y --target "$(uname -m)-unknown-linux-musl" \
      -o /component.cwasm /tmp/component.wasm

FROM public.ecr.aws/docker/library/alpine:3.22
COPY --from=cargoforge-wasmtime /usr/lib/libgcc_s.so.1 /usr/lib/
COPY --from=cargoforge-wasmtime /usr/local/bin/wasmtime /usr/local/bin/
COPY --from=cargoforge-wasmtime /component.cwasm /
STOPSIGNAL SIGINT
ENTRYPOINT ["/usr/local/bin/wasmtime"]
