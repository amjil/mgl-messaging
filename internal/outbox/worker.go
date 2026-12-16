package outbox

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/eventbus"
)

type Worker struct {
	db       *pgxpool.Pool
	pub      eventbus.Publisher
	interval time.Duration
}

func NewWorker(db *pgxpool.Pool, pub eventbus.Publisher, interval time.Duration) *Worker {
	return &Worker{db: db, pub: pub, interval: interval}
}

func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.flushOnce(ctx)
		}
	}
}

func (w *Worker) flushOnce(ctx context.Context) {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		slog.Warn("outbox begin tx failed", "err", err)
		return
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT event_id, event_type, aggregate_type, aggregate_id, payload, retry_count, created_at
		FROM outbox_events
		WHERE status = 'pending'
		  AND (next_retry_at IS NULL OR next_retry_at <= NOW())
		ORDER BY created_at ASC
		LIMIT 50
		FOR UPDATE SKIP LOCKED
	`)
	if err != nil {
		slog.Warn("outbox query failed", "err", err)
		return
	}

	type rowItem struct {
		evt        eventbus.Event
		retryCount int
	}
	var batch []rowItem
	for rows.Next() {
		var item rowItem
		var payload []byte
		if err := rows.Scan(
			&item.evt.EventID, &item.evt.EventType, &item.evt.AggregateType,
			&item.evt.AggregateID, &payload, &item.retryCount, &item.evt.OccurredAt,
		); err != nil {
			rows.Close()
			return
		}
		item.evt.Payload = json.RawMessage(payload)
		batch = append(batch, item)
	}
	rows.Close()

	for _, item := range batch {
		pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := w.pub.Publish(pubCtx, item.evt)
		cancel()

		if err != nil {
			nextRetry := time.Now().UTC().Add(backoffDuration(item.retryCount + 1))
			_, _ = tx.Exec(ctx, `
				UPDATE outbox_events
				SET retry_count = retry_count + 1, next_retry_at = $1, last_error = $2
				WHERE event_id = $3
			`, nextRetry, err.Error(), item.evt.EventID)
			continue
		}

		_, _ = tx.Exec(ctx, `
			UPDATE outbox_events
			SET status = 'published', published_at = NOW(), last_error = NULL
			WHERE event_id = $1
		`, item.evt.EventID)
	}

	_ = tx.Commit(ctx)
}

func backoffDuration(attempt int) time.Duration {
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<attempt) * time.Second
}
