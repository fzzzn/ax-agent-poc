# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ax-agent ./cmd/server

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tar \
    && adduser -D -u 1000 agentforge \
    && mkdir -p /data \
    && chown -R agentforge:agentforge /data

# Copy the static `ax` CLI into the build context before building:
#   cp ~/.local/bin/ax bin/ax
COPY --chmod=755 bin/ax /usr/local/bin/ax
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
