package message_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/conversation"
	"mgl-messaging/internal/message"
	"mgl-messaging/internal/model"
)

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL search integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("pool.Ping: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestMessageSearch_PostgresIntegration(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()

	// 1. Verify pg_trgm extracts trigrams for Traditional Mongolian on this DB locale.
	var trigrams []string
	if err := pool.QueryRow(ctx, `SELECT show_trgm('ᠮᠣᠩᠭᠣᠯ')`).Scan(&trigrams); err != nil {
		t.Fatalf("show_trgm failed (did you apply 004_message_search.sql?): %v", err)
	}
	if len(trigrams) == 0 {
		t.Logf("WARNING: show_trgm('ᠮᠣᠩᠭᠣᠯ') returned empty on current DB LC_CTYPE; " +
			"switch DB to PostgreSQL 15+ LOCALE_PROVIDER=icu (ICU_LOCALE='und') so GIN index accelerates Mongolian queries")
	}

	userA := uuid.New()
	userB := uuid.New()
	pA := model.Principal{UserID: userA, AppKey: "xamt"}
	pB := model.Principal{UserID: userB, AppKey: "xamt"}

	convSvc := conversation.NewService(pool, nil, nil, nil, 100)
	msgSvc := message.NewService(pool, nil, nil, nil, 10*time.Minute, nil, nil)

	convA, err := convSvc.CreateGroup(ctx, pA, "Search-Test-A", nil)
	if err != nil {
		t.Fatalf("CreateGroup A: %v", err)
	}
	convB, err := convSvc.CreateGroup(ctx, pB, "Search-Test-B", []uuid.UUID{userA})
	if err != nil {
		t.Fatalf("CreateGroup B: %v", err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM message_attachments WHERE message_id IN (SELECT message_id FROM messages WHERE conversation_id = ANY($1))`, []uuid.UUID{convA, convB})
		_, _ = pool.Exec(bg, `DELETE FROM messages WHERE conversation_id = ANY($1)`, []uuid.UUID{convA, convB})
		_, _ = pool.Exec(bg, `DELETE FROM conversation_members WHERE conversation_id = ANY($1)`, []uuid.UUID{convA, convB})
		_, _ = pool.Exec(bg, `DELETE FROM conversations WHERE conversation_id = ANY($1)`, []uuid.UUID{convA, convB})
	})

	// 2. Send a Traditional Mongolian message with FVS, MVS, NNBSP, and a reply_preview that must NOT be indexed.
	m1, err := msgSvc.Send(ctx, pA, message.SendInput{
		ConversationID:  convA,
		ClientMessageID: "it-m1-" + uuid.NewString(),
		MessageType:     "richtext",
		Content: json.RawMessage(`{
			"format": "mgl-richtext",
			"blocks": [{"type": "paragraph", "text": "Amjil ᠤᠯᠤᠰ\u202Fᠤᠨ ᠪᠠᠢᠨ\u180Eᠠ ᠮᠣᠩᠭᠣᠯ\u180B"}],
			"reply_preview": {"text": "quoted_secret_token"}
		}`),
	})
	if err != nil {
		t.Fatalf("Send m1: %v", err)
	}

	// Send extra messages around m1 for ListAround verification.
	m2, err := msgSvc.Send(ctx, pA, message.SendInput{
		ConversationID:  convA,
		ClientMessageID: "it-m2-" + uuid.NewString(),
		MessageType:     "text",
		Content:         json.RawMessage(`{"text":"second follow up message"}`),
	})
	if err != nil {
		t.Fatalf("Send m2: %v", err)
	}
	_, err = msgSvc.Send(ctx, pB, message.SendInput{
		ConversationID:  convB,
		ClientMessageID: "it-m3-" + uuid.NewString(),
		MessageType:     "text",
		Content:         json.RawMessage(`{"text":"Nomio ᠮᠣᠩᠭᠣᠯ report"}`),
	})
	if err != nil {
		t.Fatalf("Send m3: %v", err)
	}

	// 3. Query without FVS/MVS and with ASCII space instead of NNBSP: must hit m1 and preserve original snippet!
	res, err := msgSvc.Search(ctx, pA, message.SearchInput{
		Query:          "ᠤᠯᠤᠰ ᠤᠨ ᠪᠠᠢᠨᠠ",
		ConversationID: &convA,
	})
	if err != nil {
		t.Fatalf("Search Mongolian normalized: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].MessageID != m1.MessageID {
		t.Fatalf("expected hit m1, got %+v", res.Items)
	}
	snip := res.Items[0].Snippet
	if !strings.Contains(snip, "ᠤᠯᠤᠰ\u202Fᠤᠨ") || !strings.Contains(snip, "ᠪᠠᠢᠨ\u180Eᠠ") || !strings.Contains(snip, "Amjil") {
		t.Fatalf("snippet lost original Mongolian formatting or Latin casing: %q", snip)
	}

	// 4. reply_preview text must NOT match.
	resQuote, err := msgSvc.Search(ctx, pA, message.SearchInput{
		Query:          "quoted_secret_token",
		ConversationID: &convA,
	})
	if err != nil {
		t.Fatalf("Search reply_preview: %v", err)
	}
	if len(resQuote.Items) != 0 {
		t.Fatalf("expected 0 hits for reply_preview text, got %+v", resQuote.Items)
	}

	// 5. Cross-user isolation: userB is NOT in convA and cannot search convA even if passed explicitly.
	resIso, err := msgSvc.Search(ctx, pB, message.SearchInput{
		Query:           "ᠮᠣᠩᠭᠣᠯ",
		ConversationIDs: []uuid.UUID{convA, convB},
	})
	if err != nil {
		t.Fatalf("Search isolation: %v", err)
	}
	for _, h := range resIso.Items {
		if h.ConversationID == convA {
			t.Fatalf("userB leaked hit from unauthorized convA: %+v", h)
		}
	}

	// 6. Pure-punctuation unscoped query must be rejected with ErrShortQueryNeedsScope.
	if _, err := msgSvc.Search(ctx, pA, message.SearchInput{Query: "###"}); !errors.Is(err, message.ErrShortQueryNeedsScope) {
		t.Fatalf("expected ErrShortQueryNeedsScope for '###', got %v", err)
	}

	// 7. Edit updates search_text cleanly inside transaction (no pool deadlock).
	if _, err := msgSvc.Edit(ctx, pA, m2.MessageID, json.RawMessage(`{"text":"edited_unique_keyword"}`)); err != nil {
		t.Fatalf("Edit m2: %v", err)
	}
	resEdit, err := msgSvc.Search(ctx, pA, message.SearchInput{
		Query:          "edited_unique_keyword",
		ConversationID: &convA,
	})
	if err != nil || len(resEdit.Items) != 1 || resEdit.Items[0].MessageID != m2.MessageID {
		t.Fatalf("expected edited message hit, got res=%+v err=%v", resEdit, err)
	}

	// 8. Recall clears search_text so recalled messages disappear immediately.
	if err := msgSvc.Recall(ctx, pA, m2.MessageID); err != nil {
		t.Fatalf("Recall m2: %v", err)
	}
	resRecalled, err := msgSvc.Search(ctx, pA, message.SearchInput{
		Query:          "edited_unique_keyword",
		ConversationID: &convA,
	})
	if err != nil || len(resRecalled.Items) != 0 {
		t.Fatalf("recalled message must not appear in search, got res=%+v err=%v", resRecalled, err)
	}

	// 9. ListAround returns ascending sequence around anchor m1.
	around, err := msgSvc.ListAround(ctx, pA, convA, m1.MessageID, 10)
	if err != nil {
		t.Fatalf("ListAround: %v", err)
	}
	if around.AnchorMessageID != m1.MessageID || len(around.Items) != 2 || around.Items[0].Sequence >= around.Items[1].Sequence {
		t.Fatalf("unexpected ListAround result: %+v", around)
	}

	// 10. BackfillSearchText repopulates empty search_text idempotently.
	if _, err := pool.Exec(ctx, `UPDATE messages SET search_text = '' WHERE message_id = $1`, m1.MessageID); err != nil {
		t.Fatalf("clear search_text: %v", err)
	}
	updated, err := msgSvc.BackfillSearchText(ctx)
	if err != nil || updated < 1 {
		t.Fatalf("BackfillSearchText: updated=%d err=%v", updated, err)
	}
	updated2, err := msgSvc.BackfillSearchText(ctx)
	if err != nil || updated2 != 0 {
		t.Fatalf("expected idempotent second backfill (0 updated), got updated=%d err=%v", updated2, err)
	}
}
