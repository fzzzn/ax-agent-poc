# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ax-agent ./cmd/server

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tar kubectl

# The ax CLI is deliberately not baked in: the image expects `ax` on PATH, either
# mounted from the host or added in a derived layer, for example:
#   COPY --from=ghcr.io/google/ax/ax:latest /usr/local/bin/ax /usr/local/bin/ax
# Without it, jobs fail at RunTask and their credits are refunded.
COPY --from=build /ax-agent /usr/local/bin/ax-agent

ENV ADDR=:8090 \
    DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/ax-agent"]
