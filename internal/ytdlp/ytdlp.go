// Package ytdlp manages the yt-dlp binary: a periodic River job installs the
// latest release when it is missing, or updates an existing binary to the
// nightly build.
package ytdlp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"ytrip/internal/jobstate"
)

const (
	kind = "update_ytdlp"

	latestURL     = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp"
	nightlyTarget = "nightly"

	maxDownloadSize = 200 << 20
)

// UpdateArgs is the River job payload for installing or updating the managed
// yt-dlp binary. It takes no arguments.
type UpdateArgs struct{}

func (UpdateArgs) Kind() string { return kind }

// InsertOpts ensures at most one update job is queued or running at a time.
func (UpdateArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: jobstate.ActiveStates(),
		},
	}
}

// UpdateWorker installs the latest yt-dlp release if the binary is missing, or
// updates an existing binary to the nightly build.
type UpdateWorker struct {
	river.WorkerDefaults[UpdateArgs]

	Path   string
	Logger *slog.Logger
}

func (w *UpdateWorker) Work(ctx context.Context, job *river.Job[UpdateArgs]) error {
	logger := w.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("job_id", job.ID, "attempt", job.Attempt)

	version, err := w.update(ctx)
	if err != nil {
		msg := truncate(err.Error(), 1200)
		logger.Error("yt-dlp update failed", "path", w.Path, "err", msg)
		return errors.New(msg)
	}
	logger.Info("yt-dlp ready", "path", w.Path, "version", version)
	return nil
}

func (w *UpdateWorker) update(ctx context.Context) (string, error) {
	info, statErr := os.Stat(w.Path)
	switch {
	case statErr == nil:
		if info.IsDir() {
			return "", fmt.Errorf("yt-dlp path %s is a directory", w.Path)
		}
		return updateNightly(ctx, w.Path)
	case errors.Is(statErr, os.ErrNotExist):
		if err := installLatest(ctx, w.Path); err != nil {
			return "", err
		}
		version, err := version(ctx, w.Path)
		if err != nil {
			return "", fmt.Errorf("installed yt-dlp but could not run it: %w", err)
		}
		return version, nil
	default:
		return "", fmt.Errorf("check yt-dlp at %s: %w", w.Path, statErr)
	}
}

// updateNightly uses yt-dlp's built-in self-updater to move the existing binary
// to the nightly channel.
func updateNightly(ctx context.Context, path string) (string, error) {
	cmd := exec.CommandContext(ctx, path, "--update-to", nightlyTarget)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		msg := truncate(strings.TrimSpace(out.String()), 1000)
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("yt-dlp --update-to %s: %s", nightlyTarget, msg)
	}
	return version(ctx, path)
}

// installLatest downloads the latest yt-dlp release into path atomically and
// verifies that it runs before replacing anything.
func installLatest(ctx context.Context, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create yt-dlp directory: %w", err)
	}

	dlCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, latestURL, nil)
	if err != nil {
		return fmt.Errorf("create yt-dlp request: %w", err)
	}
	req.Header.Set("User-Agent", "ytrip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download yt-dlp: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download yt-dlp: unexpected HTTP %s", resp.Status)
	}

	tmp, err := os.CreateTemp(dir, ".yt-dlp-*")
	if err != nil {
		return fmt.Errorf("create temp file for yt-dlp: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	n, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, maxDownloadSize+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		return fmt.Errorf("download yt-dlp: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("write yt-dlp: %w", closeErr)
	}
	if n > maxDownloadSize {
		return fmt.Errorf("downloaded yt-dlp is too large (>%d MB)", maxDownloadSize>>20)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return fmt.Errorf("chmod yt-dlp: %w", err)
	}
	if _, err := version(dlCtx, tmpPath); err != nil {
		return fmt.Errorf("downloaded yt-dlp is not runnable: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("install yt-dlp: %w", err)
	}
	return nil
}

func version(ctx context.Context, path string) (string, error) {
	cmd := exec.CommandContext(ctx, path, "--version")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		msg := truncate(strings.TrimSpace(stderr.String()), 500)
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("yt-dlp --version: %s", msg)
	}
	ver := strings.TrimSpace(stdout.String())
	if ver == "" {
		return "", errors.New("yt-dlp --version printed nothing")
	}
	return ver, nil
}

func truncate(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return "…" + string(r[len(r)-maxRunes:])
}
