# ytrip

Paste a YouTube (or any yt-dlp-supported) URL into a local web page and get an MP3 on disk. Jobs run through [River](https://riverqueue.com) backed by SQLite, so downloads are queued, deduplicated while active, retried on transient errors, and survive restarts.

## Requirements

- Go 1.26+ (older Go installations with `GOTOOLCHAIN=auto` will fetch the pinned toolchain automatically)
- [`yt-dlp`](https://github.com/yt-dlp/yt-dlp) at `bin/yt-dlp` (run `make -C bin yt-dlp` to download it, or point `-yt-dlp`/`YTRIP_YTDLP` elsewhere)
- `ffmpeg` on `PATH` (yt-dlp uses it to extract/convert the MP3)
- Node.js on `PATH` (yt-dlp is invoked with `--js-runtimes node` for YouTube extraction)

## Run

```sh
go run .
# then open http://localhost:8080
```

Or build a binary:

```sh
go build -o ytrip . && ./ytrip
```

## Docker

The image bundles the app, `yt-dlp`, `ffmpeg`, Node.js and Python 3, and stores everything under `/data`.

```sh
docker build -t ytrip .
docker run --rm -p 8080:8080 -v ytrip-data:/data ytrip
```

Override the yt-dlp release with `--build-arg YTDLP_VERSION=2026.01.01` if you want to pin it. Pass app flags as container arguments, e.g. `docker run ... ytrip -workers 4`.

## Flags

| Flag       | Env            | Default    | Description                                  |
|------------|----------------|------------|----------------------------------------------|
| `-addr`    | `YTRIP_ADDR`   | `:8080`    | HTTP listen address                          |
| `-data`    | `YTRIP_DATA`   | `./data`   | Data dir (SQLite DB + `media/` MP3 files)    |
| `-workers` |                | `2`        | Concurrent download workers                  |
| `-yt-dlp`  | `YTRIP_YTDLP`  | `bin/yt-dlp` | yt-dlp binary path                         |

## How it works

- `data/ytrip.db` — SQLite database holding River's tables plus a `downloads` table with metadata for each rip (title, uploader, duration, filename, size, error).
- `data/media/` — extracted MP3s, named `<title> [<video id>].mp3`.
- `POST /jobs` — inserts a `rip` River job and a matching `downloads` row in one transaction. `river.UniqueOpts` skips URLs that are already queued/running. Workers run `yt-dlp --no-playlist --js-runtimes node -x --audio-format mp3 --audio-quality 0 --embed-metadata`, then record the file and metadata.
- `GET /partials/downloads` — HTML fragment the page polls while jobs are active.
- `GET /download/{jobID}` — streams the stored MP3; add `?dl=1` to force a download.
- `GET /river/` — the embedded [River UI](https://github.com/riverqueue/riverui) for inspecting, retrying, and cancelling jobs.

## Notes

Download only content you have the right to download (your own uploads, public-domain material, or content whose license permits it), and respect YouTube's terms of service.
