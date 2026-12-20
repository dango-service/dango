# Multi-stage Docker build for Dango Daemon
FROM golang:1.27-alpine3.24 AS builder

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app

# Copy repository (including vendor directory)
COPY . .

ARG VERSION=0.1.0
RUN CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /bin/dango ./cmd/dango

# Minimal production runtime image
FROM alpine:3.24

RUN apk add --no-cache ca-certificates tzdata && \
    mkdir -p /data/cache/posters /data/mappings

WORKDIR /app
COPY --from=builder /bin/dango /app/dango

VOLUME ["/data"]
EXPOSE 8787

ENV DANGO_PORT=8787 \
    DANGO_DB_PATH=/data/dango.db \
    DANGO_DATA_DIR=/data

ENTRYPOINT ["/app/dango"]
