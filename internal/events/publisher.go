package events

import (
	"context"

	"github.com/amjil/mgl-event-bus/pkg/event"
	"github.com/amjil/mgl-event-bus/pkg/outbox"
	"github.com/google/uuid"
)

const ServiceName = "mgl-messaging"

const (
	SubjectConversationCreated = "mgl.messaging.conversation.created"
	SubjectMemberAdded         = "mgl.messaging.member.added"
	SubjectMemberRemoved       = "mgl.messaging.member.removed"
	SubjectMemberRoleUpdated   = "mgl.messaging.member.role_updated"
	SubjectMessageCreated      = "mgl.messaging.message.created"
	SubjectMessageUpdated      = "mgl.messaging.message.updated"
	SubjectMessageDeleted      = "mgl.messaging.message.deleted"
	SubjectMessageRead         = "mgl.messaging.message.read"
)

// AttachmentRef is the cross-service attachment contract consumed by mgl-storage.
type AttachmentRef struct {
	AttachmentID uuid.UUID `json:"attachment_id"`
	ResourceType string    `json:"resource_type"` // "file" | "image"
	ObjectID     uuid.UUID `json:"object_id"`
}

// Notifier wakes the outbox relay worker immediately after a transaction commits.
type Notifier interface {
	Notify()
}

type OutboxPublisher struct {
	store    *outbox.Store
	notifier Notifier
}

func NewOutboxPublisher(store *outbox.Store, notifier Notifier) *OutboxPublisher {
	return &OutboxPublisher{store: store, notifier: notifier}
}

// Enqueue writes a standard Event Envelope to outbox_events inside the caller's transaction.
func (p *OutboxPublisher) Enqueue(ctx context.Context, tx outbox.DBTX, subject string, data any) error {
	if p == nil || p.store == nil {
		return nil
	}
	evt, err := event.New(subject, ServiceName, 1, data)
	if err != nil {
		return err
	}
	return p.store.Insert(ctx, tx, evt)
}

// Notify signals the outbox worker to flush immediately after tx.Commit succeeds.
func (p *OutboxPublisher) Notify() {
	if p != nil && p.notifier != nil {
		p.notifier.Notify()
	}
}
