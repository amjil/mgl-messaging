package message

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/events"
	"mgl-messaging/internal/model"
	"mgl-messaging/internal/search"
	"mgl-messaging/internal/storageclient"
)

var (
	ErrForbidden           = errors.New("forbidden")
	ErrNotFound            = errors.New("not found")
	ErrInvalidInput        = errors.New("invalid input")
	ErrRecallWindowExpired = errors.New("recall time window expired")
	ErrInvalidAttachment   = errors.New("invalid or unauthorized attachment")
	ErrStorageUnavailable  = errors.New("storage service unavailable")
)

// Dispatcher decouples message persistence from WebSocket delivery.
type Dispatcher interface {
	DispatchToUsers(userIDs []uuid.UUID, appScope, sharingPolicy string, frame model.WSFrame)
}

// Authorizer verifies external business-app permissions.
type Authorizer interface {
	Verify(ctx context.Context, p model.Principal, in authorization.CheckInput) error
	RequiresAuthz(appKey string) bool
}

type AttachmentGrant struct {
	AttachmentID uuid.UUID `json:"attachment_id"`
	ObjectID     uuid.UUID `json:"object_id"`
	ResourceType string    `json:"resource_type"`
	Variant      string    `json:"variant,omitempty"`
	URL          string    `json:"url"`
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type Service struct {
	db            *pgxpool.Pool
	dispatcher    Dispatcher
	authz         Authorizer
	events        *events.OutboxPublisher
	recallWindow  time.Duration
	storageClient storageclient.Client
	grantSigner   *storageclient.GrantSigner
}

func NewService(
	db *pgxpool.Pool,
	dispatcher Dispatcher,
	authz Authorizer,
	eventPub *events.OutboxPublisher,
	recallWindow time.Duration,
	storageClient storageclient.Client,
	grantSigner *storageclient.GrantSigner,
) *Service {
	return &Service{
		db:            db,
		dispatcher:    dispatcher,
		authz:         authz,
		events:        eventPub,
		recallWindow:  recallWindow,
		storageClient: storageClient,
		grantSigner:   grantSigner,
	}
}

type SendInput struct {
	ConversationID  uuid.UUID
	ClientMessageID string
	MessageType     string
	Content         json.RawMessage
	ReplyTo         *uuid.UUID
	Attachments     []AttachmentInput
}

type AttachmentInput struct {
	StorageFileID  uuid.UUID       `json:"storage_file_id"`
	AttachmentType string          `json:"attachment_type"`
	Metadata       json.RawMessage `json:"metadata,omitempty"`
}

func (s *Service) Send(ctx context.Context, p model.Principal, in SendInput) (*model.Message, error) {
	if in.ClientMessageID == "" || in.MessageType == "" {
		return nil, ErrInvalidInput
	}
	if len(in.Content) == 0 {
		in.Content = json.RawMessage(`{}`)
	}

	// Pre-transaction read-only membership check and storage verification
	// to avoid holding the conversation FOR UPDATE lock during network I/O.
	var verifiedMeta map[uuid.UUID]storageclient.VerifiedMeta
	if len(in.Attachments) > 0 {
		if _, err := s.ensureAccess(ctx, p, in.ConversationID); err != nil {
			return nil, err
		}

		// Fast-path idempotency check before calling mgl-storage.
		if existing, found, err := s.findByClientMessageID(ctx, p.UserID, in.ClientMessageID); err != nil {
			return nil, err
		} else if found {
			if existing.ConversationID != in.ConversationID {
				return nil, ErrInvalidInput
			}
			return existing, nil
		}

		if s.storageClient == nil {
			return nil, ErrStorageUnavailable
		}

		verifyItems := make([]storageclient.VerifyItem, 0, len(in.Attachments))
		for _, att := range in.Attachments {
			if att.StorageFileID == uuid.Nil {
				return nil, ErrInvalidAttachment
			}
			resType, err := storageclient.MapAttachmentType(att.AttachmentType)
			if err != nil {
				return nil, ErrInvalidAttachment
			}
			verifyItems = append(verifyItems, storageclient.VerifyItem{
				ResourceType: resType,
				ObjectID:     att.StorageFileID,
			})
		}

		verifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var err error
		verifiedMeta, err = s.storageClient.VerifyOwnership(verifyCtx, p.UserID, p.AppKey, verifyItems)
		cancel()
		if err != nil {
			if errors.Is(err, storageclient.ErrInvalidAttachment) {
				return nil, ErrInvalidAttachment
			}
			return nil, ErrStorageUnavailable
		}
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Lock conversation row to serialize sequence allocation safely.
	var convType, appScope, sharingPolicy string
	var lastSeq int64
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy, last_sequence
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, in.ConversationID).Scan(&convType, &appScope, &sharingPolicy, &lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if appScope != p.AppKey && sharingPolicy != "shared" {
		return nil, ErrForbidden
	}

	// Enforce external business policy for direct messages (block/DM rules) and channels (mute/role rules).
	if s.authz != nil {
		var action string
		switch convType {
		case "channel":
			action = authorization.ActionChannelSend
		case "direct":
			action = authorization.ActionDirectSend
		}
		if action != "" {
			if err := s.authz.Verify(ctx, p, authorization.CheckInput{
				Action:         action,
				ConversationID: in.ConversationID,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Verify active membership.
	var memberExists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM conversation_members
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		)
	`, in.ConversationID, p.UserID).Scan(&memberExists); err != nil {
		return nil, err
	}
	if !memberExists {
		return nil, ErrForbidden
	}

	// Idempotency check: return existing message without bumping sequence.
	var existing model.Message
	err = tx.QueryRow(ctx, `
		SELECT message_id, conversation_id, sequence, sender_id, client_message_id,
		       message_type, content, reply_to, created_at, edited_at, deleted_at
		FROM messages
		WHERE sender_id = $1 AND client_message_id = $2
	`, p.UserID, in.ClientMessageID).Scan(
		&existing.MessageID, &existing.ConversationID, &existing.Sequence,
		&existing.SenderID, &existing.ClientMessageID, &existing.MessageType,
		&existing.Content, &existing.ReplyTo, &existing.CreatedAt,
		&existing.EditedAt, &existing.DeletedAt,
	)
	if err == nil {
		if existing.ConversationID != in.ConversationID {
			return nil, ErrInvalidInput
		}
		// Release the conversation row lock before loading attachments.
		_ = tx.Rollback(ctx)
		existing.Attachments = []model.Attachment{}
		if existing.DeletedAt != nil {
			existing.Content = json.RawMessage(`{}`)
		} else if attMap, attErr := s.loadAttachments(ctx, []uuid.UUID{existing.MessageID}); attErr == nil {
			if atts, ok := attMap[existing.MessageID]; ok {
				existing.Attachments = atts
			}
		}
		return &existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Validate reply target belongs to the same conversation.
	if in.ReplyTo != nil {
		var replyValid bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM messages WHERE message_id = $1 AND conversation_id = $2
			)
		`, *in.ReplyTo, in.ConversationID).Scan(&replyValid); err != nil || !replyValid {
			return nil, ErrInvalidInput
		}
	}

	nextSeq := lastSeq + 1
	if _, err := tx.Exec(ctx, `
		UPDATE conversations SET last_sequence = $1, updated_at = NOW()
		WHERE conversation_id = $2
	`, nextSeq, in.ConversationID); err != nil {
		return nil, err
	}

	msg := &model.Message{
		MessageID:       uuid.New(),
		ConversationID:  in.ConversationID,
		Sequence:        nextSeq,
		SenderID:        p.UserID,
		ClientMessageID: in.ClientMessageID,
		MessageType:     in.MessageType,
		Content:         in.Content,
		ReplyTo:         in.ReplyTo,
		Attachments:     make([]model.Attachment, 0, len(in.Attachments)),
	}

	pendingNames := make([]string, 0, len(in.Attachments))
	pendingMeta := make([]json.RawMessage, 0, len(in.Attachments))
	for _, att := range in.Attachments {
		if att.StorageFileID == uuid.Nil {
			return nil, ErrInvalidAttachment
		}
		var authoritative map[string]any
		if verifiedMeta != nil {
			if vm, ok := verifiedMeta[att.StorageFileID]; ok {
				authoritative = vm.Metadata
			}
		}
		meta := mergeAttachmentMetadata(att.Metadata, authoritative)
		pendingMeta = append(pendingMeta, meta)
		if name := search.FilenameFromMetadata(meta); name != "" {
			pendingNames = append(pendingNames, name)
		}
	}
	searchText := search.SearchTextFromContent(in.Content, pendingNames)

	if err := tx.QueryRow(ctx, `
		INSERT INTO messages (message_id, conversation_id, sequence, sender_id, client_message_id, message_type, content, reply_to, search_text)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`, msg.MessageID, msg.ConversationID, msg.Sequence, msg.SenderID,
		msg.ClientMessageID, msg.MessageType, msg.Content, msg.ReplyTo, searchText,
	).Scan(&msg.CreatedAt); err != nil {
		return nil, err
	}

	for i, att := range in.Attachments {
		meta := pendingMeta[i]
		attID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_attachments (attachment_id, message_id, storage_file_id, attachment_type, metadata)
			VALUES ($1, $2, $3, $4, $5)
		`, attID, msg.MessageID, att.StorageFileID, att.AttachmentType, meta); err != nil {
			return nil, err
		}
		msg.Attachments = append(msg.Attachments, model.Attachment{
			AttachmentID:   attID,
			StorageFileID:  att.StorageFileID,
			AttachmentType: att.AttachmentType,
			Metadata:       meta,
		})
	}

	attRefs := make([]events.AttachmentRef, 0, len(msg.Attachments))
	for _, a := range msg.Attachments {
		resType, err := storageclient.MapAttachmentType(a.AttachmentType)
		if err != nil {
			continue
		}
		attRefs = append(attRefs, events.AttachmentRef{
			AttachmentID: a.AttachmentID,
			ResourceType: string(resType),
			ObjectID:     a.StorageFileID,
		})
	}

	if err := s.events.Enqueue(ctx, tx, events.SubjectMessageCreated, map[string]any{
		"message_id":      msg.MessageID,
		"conversation_id": msg.ConversationID,
		"sequence":        msg.Sequence,
		"sender_id":       msg.SenderID,
		"app_scope":       appScope,
		"message_type":    msg.MessageType,
		"attachments":     attRefs,
		"created_at":      msg.CreatedAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.events.Notify()

	// Realtime push is best-effort and never blocks persistence.
	if s.dispatcher != nil {
		memberIDs, err := s.activeMemberIDs(ctx, in.ConversationID)
		if err == nil {
			s.dispatcher.DispatchToUsers(memberIDs, appScope, sharingPolicy, model.WSFrame{
				Type: "message.new",
				Data: msg,
			})
		}
	}
	return msg, nil
}

type SendSystemInput struct {
	ConversationID  uuid.UUID
	SenderID        uuid.UUID
	ClientMessageID string
	MessageType     string
	Content         json.RawMessage
}

// SendSystem posts a system/notice message into a conversation owned by appKey
// without requiring SenderID to be listed in conversation_members.
func (s *Service) SendSystem(ctx context.Context, appKey string, in SendSystemInput) (*model.Message, error) {
	if appKey == "" || in.ConversationID == uuid.Nil || in.SenderID == uuid.Nil ||
		in.ClientMessageID == "" || in.MessageType == "" {
		return nil, ErrInvalidInput
	}
	if len(in.Content) == 0 {
		in.Content = json.RawMessage(`{}`)
	}
	if !json.Valid(in.Content) {
		return nil, ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var appScope, sharingPolicy string
	var lastSeq int64
	err = tx.QueryRow(ctx, `
		SELECT app_scope, sharing_policy, last_sequence
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, in.ConversationID).Scan(&appScope, &sharingPolicy, &lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if appScope != appKey {
		return nil, ErrForbidden
	}

	// Idempotency check on (sender_id, client_message_id) prevents duplicates on event retries.
	var existing model.Message
	err = tx.QueryRow(ctx, `
		SELECT message_id, conversation_id, sequence, sender_id, client_message_id,
		       message_type, content, reply_to, created_at, edited_at, deleted_at
		FROM messages
		WHERE sender_id = $1 AND client_message_id = $2
	`, in.SenderID, in.ClientMessageID).Scan(
		&existing.MessageID, &existing.ConversationID, &existing.Sequence,
		&existing.SenderID, &existing.ClientMessageID, &existing.MessageType,
		&existing.Content, &existing.ReplyTo, &existing.CreatedAt,
		&existing.EditedAt, &existing.DeletedAt,
	)
	if err == nil {
		if existing.ConversationID != in.ConversationID {
			return nil, ErrInvalidInput
		}
		existing.Attachments = []model.Attachment{}
		return &existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	nextSeq := lastSeq + 1
	if _, err := tx.Exec(ctx, `
		UPDATE conversations SET last_sequence = $1, updated_at = NOW()
		WHERE conversation_id = $2
	`, nextSeq, in.ConversationID); err != nil {
		return nil, err
	}

	msg := &model.Message{
		MessageID:       uuid.New(),
		ConversationID:  in.ConversationID,
		Sequence:        nextSeq,
		SenderID:        in.SenderID,
		ClientMessageID: in.ClientMessageID,
		MessageType:     in.MessageType,
		Content:         in.Content,
		Attachments:     []model.Attachment{},
	}

	searchText := search.SearchTextFromContent(in.Content, nil)
	if err := tx.QueryRow(ctx, `
		INSERT INTO messages (message_id, conversation_id, sequence, sender_id, client_message_id, message_type, content, search_text)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING created_at
	`, msg.MessageID, msg.ConversationID, msg.Sequence, msg.SenderID,
		msg.ClientMessageID, msg.MessageType, msg.Content, searchText,
	).Scan(&msg.CreatedAt); err != nil {
		return nil, err
	}

	if err := s.events.Enqueue(ctx, tx, events.SubjectMessageCreated, map[string]any{
		"message_id":      msg.MessageID,
		"conversation_id": msg.ConversationID,
		"sequence":        msg.Sequence,
		"sender_id":       msg.SenderID,
		"app_scope":       appScope,
		"message_type":    msg.MessageType,
		"attachments":     []events.AttachmentRef{},
		"created_at":      msg.CreatedAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.events.Notify()

	if s.dispatcher != nil {
		if memberIDs, err := s.activeMemberIDs(ctx, in.ConversationID); err == nil {
			s.dispatcher.DispatchToUsers(memberIDs, appScope, sharingPolicy, model.WSFrame{
				Type: "message.new",
				Data: msg,
			})
		}
	}
	return msg, nil
}

func (s *Service) List(ctx context.Context, p model.Principal, convID uuid.UUID, beforeSeq, afterSeq int64, limit int) ([]model.Message, error) {
	convType, err := s.ensureAccess(ctx, p, convID)
	if err != nil {
		return nil, err
	}
	if convType == "channel" && s.authz != nil {
		if err := s.authz.Verify(ctx, p, authorization.CheckInput{
			Action:         authorization.ActionChannelRead,
			ConversationID: convID,
		}); err != nil {
			return nil, err
		}
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var rows pgx.Rows
	switch {
	case afterSeq > 0:
		// Catch-up sync after reconnect: ascending order.
		rows, err = s.db.Query(ctx, `
			SELECT message_id, conversation_id, sequence, sender_id, client_message_id, message_type,
			       content, reply_to, created_at, edited_at, deleted_at
			FROM messages
			WHERE conversation_id = $1 AND sequence > $2
			ORDER BY sequence ASC
			LIMIT $3
		`, convID, afterSeq, limit)
	case beforeSeq > 0:
		rows, err = s.db.Query(ctx, `
			SELECT message_id, conversation_id, sequence, sender_id, client_message_id, message_type,
			       content, reply_to, created_at, edited_at, deleted_at
			FROM messages
			WHERE conversation_id = $1 AND sequence < $2
			ORDER BY sequence DESC
			LIMIT $3
		`, convID, beforeSeq, limit)
	default:
		rows, err = s.db.Query(ctx, `
			SELECT message_id, conversation_id, sequence, sender_id, client_message_id, message_type,
			       content, reply_to, created_at, edited_at, deleted_at
			FROM messages
			WHERE conversation_id = $1
			ORDER BY sequence DESC
			LIMIT $2
		`, convID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]model.Message, 0)
	msgIDs := make([]uuid.UUID, 0)
	for rows.Next() {
		var m model.Message
		if err := rows.Scan(
			&m.MessageID, &m.ConversationID, &m.Sequence, &m.SenderID, &m.ClientMessageID,
			&m.MessageType, &m.Content, &m.ReplyTo, &m.CreatedAt, &m.EditedAt, &m.DeletedAt,
		); err != nil {
			return nil, err
		}
		// Only expose client_message_id to the original sender for local outbox reconciliation.
		if m.SenderID != p.UserID {
			m.ClientMessageID = ""
		}
		if m.DeletedAt != nil {
			// Mask recalled message content in API responses.
			m.Content = json.RawMessage(`{}`)
		}
		m.Attachments = []model.Attachment{}
		msgs = append(msgs, m)
		msgIDs = append(msgIDs, m.MessageID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Batch-load attachments for returned messages.
	if len(msgIDs) > 0 {
		attMap, err := s.loadAttachments(ctx, msgIDs)
		if err != nil {
			return nil, err
		}
		for i := range msgs {
			if msgs[i].DeletedAt == nil {
				if atts, ok := attMap[msgs[i].MessageID]; ok {
					msgs[i].Attachments = atts
				}
			}
		}
	}
	return msgs, nil
}

func (s *Service) Edit(ctx context.Context, p model.Principal, msgID uuid.UUID, content json.RawMessage) (*model.Message, error) {
	if len(content) == 0 {
		return nil, ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var m model.Message
	var appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT m.message_id, m.conversation_id, m.sequence, m.sender_id, m.client_message_id,
		       m.message_type, m.reply_to, m.created_at, c.app_scope, c.sharing_policy
		FROM messages m
		JOIN conversations c ON c.conversation_id = m.conversation_id
		WHERE m.message_id = $1 AND m.deleted_at IS NULL AND c.archived_at IS NULL
		FOR UPDATE
	`, msgID).Scan(
		&m.MessageID, &m.ConversationID, &m.Sequence, &m.SenderID, &m.ClientMessageID,
		&m.MessageType, &m.ReplyTo, &m.CreatedAt, &appScope, &sharingPolicy,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if m.SenderID != p.UserID || (appScope != p.AppKey && sharingPolicy != "shared") {
		return nil, ErrForbidden
	}

	// Ensure sender is still an active member of the conversation.
	var activeMember bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM conversation_members
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		)
	`, m.ConversationID, p.UserID).Scan(&activeMember); err != nil {
		return nil, err
	}
	if !activeMember {
		return nil, ErrForbidden
	}

	filenames, err := loadAttachmentFilenamesForMessage(ctx, tx, msgID)
	if err != nil {
		return nil, err
	}
	searchText := search.SearchTextFromContent(content, filenames)

	var editedAt time.Time
	if err := tx.QueryRow(ctx, `
		UPDATE messages SET content = $1, search_text = $2, edited_at = NOW()
		WHERE message_id = $3
		RETURNING edited_at
	`, content, searchText, msgID).Scan(&editedAt); err != nil {
		return nil, err
	}
	m.Content = content
	m.EditedAt = &editedAt
	m.Attachments = []model.Attachment{}

	if err := s.events.Enqueue(ctx, tx, events.SubjectMessageUpdated, map[string]any{
		"message_id":      m.MessageID,
		"conversation_id": m.ConversationID,
		"sender_id":       m.SenderID,
		"edited_at":       editedAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.events.Notify()

	if attMap, err := s.loadAttachments(ctx, []uuid.UUID{m.MessageID}); err == nil {
		if atts, ok := attMap[m.MessageID]; ok {
			m.Attachments = atts
		}
	}

	if s.dispatcher != nil {
		if members, err := s.activeMemberIDs(ctx, m.ConversationID); err == nil {
			s.dispatcher.DispatchToUsers(members, appScope, sharingPolicy, model.WSFrame{
				Type: "message.updated",
				Data: &m,
			})
		}
	}
	return &m, nil
}

func (s *Service) Recall(ctx context.Context, p model.Principal, msgID uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convID, senderID uuid.UUID
	var createdAt time.Time
	var appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT m.conversation_id, m.sender_id, m.created_at, c.app_scope, c.sharing_policy
		FROM messages m
		JOIN conversations c ON c.conversation_id = m.conversation_id
		WHERE m.message_id = $1 AND m.deleted_at IS NULL AND c.archived_at IS NULL
		FOR UPDATE
	`, msgID).Scan(&convID, &senderID, &createdAt, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if senderID != p.UserID || (appScope != p.AppKey && sharingPolicy != "shared") {
		return ErrForbidden
	}

	// Ensure sender is still an active member of the conversation.
	var activeMember bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM conversation_members
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		)
	`, convID, p.UserID).Scan(&activeMember); err != nil {
		return err
	}
	if !activeMember {
		return ErrForbidden
	}

	// Enforce configurable recall window (0 disables the time limit).
	if s.recallWindow > 0 && time.Since(createdAt) > s.recallWindow {
		return ErrRecallWindowExpired
	}

	var deletedAt time.Time
	if err := tx.QueryRow(ctx, `
		UPDATE messages SET deleted_at = NOW(), search_text = '' WHERE message_id = $1 RETURNING deleted_at
	`, msgID).Scan(&deletedAt); err != nil {
		return err
	}

	// Query attachments inside the recall transaction so mgl-storage can release exact refs.
	attRows, err := tx.Query(ctx, `
		SELECT attachment_id, storage_file_id, attachment_type
		FROM message_attachments
		WHERE message_id = $1
	`, msgID)
	if err != nil {
		return err
	}
	var attRefs []events.AttachmentRef
	for attRows.Next() {
		var attID, objID uuid.UUID
		var attType string
		if err := attRows.Scan(&attID, &objID, &attType); err != nil {
			attRows.Close()
			return err
		}
		resType, mapErr := storageclient.MapAttachmentType(attType)
		if mapErr != nil {
			continue
		}
		attRefs = append(attRefs, events.AttachmentRef{
			AttachmentID: attID,
			ResourceType: string(resType),
			ObjectID:     objID,
		})
	}
	attRows.Close()
	if err := attRows.Err(); err != nil {
		return err
	}

	if err := s.events.Enqueue(ctx, tx, events.SubjectMessageDeleted, map[string]any{
		"message_id":      msgID,
		"conversation_id": convID,
		"sender_id":       senderID,
		"attachments":     attRefs,
		"deleted_at":      deletedAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.events.Notify()

	if s.dispatcher != nil {
		if members, err := s.activeMemberIDs(ctx, convID); err == nil {
			s.dispatcher.DispatchToUsers(members, appScope, sharingPolicy, model.WSFrame{
				Type: "message.deleted",
				Data: map[string]any{
					"message_id":      msgID,
					"conversation_id": convID,
					"deleted_at":      deletedAt,
				},
			})
		}
	}
	return nil
}

func (s *Service) MarkRead(ctx context.Context, p model.Principal, convID uuid.UUID, seq int64) error {
	return s.updateCursor(ctx, p, convID, seq, true)
}

func (s *Service) MarkDelivered(ctx context.Context, p model.Principal, convID uuid.UUID, seq int64) error {
	return s.updateCursor(ctx, p, convID, seq, false)
}

func (s *Service) updateCursor(ctx context.Context, p model.Principal, convID uuid.UUID, seq int64, isRead bool) error {
	if seq < 0 {
		return ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var maxSeq int64
	var appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT c.last_sequence, c.app_scope, c.sharing_policy
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		WHERE c.conversation_id = $1 AND m.user_id = $2 AND m.left_at IS NULL
	`, convID, p.UserID).Scan(&maxSeq, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if appScope != p.AppKey && sharingPolicy != "shared" {
		return ErrForbidden
	}
	if seq > maxSeq {
		return ErrInvalidInput
	}

	if isRead {
		tag, err := tx.Exec(ctx, `
			UPDATE conversation_members
			SET last_read_sequence = GREATEST(last_read_sequence, $1),
			    last_delivered_sequence = GREATEST(last_delivered_sequence, $1)
			WHERE conversation_id = $2 AND user_id = $3 AND last_read_sequence < $1
		`, seq, convID, p.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			if err := s.events.Enqueue(ctx, tx, events.SubjectMessageRead, map[string]any{
				"conversation_id":    convID,
				"user_id":            p.UserID,
				"last_read_sequence": seq,
			}); err != nil {
				return err
			}
		}
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE conversation_members
			SET last_delivered_sequence = GREATEST(last_delivered_sequence, $1)
			WHERE conversation_id = $2 AND user_id = $3 AND last_delivered_sequence < $1
		`, seq, convID, p.UserID)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if isRead {
		s.events.Notify()
	}
	return nil
}

func (s *Service) IssueAttachmentGrant(
	ctx context.Context,
	p model.Principal,
	messageID, attachmentID uuid.UUID,
	variant string,
) (*AttachmentGrant, error) {
	if s.grantSigner == nil || !s.grantSigner.Enabled() {
		return nil, ErrStorageUnavailable
	}

	var (
		storageFileID  uuid.UUID
		attachmentType string
		appScope       string
		sharingPolicy  string
	)
	err := s.db.QueryRow(ctx, `
		SELECT ma.storage_file_id, ma.attachment_type, c.app_scope, c.sharing_policy
		FROM message_attachments ma
		JOIN messages m ON m.message_id = ma.message_id
		JOIN conversations c ON c.conversation_id = m.conversation_id
		JOIN conversation_members cm ON cm.conversation_id = c.conversation_id
		WHERE ma.attachment_id = $1
		  AND ma.message_id = $2
		  AND m.deleted_at IS NULL
		  AND c.archived_at IS NULL
		  AND cm.user_id = $3
		  AND cm.left_at IS NULL
	`, attachmentID, messageID, p.UserID).Scan(&storageFileID, &attachmentType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if appScope != p.AppKey && sharingPolicy != "shared" {
		return nil, ErrForbidden
	}

	resType, err := storageclient.MapAttachmentType(attachmentType)
	if err != nil {
		return nil, ErrInvalidAttachment
	}

	if resType == storageclient.ResourceImage {
		if variant == "" {
			variant = "medium"
		}
		if variant != "medium" && variant != "thumbnail" {
			return nil, ErrInvalidInput
		}
	} else {
		variant = ""
	}

	token, exp, err := s.grantSigner.Sign(resType, storageFileID, p.UserID)
	if err != nil {
		return nil, ErrStorageUnavailable
	}
	signedURL, err := s.grantSigner.BuildURL(resType, storageFileID, variant, token)
	if err != nil {
		return nil, ErrInvalidInput
	}

	return &AttachmentGrant{
		AttachmentID: attachmentID,
		ObjectID:     storageFileID,
		ResourceType: string(resType),
		Variant:      variant,
		URL:          signedURL,
		Token:        token,
		ExpiresAt:    exp,
	}, nil
}

func mergeAttachmentMetadata(clientRaw json.RawMessage, authoritative map[string]any) json.RawMessage {
	merged := make(map[string]any)
	if len(clientRaw) > 0 {
		_ = json.Unmarshal(clientRaw, &merged)
	}
	for k, v := range authoritative {
		merged[k] = v
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

func (s *Service) findByClientMessageID(ctx context.Context, senderID uuid.UUID, clientMessageID string) (*model.Message, bool, error) {
	var existing model.Message
	err := s.db.QueryRow(ctx, `
		SELECT message_id, conversation_id, sequence, sender_id, client_message_id,
		       message_type, content, reply_to, created_at, edited_at, deleted_at
		FROM messages
		WHERE sender_id = $1 AND client_message_id = $2
	`, senderID, clientMessageID).Scan(
		&existing.MessageID, &existing.ConversationID, &existing.Sequence,
		&existing.SenderID, &existing.ClientMessageID, &existing.MessageType,
		&existing.Content, &existing.ReplyTo, &existing.CreatedAt,
		&existing.EditedAt, &existing.DeletedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	existing.Attachments = []model.Attachment{}
	if existing.DeletedAt != nil {
		existing.Content = json.RawMessage(`{}`)
	} else if attMap, attErr := s.loadAttachments(ctx, []uuid.UUID{existing.MessageID}); attErr == nil {
		if atts, ok := attMap[existing.MessageID]; ok {
			existing.Attachments = atts
		}
	}
	return &existing, true, nil
}

func (s *Service) ensureAccess(ctx context.Context, p model.Principal, convID uuid.UUID) (string, error) {
	var convType string
	err := s.db.QueryRow(ctx, `
		SELECT c.conversation_type
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		WHERE c.conversation_id = $1
		  AND m.user_id = $2
		  AND m.left_at IS NULL
		  AND c.archived_at IS NULL
		  AND (c.app_scope = $3 OR c.sharing_policy = 'shared')
	`, convID, p.UserID, p.AppKey).Scan(&convType)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", err
	}
	return convType, nil
}

func (s *Service) activeMemberIDs(ctx context.Context, convID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `
		SELECT user_id FROM conversation_members
		WHERE conversation_id = $1 AND left_at IS NULL
	`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var uid uuid.UUID
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		ids = append(ids, uid)
	}
	return ids, rows.Err()
}

func (s *Service) loadAttachments(ctx context.Context, msgIDs []uuid.UUID) (map[uuid.UUID][]model.Attachment, error) {
	rows, err := s.db.Query(ctx, `
		SELECT attachment_id, message_id, storage_file_id, attachment_type, metadata
		FROM message_attachments
		WHERE message_id = ANY($1)
	`, msgIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[uuid.UUID][]model.Attachment)
	for rows.Next() {
		var msgID uuid.UUID
		var a model.Attachment
		if err := rows.Scan(&a.AttachmentID, &msgID, &a.StorageFileID, &a.AttachmentType, &a.Metadata); err != nil {
			return nil, err
		}
		result[msgID] = append(result[msgID], a)
	}
	return result, rows.Err()
}
