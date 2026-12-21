package search

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	MaxSearchTextRunes = 8192
	MaxQueryRunes      = 100
	MaxQueryTokens     = 5
)

// NormalizeText normalizes Traditional Mongolian, CJK, Cyrillic, and Latin text
// identically at index time and query time.
func NormalizeText(raw string) string {
	if raw == "" {
		return ""
	}
	s := norm.NFC.String(raw)

	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true

	for _, r := range s {
		switch r {
		// Strip Mongolian FVS1-4, MVS, zero-width controls, BOM, soft hyphen
		case 0x180B, 0x180C, 0x180D, 0x180E, 0x180F,
			0x200B, 0x200C, 0x200D, 0xFEFF, 0x00AD:
			continue
		// Fold NNBSP, NBSP, and all whitespace into a single ASCII space
		case 0x202F, 0x00A0:
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}

		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}

		b.WriteRune(unicode.ToLower(r))
		lastSpace = false
	}

	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) > MaxSearchTextRunes {
		out = string([]rune(out)[:MaxSearchTextRunes])
	}
	return out
}

// ParseQueryTokens normalizes a search query and splits it into up to MaxQueryTokens AND terms.
func ParseQueryTokens(rawQuery string) []string {
	normQ := NormalizeText(rawQuery)
	if normQ == "" {
		return nil
	}
	if utf8.RuneCountInString(normQ) > MaxQueryRunes {
		normQ = string([]rune(normQ)[:MaxQueryRunes])
	}
	parts := strings.Fields(normQ)
	if len(parts) > MaxQueryTokens {
		parts = parts[:MaxQueryTokens]
	}
	return parts
}

// EscapeLike escapes %, _, and \ so user input cannot inject SQL LIKE wildcards.
func EscapeLike(token string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(token)
}

func RuneLen(s string) int {
	return utf8.RuneCountInString(s)
}

// AlnumRuneLen counts Unicode letters (including Traditional Mongolian, CJK, Cyrillic, Latin)
// and digits, matching what pg_trgm indexes as trigram characters.
func AlnumRuneLen(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

// IsASCIIAlnum reports whether s consists solely of ASCII letters or digits.
func IsASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// HasTokenWithMinAlnum reports whether at least one token contains >= min letter/digit runes.
func HasTokenWithMinAlnum(tokens []string, min int) bool {
	for _, t := range tokens {
		if AlnumRuneLen(t) >= min {
			return true
		}
	}
	return false
}
