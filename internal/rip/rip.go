// Package rip implements the River job that downloads a URL with yt-dlp and
// extracts an MP3 into the media directory.
package rip

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"ytrip/internal/jobstate"
)

const (
	kind           = "rip"
	metaLinePrefix = "ytrip-meta\t"
	fileLinePrefix = "ytrip-file\t"

	maxDurationSeconds = 8 * 60
)

// rejectError marks a permanent rejection (e.g. video too long). Jobs that fail
// with one are cancelled instead of retried.
type rejectError struct {
	msg string
}

func (e *rejectError) Error() string { return e.msg }

// SearchResult is a single match from a YouTube search.
type SearchResult struct {
	ID       string
	URL      string
	Title    string
	Uploader string
	Duration float64
}

// CanRip reports whether the result is within the duration limit and has a
// known duration.
func (r SearchResult) CanRip() bool {
	return r.Duration > 0 && r.Duration <= maxDurationSeconds
}

// Search runs a YouTube search with yt-dlp and returns up to limit matches.
// It only fetches search metadata, not the videos themselves.
func Search(ctx context.Context, ytdlpPath, query string, limit int) ([]SearchResult, error) {
	if _, err := os.Stat(ytdlpPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("yt-dlp is not installed at %s yet", ytdlpPath)
		}
		return nil, fmt.Errorf("check yt-dlp: %w", err)
	}

	cmd := exec.CommandContext(ctx, ytdlpPath,
		"--flat-playlist",
		"--no-warnings",
		"--js-runtimes", "node",
		"--print", "%(id)j\t%(title)j\t%(url)j\t%(uploader)j\t%(duration)j",
		fmt.Sprintf("ytsearch%d:%s", limit, query),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("yt-dlp search failed: %s", msg)
	}

	var results []SearchResult
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		res := SearchResult{
			ID:       decodeJSONString(fields[0]),
			Title:    decodeJSONString(fields[1]),
			URL:      decodeJSONString(fields[2]),
			Uploader: decodeJSONString(fields[3]),
			Duration: decodeJSONFloat(fields[4]),
		}
		if res.URL == "" && res.ID != "" {
			res.URL = "https://www.youtube.com/watch?v=" + res.ID
		}
		if res.Title == "" || res.URL == "" {
			continue
		}
		results = append(results, res)
	}
	return results, nil
}

// Args is the River job payload: just the URL to rip.
type Args struct {
	URL string `json:"url"`
}

func (Args) Kind() string { return kind }

// InsertOpts deduplicates URLs that are already queued or running. Retries use
// River's default retry policy and max attempts.
func (Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: jobstate.ActiveStates(),
		},
	}
}

// Worker downloads a URL with yt-dlp and extracts an MP3 into MediaDir.
type Worker struct {
	river.WorkerDefaults[Args]

	DB       *sql.DB
	MediaDir string
	YTDLP    string
	Logger   *slog.Logger
}

type result struct {
	Title    string
	Uploader string
	Duration float64
	Filename string
	Size     int64
}

func (w *Worker) Work(ctx context.Context, job *river.Job[Args]) error {
	logger := w.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("job_id", job.ID, "attempt", job.Attempt)

	res, err := w.rip(ctx, job.Args.URL)
	if err != nil {
		msg := truncate(err.Error(), 1200)
		if _, dbErr := w.DB.ExecContext(ctx,
			`UPDATE downloads SET error = ?, updated_at = ? WHERE job_id = ?`,
			msg, time.Now().Unix(), job.ID,
		); dbErr != nil {
			logger.Error("record failure", "err", dbErr)
		}
		logger.Error("rip failed", "url", job.Args.URL, "err", msg)
		if isReject(err) {
			return river.JobCancel(errors.New(msg))
		}
		return errors.New(msg)
	}

	if err := w.recordSuccess(ctx, job.ID, res); err != nil {
		logger.Error("record success", "err", err)
		return err
	}

	logger.Info("ripped", "url", job.Args.URL, "file", res.Filename, "bytes", res.Size, "title", res.Title)
	return nil
}

func (w *Worker) recordSuccess(ctx context.Context, jobID int64, res *result) error {
	out, err := w.DB.ExecContext(ctx,
		`UPDATE downloads
		 SET title = ?, uploader = ?, duration = ?, filename = ?, file_size = ?, error = '', updated_at = ?
		 WHERE job_id = ?`,
		res.Title, res.Uploader, res.Duration, res.Filename, res.Size, time.Now().Unix(), jobID,
	)
	if err != nil {
		return fmt.Errorf("update download %d: %w", jobID, err)
	}
	n, err := out.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("download row for job %d not found", jobID)
	}
	return nil
}

