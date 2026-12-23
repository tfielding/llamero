package meshcore

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tfielding/llamero/internal/markdown"
)

// MaxPartBytes is the most text one mesh message carries, in bytes of UTF-8. The firmware refuses
// more than 160 (MAX_TEXT_LEN in its BaseChatMesh.h), and MeshCore's companion protocol document
// says to keep messages to 133 characters: this is within both.
const MaxPartBytes = 130

// cutMark ends the text of a reply that needed more than the parts allowed.
const cutMark = "… [cut]"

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

// split divides text into at most maxParts messages of at most maxBytes bytes each. With more
// than one, each starts with its number ("1/2 "). Text that needs more than maxParts is cut
// (wasCut), and ends with cutMark. note, if any, is a short line that goes after the text and is
// always sent whole: the text makes room for it.
func split(text, note string, maxBytes, maxParts int) (parts []string, wasCut bool) {
	text = strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "")
	text = strings.TrimSpace(text)
	if text == "" && note == "" {
		return nil, false
	}
	if whole := withNote(text, note); len(whole) <= maxBytes {
		return []string{whole}, false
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
	rest := text
	for {
		if last := withNote(rest, note); len(last) <= budget {
			parts = append(parts, last)
			break
		}
		if len(parts) == maxParts-1 {
			// The last part, and it doesn't all fit: cut the text, not the note.
			room := budget - len(cutMark)
			if note != "" {
				room -= len("\n" + note)
			}
			parts = append(parts, withNote(strings.TrimSpace(cut(rest, room))+cutMark, note))
			wasCut = true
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
	return parts, wasCut
}

// withNote is text with note on a line below it; either may be empty.
func withNote(text, note string) string {
	if text == "" || note == "" {
		return text + note
	}
	return text + "\n" + note
}

// cut is the start of s that fits in n bytes: all of s if it fits, else up to a line break in the
// second half of those n bytes, else up to the last space. Only a word that wouldn't fit in n
// bytes by itself is broken (never mid-character): a long address, or a language written without
// spaces.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	head := s[:n]
	if s[n] == '\n' {
		return head
	}
	if at := strings.LastIndexByte(head, '\n'); at >= n/2 {
		return head[:at+1]
	}
	if s[n] == ' ' {
		return head
	}
	at := strings.LastIndexAny(head, " \n")
	if at < 0 {
		return head
	}
	word := s[at+1:]
	if end := strings.IndexAny(word, " \n"); end >= 0 {
		word = word[:end]
	}
	if len(word) > n {
		return head
	}
	return head[:at+1]
}
