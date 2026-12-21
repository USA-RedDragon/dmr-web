ARG PREVIOUS_IMAGE=ghcr.io/usa-reddragon/dmr-web:main

FROM --platform=$BUILDPLATFORM ${PREVIOUS_IMAGE} AS previous

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS wasm

WORKDIR /src/wasm
COPY wasm/go.mod wasm/go.sum ./
RUN go mod download
COPY wasm/ ./
RUN CGO_ENABLED=0 GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o /out/radio.wasm ./cmd/radio \
 && cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" /out/wasm_exec.js

FROM --platform=$BUILDPLATFORM node:26.15.1-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS web

WORKDIR /src
COPY package.json package-lock.json ./
RUN CYPRESS_INSTALL_BINARY=0 npm ci
COPY . .
COPY --from=wasm /out/radio.wasm src/radio/radio.wasm
COPY --from=wasm /out/wasm_exec.js src/radio/wasm_exec.js
RUN npm run build:tsc && npx vite build

FROM --platform=$BUILDPLATFORM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS carry
ARG CARRY_FIRST_BUILD
COPY scripts/carry-assets.sh /carry-assets.sh
COPY --from=web /src/dist /out/html
RUN --mount=type=bind,from=previous,target=/previous \
    sh /carry-assets.sh \
      /previous/usr/share/nginx/carry-builds /out/carry-builds \
      /previous/usr/share/nginx/html/assets /out/html/assets \
 && if [ ! -f /previous/usr/share/nginx/carry-builds ] && [ -f /previous/usr/share/nginx/html/radio.wasm ]; then \
      cp -p /previous/usr/share/nginx/html/radio.wasm /out/html/radio.wasm; \
    fi

FROM nginx:1.31.11-alpine@sha256:25a0ee122bb000ec1286aa01f6dd34c8e01fb1a2c730e723398c513093cdc2c8

RUN apk upgrade --no-cache zlib busybox busybox-binsh ssl_client

COPY nginx/nginx.conf /etc/nginx/nginx.conf
COPY nginx/headers.conf /etc/nginx/headers.conf
COPY --from=carry /out/html /usr/share/nginx/html
COPY --from=carry /out/carry-builds /usr/share/nginx/carry-builds

USER 101:101
EXPOSE 8080
