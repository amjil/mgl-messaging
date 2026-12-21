package search

import (
	"strings"
	"unicode/utf8"
)

const snippetRadius = 60

// Snippet returns a preview around the first token hit in already-normalized text.
func Snippet(searchText string, tokens []string) string {
	if searchText == "" {
		return ""
	}
	runes := []rune(searchText)
	hit := firstHitIndex(searchText, tokens)
	if hit < 0 {
		if len(runes) <= snippetRadius*2 {
			return searchText
		}
		return string(runes[:snippetRadius*2]) + "…"
	}

	start := hit - snippetRadius
	if start < 0 {
		start = 0
	}
	end := hit + snippetRadius
	if first := tokens; len(first) > 0 {
		// Extend the window to cover the matched token itself.
		tokenRunes := utf8.RuneCountInString(firstMatchToken(searchText, tokens, hit))
		if hit+tokenRunes+snippetRadius > end {
			end = hit + tokenRunes + snippetRadius
		}
	}
	if end > len(runes) {
		end = len(runes)
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		b.WriteString("…")
	}
	return b.String()
}

func firstHitIndex(searchText string, tokens []string) int {
	best := -1
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		idx := strings.Index(searchText, tok)
		if idx < 0 {
			continue
		}
		runeIdx := utf8.RuneCountInString(searchText[:idx])
		if best < 0 || runeIdx < best {
			best = runeIdx
		}
	}
	return best
}

func firstMatchToken(searchText string, tokens []string, hit int) string {
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		idx := strings.Index(searchText, tok)
		if idx < 0 {
			continue
		}
		if utf8.RuneCountInString(searchText[:idx]) == hit {
			return tok
		}
	}
	return ""
}
