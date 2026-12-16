package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mgl-messaging/internal/auth"
	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/config"
	"mgl-messaging/internal/conversation"
	"mgl-messaging/internal/database"
	"mgl-messaging/internal/eventbus"
	"mgl-messaging/internal/httpapi"
	"mgl-messaging/internal/message"
	"mgl-messaging/internal/outbox"
	"mgl-messaging/internal/realtime"
	"mgl-messaging/internal/storageclient"
)

func main() {
	cfg := config.Load()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := database.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("failed to connect postgresql", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	var pub eventbus.Publisher = eventbus.NoopPublisher{}
	if cfg.EventBusEnabled {
		natsPub, err := eventbus.NewNATSPublisher(cfg.EventBusEndpoint, cfg.EventBusSubject)
		if err != nil {
			slog.Error("failed to connect mgl-event-bus", "err", err)
			os.Exit(1)
		}
		pub = natsPub
	}
	defer pub.Close()

	authenticator := auth.NewAuthenticator(pool, auth.AuthenticatorConfig{
		BaseURL:      cfg.AmjilIDBaseURL,
		ClientID:     cfg.AmjilIDClientID,
		ClientSecret: cfg.AmjilIDClientSecret,
		ClientAppMap: cfg.AmjilIDClientAppMap,
		CacheTTL:     cfg.AuthCacheTTL,
		DevMode:      cfg.DevAuthEnabled,
	})
	hub := realtime.NewHub(
		pool,
		cfg.WSHeartbeat,
		cfg.WSTimeout,
		cfg.WSMaxMsgSize,
		cfg.MaxSendQueue,
		cfg.MaxConnsPerUser,
	)
	authzVerifier := authorization.NewVerifier(cfg.AuthzSecrets, cfg.AuthzRequired, cfg.AuthzMaxTTL)
	convSvc := conversation.NewService(pool, hub, authzVerifier, cfg.MaxGroupMembers)

	var storageCli storageclient.Client
	if cfg.StorageInternalURL != "" {
		storageCli = storageclient.NewHTTPClient(storageclient.HTTPClientConfig{
			BaseURL:      cfg.StorageInternalURL,
			ServiceName:  cfg.StorageServiceName,
			ServiceToken: cfg.StorageServiceToken,
		})
	}
	grantSigner := storageclient.NewGrantSigner(cfg.StorageGrantSecret, cfg.StoragePublicURL, cfg.StorageGrantTTL)
	msgSvc := message.NewService(pool, hub, authzVerifier, cfg.RecallWindow, storageCli, grantSigner)
	hub.BindMessageService(msgSvc)

	// Start background Outbox publisher.
	outboxWorker := outbox.NewWorker(pool, pub, 500*time.Millisecond)
	go outboxWorker.Run(ctx)

	router := httpapi.NewRouter(
		pool,
		authenticator,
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
	}

	go func() {
		slog.Info("mgl-messaging server started", "addr", cfg.Addr, "event_bus", cfg.EventBusEnabled)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("http server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down mgl-messaging...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
