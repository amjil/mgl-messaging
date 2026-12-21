package message

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/model"
	"mgl-messaging/internal/search"
)

const (
	defaultSearchLimit     = 20
	maxSearchLimit         = 50
	maxSearchConversations = 50
	defaultAroundLimit     = 40
	maxAroundHalf          = 25
	searchBackfillBatch    = 200
	searchContextTimeout   = 4 * time.Second
)

var (
	ErrShortQueryNeedsScope = errors.New("short queries require conversation_id or conversation_ids")
	ErrSearchTimeout        = errors.New("search timed out")
)

type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type SearchInput struct {
	Query           string
	ConversationID  *uuid.UUID
	ConversationIDs []uuid.UUID
	SenderID        *uuid.UUID
	After           *time.Time
	Before          *time.Time
	Limit           int
	Cursor          string
}

type SearchHit struct {
	MessageID      uuid.UUID `json:"message_id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	Sequence       int64     `json:"sequence"`
	SenderID       uuid.UUID `json:"sender_id"`
	MessageType    string    `json:"message_type"`
	Snippet        string    `json:"snippet"`
	CreatedAt      time.Time `json:"created_at"`
}

type SearchResult struct {
	Items         []SearchHit `json:"items"`
	MatchedTokens []string    `json:"matched_tokens"`
	NextCursor    string      `json:"next_cursor,omitempty"`
}

type AroundResult struct {
	Items           []model.Message `json:"items"`
	AnchorMessageID uuid.UUID       `json:"anchor_message_id"`
	AnchorSeq       int64           `json:"anchor_seq"`
	HasOlder        bool            `json:"has_older"`
	HasNewer        bool            `json:"has_newer"`
}

func (s *Service) Search(ctx context.Context, p model.Principal, in SearchInput) (*SearchResult, error) {
	normQ := search.NormalizeText(in.Query)
	if normQ == "" {
		return nil, fmt.Errorf("%w: query is empty after normalization", ErrInvalidInput)
	}
	if search.RuneLen(normQ) > search.MaxQueryRunes {
		return nil, fmt.Errorf("%w: query exceeds %d characters", ErrInvalidInput, search.MaxQueryRunes)
	}
	tokens := search.ParseQueryTokens(normQ)
	if len(tokens) == 0 {
		return nil, fmt.Errorf("%w: query is empty after normalization", ErrInvalidInput)
	}

	if in.After != nil && in.Before != nil && in.After.After(*in.Before) {
		return nil, fmt.Errorf("%w: after must be earlier than or equal to before", ErrInvalidInput)
	}

	convIDs, err := normalizeSearchConversations(in.ConversationID, in.ConversationIDs)
	if err != nil {
		return nil, err
	}
	scoped := len(convIDs) > 0
	if !scoped {
		for _, tok := range tokens {
			if search.IsASCIIAlnum(tok) && search.RuneLen(tok) < 2 {
				return nil, fmt.Errorf("%w: ascii queries must be at least 2 characters unless scoped to a conversation", ErrInvalidInput)
			}
		}
		// Require at least one token with >= 3 letter/digit runes so pg_trgm GIN index is engaged
		// and pure-punctuation strings like "###" cannot force a full table scan.
		if !search.HasTokenWithMinAlnum(tokens, 3) {
			return nil, ErrShortQueryNeedsScope
		}
	}

	// Enforce business-app ActionChannelRead consistently with List / ListAround.
	excludeChannels := false
	if s.authz != nil && s.authz.RequiresAuthz(p.AppKey) {
		if len(convIDs) == 1 {
			convType, accessErr := s.ensureAccess(ctx, p, convIDs[0])
			if accessErr != nil {
				return nil, accessErr
			}
			if convType == "channel" {
				if authzErr := s.authz.Verify(ctx, p, authorization.CheckInput{
					Action:         authorization.ActionChannelRead,
					ConversationID: convIDs[0],
				}); authzErr != nil {
					return nil, authzErr
				}
			}
		} else {
			excludeChannels = true
		}
	}

	if in.Limit <= 0 {
		in.Limit = defaultSearchLimit
	}
	if in.Limit > maxSearchLimit {
		in.Limit = maxSearchLimit
	}

	fingerprint := search.QueryFingerprint(normQ, convIDs, in.SenderID, in.After, in.Before)
	cursor, err := search.DecodeCursor(in.Cursor, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
	}

	searchCtx, cancel := context.WithTimeout(ctx, searchContextTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(searchCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		if isSearchTimeoutErr(err, searchCtx) {
			return nil, ErrSearchTimeout
		}
		return nil, err
	}
	defer tx.Rollback(context.Background())

	if _, err := tx.Exec(searchCtx, `SET LOCAL statement_timeout = '3500ms'`); err != nil {
		return nil, err
	}

	query, args := buildSearchSQL(p, convIDs, excludeChannels, in.SenderID, in.After, in.Before, tokens, cursor, in.Limit+1)
	rows, err := tx.Query(searchCtx, query, args...)
	if err != nil {
		if isSearchTimeoutErr(err, searchCtx) {
			return nil, ErrSearchTimeout
		}
		return nil, err
	}

	type scannedHit struct {
		hit        SearchHit
		content    json.RawMessage
		searchText string
	}
	scanned := make([]scannedHit, 0, in.Limit+1)
	for rows.Next() {
		var item scannedHit
		if scanErr := rows.Scan(
			&item.hit.MessageID, &item.hit.ConversationID, &item.hit.Sequence, &item.hit.SenderID,
			&item.hit.MessageType, &item.content, &item.searchText, &item.hit.CreatedAt,
		); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		scanned = append(scanned, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		if isSearchTimeoutErr(err, searchCtx) {
			return nil, ErrSearchTimeout
		}
		return nil, err
	}

	hasMore := len(scanned) > in.Limit
	if hasMore {
		scanned = scanned[:in.Limit]
	}

	hitIDs := make([]uuid.UUID, len(scanned))
	for i := range scanned {
		hitIDs[i] = scanned[i].hit.MessageID
	}
	attNames, err := loadAttachmentFilenames(searchCtx, tx, hitIDs)
	if err != nil {
		if isSearchTimeoutErr(err, searchCtx) {
			return nil, ErrSearchTimeout
		}
		return nil, err
	}

	hits := make([]SearchHit, 0, len(scanned))
	for _, item := range scanned {
		origPlain := search.ExtractPlainText(item.content, attNames[item.hit.MessageID])
		snippet := search.SnippetFromOriginal(origPlain, tokens)
		if snippet == "" {
			snippet = search.Snippet(item.searchText, tokens)
		}
		item.hit.Snippet = snippet
		hits = append(hits, item.hit)
	}

	result := &SearchResult{
		Items:         hits,
		MatchedTokens: tokens,
	}
	if hasMore && len(hits) > 0 {
		last := hits[len(hits)-1]
		result.NextCursor = search.EncodeCursor(last.CreatedAt, last.MessageID, fingerprint)
	}
	return result, nil
}

func (s *Service) ListAround(ctx context.Context, p model.Principal, convID, messageID uuid.UUID, limit int) (*AroundResult, error) {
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
	if limit <= 0 {
		limit = defaultAroundLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	half := limit / 2
	if half > maxAroundHalf {
		half = maxAroundHalf
	}
	if half < 1 {
		half = 1
	}

	var targetSeq int64
	err = s.db.QueryRow(ctx, `
		SELECT sequence
		FROM messages
		WHERE message_id = $1 AND conversation_id = $2
	`, messageID, convID).Scan(&targetSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	older, err := s.queryAroundSide(ctx, p, convID, targetSeq, half+1, true)
	if err != nil {
		return nil, err
	}
	newer, err := s.queryAroundSide(ctx, p, convID, targetSeq, half+1, false)
	if err != nil {
		return nil, err
	}

	hasOlder := len(older) > half
	if hasOlder {
		older = older[:half]
	}
	hasNewer := len(newer) > half
	if hasNewer {
		newer = newer[:half]
	}

	// older is DESC and includes the anchor; reverse to ASC.
	for i, j := 0, len(older)-1; i < j; i, j = i+1, j-1 {
		older[i], older[j] = older[j], older[i]
	}
	items := append(older, newer...)
	if err := s.hydrateMessages(ctx, p, items); err != nil {
		return nil, err
	}

	return &AroundResult{
		Items:           items,
		AnchorMessageID: messageID,
		AnchorSeq:       targetSeq,
		HasOlder:        hasOlder,
		HasNewer:        hasNewer,
	}, nil
}

// BackfillSearchText fills search_text for historical non-deleted messages idempotently.
func (s *Service) BackfillSearchText(ctx context.Context) (updated int, err error) {
	var (
		lastConv uuid.UUID
		lastSeq  int64
		started  bool
	)
	for {
		if err := ctx.Err(); err != nil {
			return updated, err
		}

		var rows pgx.Rows
		if !started {
			rows, err = s.db.Query(ctx, `
				SELECT message_id, conversation_id, sequence, content
				FROM messages
				WHERE deleted_at IS NULL AND search_text = ''
				ORDER BY conversation_id, sequence
				LIMIT $1
			`, searchBackfillBatch)
		} else {
			rows, err = s.db.Query(ctx, `
				SELECT message_id, conversation_id, sequence, content
				FROM messages
				WHERE deleted_at IS NULL AND search_text = ''
				  AND (conversation_id, sequence) > ($1, $2)
				ORDER BY conversation_id, sequence
				LIMIT $3
			`, lastConv, lastSeq, searchBackfillBatch)
		}
		if err != nil {
			return updated, err
		}

		type row struct {
			id      uuid.UUID
			convID  uuid.UUID
			seq     int64
			content json.RawMessage
		}
		batch := make([]row, 0, searchBackfillBatch)
		for rows.Next() {
			var r row
			if scanErr := rows.Scan(&r.id, &r.convID, &r.seq, &r.content); scanErr != nil {
				rows.Close()
				return updated, scanErr
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return updated, err
		}
		if len(batch) == 0 {
			return updated, nil
		}

		ids := make([]uuid.UUID, len(batch))
		for i, r := range batch {
			ids[i] = r.id
		}
		names, nameErr := loadAttachmentFilenames(ctx, s.db, ids)
		if nameErr != nil {
			return updated, nameErr
		}

		for _, r := range batch {
			text := search.SearchTextFromContent(r.content, names[r.id])
			if text != "" {
				tag, execErr := s.db.Exec(ctx, `
					UPDATE messages
					SET search_text = $1
					WHERE message_id = $2 AND deleted_at IS NULL AND search_text = ''
				`, text, r.id)
				if execErr != nil {
					return updated, execErr
				}
				updated += int(tag.RowsAffected())
			}
			lastConv = r.convID
			lastSeq = r.seq
			started = true
		}
	}
}

func (s *Service) queryAroundSide(
	ctx context.Context,
	p model.Principal,
	convID uuid.UUID,
	targetSeq int64,
	limit int,
	olderOrAnchor bool,
) ([]model.Message, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if olderOrAnchor {
		rows, err = s.db.Query(ctx, `
			SELECT message_id, conversation_id, sequence, sender_id, client_message_id, message_type,
			       content, reply_to, created_at, edited_at, deleted_at
			FROM messages
			WHERE conversation_id = $1 AND sequence <= $2
			ORDER BY sequence DESC
			LIMIT $3
		`, convID, targetSeq, limit)
	} else {
		rows, err = s.db.Query(ctx, `
			SELECT message_id, conversation_id, sequence, sender_id, client_message_id, message_type,
			       content, reply_to, created_at, edited_at, deleted_at
			FROM messages
			WHERE conversation_id = $1 AND sequence > $2
			ORDER BY sequence ASC
			LIMIT $3
		`, convID, targetSeq, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]model.Message, 0, limit)
	for rows.Next() {
		var m model.Message
		if err := rows.Scan(
			&m.MessageID, &m.ConversationID, &m.Sequence, &m.SenderID, &m.ClientMessageID,
			&m.MessageType, &m.Content, &m.ReplyTo, &m.CreatedAt, &m.EditedAt, &m.DeletedAt,
		); err != nil {
			return nil, err
		}
		if m.SenderID != p.UserID {
			m.ClientMessageID = ""
		}
		if m.DeletedAt != nil {
			m.Content = json.RawMessage(`{}`)
		}
		m.Attachments = []model.Attachment{}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func (s *Service) hydrateMessages(ctx context.Context, p model.Principal, msgs []model.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(msgs))
	for i := range msgs {
		if msgs[i].SenderID != p.UserID {
			msgs[i].ClientMessageID = ""
		}
		if msgs[i].DeletedAt != nil {
			msgs[i].Content = json.RawMessage(`{}`)
			continue
		}
		ids = append(ids, msgs[i].MessageID)
	}
	if len(ids) == 0 {
		return nil
	}
	attMap, err := s.loadAttachments(ctx, ids)
	if err != nil {
		return err
	}
	for i := range msgs {
		if msgs[i].DeletedAt != nil {
			continue
		}
		if atts, ok := attMap[msgs[i].MessageID]; ok {
			msgs[i].Attachments = atts
		}
	}
	return nil
}

func normalizeSearchConversations(single *uuid.UUID, many []uuid.UUID) ([]uuid.UUID, error) {
	if single != nil && len(many) > 0 {
		return nil, fmt.Errorf("%w: conversation_id and conversation_ids are mutually exclusive", ErrInvalidInput)
	}
	if single != nil {
		if *single == uuid.Nil {
			return nil, fmt.Errorf("%w: invalid conversation_id", ErrInvalidInput)
		}
		return []uuid.UUID{*single}, nil
	}
	if len(many) == 0 {
		return nil, nil
	}
	if len(many) > maxSearchConversations {
		return nil, fmt.Errorf("%w: conversation_ids exceeds %d", ErrInvalidInput, maxSearchConversations)
	}
	seen := make(map[uuid.UUID]struct{}, len(many))
	out := make([]uuid.UUID, 0, len(many))
	for _, id := range many {
		if id == uuid.Nil {
			return nil, fmt.Errorf("%w: invalid conversation_ids", ErrInvalidInput)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

func buildSearchSQL(
	p model.Principal,
	convIDs []uuid.UUID,
	excludeChannels bool,
	senderID *uuid.UUID,
	after, before *time.Time,
	tokens []string,
	cursor *search.Cursor,
	limit int,
) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 10+len(tokens))
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	b.WriteString(`
		SELECT msg.message_id, msg.conversation_id, msg.sequence, msg.sender_id,
		       msg.message_type, msg.content, msg.search_text, msg.created_at
		FROM messages msg
		JOIN conversation_members cm
		  ON cm.conversation_id = msg.conversation_id
		 AND cm.user_id = `)
	b.WriteString(arg(p.UserID))
	b.WriteString(`
		 AND cm.left_at IS NULL
		JOIN conversations c
		  ON c.conversation_id = msg.conversation_id
		 AND c.archived_at IS NULL
		 AND (c.app_scope = `)
	b.WriteString(arg(p.AppKey))
	b.WriteString(` OR c.sharing_policy = 'shared')
		WHERE msg.deleted_at IS NULL
		  AND msg.search_text <> ''
	`)

	if excludeChannels {
		b.WriteString(" AND c.conversation_type <> 'channel'")
	}
	if len(convIDs) > 0 {
		b.WriteString(" AND msg.conversation_id = ANY(")
		b.WriteString(arg(convIDs))
		b.WriteString("::uuid[])")
	}
	if senderID != nil {
		b.WriteString(" AND msg.sender_id = ")
		b.WriteString(arg(*senderID))
	}
	if after != nil {
		b.WriteString(" AND msg.created_at >= ")
		b.WriteString(arg(*after))
	}
	if before != nil {
		b.WriteString(" AND msg.created_at <= ")
		b.WriteString(arg(*before))
	}
	for _, tok := range tokens {
		b.WriteString(" AND msg.search_text LIKE '%' || ")
		b.WriteString(arg(search.EscapeLike(tok)))
		b.WriteString(` || '%' ESCAPE '\'`)
	}
	if cursor != nil {
		b.WriteString(" AND (msg.created_at, msg.message_id) < (")
		b.WriteString(arg(cursor.CreatedAt))
		b.WriteString(", ")
		b.WriteString(arg(cursor.MessageID))
		b.WriteString(")")
	}
	b.WriteString(" ORDER BY msg.created_at DESC, msg.message_id DESC LIMIT ")
	b.WriteString(arg(limit))
	return b.String(), args
}

func loadAttachmentFilenames(ctx context.Context, q pgxQuerier, msgIDs []uuid.UUID) (map[uuid.UUID][]string, error) {
	result := make(map[uuid.UUID][]string, len(msgIDs))
	if len(msgIDs) == 0 {
		return result, nil
	}
	rows, err := q.Query(ctx, `
		SELECT message_id, metadata
		FROM message_attachments
		WHERE message_id = ANY($1)
	`, msgIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var msgID uuid.UUID
		var meta json.RawMessage
		if err := rows.Scan(&msgID, &meta); err != nil {
			return nil, err
		}
		if name := search.FilenameFromMetadata(meta); name != "" {
			result[msgID] = append(result[msgID], name)
		}
	}
	return result, rows.Err()
}

func loadAttachmentFilenamesForMessage(ctx context.Context, q pgxQuerier, msgID uuid.UUID) ([]string, error) {
	names, err := loadAttachmentFilenames(ctx, q, []uuid.UUID{msgID})
	if err != nil {
		return nil, err
	}
	return names[msgID], nil
}

func isSearchTimeoutErr(err error, ctx context.Context) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "57014"
}
