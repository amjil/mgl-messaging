package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	busclient "github.com/amjil/mgl-event-bus/pkg/client"
	"github.com/amjil/mgl-event-bus/pkg/consumer"
	"github.com/amjil/mgl-event-bus/pkg/event"
	"github.com/amjil/mgl-event-bus/pkg/idempotency"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	storageDeletedConsumer  = "mgl-messaging_storage_deleted"
	identityConsumerName    = "mgl-messaging_identity_events"
	coreKickInternalSubject = "mgl.messaging.internal.kick"
)

type storageObjectDeletedData struct {
	ResourceType string    `json:"resource_type"` // "file" | "image"
	ObjectID     uuid.UUID `json:"object_id"`
}

type SessionRevoker interface {
	DisconnectUser(userID uuid.UUID, reason string) int
}

type TokenInvalidator interface {
	InvalidateUser(userID uuid.UUID)
}

type identityEventData struct {
	UserID uuid.UUID `json:"user_id"`
}

// RegisterConsumers subscribes mgl-messaging to external JetStream streams.
func RegisterConsumers(
	ctx context.Context,
	bus *busclient.Client,
	pool *pgxpool.Pool,
	revoker SessionRevoker,
	invalidator TokenInvalidator,
	logger *slog.Logger,
) error {
	idemStore := idempotency.NewStore(pool)

	handler := idempotency.NewTransactionalHandler(
		idemStore,
		storageDeletedConsumer,
		logger,
		func(ctx context.Context, tx pgx.Tx, evt event.Event) error {
			var data storageObjectDeletedData
			if err := evt.UnmarshalData(&data); err != nil {
				return fmt.Errorf("%w: unmarshal storage deleted payload: %v", consumer.ErrPermanent, err)
			}
			if data.ObjectID == uuid.Nil {
				return fmt.Errorf("%w: missing object_id", consumer.ErrPermanent)
			}

			// Mark all referencing attachments as unavailable in metadata.
			_, err := tx.Exec(ctx, `
				UPDATE message_attachments
				SET metadata = COALESCE(metadata, '{}'::jsonb) || '{"unavailable":true}'::jsonb
				WHERE storage_file_id = $1
			`, data.ObjectID)
			return err
		},
	)

	if _, err := bus.SubscribeDurable(ctx, consumer.Config{
		Stream:         "MGL_STORAGE",
		DurableName:    storageDeletedConsumer,
		FilterSubjects: []string{"mgl.storage.object.deleted"},
		Concurrency:    4,
	}, handler); err != nil {
		return err
	}

	return RegisterIdentityConsumer(ctx, bus, pool, revoker, invalidator, logger)
}

// RegisterIdentityConsumer handles user disable, deletion, and session revocation from mgl-id.
func RegisterIdentityConsumer(
	ctx context.Context,
	bus *busclient.Client,
	pool *pgxpool.Pool,
	revoker SessionRevoker,
	invalidator TokenInvalidator,
	logger *slog.Logger,
) error {
	idemStore := idempotency.NewStore(pool)

	kickLocal := func(userID uuid.UUID, reason string) {
		if invalidator != nil {
			invalidator.InvalidateUser(userID)
		}
		if revoker != nil {
			closed := revoker.DisconnectUser(userID, reason)
			if closed > 0 {
				logger.Info("disconnected user websocket sessions",
					"user_id", userID,
					"closed_conns", closed,
					"reason", reason,
				)
			}
		}
	}

	// Fan-out listener on NATS Core so multi-instance deployments kick sessions on every node.
	if _, err := bus.SubscribeCore(coreKickInternalSubject, "", func(_ string, raw []byte) {
		var msg struct {
			UserID uuid.UUID `json:"user_id"`
			Reason string    `json:"reason"`
		}
		if err := json.Unmarshal(raw, &msg); err == nil && msg.UserID != uuid.Nil {
			kickLocal(msg.UserID, msg.Reason)
		}
	}); err != nil {
		return err
	}

	handler := idempotency.NewTransactionalHandler(
		idemStore,
		identityConsumerName,
		logger,
		func(ctx context.Context, tx pgx.Tx, evt event.Event) error {
			var data identityEventData
			if err := evt.UnmarshalData(&data); err != nil {
				return fmt.Errorf("%w: unmarshal identity event: %v", consumer.ErrPermanent, err)
			}
			if data.UserID == uuid.Nil {
				return fmt.Errorf("%w: missing user_id", consumer.ErrPermanent)
			}

			// Mark presence offline immediately in DB.
			if _, err := tx.Exec(ctx, `
				UPDATE user_presence
				SET status = 'offline', updated_at = NOW()
				WHERE user_id = $1
			`, data.UserID); err != nil {
				return err
			}

			// Broadcast kick signal to all messaging instances (including self) via NATS Core.
			if err := bus.PublishCore(coreKickInternalSubject, map[string]any{
				"user_id": data.UserID,
				"reason":  evt.Type,
			}); err != nil {
				// Fallback to local kick even if Core broadcast fails.
				kickLocal(data.UserID, evt.Type)
			}
			return nil
		},
	)

	_, err := bus.SubscribeDurable(ctx, consumer.Config{
		Stream:      "MGL_IDENTITY",
		DurableName: identityConsumerName,
		FilterSubjects: []string{
			"mgl.identity.user.disabled",
			"mgl.identity.user.deleted",
			"mgl.identity.session.revoked",
		},
		Concurrency: 4,
	}, handler)
	return err
}
