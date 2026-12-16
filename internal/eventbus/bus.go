package eventbus

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

type Event struct {
	EventID       uuid.UUID       `json:"event_id"`
	EventType     string          `json:"event_type"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   uuid.UUID       `json:"aggregate_id"`
	Payload       json.RawMessage `json:"payload"`
	OccurredAt    time.Time       `json:"occurred_at"`
}

type Publisher interface {
	Publish(ctx context.Context, evt Event) error
	Close()
}

// NoopPublisher is used when EVENT_BUS_ENABLED=false in local development.
type NoopPublisher struct{}

func (NoopPublisher) Publish(_ context.Context, evt Event) error {
	slog.Debug("eventbus disabled; skipping event", "event_id", evt.EventID, "type", evt.EventType)
	return nil
}

func (NoopPublisher) Close() {}

// NATSPublisher adapts mgl-messaging events to mgl-event-bus (NATS JetStream).
type NATSPublisher struct {
	nc            *nats.Conn
	js            nats.JetStreamContext
	subjectPrefix string
}

func NewNATSPublisher(endpoint, subjectPrefix string) (*NATSPublisher, error) {
	nc, err := nats.Connect(endpoint)
	if err != nil {
		return nil, err
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		return nil, err
	}
	return &NATSPublisher{nc: nc, js: js, subjectPrefix: subjectPrefix}, nil
}

func (p *NATSPublisher) Publish(ctx context.Context, evt Event) error {
	subject := fmt.Sprintf("%s.%s", p.subjectPrefix, evt.EventType)
	data, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	// Pass stable EventID as Nats-Msg-Id for JetStream deduplication.
	_, err = p.js.Publish(subject, data, nats.MsgId(evt.EventID.String()), nats.Context(ctx))
	return err
}

func (p *NATSPublisher) Close() {
	if p.nc != nil {
		p.nc.Close()
	}
}
