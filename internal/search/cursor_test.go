package search

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCursorRoundTrip(t *testing.T) {
	id := uuid.MustParse("7f3b0000-0000-0000-0000-000000000001")
	ts := time.Date(2026, 12, 20, 12, 30, 11, 0, time.UTC)
	qh := QueryFingerprint("hello", nil, nil, nil, nil)
	enc := EncodeCursor(ts, id, qh)
	got, err := DecodeCursor(enc, qh)
	if err != nil {
		t.Fatal(err)
	}
	if got.MessageID != id || !got.CreatedAt.Equal(ts) || got.QueryHash != qh {
		t.Fatalf("decoded %#v", got)
	}
}

func TestCursorRejectsMismatchedQuery(t *testing.T) {
	id := uuid.New()
	enc := EncodeCursor(time.Now().UTC(), id, "aaaa")
	if _, err := DecodeCursor(enc, "bbbb"); err == nil {
		t.Fatal("expected mismatch error")
	}
}
