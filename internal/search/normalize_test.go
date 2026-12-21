package search

import (
	"testing"
)

func TestNormalizeTextMongolianVariants(t *testing.T) {
	withFVS := "ᠮᠣᠩᠭᠣᠯ\u180B"
	without := "ᠮᠣᠩᠭᠣᠯ"
	if NormalizeText(withFVS) != NormalizeText(without) {
		t.Fatalf("FVS should be stripped: %q vs %q", NormalizeText(withFVS), NormalizeText(without))
	}

	withMVS := "ᠪᠠᠢᠨ\u180Eᠠ"
	withoutMVS := "ᠪᠠᠢᠨᠠ"
	if NormalizeText(withMVS) != NormalizeText(withoutMVS) {
		t.Fatalf("MVS should be stripped: %q vs %q", NormalizeText(withMVS), NormalizeText(withoutMVS))
	}

	nnbsp := "ᠤᠯᠤᠰ\u202Fᠤᠨ"
	space := "ᠤᠯᠤᠰ ᠤᠨ"
	if NormalizeText(nnbsp) != NormalizeText(space) {
		t.Fatalf("NNBSP should fold to space: %q vs %q", NormalizeText(nnbsp), NormalizeText(space))
	}
}

func TestNormalizeTextLatinAndWhitespace(t *testing.T) {
	got := NormalizeText("  Hello\tWORLD\n#mgl.nomio  ")
	want := "hello world #mgl.nomio"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestParseQueryTokens(t *testing.T) {
	tokens := ParseQueryTokens("  Hello   ᠮᠣᠩᠭᠣᠯ\u180B  extra1 extra2 extra3 extra4 ")
	if len(tokens) != MaxQueryTokens {
		t.Fatalf("expected %d tokens, got %v", MaxQueryTokens, tokens)
	}
	if tokens[0] != "hello" {
		t.Fatalf("first token = %q", tokens[0])
	}
	if tokens[1] != "ᠮᠣᠩᠭᠣᠯ" {
		t.Fatalf("mongolian token = %q", tokens[1])
	}
}

func TestEscapeLike(t *testing.T) {
	got := EscapeLike(`100%_off\sale`)
	want := `100\%\_off\\sale`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestHasTokenWithMinAlnum(t *testing.T) {
	if HasTokenWithMinAlnum([]string{"go", "群", "###", "..."}, 3) {
		t.Fatal("punctuation and short tokens must not satisfy min alnum 3")
	}
	if !HasTokenWithMinAlnum([]string{"###", "ᠮᠣᠩᠭᠣᠯ"}, 3) {
		t.Fatal("Traditional Mongolian word should satisfy min alnum 3")
	}
	if !HasTokenWithMinAlnum([]string{"go", "hello"}, 3) {
		t.Fatal("hello should satisfy min alnum 3")
	}
}
