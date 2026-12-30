package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type Principal struct {
	UserID uuid.UUID
	AppID  uuid.UUID
	AppKey string
}

type LastMessagePreview struct {
	MessageID       uuid.UUID  `json:"message_id"`
	Sequence        int64      `json:"sequence"`
	SenderID        uuid.UUID  `json:"sender_id"`
	MessageType     string     `json:"message_type"`
	Preview         string     `json:"preview,omitempty"`
	IsVoice         bool       `json:"is_voice,omitempty"`
	VoiceDurationMs int        `json:"voice_duration_ms,omitempty"`
	DeletedAt       *time.Time `json:"deleted_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

type Conversation struct {
	ConversationID   uuid.UUID           `json:"conversation_id"`
	AppScope         string              `json:"app_scope"`
	ConversationType string              `json:"conversation_type"`
	Title            *string             `json:"title,omitempty"`
	AvatarFileID     *uuid.UUID          `json:"avatar_file_id,omitempty"`
	SharingPolicy    string              `json:"sharing_policy"`
	LastSequence     int64               `json:"last_sequence"`
	CreatedBy        uuid.UUID           `json:"created_by"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
	LastReadSeq      int64               `json:"last_read_sequence,omitempty"`
	LastDeliveredSeq int64               `json:"last_delivered_sequence,omitempty"`
	LastMessage      *LastMessagePreview `json:"last_message,omitempty"`
}

type ConversationMember struct {
	ConversationID   uuid.UUID  `json:"conversation_id"`
	UserID           uuid.UUID  `json:"user_id"`
	MemberRole       string     `json:"member_role"`
	JoinedAt         time.Time  `json:"joined_at"`
	LastReadSeq      int64      `json:"last_read_sequence"`
	LastDeliveredSeq int64      `json:"last_delivered_sequence"`
	MutedUntil       *time.Time `json:"muted_until,omitempty"`
}

type Attachment struct {
	AttachmentID   uuid.UUID       `json:"attachment_id"`
	StorageFileID  uuid.UUID       `json:"storage_file_id"`
	AttachmentType string          `json:"attachment_type"`
	Metadata       json.RawMessage `json:"metadata,omitempty"`
}

type Message struct {
	MessageID       uuid.UUID       `json:"message_id"`
	ConversationID  uuid.UUID       `json:"conversation_id"`
	Sequence        int64           `json:"sequence"`
	SenderID        uuid.UUID       `json:"sender_id"`
	ClientMessageID string          `json:"client_message_id,omitempty"`
	MessageType     string          `json:"message_type"`
	Content         json.RawMessage `json:"content"`
	ReplyTo         *uuid.UUID      `json:"reply_to"`
	Attachments     []Attachment    `json:"attachments"`
	CreatedAt       time.Time       `json:"created_at"`
	EditedAt        *time.Time      `json:"edited_at"`
	DeletedAt       *time.Time      `json:"deleted_at"`
}

type Presence struct {
	UserID     uuid.UUID  `json:"user_id"`
	Status     string     `json:"status"`
	LastSeenAt *time.Time `json:"last_seen_at"`
}

type WSFrame struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}
