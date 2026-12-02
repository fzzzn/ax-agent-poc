# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
ARG AX_VERSION=v0.4.0-rc.2
ARG TARGETARCH=amd64
WORKDIR /src

RUN set -eux; \
    curl -fsSL -o /tmp/ax.tar.gz "https://github.com/google/ax/releases/download/${AX_VERSION}/ax_linux_${TARGETARCH}.tar.gz"; \
    curl -fsSL -o /tmp/checksums.txt "https://github.com/google/ax/releases/download/${AX_VERSION}/checksums.txt"; \
    grep "  ax_linux_${TARGETARCH}.tar.gz$" /tmp/checksums.txt | sed "s|ax_linux_${TARGETARCH}.tar.gz|/tmp/ax.tar.gz|" | sha256sum -c -; \
    tar -C /usr/local/bin -xzf /tmp/ax.tar.gz ax; \
    chmod 755 /usr/local/bin/ax; \
    rm -f /tmp/ax.tar.gz /tmp/checksums.txt

COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ax-agent ./cmd/server

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tar \
    && adduser -D -u 1000 agentforge \
    && mkdir -p /data \
    && chown -R agentforge:agentforge /data

COPY --from=build /usr/local/bin/ax /usr/local/bin/ax
COPY --from=build /ax-agent /usr/local/bin/ax-agent

USER agentforge
ENV ADDR=:8090 \
    DATA_DIR=/data \
    LOG_FORMAT=json
VOLUME ["/data"]
EXPOSE 8090
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8090/healthz >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/ax-agent"]
