package search

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const snippetRadius = 60

// SnippetFromOriginal locates the earliest token hit using the exact same normalization rules
// as NormalizeText, then slices the original text so Mongolian FVS/MVS/NNBSP and Latin casing
// remain intact for display.
func SnippetFromOriginal(original string, tokens []string) string {
	if strings.TrimSpace(original) == "" {
		return ""
	}
	nfc := norm.NFC.String(original)
	origRunes := []rune(nfc)

	normRunes := make([]rune, 0, len(origRunes))
	normToOrig := make([]int, 0, len(origRunes))
	lastSpace := true

	for i, r := range origRunes {
		switch r {
		case 0x180B, 0x180C, 0x180D, 0x180E, 0x180F,
			0x200B, 0x200C, 0x200D, 0xFEFF, 0x00AD:
			continue
		case 0x202F, 0x00A0:
			if !lastSpace {
				normRunes = append(normRunes, ' ')
				normToOrig = append(normToOrig, i)
				lastSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				normRunes = append(normRunes, ' ')
				normToOrig = append(normToOrig, i)
				lastSpace = true
			}
			continue
		}
		normRunes = append(normRunes, unicode.ToLower(r))
		normToOrig = append(normToOrig, i)
		lastSpace = false
	}

	// Trim trailing folded space to match NormalizeText output.
	for len(normRunes) > 0 && normRunes[len(normRunes)-1] == ' ' {
		normRunes = normRunes[:len(normRunes)-1]
		normToOrig = normToOrig[:len(normToOrig)-1]
	}
	if len(normRunes) == 0 {
		return ""
	}

	normStr := string(normRunes)
	hitNormIdx, hitTok := firstHit(normStr, tokens)

	var winStart, winEnd int
	if hitNormIdx < 0 {
		winStart = 0
		winEnd = min(len(origRunes), snippetRadius*2)
	} else {
		tokRuneLen := utf8.RuneCountInString(hitTok)
		if tokRuneLen < 1 {
			tokRuneLen = 1
		}
		endNormIdx := hitNormIdx + tokRuneLen - 1
		if endNormIdx >= len(normToOrig) {
			endNormIdx = len(normToOrig) - 1
		}
		origStart := normToOrig[hitNormIdx]
		origEnd := normToOrig[endNormIdx] + 1

		winStart = max(0, origStart-snippetRadius)
		winEnd = min(len(origRunes), origEnd+snippetRadius)
	}

	// Avoid slicing right before a combining/Mongolian format selector at snippet edges.
	if winStart > 0 {
		for winStart < winEnd && isTrailingFormatRune(origRunes[winStart]) {
			winStart++
		}
	}
	if winEnd < len(origRunes) {
		for winEnd < len(origRunes) && isTrailingFormatRune(origRunes[winEnd]) {
			winEnd++
		}
	}

	segment := collapsePreviewBreaks(origRunes[winStart:winEnd])
	if segment == "" {
		return ""
	}

	var b strings.Builder
	if winStart > 0 {
		b.WriteString("…")
	}
	b.WriteString(segment)
	if winEnd < len(origRunes) {
		b.WriteString("…")
	}
	return b.String()
}

// Snippet returns a fallback preview directly from already-normalized search_text.
func Snippet(searchText string, tokens []string) string {
	return SnippetFromOriginal(searchText, tokens)
}

func firstHit(normStr string, tokens []string) (int, string) {
	bestIdx := -1
	bestTok := ""
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		idx := strings.Index(normStr, tok)
		if idx < 0 {
			continue
		}
		runeIdx := utf8.RuneCountInString(normStr[:idx])
		if bestIdx < 0 || runeIdx < bestIdx {
			bestIdx = runeIdx
			bestTok = tok
		}
	}
	return bestIdx, bestTok
}

func isTrailingFormatRune(r rune) bool {
	switch r {
	case 0x180B, 0x180C, 0x180D, 0x180E, 0x180F, 0x200B, 0x200C, 0x200D:
		return true
	}
	return unicode.Is(unicode.Mn, r)
}

// collapsePreviewBreaks folds raw line breaks/tabs into spaces while preserving NNBSP (U+202F) and FVS/MVS.
func collapsePreviewBreaks(runes []rune) string {
	var b strings.Builder
	b.Grow(len(runes) * 2)
	prevBreakSpace := false
	for _, r := range runes {
		if r == '\r' || r == '\n' || r == '\t' {
			if !prevBreakSpace {
				b.WriteByte(' ')
				prevBreakSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevBreakSpace = false
	}
	return strings.Trim(b.String(), " \t\r\n")
}
