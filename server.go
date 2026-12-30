package main

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"ytrip/internal/rip"
)

//go:embed templates/*.html
var templateFS embed.FS

type Server struct {
	db          *sql.DB
	river       *river.Client[*sql.Tx]
	mediaDir    string
	ytdlpPath   string
	workerCount int
	logger      *slog.Logger
	tmpl        *template.Template
}

type searchData struct {
	Query   string
	Results []rip.SearchResult
	Error   string
}

type pageData struct {
	Downloads   []Download
	HasActive   bool
	Notice      string
	NoticeClass string
	MediaDir    string
	WorkerCount int
}

func newServer(db *sql.DB, riverClient *river.Client[*sql.Tx], riverUI http.Handler, ytdlpPath, mediaDir string, workerCount int, logger *slog.Logger) (*Server, http.Handler, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"fmtDuration": fmtDuration,
		"fmtSize":     fmtSize,
		"fmtTime":     fmtTime,
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, nil, fmt.Errorf("parse templates: %w", err)
	}

	s := &Server{
		db:          db,
		river:       riverClient,
		mediaDir:    mediaDir,
		ytdlpPath:   ytdlpPath,
		workerCount: workerCount,
		logger:      logger,
		tmpl:        tmpl,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /jobs", s.handleCreateJob)
	mux.HandleFunc("GET /search", s.handleSearch)
	mux.HandleFunc("GET /partials/downloads", s.handleDownloadsPartial)
	mux.HandleFunc("GET /download/{id}", s.handleDownload)
	if riverUI != nil {
		mux.Handle("/river/", riverUI)
	}
	return s, mux, nil
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := s.loadPageData(r.Context(), r.URL.Query().Get("notice"))
	if err != nil {
		s.logger.Error("load downloads", "err", err)
		http.Error(w, "failed to load downloads", http.StatusInternalServerError)
		return
	}
	s.render(w, "index", data)
}

func (s *Server) handleDownloadsPartial(w http.ResponseWriter, r *http.Request) {
	data, err := s.loadPageData(r.Context(), "")
	if err != nil {
		s.logger.Error("load downloads", "err", err)
		http.Error(w, "failed to load downloads", http.StatusInternalServerError)
		return
	}
	s.render(w, "download_rows", data)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 200 {
		s.render(w, "search_results", searchData{Error: "Enter a search query."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	results, err := rip.Search(ctx, s.ytdlpPath, q, 10)
	if err != nil {
		s.logger.Error("youtube search", "q", q, "err", err)
		s.render(w, "search_results", searchData{Query: q, Error: "Search failed. Check that yt-dlp is installed and try again."})
		return
	}
	s.render(w, "search_results", searchData{Query: q, Results: results})
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.redirectNotice(w, r, "invalid")
		return
	}
	target, ok := parseTargetURL(r.PostFormValue("url"))
	if !ok {
		s.redirectNotice(w, r, "invalid")
		return
	}

	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.logger.Error("begin tx", "err", err)
		s.redirectNotice(w, r, "unavailable")
		return
	}
	defer tx.Rollback()

	res, err := s.river.InsertTx(ctx, tx, rip.Args{URL: target}, nil)
	if err != nil {
		s.logger.Error("insert job", "url", target, "err", err)
		s.redirectNotice(w, r, "unavailable")
		return
	}

	notice := "queued"
	if res.UniqueSkippedAsDuplicate {
		notice = "duplicate"
	} else {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO downloads (job_id, url, created_at, updated_at) VALUES (?, ?, ?, ?)`,
			res.Job.ID, target, now, now,
		); err != nil {
			s.logger.Error("insert download", "url", target, "err", err)
			s.redirectNotice(w, r, "unavailable")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		s.logger.Error("commit job", "url", target, "err", err)
		s.redirectNotice(w, r, "unavailable")
		return
	}

	s.logger.Info("queued rip", "job_id", res.Job.ID, "url", target, "duplicate", res.UniqueSkippedAsDuplicate)
	s.redirectNotice(w, r, notice)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var filename, title string
	err = s.db.QueryRowContext(r.Context(),
		`SELECT filename, title FROM downloads WHERE job_id = ?`, id,
	).Scan(&filename, &title)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && filename == "") {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.logger.Error("lookup download", "job_id", id, "err", err)
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return
	}

	name := filepath.Base(filename)
	f, err := os.Open(filepath.Join(s.mediaDir, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}

	if r.URL.Query().Get("dl") != "" {
		dlName := name
		if title != "" {
			dlName = title + ".mp3"
		}
		if cd := mime.FormatMediaType("attachment", map[string]string{"filename": dlName}); cd != "" {
			w.Header().Set("Content-Disposition", cd)
		}
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (s *Server) loadPageData(ctx context.Context, notice string) (pageData, error) {
	downloads, err := listDownloads(ctx, s.db)
	if err != nil {
		return pageData{}, err
	}
	data := pageData{
		Downloads:   downloads,
		MediaDir:    s.mediaDir,
		WorkerCount: s.workerCount,
	}
	for _, d := range downloads {
		if d.Active() {
			data.HasActive = true
			break
		}
	}

	switch notice {
	case "queued":
		data.Notice, data.NoticeClass = "Queued. It'll start ripping in a moment.", "ok"
	case "duplicate":
		data.Notice, data.NoticeClass = "That URL is already queued or in progress.", "warn"
	case "invalid":
		data.Notice, data.NoticeClass = "That doesn't look like a valid http(s) URL.", "error"
	case "unavailable":
		data.Notice, data.NoticeClass = "Couldn't queue that job. Check the logs.", "error"
	}
	return data, nil
}

func (s *Server) redirectNotice(w http.ResponseWriter, r *http.Request, notice string) {
	http.Redirect(w, r, "/?notice="+notice, http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		s.logger.Error("render template", "name", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

func parseTargetURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return u.String(), true
}

func fmtDuration(sec float64) string {
	total := int(sec + 0.5)
	if total <= 0 {
		return ""
	}
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func fmtSize(n int64) string {
	if n <= 0 {
		return ""
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func fmtTime(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).Format("Jan 2, 3:04 PM")
}
