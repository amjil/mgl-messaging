package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	busclient "github.com/amjil/mgl-event-bus/pkg/client"
	busconfig "github.com/amjil/mgl-event-bus/pkg/config"
	busoutbox "github.com/amjil/mgl-event-bus/pkg/outbox"

	"mgl-messaging/internal/auth"
	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/config"
	"mgl-messaging/internal/conversation"
	"mgl-messaging/internal/database"
	"mgl-messaging/internal/events"
	"mgl-messaging/internal/httpapi"
	"mgl-messaging/internal/message"
	"mgl-messaging/internal/realtime"
	"mgl-messaging/internal/storageclient"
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

	var (
		bus          *busclient.Client
		outboxStore  *busoutbox.Store
		outboxWorker *busoutbox.Worker
		wg           sync.WaitGroup
	)

	authenticator := auth.NewAuthenticator(pool, auth.AuthenticatorConfig{
		BaseURL:      cfg.AmjilIDBaseURL,
		ClientID:     cfg.AmjilIDClientID,
		ClientSecret: cfg.AmjilIDClientSecret,
		ClientAppMap: cfg.AmjilIDClientAppMap,
		CacheTTL:     cfg.AuthCacheTTL,
		DevMode:      cfg.DevAuthEnabled,
	})
	internalAuth := auth.NewInternalAuthenticator(pool, cfg.InternalServiceTokens)
	hub := realtime.NewHub(
		pool,
		cfg.WSHeartbeat,
		cfg.WSTimeout,
		cfg.WSMaxMsgSize,
		cfg.MaxSendQueue,
		cfg.MaxConnsPerUser,
	)

	if cfg.EventBusEnabled {
		var err error
		bus, err = busclient.Connect(busconfig.Config{
			ServiceName: events.ServiceName,
			URL:         cfg.EventBusEndpoint,
			Username:    cfg.EventBusUser,
			Password:    cfg.EventBusPassword,
			Token:       cfg.EventBusToken,
			TLSCAFile:   cfg.EventBusTLSCA,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("failed to connect mgl-event-bus", "err", err)
			os.Exit(1)
		}

		outboxStore = busoutbox.NewStore(pool)
		outboxWorker, err = busoutbox.NewWorker(pool, bus, busoutbox.WorkerConfig{
			ServiceName: events.ServiceName,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("failed to init outbox worker", "err", err)
			os.Exit(1)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = outboxWorker.Run(ctx)
		}()

		if err := events.RegisterConsumers(ctx, bus, pool, hub, authenticator, logger); err != nil {
			logger.Error("failed to register event bus consumers", "err", err)
			os.Exit(1)
		}
	}

	var notifier events.Notifier
	if outboxWorker != nil {
		notifier = outboxWorker
	}
	// Passing nil outboxStore when EventBusEnabled=false turns Enqueue into a safe no-op.
	eventPub := events.NewOutboxPublisher(outboxStore, notifier)

	authzVerifier := authorization.NewVerifier(cfg.AuthzSecrets, cfg.AuthzRequired, cfg.AuthzMaxTTL)
	convSvc := conversation.NewService(pool, hub, authzVerifier, eventPub, cfg.MaxGroupMembers)

	var storageCli storageclient.Client
	if cfg.StorageInternalURL != "" {
		storageCli = storageclient.NewHTTPClient(storageclient.HTTPClientConfig{
			BaseURL:      cfg.StorageInternalURL,
			ServiceName:  cfg.StorageServiceName,
			ServiceToken: cfg.StorageServiceToken,
		})
	}
	grantSigner := storageclient.NewGrantSigner(cfg.StorageGrantSecret, cfg.StoragePublicURL, cfg.StorageGrantTTL)
	msgSvc := message.NewService(pool, hub, authzVerifier, eventPub, cfg.RecallWindow, storageCli, grantSigner)
	hub.BindMessageService(msgSvc)

	router := httpapi.NewRouter(
		pool,
		authenticator,
		internalAuth,
		convSvc,
		msgSvc,
		hub,
		cfg.AllowedOrigins,
		cfg.HTTPMaxBodyBytes,
	)
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logger.Info("mgl-messaging server started", "addr", cfg.Addr, "event_bus", cfg.EventBusEnabled)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down mgl-messaging...")
	hub.CloseAll(3 * time.Second)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	wg.Wait()
	if bus != nil {
		if err := bus.Close(shutdownCtx); err != nil {
			logger.Warn("event bus close warning", "err", err)
		}
	}
}
