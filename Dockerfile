# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/p2psearch ./cmd/p2psearch

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 app
WORKDIR /app
COPY --from=builder /out/p2psearch /app/p2psearch
COPY config.example.yaml /app/config.example.yaml
RUN cp /app/config.example.yaml /app/config.yaml && chown app:app /app/config.yaml
USER app
ENV HTTP_ADDR=:8080 \
    CONFIG_PATH=/app/config.yaml \
    GOED2K_KAD=1 \
    GOED2K_UPNP=0 \
    GOED2K_NO_STATE=1
EXPOSE 8080 4661 4662/udp
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/health >/dev/null 2>&1 || exit 1
ENTRYPOINT ["/app/p2psearch"]
