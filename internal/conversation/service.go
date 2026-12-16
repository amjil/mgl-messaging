package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/model"
)

var (
	ErrForbidden    = errors.New("forbidden")
	ErrNotFound     = errors.New("conversation not found")
	ErrInvalidInput = errors.New("invalid input")
)

type Service struct {
	db *pgxpool.Pool
}

func NewService(db *pgxpool.Pool) *Service {
	return &Service{db: db}
}

// GetOrCreateDirect guarantees a single direct conversation per (scope_key, user_low, user_high).
func (s *Service) GetOrCreateDirect(ctx context.Context, p model.Principal, targetUserID uuid.UUID, sharingPolicy string) (uuid.UUID, bool, error) {
	if targetUserID == uuid.Nil || targetUserID == p.UserID {
		return uuid.Nil, false, ErrInvalidInput
	}
	if sharingPolicy == "" {
		sharingPolicy = "shared"
	}
	if sharingPolicy != "shared" && sharingPolicy != "private" {
		return uuid.Nil, false, ErrInvalidInput
	}

	userLow, userHigh := orderUUIDs(p.UserID, targetUserID)
	scopeKey := p.AppKey
	if sharingPolicy == "shared" {
		scopeKey = "global"
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return uuid.Nil, false, err
	}
	defer tx.Rollback(ctx)

	var existingID uuid.UUID
	err = tx.QueryRow(ctx,
		`SELECT conversation_id FROM direct_conversation_keys
		 WHERE scope_key = $1 AND user_low = $2 AND user_high = $3`,
		scopeKey, userLow, userHigh,
	).Scan(&existingID)
	if err == nil {
		return existingID, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, err
	}

	convID := uuid.New()
	_, err = tx.Exec(ctx,
		`INSERT INTO conversations (conversation_id, app_scope, conversation_type, sharing_policy, created_by)
		 VALUES ($1, $2, 'direct', $3, $4)`,
		convID, p.AppKey, sharingPolicy, p.UserID,
	)
	if err != nil {
		return uuid.Nil, false, err
	}

	// Guard against concurrent direct conversation creation races.
	tag, err := tx.Exec(ctx,
		`INSERT INTO direct_conversation_keys (scope_key, user_low, user_high, conversation_id)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (scope_key, user_low, user_high) DO NOTHING`,
		scopeKey, userLow, userHigh, convID,
	)
	if err != nil {
		return uuid.Nil, false, err
	}
	if tag.RowsAffected() == 0 {
		_ = tx.Rollback(ctx)
		if err := s.db.QueryRow(ctx,
			`SELECT conversation_id FROM direct_conversation_keys
			 WHERE scope_key = $1 AND user_low = $2 AND user_high = $3`,
			scopeKey, userLow, userHigh,
		).Scan(&existingID); err != nil {
			return uuid.Nil, false, err
		}
		return existingID, false, nil
	}

	for _, uid := range []uuid.UUID{p.UserID, targetUserID} {
		_, err = tx.Exec(ctx,
			`INSERT INTO conversation_members (conversation_id, user_id, member_role)
			 VALUES ($1, $2, 'member')`,
			convID, uid,
		)
		if err != nil {
			return uuid.Nil, false, err
		}
	}

	if err := insertOutbox(ctx, tx, "conversation.created", "conversation", convID, map[string]any{
		"conversation_id":   convID,
		"conversation_type": "direct",
		"app_scope":         p.AppKey,
		"sharing_policy":    sharingPolicy,
		"created_by":        p.UserID,
	}); err != nil {
		return uuid.Nil, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, false, err
	}
	return convID, true, nil
}

func (s *Service) CreateGroup(ctx context.Context, p model.Principal, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	return s.createMultiUserConversation(ctx, p, "group", title, memberIDs)
}

func (s *Service) CreateChannel(ctx context.Context, p model.Principal, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	return s.createMultiUserConversation(ctx, p, "channel", title, memberIDs)
}

func (s *Service) createMultiUserConversation(ctx context.Context, p model.Principal, convType, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)

	convID := uuid.New()
	_, err = tx.Exec(ctx,
		`INSERT INTO conversations (conversation_id, app_scope, conversation_type, title, sharing_policy, created_by)
		 VALUES ($1, $2, $3, $4, 'private', $5)`,
		convID, p.AppKey, convType, title, p.UserID,
	)
	if err != nil {
		return uuid.Nil, err
	}

	seen := map[uuid.UUID]bool{p.UserID: true}
	_, err = tx.Exec(ctx,
		`INSERT INTO conversation_members (conversation_id, user_id, member_role)
		 VALUES ($1, $2, 'owner')`,
		convID, p.UserID,
	)
	if err != nil {
		return uuid.Nil, err
	}

	for _, uid := range memberIDs {
		if uid == uuid.Nil || seen[uid] {
			continue
		}
		seen[uid] = true
		_, err = tx.Exec(ctx,
			`INSERT INTO conversation_members (conversation_id, user_id, member_role)
			 VALUES ($1, $2, 'member')`,
			convID, uid,
		)
		if err != nil {
			return uuid.Nil, err
		}
	}

	if err := insertOutbox(ctx, tx, "conversation.created", "conversation", convID, map[string]any{
		"conversation_id":   convID,
		"conversation_type": convType,
		"app_scope":         p.AppKey,
		"created_by":        p.UserID,
	}); err != nil {
		return uuid.Nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return convID, nil
}

