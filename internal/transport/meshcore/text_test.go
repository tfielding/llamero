package meshcore

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPlain(t *testing.T) {
	for in, want := range map[string]string{
		"**Water** in the *basement*.":           "Water in the basement.",
		"Two things:\n\n- the pump\n- the drain": "Two things:\n- the pump\n- the drain",
		"See [the cam](http://cam.lan/1)":        "See the cam (http://cam.lan/1)",
		"## Status\nAll   good":                  "Status\nAll good",
		"> quoted":                               "> quoted",
	} {
		if got := plain(in); got != want {
			t.Errorf("plain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplit(t *testing.T) {
	if got := split("  short  ", 130, 3); len(got) != 1 || got[0] != "short" {
		t.Errorf("short text: %q", got)
	}
	if got := split("  ", 130, 3); got != nil {
		t.Errorf("blank text: %q", got)
	}

	long := strings.Repeat("word ", 50) // 250 bytes
	parts := split(long, 130, 3)
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want 2: %q", len(parts), parts)
	}
	joined := ""
	for i, p := range parts {
		if len(p) > 130 {
			t.Errorf("part %d is %d bytes", i+1, len(p))
		}
		prefix := []string{"1/2 ", "2/2 "}[i]
		if !strings.HasPrefix(p, prefix) {
			t.Errorf("part %d: %q", i+1, p)
		}
		if strings.HasSuffix(strings.TrimPrefix(p, prefix), " wor") || strings.HasPrefix(strings.TrimPrefix(p, prefix), "d ") {
			t.Errorf("part %d is cut mid-word: %q", i+1, p)
		}
		joined += strings.TrimPrefix(p, prefix) + " "
	}
	if strings.Fields(joined) == nil || len(strings.Fields(joined)) != 50 {
		t.Errorf("words lost or added: %d", len(strings.Fields(joined)))
	}

	// One part allowed: cut, with "…", and no number.
	one := split(long, 130, 1)
	if len(one) != 1 || len(one[0]) > 130 || !strings.HasSuffix(one[0], "…") || strings.HasPrefix(one[0], "1/1") {
		t.Errorf("one part: %q", one)
	}

	// Multi-byte text is never cut mid-character.
	emoji := strings.Repeat("🌊", 100) // 400 bytes, no spaces
	for i, p := range split(emoji, 130, 4) {
		if !utf8.ValidString(p) || len(p) > 130 {
			t.Errorf("part %d: %d bytes, valid %v", i+1, len(p), utf8.ValidString(p))
		}
	}
}