// rip checks the video metadata (rejecting anything over the length limit),
// downloads the audio, and returns its metadata and final file info.
func (w *Worker) rip(ctx context.Context, target string) (*result, error) {
	if _, err := os.Stat(w.YTDLP); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("yt-dlp is not installed at %s yet; run the yt-dlp update job to install it", w.YTDLP)
		}
		return nil, fmt.Errorf("check yt-dlp: %w", err)
	}

	res, err := w.probe(ctx, target)
	if err != nil {
		return nil, err
	}

	outputPath, err := w.download(ctx, target)
	if err != nil {
		return nil, err
	}

	abs, err := filepath.Abs(outputPath)
	if err != nil {
		return nil, fmt.Errorf("resolve output path: %w", err)
	}
	rel, err := filepath.Rel(w.MediaDir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("yt-dlp wrote outside the media directory: %s", abs)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("stat output file: %w", err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("output path is a directory: %s", abs)
	}

	res.Filename = filepath.Base(abs)
	res.Size = st.Size()
	return res, nil
}

// probe fetches the video metadata without downloading and enforces the
// duration limit.
func (w *Worker) probe(ctx context.Context, target string) (*result, error) {
	cmd := exec.CommandContext(ctx, w.YTDLP,
		"--no-playlist",
		"--no-progress",
		"--skip-download",
		"--js-runtimes", "node",
		"--print", metaLinePrefix+"%(title)j\t%(uploader)j\t%(duration)j",
		target,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("yt-dlp failed: %s", msg)
	}

	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, metaLinePrefix) {
			continue
		}
		res := &result{}
		res.Title, res.Uploader, res.Duration = parseMetaLine(line)
		if res.Duration <= 0 {
			return nil, &rejectError{msg: "video duration is unknown or it is a live stream; refusing to download"}
		}
		if res.Duration > maxDurationSeconds {
			return nil, &rejectError{msg: fmt.Sprintf("video is too long: %s (limit is %s)",
				formatDuration(res.Duration), formatDuration(maxDurationSeconds))}
		}
		return res, nil
	}
	return nil, errors.New("yt-dlp did not report video metadata")
}

// download runs yt-dlp to extract the MP3 and returns the final output path.
func (w *Worker) download(ctx context.Context, target string) (string, error) {
	outputTemplate := filepath.Join(w.MediaDir, "%(title).120s [%(id)s].%(ext)s")
	cmd := exec.CommandContext(ctx, w.YTDLP,
		"--no-playlist",
		"--no-progress",
		"--no-simulate",
		"--js-runtimes", "node",
		"-x",
		"--audio-format", "mp3",
		"--audio-quality", "0",
		"--embed-metadata",
		"-o", outputTemplate,
		"--print", "after_move:"+fileLinePrefix+"%(filepath)s",
		target,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("yt-dlp failed: %s", msg)
	}

	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, fileLinePrefix) {
			continue
		}
		if p := strings.TrimSpace(strings.TrimPrefix(line, fileLinePrefix)); p != "" {
			return p, nil
		}
	}
	return "", errors.New("yt-dlp finished but did not report an output file")
}

func parseMetaLine(line string) (title, uploader string, duration float64) {
	fields := strings.Split(strings.TrimPrefix(line, metaLinePrefix), "\t")
	if len(fields) < 3 {
		return "", "", 0
	}
	return decodeJSONString(fields[0]), decodeJSONString(fields[1]), decodeJSONFloat(fields[2])
}

func isReject(err error) bool {
	var reject *rejectError
	return errors.As(err, &reject)
}

func formatDuration(seconds float64) string {
	total := int(seconds + 0.5)
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

func decodeJSONString(tok string) string {
	var s string
	if err := json.Unmarshal([]byte(tok), &s); err == nil {
		return s
	}
	if tok == "" || tok == "NA" || tok == "null" {
		return ""
	}
	return tok
}

func decodeJSONFloat(tok string) float64 {
	var f float64
	if err := json.Unmarshal([]byte(tok), &f); err == nil {
		return f
	}
	if f, err := strconv.ParseFloat(tok, 64); err == nil {
		return f
	}
	return 0
}

func truncate(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return "…" + string(r[len(r)-maxRunes:])
}
