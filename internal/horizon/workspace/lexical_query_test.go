package workspace

import (
	"slices"
	"testing"

	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestSanitizeLexicalQueryAndAnaphora(t *testing.T) {
	// 1. Natural-language Chinese question strips framing without boundary bigrams.
	got := sanitizeLexicalQuery("请问杭州周末酒店现在的最新预算是多少？")
	toks := hzstore.Tokens(got)
	for _, want := range []string{"杭州", "周末", "酒店", "预算"} {
		if !slices.Contains(toks, want) {
			t.Fatalf("expected token %q in %v (cleaned=%q)", want, toks, got)
		}
	}
	for _, unwanted := range []string{"请问", "问杭", "现在", "是多", "多少"} {
		if slices.Contains(toks, unwanted) {
			t.Fatalf("unexpected noise token %q in %v (cleaned=%q)", unwanted, toks, got)
		}
	}

	// 2. Single-character Han noun stands alone when possessive & modal particle are stripped.
	catToks := hzstore.Tokens(sanitizeLexicalQuery("我的猫呢？"))
	if !slices.Contains(catToks, "猫") {
		t.Fatalf("expected single-rune token '猫' in %v", catToks)
	}

	// 3. Real words containing '了' or '的' (e.g. 了解, 目的) remain intact!
	keepToks := hzstore.Tokens(sanitizeLexicalQuery("项目目的和了解情况"))
	for _, want := range []string{"目的", "了解"} {
		if !slices.Contains(keepToks, want) {
			t.Fatalf("expected %q to be preserved in %v", want, keepToks)
		}
	}

	// 4. English question strips stop words while keeping technical identifiers & numbers.
	enToks := hzstore.Tokens(sanitizeLexicalQuery("What is the current BGP hold-timer on core-01 in 2026?"))
	for _, want := range []string{"bgp", "hold-timer", "core-01", "2026"} {
		if !slices.Contains(enToks, want) {
			t.Fatalf("expected %q in %v", want, enToks)
		}
	}
	for _, unwanted := range []string{"what", "is", "the", "current"} {
		if slices.Contains(enToks, unwanted) {
			t.Fatalf("unexpected stop word %q in %v", unwanted, enToks)
		}
	}

	// 5. All-stopword query falls back to original trimmed query rather than returning empty.
	if fb := sanitizeLexicalQuery("what is it?"); fb == "" {
		t.Fatal("expected non-empty fallback for all-stopword query")
	}

	// 6. Anaphora detection & recent context extraction.
	if !isAnaphoricQuery("那就按上次定的预算订吧") {
		t.Fatal("expected Chinese anaphoric query to be detected")
	}
	if !isAnaphoricQuery("Book it using the budget we agreed on") {
		t.Fatal("expected English anaphoric query to be detected")
	}
	if isAnaphoricQuery("深圳南山办公室地址在哪里？") {
		t.Fatal("did not expect self-contained topic query to be marked anaphoric")
	}

	ctxStr := extractRecentLexicalContext([]hzretrieve.Message{
		{Role: "user", Text: "周末去杭州住西湖边怎么样？"},
		{Role: "assistant", Text: "西湖边有很多不错的民宿和酒店。"},
	})
	ctxToks := hzstore.Tokens(ctxStr)
	if !slices.Contains(ctxToks, "杭州") || !slices.Contains(ctxToks, "西湖") {
		t.Fatalf("expected recent user context tokens to contain 杭州 and 西湖, got %v (%q)", ctxToks, ctxStr)
	}
}

func TestMixedIndicLexicalQuery(t *testing.T) {
	cleaned := sanitizeLexicalQuery("What is cedar বাংলা बिल्ली 玄鲸?")
	for _, token := range []string{"cedar", "বাংলা", "बिल्ली", "玄鲸"} {
		if !slices.Contains(hzstore.Tokens(cleaned), token) {
			t.Errorf("missing %q in %q", token, cleaned)
		}
	}
}
