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
