package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"riverqueue.com/riverui"

	"ytrip/internal/rip"
	"ytrip/internal/ytdlp"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ytrip:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr    = flag.String("addr", envOr("YTRIP_ADDR", ":8080"), "HTTP listen address")
		dataDir = flag.String("data", envOr("YTRIP_DATA", "./data"), "data directory for the SQLite DB and media files")
		workers = flag.Int("workers", 2, "number of concurrent download workers")
		//ytdlpFlag = flag.String("yt-dlp", os.Getenv("YTRIP_YTDLP"), "path to the managed yt-dlp binary (default <data>/bin/yt-dlp)")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *workers < 1 {
		return errors.New("-workers must be at least 1")
	}

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	mediaDir := filepath.Join(absData, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		return fmt.Errorf("create media dir: %w", err)
	}

	ytdlpPath := filepath.Join(absData, "bin", "yt-dlp")

	db, err := openDB(filepath.Join(absData, "ytrip.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := migrateRiver(ctx, db); err != nil {
		return err
	}
	if err := initSchema(ctx, db); err != nil {
		return err
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		logger.Warn("ffmpeg not found; yt-dlp needs it to extract MP3s", "err", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		logger.Warn("node not found; yt-dlp uses --js-runtimes node for YouTube extraction", "err", err)
	}

	riverClient, err := newRiverClient(db, ytdlpPath, mediaDir, *workers, logger)
	if err != nil {
		return err
	}
	if err := riverClient.Start(ctx); err != nil {
		return fmt.Errorf("start river: %w", err)
	}
	riverStopped := false
	defer func() {
		if riverStopped {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := riverClient.Stop(stopCtx); err != nil {
			logger.Error("stop river", "err", err)
		}
	}()

	ui, err := newRiverUI(riverClient, logger)
	if err != nil {
		return err
	}
	if err := ui.Start(ctx); err != nil {
		return fmt.Errorf("start river ui: %w", err)
	}

	_, handler, err := newServer(db, riverClient, ui, ytdlpPath, mediaDir, *workers, logger)
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("ytrip listening", "addr", *addr, "data", absData, "media", mediaDir)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown http server", "err", err)
	}
	if err := riverClient.Stop(shutdownCtx); err != nil {
		logger.Error("stop river", "err", err)
	}
	riverStopped = true
	return nil
}

func newRiverClient(db *sql.DB, ytdlpPath, mediaDir string, workerCount int, logger *slog.Logger) (*river.Client[*sql.Tx], error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &rip.Worker{
		DB:       db,
		MediaDir: mediaDir,
		YTDLP:    ytdlpPath,
		Logger:   logger,
	})
	river.AddWorker(workers, &ytdlp.UpdateWorker{
		Path:   ytdlpPath,
		Logger: logger,
	})

	client, err := river.NewClient(riversqlite.New(db), &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: workerCount},
		},
		Workers: workers,
		Logger:  logger,
		// Check for yt-dlp updates every 5 minutes, starting immediately at
		// startup (which bootstraps the initial download if it's missing).
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Minute),
				func() (river.JobArgs, *river.InsertOpts) {
					return ytdlp.UpdateArgs{}, nil
				},
				&river.PeriodicJobOpts{RunOnStart: true},
			),
		},
		// Downloads can take a while; the River default is only 1 minute.
		JobTimeout: 15 * time.Minute,
		// Keep the job history around so old downloads keep their state.
		CancelledJobRetentionPeriod: -1,
		CompletedJobRetentionPeriod: -1,
		DiscardedJobRetentionPeriod: -1,
	})
	if err != nil {
		return nil, fmt.Errorf("create river client: %w", err)
	}
	return client, nil
}

func newRiverUI(client *river.Client[*sql.Tx], logger *slog.Logger) (*riverui.Handler, error) {
	h, err := riverui.NewHandler(&riverui.HandlerOpts{
		Endpoints: riverui.NewEndpoints(client, nil),
		Logger:    logger,
		Prefix:    "/river",
	})
	if err != nil {
		return nil, fmt.Errorf("create river ui: %w", err)
	}
	return h, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
