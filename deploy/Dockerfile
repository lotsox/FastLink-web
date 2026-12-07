# syntax=docker/dockerfile:1
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /out/flapp-web .

FROM alpine:3.20
ARG MIHOMO_VER=v1.19.34
ARG TARGETARCH=amd64
RUN apk add --no-cache ca-certificates curl tzdata bash \
 && set -eux; \
    for u in \
      "https://github.com/MetaCubeX/mihomo/releases/download/${MIHOMO_VER}/mihomo-linux-${TARGETARCH}-compatible-${MIHOMO_VER}.gz" \
      "https://ghproxy.net/https://github.com/MetaCubeX/mihomo/releases/download/${MIHOMO_VER}/mihomo-linux-${TARGETARCH}-compatible-${MIHOMO_VER}.gz" \
      "https://gh-proxy.com/https://github.com/MetaCubeX/mihomo/releases/download/${MIHOMO_VER}/mihomo-linux-${TARGETARCH}-compatible-${MIHOMO_VER}.gz" ; do \
      if curl -fL --retry 2 --connect-timeout 15 -o /tmp/m.gz "$u"; then break; fi; \
    done; \
    gunzip -c /tmp/m.gz > /usr/local/bin/mihomo; \
    chmod 0755 /usr/local/bin/mihomo; \
    rm -f /tmp/m.gz

COPY --from=build /out/flapp-web /usr/local/bin/flapp-web

WORKDIR /data
EXPOSE 8080 7890 7891
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/flapp-web"]
CMD ["-addr", "0.0.0.0:8080", "-data", "/data", "-core", "/usr/local/bin/mihomo"]