func (s *Service) List(ctx context.Context, p model.Principal, convType string, cursor *time.Time, limit int) ([]model.Conversation, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	query := `
		SELECT c.conversation_id, c.app_scope, c.conversation_type, c.title,
		       c.avatar_file_id, c.sharing_policy, c.last_sequence, c.created_by,
		       c.created_at, c.updated_at, m.last_read_sequence, m.last_delivered_sequence
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		WHERE m.user_id = $1
		  AND m.left_at IS NULL
		  AND c.archived_at IS NULL
		  AND (c.app_scope = $2 OR c.sharing_policy = 'shared')
		  AND ($3 = '' OR c.conversation_type = $3)
		  AND ($4::timestamptz IS NULL OR c.updated_at < $4)
		ORDER BY c.updated_at DESC
		LIMIT $5
	`
	rows, err := s.db.Query(ctx, query, p.UserID, p.AppKey, convType, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]model.Conversation, 0)
	for rows.Next() {
		var c model.Conversation
		if err := rows.Scan(
			&c.ConversationID, &c.AppScope, &c.ConversationType, &c.Title,
			&c.AvatarFileID, &c.SharingPolicy, &c.LastSequence, &c.CreatedBy,
			&c.CreatedAt, &c.UpdatedAt, &c.LastReadSeq, &c.LastDeliveredSeq,
		); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Service) Get(ctx context.Context, p model.Principal, convID uuid.UUID) (*model.Conversation, error) {
	var c model.Conversation
	err := s.db.QueryRow(ctx, `
		SELECT c.conversation_id, c.app_scope, c.conversation_type, c.title,
		       c.avatar_file_id, c.sharing_policy, c.last_sequence, c.created_by,
		       c.created_at, c.updated_at, m.last_read_sequence, m.last_delivered_sequence
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		WHERE c.conversation_id = $1
		  AND m.user_id = $2
		  AND m.left_at IS NULL
		  AND c.archived_at IS NULL
		  AND (c.app_scope = $3 OR c.sharing_policy = 'shared')
	`, convID, p.UserID, p.AppKey).Scan(
		&c.ConversationID, &c.AppScope, &c.ConversationType, &c.Title,
		&c.AvatarFileID, &c.SharingPolicy, &c.LastSequence, &c.CreatedBy,
		&c.CreatedAt, &c.UpdatedAt, &c.LastReadSeq, &c.LastDeliveredSeq,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Service) AddMembers(ctx context.Context, p model.Principal, convID uuid.UUID, userIDs []uuid.UUID) error {
	conv, err := s.Get(ctx, p, convID)
	if err != nil {
		return err
	}
	if conv.ConversationType == "direct" {
		return ErrForbidden
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	for _, uid := range userIDs {
		if uid == uuid.Nil {
			continue
		}
		// Re-activate previously removed members cleanly without duplicate rows.
		_, err = tx.Exec(ctx, `
			INSERT INTO conversation_members (conversation_id, user_id, member_role, joined_at, left_at)
			VALUES ($1, $2, 'member', NOW(), NULL)
			ON CONFLICT (conversation_id, user_id)
			DO UPDATE SET left_at = NULL, joined_at = NOW()
		`, convID, uid)
		if err != nil {
			return err
		}
		if err := insertOutbox(ctx, tx, "conversation.member_added", "conversation", convID, map[string]any{
			"conversation_id": convID,
			"user_id":         uid,
			"added_by":        p.UserID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) RemoveMember(ctx context.Context, p model.Principal, convID, targetUserID uuid.UUID) error {
	conv, err := s.Get(ctx, p, convID)
	if err != nil {
		return err
	}
	if conv.ConversationType == "direct" {
		return ErrForbidden
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE conversation_members
		SET left_at = NOW()
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, targetUserID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if err := insertOutbox(ctx, tx, "conversation.member_removed", "conversation", convID, map[string]any{
			"conversation_id": convID,
			"user_id":         targetUserID,
			"removed_by":      p.UserID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func orderUUIDs(a, b uuid.UUID) (uuid.UUID, uuid.UUID) {
	if a.String() < b.String() {
		return a, b
	}
	return b, a
}

func insertOutbox(ctx context.Context, tx pgx.Tx, eventType, aggType string, aggID uuid.UUID, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO outbox_events (event_id, event_type, aggregate_type, aggregate_id, payload)
		VALUES ($1, $2, $3, $4, $5)
	`, uuid.New(), eventType, aggType, aggID, raw)
	return err
}
