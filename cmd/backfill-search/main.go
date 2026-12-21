package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mgl-messaging/internal/config"
	"mgl-messaging/internal/database"
	"mgl-messaging/internal/message"
)

func main() {
	cfg := config.Load()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := database.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to connect postgresql", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	svc := message.NewService(pool, nil, nil, nil, 0, nil, nil)
	start := time.Now()
	updated, err := svc.BackfillSearchText(ctx)
	if err != nil {
		logger.Error("search_text backfill failed", "err", err, "updated", updated)
		os.Exit(1)
	}
	logger.Info("search_text backfill completed", "updated", updated, "elapsed", time.Since(start).String())
}
