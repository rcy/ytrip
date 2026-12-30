package main

import (
	"context"
	"database/sql"
	"fmt"
)

// Download is a row in the downloads table joined with its River job state.
type Download struct {
	JobID       int64
	URL         string
	Title       string
	Uploader    string
	Duration    float64
	Filename    string
	FileSize    int64
	Error       string
	CreatedAt   int64
	State       string
	Attempt     int
	MaxAttempts int
}

// Active reports whether the River job is still queued or in progress.
func (d Download) Active() bool {
	switch d.State {
	case "available", "pending", "running", "scheduled", "retryable":
		return true
	}
	return false
}

// Status is the human-readable state shown in the UI.
func (d Download) Status() string {
	switch d.State {
	case "completed":
		return "Done"
	case "running":
		return "Ripping"
	case "retryable":
		return "Retrying"
	case "discarded", "cancelled":
		return "Failed"
	default:
		return "Queued"
	}
}

// StatusClass maps the job state to a CSS class.
func (d Download) StatusClass() string {
	switch d.State {
	case "completed":
		return "done"
	case "running":
		return "running"
	case "retryable":
		return "warn"
	case "discarded", "cancelled":
		return "failed"
	default:
		return "queued"
	}
}

// DisplayTitle falls back to the URL until metadata is known.
func (d Download) DisplayTitle() string {
	if d.Title != "" {
		return d.Title
	}
	return d.URL
}

func listDownloads(ctx context.Context, db *sql.DB) ([]Download, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT d.job_id, d.url, d.title, d.uploader, d.duration, d.filename, d.file_size,
		       d.error, d.created_at,
		       COALESCE(j.state, CASE WHEN d.filename != '' THEN 'completed' ELSE 'available' END),
		       COALESCE(j.attempt, 0),
		       COALESCE(j.max_attempts, 1)
		FROM downloads d
		LEFT JOIN river_job j ON j.id = d.job_id
		ORDER BY d.job_id DESC
		LIMIT 200`)
	if err != nil {
		return nil, fmt.Errorf("query downloads: %w", err)
	}
	defer rows.Close()

	var downloads []Download
	for rows.Next() {
		var d Download
		if err := rows.Scan(
			&d.JobID, &d.URL, &d.Title, &d.Uploader, &d.Duration, &d.Filename, &d.FileSize,
			&d.Error, &d.CreatedAt, &d.State, &d.Attempt, &d.MaxAttempts,
		); err != nil {
			return nil, fmt.Errorf("scan download: %w", err)
		}
		downloads = append(downloads, d)
	}
	return downloads, rows.Err()
}
