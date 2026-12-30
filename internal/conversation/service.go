package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/events"
	"mgl-messaging/internal/model"
	"mgl-messaging/internal/search"
)

var (
	ErrForbidden         = errors.New("forbidden")
	ErrNotFound          = errors.New("conversation not found")
	ErrInvalidInput      = errors.New("invalid input")
	ErrLimitExceeded     = errors.New("member limit exceeded")
	ErrOwnerMustTransfer = errors.New("owner must transfer ownership before leaving")
)

// Dispatcher decouples conversation mutations from WebSocket delivery.
type Dispatcher interface {
	DispatchToUsers(userIDs []uuid.UUID, appScope, sharingPolicy string, frame model.WSFrame)
}

// Authorizer verifies external business-app permissions (e.g. Zangila DM policy, Xamt channel creation).
type Authorizer interface {
	Verify(ctx context.Context, p model.Principal, in authorization.CheckInput) error
}

type Service struct {
	db              *pgxpool.Pool
	dispatcher      Dispatcher
	authz           Authorizer
	events          *events.OutboxPublisher
	maxGroupMembers int
}

func NewService(db *pgxpool.Pool, dispatcher Dispatcher, authz Authorizer, eventPub *events.OutboxPublisher, maxGroupMembers int) *Service {
	return &Service{
		db:              db,
		dispatcher:      dispatcher,
		authz:           authz,
		events:          eventPub,
		maxGroupMembers: maxGroupMembers,
	}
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

	if s.authz != nil {
		if err := s.authz.Verify(ctx, p, authorization.CheckInput{
			Action:       authorization.ActionDirectCreate,
			TargetUserID: targetUserID,
		}); err != nil {
			return uuid.Nil, false, err
		}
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

	if err := s.events.Enqueue(ctx, tx, events.SubjectConversationCreated, map[string]any{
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
	s.events.Notify()
	return convID, true, nil
}

func (s *Service) CreateGroup(ctx context.Context, p model.Principal, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	if s.authz != nil {
		if err := s.authz.Verify(ctx, p, authorization.CheckInput{
			Action: authorization.ActionGroupCreate,
		}); err != nil {
			return uuid.Nil, err
		}
	}
	return s.createMultiUserConversation(ctx, p, "group", title, memberIDs)
}

func (s *Service) CreateChannel(ctx context.Context, p model.Principal, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	if s.authz != nil {
		if err := s.authz.Verify(ctx, p, authorization.CheckInput{
			Action: authorization.ActionChannelCreate,
		}); err != nil {
			return uuid.Nil, err
		}
	}
	return s.createMultiUserConversation(ctx, p, "channel", title, memberIDs)
}

// CreateChannelInternal provisions a channel conversation on behalf of a trusted ecosystem app.
func (s *Service) CreateChannelInternal(
	ctx context.Context,
	appKey string,
	createdBy uuid.UUID,
	title string,
	memberIDs []uuid.UUID,
) (uuid.UUID, error) {
	if appKey == "" || createdBy == uuid.Nil {
		return uuid.Nil, ErrInvalidInput
	}
	p := model.Principal{
		UserID: createdBy,
		AppKey: appKey,
	}
	return s.createMultiUserConversation(ctx, p, "channel", title, memberIDs)
}

// AddMembersInternal idempotently syncs members into a non-direct conversation owned by appKey.
func (s *Service) AddMembersInternal(
	ctx context.Context,
	appKey string,
	convID uuid.UUID,
	actorID uuid.UUID,
	userIDs []uuid.UUID,
) error {
	if appKey == "" || convID == uuid.Nil || len(userIDs) == 0 {
		return ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convType, appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, convID).Scan(&convType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if convType == "direct" || appScope != appKey {
		return ErrForbidden
	}

	var activeCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM conversation_members
		WHERE conversation_id = $1 AND left_at IS NULL
	`, convID).Scan(&activeCount); err != nil {
		return err
	}

	seen := make(map[uuid.UUID]bool, len(userIDs))
	addedIDs := make([]uuid.UUID, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid == uuid.Nil || seen[uid] {
			continue
		}
		seen[uid] = true

		tag, err := tx.Exec(ctx, `
			INSERT INTO conversation_members (conversation_id, user_id, member_role, joined_at, left_at)
			VALUES ($1, $2, 'member', NOW(), NULL)
			ON CONFLICT (conversation_id, user_id)
			DO UPDATE SET left_at = NULL, joined_at = NOW(), member_role = 'member'
			WHERE conversation_members.left_at IS NOT NULL
		`, convID, uid)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}

		activeCount++
		if s.maxGroupMembers > 0 && activeCount > s.maxGroupMembers {
			return ErrLimitExceeded
		}
		addedIDs = append(addedIDs, uid)

		if err := s.events.Enqueue(ctx, tx, events.SubjectMemberAdded, map[string]any{
			"conversation_id": convID,
			"user_id":         uid,
			"added_by":        actorID,
		}); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if len(addedIDs) > 0 {
		s.events.Notify()
	}

	if s.dispatcher != nil && len(addedIDs) > 0 {
		if recipients, err := s.activeMemberIDs(ctx, convID); err == nil {
			s.dispatcher.DispatchToUsers(recipients, appScope, sharingPolicy, model.WSFrame{
				Type: "conversation.member_added",
				Data: map[string]any{
					"conversation_id": convID,
					"user_ids":        addedIDs,
					"added_by":        actorID,
					"occurred_at":     time.Now().UTC().Format(time.RFC3339),
				},
			})
		}
	}
	return nil
}

// RemoveMemberInternal idempotently removes a user from a non-direct conversation owned by appKey.
func (s *Service) RemoveMemberInternal(
	ctx context.Context,
	appKey string,
	convID uuid.UUID,
	targetUserID uuid.UUID,
	actorID uuid.UUID,
	reason string,
) error {
	if appKey == "" || convID == uuid.Nil || targetUserID == uuid.Nil {
		return ErrInvalidInput
	}
	if reason != "left" && reason != "removed" {
		reason = "removed"
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convType, appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, convID).Scan(&convType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if convType == "direct" || appScope != appKey {
		return ErrForbidden
	}

	tag, err := tx.Exec(ctx, `
		UPDATE conversation_members
		SET left_at = NOW()
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, targetUserID)
	if err != nil {
		return err
	}

	removed := tag.RowsAffected() > 0
	if removed {
		if err := s.events.Enqueue(ctx, tx, events.SubjectMemberRemoved, map[string]any{
			"conversation_id": convID,
			"user_id":         targetUserID,
			"removed_by":      actorID,
			"reason":          reason,
		}); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if removed {
		s.events.Notify()
	}

	if s.dispatcher != nil && removed {
		if recipients, err := s.activeMemberIDs(ctx, convID); err == nil {
			recipients = append(recipients, targetUserID)
			s.dispatcher.DispatchToUsers(recipients, appScope, sharingPolicy, model.WSFrame{
				Type: "conversation.member_removed",
				Data: map[string]any{
					"conversation_id": convID,
					"user_id":         targetUserID,
					"removed_by":      actorID,
					"reason":          reason,
					"occurred_at":     time.Now().UTC().Format(time.RFC3339),
				},
			})
		}
	}
	return nil
}

func (s *Service) createMultiUserConversation(ctx context.Context, p model.Principal, convType, title string, memberIDs []uuid.UUID) (uuid.UUID, error) {
	// Deduplicate initial members and enforce configured group size limit.
	uniqueMembers := make([]uuid.UUID, 0, len(memberIDs))
	seen := map[uuid.UUID]bool{p.UserID: true}
	for _, uid := range memberIDs {
		if uid == uuid.Nil || seen[uid] {
			continue
		}
		seen[uid] = true
		uniqueMembers = append(uniqueMembers, uid)
	}
	if s.maxGroupMembers > 0 && len(uniqueMembers)+1 > s.maxGroupMembers {
		return uuid.Nil, ErrLimitExceeded
	}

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

	_, err = tx.Exec(ctx,
		`INSERT INTO conversation_members (conversation_id, user_id, member_role)
		 VALUES ($1, $2, 'owner')`,
		convID, p.UserID,
	)
	if err != nil {
		return uuid.Nil, err
	}

	for _, uid := range uniqueMembers {
		_, err = tx.Exec(ctx,
			`INSERT INTO conversation_members (conversation_id, user_id, member_role)
			 VALUES ($1, $2, 'member')`,
			convID, uid,
		)
		if err != nil {
			return uuid.Nil, err
		}
	}

	if err := s.events.Enqueue(ctx, tx, events.SubjectConversationCreated, map[string]any{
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
	s.events.Notify()
	return convID, nil
}

func (s *Service) List(ctx context.Context, p model.Principal, convType string, cursor *time.Time, limit int) ([]model.Conversation, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	query := `
		SELECT c.conversation_id, c.app_scope, c.conversation_type, c.title,
		       c.avatar_file_id, c.sharing_policy, c.last_sequence, c.created_by,
		       c.created_at, c.updated_at, m.last_read_sequence, m.last_delivered_sequence,
		       lm.message_id, lm.sequence, lm.sender_id, lm.message_type,
		       CASE WHEN lm.deleted_at IS NULL THEN lm.content ELSE NULL END,
		       lm.deleted_at, lm.created_at
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		LEFT JOIN LATERAL (
			SELECT msg.message_id, msg.sequence, msg.sender_id, msg.message_type,
			       msg.content, msg.deleted_at, msg.created_at
			FROM messages msg
			WHERE msg.conversation_id = c.conversation_id
			ORDER BY msg.sequence DESC
			LIMIT 1
		) lm ON TRUE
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
		c, err := scanConversationWithLastMessage(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Service) Get(ctx context.Context, p model.Principal, convID uuid.UUID) (*model.Conversation, error) {
	row := s.db.QueryRow(ctx, `
		SELECT c.conversation_id, c.app_scope, c.conversation_type, c.title,
		       c.avatar_file_id, c.sharing_policy, c.last_sequence, c.created_by,
		       c.created_at, c.updated_at, m.last_read_sequence, m.last_delivered_sequence,
		       lm.message_id, lm.sequence, lm.sender_id, lm.message_type,
		       CASE WHEN lm.deleted_at IS NULL THEN lm.content ELSE NULL END,
		       lm.deleted_at, lm.created_at
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.conversation_id
		LEFT JOIN LATERAL (
			SELECT msg.message_id, msg.sequence, msg.sender_id, msg.message_type,
			       msg.content, msg.deleted_at, msg.created_at
			FROM messages msg
			WHERE msg.conversation_id = c.conversation_id
			ORDER BY msg.sequence DESC
			LIMIT 1
		) lm ON TRUE
		WHERE c.conversation_id = $1
		  AND m.user_id = $2
		  AND m.left_at IS NULL
		  AND c.archived_at IS NULL
		  AND (c.app_scope = $3 OR c.sharing_policy = 'shared')
	`, convID, p.UserID, p.AppKey)

	c, err := scanConversationWithLastMessage(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

type convRowScanner interface {
	Scan(dest ...any) error
}

func scanConversationWithLastMessage(row convRowScanner) (model.Conversation, error) {
	var (
		c           model.Conversation
		lmID        *uuid.UUID
		lmSeq       *int64
		lmSenderID  *uuid.UUID
		lmType      *string
		lmContent   []byte
		lmDeletedAt *time.Time
		lmCreatedAt *time.Time
	)
	if err := row.Scan(
		&c.ConversationID, &c.AppScope, &c.ConversationType, &c.Title,
		&c.AvatarFileID, &c.SharingPolicy, &c.LastSequence, &c.CreatedBy,
		&c.CreatedAt, &c.UpdatedAt, &c.LastReadSeq, &c.LastDeliveredSeq,
		&lmID, &lmSeq, &lmSenderID, &lmType, &lmContent, &lmDeletedAt, &lmCreatedAt,
	); err != nil {
		return c, err
	}
	if lmID != nil && lmSeq != nil && lmSenderID != nil && lmType != nil && lmCreatedAt != nil {
		c.LastMessage = buildLastMessagePreview(
			*lmID, *lmSeq, *lmSenderID, *lmType, lmContent, lmDeletedAt, *lmCreatedAt,
		)
	}
	return c, nil
}

func buildLastMessagePreview(
	id uuid.UUID,
	seq int64,
	senderID uuid.UUID,
	msgType string,
	rawContent []byte,
	deletedAt *time.Time,
	createdAt time.Time,
) *model.LastMessagePreview {
	lm := &model.LastMessagePreview{
		MessageID:   id,
		Sequence:    seq,
		SenderID:    senderID,
		MessageType: msgType,
		DeletedAt:   deletedAt,
		CreatedAt:   createdAt,
	}
	if deletedAt != nil || len(rawContent) == 0 {
		return lm
	}

	var obj map[string]any
	if err := json.Unmarshal(rawContent, &obj); err == nil {
		if voiceObj, ok := obj["voice"].(map[string]any); ok {
			lm.IsVoice = true
			if dur, ok := voiceObj["duration_ms"].(float64); ok && dur > 0 {
				lm.VoiceDurationMs = int(dur)
			}
			return lm
		}
		if msgType == "shared_post" || obj["type"] == "shared_post" {
			lm.MessageType = "shared_post"
			if excerpt, ok := obj["excerpt"].(string); ok && strings.TrimSpace(excerpt) != "" {
				lm.Preview = truncatePreviewRunes(excerpt, 80)
				return lm
			}
			if author, ok := obj["author_name"].(string); ok && strings.TrimSpace(author) != "" {
				lm.Preview = truncatePreviewRunes(author, 80)
				return lm
			}
		}
	}

	if plain := search.ExtractPlainText(json.RawMessage(rawContent), nil); plain != "" {
		lm.Preview = truncatePreviewRunes(plain, 80)
	}
	return lm
}

// 仅折叠换行/制表符/ASCII空格，保留蒙古文 U+202F 与 FVS/MVS 变体选择符
func truncatePreviewRunes(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.Trim(b.String(), " ")
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	return string(runes[:maxRunes]) + "…"
}

// ListMembers returns all active members of a conversation after verifying caller access.
func (s *Service) ListMembers(ctx context.Context, p model.Principal, convID uuid.UUID) ([]model.ConversationMember, error) {
	if _, err := s.Get(ctx, p, convID); err != nil {
		return nil, err
	}

	rows, err := s.db.Query(ctx, `
		SELECT conversation_id, user_id, member_role, joined_at,
		       last_read_sequence, last_delivered_sequence, muted_until
		FROM conversation_members
		WHERE conversation_id = $1 AND left_at IS NULL
		ORDER BY
			CASE member_role
				WHEN 'owner' THEN 0
				WHEN 'admin' THEN 1
				ELSE 2
			END,
			joined_at ASC
	`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	members := make([]model.ConversationMember, 0)
	for rows.Next() {
		var m model.ConversationMember
		if err := rows.Scan(
			&m.ConversationID, &m.UserID, &m.MemberRole, &m.JoinedAt,
			&m.LastReadSeq, &m.LastDeliveredSeq, &m.MutedUntil,
		); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func (s *Service) AddMembers(ctx context.Context, p model.Principal, convID uuid.UUID, userIDs []uuid.UUID) error {
	if len(userIDs) == 0 {
		return ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convType, appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, convID).Scan(&convType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if convType == "direct" || (appScope != p.AppKey && sharingPolicy != "shared") {
		return ErrForbidden
	}

	var actorRole string
	err = tx.QueryRow(ctx, `
		SELECT member_role FROM conversation_members
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, p.UserID).Scan(&actorRole)
	if errors.Is(err, pgx.ErrNoRows) || (actorRole != "owner" && actorRole != "admin") {
		return ErrForbidden
	}
	if err != nil {
		return err
	}

	var activeCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM conversation_members
		WHERE conversation_id = $1 AND left_at IS NULL
	`, convID).Scan(&activeCount); err != nil {
		return err
	}

	seen := make(map[uuid.UUID]bool, len(userIDs))
	addedIDs := make([]uuid.UUID, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid == uuid.Nil || seen[uid] {
			continue
		}
		seen[uid] = true

		tag, err := tx.Exec(ctx, `
			INSERT INTO conversation_members (conversation_id, user_id, member_role, joined_at, left_at)
			VALUES ($1, $2, 'member', NOW(), NULL)
			ON CONFLICT (conversation_id, user_id)
			DO UPDATE SET left_at = NULL, joined_at = NOW(), member_role = 'member'
			WHERE conversation_members.left_at IS NOT NULL
		`, convID, uid)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}

		activeCount++
		if s.maxGroupMembers > 0 && activeCount > s.maxGroupMembers {
			return ErrLimitExceeded
		}
		addedIDs = append(addedIDs, uid)

		if err := s.events.Enqueue(ctx, tx, events.SubjectMemberAdded, map[string]any{
			"conversation_id": convID,
			"user_id":         uid,
			"added_by":        p.UserID,
		}); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if len(addedIDs) > 0 {
		s.events.Notify()
	}

	// Notify both existing and newly added active members after commit.
	if s.dispatcher != nil && len(addedIDs) > 0 {
		if recipients, err := s.activeMemberIDs(ctx, convID); err == nil {
			s.dispatcher.DispatchToUsers(recipients, appScope, sharingPolicy, model.WSFrame{
				Type: "conversation.member_added",
				Data: map[string]any{
					"conversation_id": convID,
					"user_ids":        addedIDs,
					"added_by":        p.UserID,
					"occurred_at":     time.Now().UTC().Format(time.RFC3339),
				},
			})
		}
	}
	return nil
}

func (s *Service) RemoveMember(ctx context.Context, p model.Principal, convID, targetUserID uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convType, appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, convID).Scan(&convType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if convType == "direct" || (appScope != p.AppKey && sharingPolicy != "shared") {
		return ErrForbidden
	}

	var actorRole string
	err = tx.QueryRow(ctx, `
		SELECT member_role FROM conversation_members
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, p.UserID).Scan(&actorRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}

	isSelfLeave := targetUserID == p.UserID
	if isSelfLeave && actorRole == "owner" {
		var otherActiveCount int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM conversation_members
			WHERE conversation_id = $1 AND user_id <> $2 AND left_at IS NULL
		`, convID, p.UserID).Scan(&otherActiveCount); err != nil {
			return err
		}
		if otherActiveCount > 0 {
			return ErrOwnerMustTransfer
		}
	}

	if !isSelfLeave {
		if actorRole != "owner" && actorRole != "admin" {
			return ErrForbidden
		}

		var targetRole string
		err = tx.QueryRow(ctx, `
			SELECT member_role FROM conversation_members
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		`, convID, targetUserID).Scan(&targetRole)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		if targetRole == "owner" || (actorRole == "admin" && targetRole == "admin") {
			return ErrForbidden
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE conversation_members
		SET left_at = NOW()
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, targetUserID)
	if err != nil {
		return err
	}

	reason := "removed"
	if isSelfLeave {
		reason = "left"
	}
	removed := tag.RowsAffected() > 0
	if removed {
		if err := s.events.Enqueue(ctx, tx, events.SubjectMemberRemoved, map[string]any{
			"conversation_id": convID,
			"user_id":         targetUserID,
			"removed_by":      p.UserID,
			"reason":          reason,
		}); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if removed {
		s.events.Notify()
	}

	// Notify remaining active members plus the removed/departed user's devices.
	if s.dispatcher != nil && removed {
		if recipients, err := s.activeMemberIDs(ctx, convID); err == nil {
			recipients = append(recipients, targetUserID)
			s.dispatcher.DispatchToUsers(recipients, appScope, sharingPolicy, model.WSFrame{
				Type: "conversation.member_removed",
				Data: map[string]any{
					"conversation_id": convID,
					"user_id":         targetUserID,
					"removed_by":      p.UserID,
					"reason":          reason,
					"occurred_at":     time.Now().UTC().Format(time.RFC3339),
				},
			})
		}
	}
	return nil
}

func (s *Service) UpdateMemberRole(ctx context.Context, p model.Principal, convID, targetUserID uuid.UUID, newRole string) error {
	if newRole != "owner" && newRole != "admin" && newRole != "member" {
		return ErrInvalidInput
	}
	if targetUserID == uuid.Nil || targetUserID == p.UserID {
		return ErrInvalidInput
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var convType, appScope, sharingPolicy string
	err = tx.QueryRow(ctx, `
		SELECT conversation_type, app_scope, sharing_policy
		FROM conversations
		WHERE conversation_id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, convID).Scan(&convType, &appScope, &sharingPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if convType == "direct" || (appScope != p.AppKey && sharingPolicy != "shared") {
		return ErrForbidden
	}

	var actorRole string
	err = tx.QueryRow(ctx, `
		SELECT member_role FROM conversation_members
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, p.UserID).Scan(&actorRole)
	if errors.Is(err, pgx.ErrNoRows) || actorRole != "owner" {
		return ErrForbidden
	}
	if err != nil {
		return err
	}

	var targetRole string
	err = tx.QueryRow(ctx, `
		SELECT member_role FROM conversation_members
		WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
	`, convID, targetUserID).Scan(&targetRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if targetRole == newRole {
		return nil
	}

	eventPayload := map[string]any{
		"conversation_id": convID,
		"user_id":         targetUserID,
		"old_role":        targetRole,
		"new_role":        newRole,
		"updated_by":      p.UserID,
		"occurred_at":     time.Now().UTC().Format(time.RFC3339),
	}

	if newRole == "owner" {
		if _, err := tx.Exec(ctx, `
			UPDATE conversation_members
			SET member_role = 'admin'
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		`, convID, p.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE conversation_members
			SET member_role = 'owner'
			WHERE conversation_id = $1 AND user_id = $2 AND left_at IS NULL
		`, convID, targetUserID); err != nil {
			return err
		}
		eventPayload["previous_owner_id"] = p.UserID
		eventPayload["previous_owner_role"] = "admin"
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE conversation_members
			SET member_role = $1
			WHERE conversation_id = $2 AND user_id = $3 AND left_at IS NULL
		`, newRole, convID, targetUserID); err != nil {
			return err
		}
	}

	if err := s.events.Enqueue(ctx, tx, events.SubjectMemberRoleUpdated, eventPayload); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.events.Notify()

	if s.dispatcher != nil {
		if recipients, err := s.activeMemberIDs(ctx, convID); err == nil {
			s.dispatcher.DispatchToUsers(recipients, appScope, sharingPolicy, model.WSFrame{
				Type: "conversation.member_role_updated",
				Data: eventPayload,
			})
		}
	}
	return nil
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

func orderUUIDs(a, b uuid.UUID) (uuid.UUID, uuid.UUID) {
	if a.String() < b.String() {
		return a, b
	}
	return b, a
}
