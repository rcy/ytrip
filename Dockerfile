# syntax=docker/dockerfile:1

# ---- build the Go binary ----
FROM golang:1.26-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ytrip .

# ---- runtime ----
FROM alpine:3.22
ARG YTDLP_VERSION=latest

RUN set -eux; \
    apk add --no-cache ca-certificates ffmpeg nodejs python3 tzdata; \
    if [ "$YTDLP_VERSION" = "latest" ]; then \
        url="https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp"; \
    else \
        url="https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp"; \
    fi; \
    wget -qO /usr/local/bin/yt-dlp "$url"; \
    chmod 755 /usr/local/bin/yt-dlp; \
    addgroup -S ytrip; \
    adduser -S -G ytrip -h /data ytrip; \
    mkdir -p /data; \
    chown -R ytrip:ytrip /data

COPY --from=build /out/ytrip /usr/local/bin/ytrip

ENV YTRIP_ADDR=:8080 \
    YTRIP_DATA=/data \
    YTRIP_YTDLP=/usr/local/bin/yt-dlp

USER ytrip
VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/ || exit 1

ENTRYPOINT ["/usr/local/bin/ytrip"]
