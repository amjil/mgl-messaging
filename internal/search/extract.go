package search

import (
	"encoding/json"
	"html"
	"regexp"
	"sort"
	"strings"
)

// Text-bearing keys extracted from message content. Structural keys such as
// type/id/style/url/object_key are ignored so queries like "text" cannot match
// every rich-text payload.
var extractKeys = map[string]struct{}{
	"text":          {},
	"content":       {},
	"title":         {},
	"body":          {},
	"filename":      {},
	"file_name":     {},
	"original_name": {},
}

var skipKeys = map[string]struct{}{
	"type":            {},
	"id":              {},
	"style":           {},
	"url":             {},
	"object_key":      {},
	"format":          {},
	"source":          {},
	"event_type":      {},
	"link_url":        {},
	"link_label":      {},
	"reply_to":        {},
	"html":            {},
	"checked":         {},
	"collapsed":       {},
	"number":          {},
	"storage_file_id": {},
	"attachment_id":   {},
	"attachment_type": {},
}

var htmlTagRe = regexp.MustCompile(`(?s)<[^>]*>`)

// ExtractPlainText recursively collects searchable text from message content JSON.
// Adjacent blocks are joined with a single space.
func ExtractPlainText(content json.RawMessage, extraNames []string) string {
	parts := make([]string, 0, 8)
	if len(content) > 0 && json.Valid(content) {
		var v any
		if err := json.Unmarshal(content, &v); err == nil {
			collectText(v, "", &parts)
			if len(parts) == 0 {
				if htmlFallback := topLevelHTML(v); htmlFallback != "" {
					parts = append(parts, htmlFallback)
				}
			}
		}
	}
	for _, name := range extraNames {
		name = strings.TrimSpace(name)
		if name != "" {
			parts = append(parts, name)
		}
	}
	return strings.Join(parts, " ")
}

// SearchTextFromContent extracts and normalizes message content for indexing.
func SearchTextFromContent(content json.RawMessage, extraNames []string) string {
	return NormalizeText(ExtractPlainText(content, extraNames))
}

func collectText(v any, key string, parts *[]string) {
	switch t := v.(type) {
	case string:
		if _, ok := extractKeys[key]; ok {
			if s := strings.TrimSpace(t); s != "" {
				*parts = append(*parts, s)
			}
		}
	case []any:
		for _, item := range t {
			collectText(item, key, parts)
		}
	case map[string]any:
		// Prefer stable extraction order: text-bearing keys first, then nested blocks/children.
		for _, k := range orderedKeys(t) {
			if _, skip := skipKeys[k]; skip {
				continue
			}
			child := t[k]
			if _, ok := extractKeys[k]; ok {
				collectText(child, k, parts)
				continue
			}
			collectText(child, k, parts)
		}
	}
}

func orderedKeys(m map[string]any) []string {
	preferred := []string{"title", "text", "body", "content", "blocks", "children", "filename", "file_name", "original_name"}
	seen := make(map[string]struct{}, len(m))
	out := make([]string, 0, len(m))
	for _, k := range preferred {
		if _, ok := m[k]; ok {
			out = append(out, k)
			seen[k] = struct{}{}
		}
	}
	rest := make([]string, 0, len(m))
	for k := range m {
		if _, ok := seen[k]; ok {
			continue
		}
		rest = append(rest, k)
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func topLevelHTML(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	raw, ok := m["html"].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return ""
	}
	stripped := htmlTagRe.ReplaceAllString(raw, " ")
	stripped = html.UnescapeString(stripped)
	return strings.TrimSpace(stripped)
}

// FilenameFromMetadata reads a display filename from attachment metadata JSON.
func FilenameFromMetadata(metadata json.RawMessage) string {
	if len(metadata) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(metadata, &m); err != nil {
		return ""
	}
	for _, k := range []string{"filename", "file_name", "original_name", "name"} {
		if s, ok := m[k].(string); ok {
			if name := strings.TrimSpace(s); name != "" {
				return name
			}
		}
	}
	return ""
}
