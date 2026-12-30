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

# yt-dlp is not baked into the image: the app installs it into /data/bin/yt-dlp
# on first start (or via the "Update to nightly" button). Python 3 is required
# to run the yt-dlp zipapp.
RUN set -eux; \
    apk add --no-cache ca-certificates ffmpeg nodejs python3 tzdata; \
    addgroup -S ytrip; \
    adduser -S -G ytrip -h /data ytrip; \
    mkdir -p /data; \
    chown -R ytrip:ytrip /data

COPY --from=build /out/ytrip /usr/local/bin/ytrip

ENV YTRIP_ADDR=:8080 \
    YTRIP_DATA=/data

USER ytrip
VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/ || exit 1

ENTRYPOINT ["/usr/local/bin/ytrip"]
