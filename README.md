# ytrip

Paste a YouTube (or any yt-dlp-supported) URL, or search YouTube and pick a match, to get an MP3 on disk. Jobs run through [River](https://riverqueue.com) backed by SQLite, so downloads are queued, deduplicated while active, retried on transient errors, and survive restarts.

## Requirements

- Go 1.26+ (older Go installations with `GOTOOLCHAIN=auto` will fetch the pinned toolchain automatically)
- `ffmpeg` on `PATH` (yt-dlp uses it to extract/convert the MP3)
- Node.js on `PATH` (yt-dlp is invoked with `--js-runtimes node` for YouTube extraction)
- Python 3 on `PATH` (needed to run the official yt-dlp zipapp)

yt-dlp itself is managed by the app: it lives at `<data>/bin/yt-dlp`. A periodic `update_ytdlp` River job runs immediately at startup and then every 5 minutes: if the binary is missing it downloads the latest release there; if it exists it runs `yt-dlp --update-to nightly`. Use `-yt-dlp`/`YTRIP_YTDLP` to point at a different path.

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

The image bundles the app, `ffmpeg`, Node.js and Python 3, and stores everything (including the managed `yt-dlp`) under `/data`. yt-dlp is not baked into the image; it is installed into the `/data` volume on first start, so mount a volume to keep it across runs.

```sh
docker build -t ytrip .
docker run --rm -p 8080:8080 -v ytrip-data:/data ytrip
```

Pass app flags as container arguments, e.g. `docker run ... ytrip -workers 4`.

## Flags

| Flag       | Env            | Default    | Description                                  |
|------------|----------------|------------|----------------------------------------------|
| `-addr`    | `YTRIP_ADDR`   | `:8080`    | HTTP listen address                          |
| `-data`    | `YTRIP_DATA`   | `./data`   | Data dir (SQLite DB + `media/` MP3 files)    |
| `-workers` |                | `2`        | Concurrent download workers                  |
| `-yt-dlp`  | `YTRIP_YTDLP`  | `<data>/bin/yt-dlp` | path of the managed yt-dlp binary     |

## How it works

- `data/ytrip.db` — SQLite database holding River's tables plus a `downloads` table with metadata for each rip (title, uploader, duration, filename, size, error).
- `data/media/` — extracted MP3s, named `<title> [<video id>].mp3`.
- `data/bin/yt-dlp` — the managed yt-dlp binary.
- `GET /search?q=...` — metadata-only YouTube search (`yt-dlp --flat-playlist "ytsearch10:<q>"`), returning HTML match rows with a one-click "Rip to MP3" button. Matches over 8 minutes (or with unknown length) are shown disabled.
- `POST /jobs` — inserts a `rip` River job and a matching `downloads` row in one transaction. `river.UniqueOpts` skips URLs that are already queued/running. Workers run `yt-dlp --no-playlist --js-runtimes node -x --audio-format mp3 --audio-quality 0 --embed-metadata`, then record the file and metadata. Videos longer than 8 minutes (or with unknown duration/live streams) are rejected before downloading and the job is cancelled without retries.
- `GET /partials/downloads` — HTML fragment the page polls while jobs are active.
- `update_ytdlp` periodic job — runs at startup and every 5 minutes; installs the latest yt-dlp release if the binary is missing, otherwise updates it to the nightly build (`yt-dlp --update-to nightly`). At most one update job is active at a time.
- `GET /download/{jobID}` — streams the stored MP3; add `?dl=1` to force a download.
- `GET /river/` — the embedded [River UI](https://github.com/riverqueue/riverui) for inspecting, retrying, and cancelling jobs.

## Notes

Download only content you have the right to download (your own uploads, public-domain material, or content whose license permits it), and respect YouTube's terms of service.
