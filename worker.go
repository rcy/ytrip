package main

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
	"github.com/riverqueue/river/rivertype"
)

const (
	ripKind        = "rip"
	metaLinePrefix = "ytrip-meta\t"
	fileLinePrefix = "ytrip-file\t"
)

// RipArgs is the River job payload: just the URL to rip.
type RipArgs struct {
	URL string `json:"url"`
}

func (RipArgs) Kind() string { return ripKind }

// InsertOpts deduplicates URLs that are already queued or running. Retries use
// River's default retry policy and max attempts.
func (RipArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateScheduled,
				rivertype.JobStateRetryable,
			},
		},
	}
}

// RipWorker downloads a URL with yt-dlp and extracts an MP3 into MediaDir.
type RipWorker struct {
	river.WorkerDefaults[RipArgs]

	DB       *sql.DB
	MediaDir string
	YTDLP    string
	Logger   *slog.Logger
}

type ripResult struct {
	Title    string
	Uploader string
	Duration float64
	Path     string
	Filename string
	Size     int64
}

func (w *RipWorker) Work(ctx context.Context, job *river.Job[RipArgs]) error {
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
		return errors.New(msg)
	}

	if err := w.recordSuccess(ctx, job.ID, res); err != nil {
		logger.Error("record success", "err", err)
		return err
	}

	logger.Info("ripped", "url", job.Args.URL, "file", res.Filename, "bytes", res.Size, "title", res.Title)
	return nil
}

func (w *RipWorker) recordSuccess(ctx context.Context, jobID int64, res *ripResult) error {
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

// rip runs yt-dlp and parses the final filepath and metadata from its output.
func (w *RipWorker) rip(ctx context.Context, target string) (*ripResult, error) {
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
		"--print", "before_dl:"+metaLinePrefix+"%(title)j\t%(uploader)j\t%(duration)j",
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
		return nil, fmt.Errorf("yt-dlp failed: %s", msg)
	}

	res := &ripResult{}
	foundFile := false
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, metaLinePrefix):
			fields := strings.Split(strings.TrimPrefix(line, metaLinePrefix), "\t")
			if len(fields) >= 3 {
				res.Title = decodeJSONString(fields[0])
				res.Uploader = decodeJSONString(fields[1])
				res.Duration = decodeJSONFloat(fields[2])
			}
		case strings.HasPrefix(line, fileLinePrefix):
			res.Path = strings.TrimSpace(strings.TrimPrefix(line, fileLinePrefix))
			foundFile = true
		}
	}
	if !foundFile || res.Path == "" {
		return nil, errors.New("yt-dlp finished but did not report an output file")
	}

	abs, err := filepath.Abs(res.Path)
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
