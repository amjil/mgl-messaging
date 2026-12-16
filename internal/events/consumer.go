package events

import (
	"context"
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

const storageDeletedConsumer = "mgl-messaging_storage_deleted"

type storageObjectDeletedData struct {
	ResourceType string    `json:"resource_type"` // "file" | "image"
	ObjectID     uuid.UUID `json:"object_id"`
}

// RegisterConsumers subscribes mgl-messaging to external JetStream streams.
func RegisterConsumers(
	ctx context.Context,
	bus *busclient.Client,
	pool *pgxpool.Pool,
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

	_, err := bus.SubscribeDurable(ctx, consumer.Config{
		Stream:         "MGL_STORAGE",
		DurableName:    storageDeletedConsumer,
		FilterSubjects: []string{"mgl.storage.object.deleted"},
		Concurrency:    4,
	}, handler)
	return err
}
