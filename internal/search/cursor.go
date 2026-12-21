package search

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Cursor struct {
	CreatedAt time.Time `json:"-"`
	MessageID uuid.UUID `json:"-"`
	QueryHash string    `json:"qh"`
	rawTime   string    `json:"t"`
	rawID     string    `json:"id"`
}

type cursorWire struct {
	T  string `json:"t"`
	ID string `json:"id"`
	QH string `json:"qh"`
}

// QueryFingerprint hashes the normalized query and filters so a cursor cannot be
// replayed against a different search.
func QueryFingerprint(q string, conversationIDs []uuid.UUID, senderID *uuid.UUID, after, before *time.Time) string {
	var b strings.Builder
	b.WriteString(q)
	b.WriteByte('|')
	for i, id := range conversationIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(id.String())
	}
	b.WriteByte('|')
	if senderID != nil {
		b.WriteString(senderID.String())
	}
	b.WriteByte('|')
	if after != nil {
		b.WriteString(after.UTC().Format(time.RFC3339Nano))
	}
	b.WriteByte('|')
	if before != nil {
		b.WriteString(before.UTC().Format(time.RFC3339Nano))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:4])
}

func EncodeCursor(createdAt time.Time, messageID uuid.UUID, queryHash string) string {
	payload, _ := json.Marshal(cursorWire{
		T:  createdAt.UTC().Format(time.RFC3339Nano),
		ID: messageID.String(),
		QH: queryHash,
	})
	return base64.RawURLEncoding.EncodeToString(payload)
}

func DecodeCursor(raw, expectedHash string) (*Cursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	buf, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor")
	}
	var wire cursorWire
	if err := json.Unmarshal(buf, &wire); err != nil {
		return nil, fmt.Errorf("invalid cursor")
	}
	if wire.QH == "" || wire.QH != expectedHash {
		return nil, fmt.Errorf("cursor does not match current query")
	}
	ts, err := time.Parse(time.RFC3339Nano, wire.T)
	if err != nil {
		ts, err = time.Parse(time.RFC3339, wire.T)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor")
		}
	}
	id, err := uuid.Parse(wire.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor")
	}
	return &Cursor{
		CreatedAt: ts,
		MessageID: id,
		QueryHash: wire.QH,
	}, nil
}
