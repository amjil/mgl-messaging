package search

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractPlainTextIgnoresStructuralKeys(t *testing.T) {
	raw := json.RawMessage(`{
		"format": "mgl-richtext",
		"html": "<p>ignored when text exists</p>",
		"blocks": [
			{"type": "callout", "id": "b1", "text": "ᠮᠣᠩᠭᠣᠯ", "children": [
				{"type": "paragraph", "text": "hello"}
			]},
			{"type": "paragraph", "text": "world"}
		]
	}`)
	got := ExtractPlainText(raw, nil)
	if got != "ᠮᠣᠩᠭᠣᠯ hello world" {
		t.Fatalf("got %q", got)
	}
	if SearchTextFromContent(raw, nil) == "" {
		t.Fatal("normalized search text should not be empty")
	}
}

func TestExtractPlainTextNoticeAndFilename(t *testing.T) {
	raw := json.RawMessage(`{"title":"Nomio","text":"Notice body","link_url":"https://example.com"}`)
	got := ExtractPlainText(raw, []string{"report.pdf"})
	if got != "Nomio Notice body report.pdf" {
		t.Fatalf("got %q", got)
	}
}

func TestExtractPlainTextDoesNotIndexKeyNames(t *testing.T) {
	raw := json.RawMessage(`{"text":"hello"}`)
	got := SearchTextFromContent(raw, nil)
	if got != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestSnippet(t *testing.T) {
	text := "aaa bbb ccc target ddd eee"
	got := Snippet(text, []string{"target"})
	if got == "" {
		t.Fatal("empty snippet")
	}
	if !strings.Contains(got, "target") {
		t.Fatalf("snippet %q missing target", got)
	}
}

func TestExtractPlainTextSkipsReplyPreview(t *testing.T) {
	raw := json.RawMessage(`{
		"text": "new answer",
		"reply_preview": {"text": "old quoted text"}
	}`)
	got := ExtractPlainText(raw, nil)
	if got != "new answer" {
		t.Fatalf("expected reply_preview skipped, got %q", got)
	}
}

func TestSnippetFromOriginalPreservesMongolianFormattingAndCasing(t *testing.T) {
	original := "Amjil ᠤᠯᠤᠰ\u202Fᠤᠨ ᠪᠠᠢᠨ\u180Eᠠ ᠮᠣᠩᠭᠣᠯ\u180B Message"
	tokens := ParseQueryTokens("ᠤᠯᠤᠰ ᠤᠨ ᠪᠠᠢᠨᠠ")
	got := SnippetFromOriginal(original, tokens)

	if !strings.Contains(got, "ᠤᠯᠤᠰ\u202Fᠤᠨ") {
		t.Fatalf("expected NNBSP preserved in snippet, got %q", got)
	}
	if !strings.Contains(got, "ᠪᠠᠢᠨ\u180Eᠠ") {
		t.Fatalf("expected MVS preserved in snippet, got %q", got)
	}
	if !strings.Contains(got, "ᠮᠣᠩᠭᠣᠯ\u180B") {
		t.Fatalf("expected FVS preserved in snippet, got %q", got)
	}
	if !strings.Contains(got, "Amjil") || !strings.Contains(got, "Message") {
		t.Fatalf("expected original Latin casing preserved, got %q", got)
	}
}
