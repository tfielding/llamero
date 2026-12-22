package meshcore

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tfielding/llamero/internal/markdown"
)

// MaxPartBytes is the most text one mesh message carries. The firmware takes a little more
// (about 150 bytes), but the MeshCore apps and other integrations keep to this so a message
// always fits.
const MaxPartBytes = 130

// ellipsis ends a reply that was cut because it needed more than the parts allowed.
const ellipsis = "…"

// plainRenderer turns the model's Markdown into plain text: formatting is dropped, links keep
// their address.
var plainRenderer = markdown.Renderer{
	Escape:     func(s string) string { return s },
	Bold:       func(s string) string { return s },
	Italic:     func(s string) string { return s },
	Strike:     func(s string) string { return s },
	InlineCode: func(s string) string { return s },
	CodeBlock:  func(lines []string) []string { return lines },
	Link: func(_ func(string) string, text, url string) string {
		if text == url {
			return url
		}
		return text + " (" + url + ")"
	},
}

var (
	blankLines = regexp.MustCompile(`\n{2,}`)
	spaces     = regexp.MustCompile(`[ \t]+`)
)

// plain is the model's Markdown as compact plain text: no formatting, single line breaks, and
// ASCII for the bullet and quote marks the converter uses (each saves two bytes on the air).
func plain(md string) string {
	s := markdown.To(md, plainRenderer)
	s = strings.NewReplacer("• ", "- ", "◦ ", "- ", "▍", "> ").Replace(s)
	return compact(s)
}

// compact trims every line, collapses runs of spaces and of blank lines.
func compact(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spaces.ReplaceAllString(l, " "))
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n"))
}

// split cuts text into at most maxParts messages of at most maxBytes bytes each. With more than
// one, each starts with its number ("1/2 "). Text that needs more than maxParts is cut at the
// end of the last part, which ends with "…".
func split(text string, maxBytes, maxParts int) []string {
	text = strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len(text) <= maxBytes {
		return []string{text}
	}
	if maxParts < 1 {
		maxParts = 1
	}
	// Room for the number: "9/9 " (or "10/10 " with ten parts or more).
	numbering := len(fmt.Sprintf("%d/%d ", maxParts, maxParts))
	budget := maxBytes
	if maxParts > 1 {
		budget -= numbering
	}
	var parts []string
	rest := text
	for len(parts) < maxParts && rest != "" {
		if len(parts) == maxParts-1 && len(rest) > budget {
			// The last part, and it doesn't all fit: cut it, with "…".
			parts = append(parts, strings.TrimSpace(cut(rest, budget-len(ellipsis)))+ellipsis)
			rest = ""
			break
		}
		part := cut(rest, budget)
		parts = append(parts, strings.TrimSpace(part))
		rest = strings.TrimSpace(rest[len(part):])
	}
	if len(parts) > 1 {
		for i := range parts {
			parts[i] = fmt.Sprintf("%d/%d %s", i+1, len(parts), parts[i])
		}
	}
	return parts
}

// cut is the start of s that fits in n bytes: all of s if it fits, else up to the last line
// break or space in the second half of those n bytes, else n bytes (never mid-character).
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	head := s[:n]
	if at := strings.LastIndexAny(head, "\n"); at >= n/2 {
		return head[:at+1]
	}
	if at := strings.LastIndexAny(head, " "); at >= n/2 {
		return head[:at+1]
	}
	return head
}
