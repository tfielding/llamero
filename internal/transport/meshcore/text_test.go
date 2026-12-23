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
	if got, wasCut := split("  short  ", "", 130, 3); len(got) != 1 || got[0] != "short" || wasCut {
		t.Errorf("short text: %q, cut %v", got, wasCut)
	}
	if got, _ := split("  ", "", 130, 3); got != nil {
		t.Errorf("blank text: %q", got)
	}

	long := strings.Repeat("word ", 50) // 250 bytes
	parts, wasCut := split(long, "", 130, 3)
	if len(parts) != 2 || wasCut {
		t.Fatalf("got %d parts (cut %v), want 2: %q", len(parts), wasCut, parts)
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

	// One part allowed: cut, marked as cut, and no number.
	one, wasCut := split(long, "", 130, 1)
	if len(one) != 1 || !wasCut || len(one[0]) > 130 || !strings.HasSuffix(one[0], "word… [cut]") || strings.HasPrefix(one[0], "1/1") {
		t.Errorf("one part: %q, cut %v", one, wasCut)
	}
}

func TestSplitMultiByte(t *testing.T) {
	for name, text := range map[string]string{
		"emoji":    strings.Repeat("🌊", 100),                          // 4 bytes each, no spaces
		"cjk":      strings.Repeat("水位正常。", 40),                       // 3 bytes each, no spaces
		"accented": strings.TrimSpace(strings.Repeat("élève à ", 40)), // 1 and 2 bytes, with spaces
	} {
		t.Run(name, func(t *testing.T) {
			parts, wasCut := split(text, "", 130, 10)
			if wasCut || len(parts) < 3 {
				t.Fatalf("%d parts, cut %v", len(parts), wasCut)
			}
			joined := ""
			for i, p := range parts {
				if !utf8.ValidString(p) || len(p) > 130 {
					t.Errorf("part %d: %d bytes, valid %v", i+1, len(p), utf8.ValidString(p))
				}
				_, body, _ := strings.Cut(p, " ") // without its number
				joined += body
			}
			if strings.ReplaceAll(joined, " ", "") != strings.ReplaceAll(text, " ", "") {
				t.Errorf("text lost or changed:\n%s", joined)
			}

			parts, wasCut = split(text, "", 130, 2)
			if len(parts) != 2 || !wasCut || !strings.HasSuffix(parts[1], cutMark) || !utf8.ValidString(parts[1]) || len(parts[1]) > 130 {
				t.Errorf("two parts at most: %q, cut %v", parts, wasCut)
			}
		})
	}
}

func TestSplitKeepsWordsWhole(t *testing.T) {
	// A long address that starts early in the first part goes to the next part whole.
	url := "http://camera.example/view/driveway/recordings/clip-000123456789.mp4?download=true"
	parts, wasCut := split("Here is the camera page you asked about just now: "+url+" and a few more words", "", 130, 3)
	if wasCut || len(parts) != 2 || !strings.Contains(parts[1], url) {
		t.Errorf("address not whole: %q", parts)
	}

	// A word longer than a part has to be broken, and loses nothing.
	word := strings.Repeat("x", 300)
	parts, wasCut = split("Token: "+word, "", 130, 5)
	joined := ""
	for _, p := range parts {
		if len(p) > 130 {
			t.Errorf("%d bytes: %q", len(p), p)
		}
		joined += p[len("1/3 "):]
	}
	if wasCut || len(parts) != 3 || joined != "Token: "+word {
		t.Errorf("long word: %q, cut %v", parts, wasCut)
	}

	// A word that ends exactly where the part does stays in it.
	if got := cut("aaaa bbbb cccc", 9); got != "aaaa bbbb" {
		t.Errorf("exact fit: %q", got)
	}
}

func TestSplitPartsCap(t *testing.T) {
	text := strings.Repeat("Check the sump pump and the floor drain. ", 60)
	for limit := 1; limit <= 10; limit++ {
		parts, wasCut := split(text, "", 130, limit)
		if len(parts) != limit || !wasCut {
			t.Errorf("limit %d: %d parts, cut %v", limit, len(parts), wasCut)
		}
		for i, p := range parts {
			if len(p) > 130 {
				t.Errorf("limit %d, part %d: %d bytes", limit, i+1, len(p))
			}
			if last := i == len(parts)-1; strings.HasSuffix(p, cutMark) != last {
				t.Errorf("limit %d, part %d of %d: only the last should say it was cut: %q", limit, i+1, len(parts), p)
			}
		}
	}
}

func TestSplitAlwaysSendsTheNote(t *testing.T) {
	const note = "(2 pictures not sent over the mesh)"
	// Every length, so that some leave too little room for the note after the last of the text.
	for n := 0; n <= 500; n++ {
		text := strings.TrimSpace(strings.Repeat("water ", n/6+1)[:n])
		for limit := 1; limit <= 3; limit++ {
			parts, wasCut := split(text, note, 130, limit)
			if len(parts) == 0 || len(parts) > limit {
				t.Fatalf("%d bytes, limit %d: %d parts", n, limit, len(parts))
			}
			for _, p := range parts {
				if len(p) > 130 {
					t.Errorf("%d bytes, limit %d: a part of %d bytes", n, limit, len(p))
				}
			}
			last := parts[len(parts)-1]
			if !strings.HasSuffix(last, note) || strings.Contains(last, cutMark+"\n"+note) != wasCut {
				t.Errorf("%d bytes, limit %d, cut %v: last part %q", n, limit, wasCut, last)
			}
		}
	}
}
