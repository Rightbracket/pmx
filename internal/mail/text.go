// Package mail turns raw message parts into text an agent can read safely:
// transfer and charset decoding, HTML to text, quote stripping, truncation
// and the untrusted-content wrapper (DESIGN.md §8).
package mail

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sentinels that wrap every body, so an agent can tell mail content from
// pmx's own output.
const (
	UntrustedOpen  = "<<<UNTRUSTED_EMAIL_CONTENT"
	UntrustedClose = "UNTRUSTED_EMAIL_CONTENT>>>"
)

// Wrap puts a body between the untrusted-content sentinels. A sentinel that
// appears inside the body is defused, so mail cannot fake the end of its own
// wrapper.
func Wrap(body string) string {
	body = strings.ReplaceAll(body, UntrustedClose, "UNTRUSTED_EMAIL_CONTENT>>")
	body = strings.ReplaceAll(body, UntrustedOpen, "<<UNTRUSTED_EMAIL_CONTENT")
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return UntrustedOpen + "\n" + UntrustedClose
	}
	return UntrustedOpen + "\n" + body + "\n" + UntrustedClose
}

// OneLine makes a sender-controlled string safe for a single output field:
// control characters and line breaks become spaces, runs of space collapse,
// and invalid UTF-8 is replaced.
func OneLine(s string) string {
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || isInvisible(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// Snippet makes the start of a body fit one output field: a single line of at
// most max characters, ending in "…" when text was cut. The wrapper sentinels
// are defused as in Wrap, so a snippet cannot pass for the end of a body.
func Snippet(text string, max int) string {
	s := OneLine(text)
	s = strings.ReplaceAll(s, UntrustedClose, "UNTRUSTED_EMAIL_CONTENT>>")
	s = strings.ReplaceAll(s, UntrustedOpen, "<<UNTRUSTED_EMAIL_CONTENT")
	out, _, cut := Window(s, 0, max)
	if cut {
		return strings.TrimRight(out, " ") + "…"
	}
	return out
}

// isInvisible reports format characters that hide or reorder text: zero-width
// characters, bidirectional overrides and the byte-order mark.
func isInvisible(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200F, r >= 0x202A && r <= 0x202E, r >= 0x2060 && r <= 0x2064,
		r >= 0x2066 && r <= 0x2069, r == 0xFEFF, r == 0x00AD:
		return true
	}
	return false
}

// Clean normalizes a decoded body: CRLF to LF, invisible and control
// characters removed (tabs and newlines stay), trailing space trimmed, and at
// most one blank line in a row.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == 0x00A0:
			b.WriteByte(' ')
		case unicode.IsControl(r) || isInvisible(r):
		default:
			b.WriteRune(r)
		}
	}
	lines := strings.Split(b.String(), "\n")
	out := lines[:0]
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return strings.Trim(strings.Join(out, "\n"), "\n")
}

// Window returns max characters of s starting at character offset, the total
// character count, and whether anything after the window was cut. max <= 0
// means no limit.
func Window(s string, offset, max int) (out string, total int, truncated bool) {
	total = utf8.RuneCountInString(s)
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return "", total, false
	}
	start := byteOffset(s, offset)
	rest := s[start:]
	if max <= 0 || total-offset <= max {
		return rest, total, false
	}
	return rest[:byteOffset(rest, max)], total, true
}

func byteOffset(s string, chars int) int {
	n := 0
	for i := range s {
		if n == chars {
			return i
		}
		n++
	}
	return len(s)
}

var (
	// "On Mon, 7 Dec 2026 at 09:14, Alice <a@example.org> wrote:" and friends.
	// A long attribution wraps, so the tail may stand on a line of its own.
	attributionRE = regexp.MustCompile(`(?i)^(on\b.*\bwrote:|le\b.*\ba écrit\s*:|am\b.*\bschrieb.*:|el\b.*\bescribió:)\s*$`)
	wroteTailRE   = regexp.MustCompile(`(?i)\b(wrote|a écrit|schrieb|escribió)\s*:\s*$`)
	// Separators that start a forwarded or quoted original.
	originalRE = regexp.MustCompile(`(?i)^\s*-{2,}\s*(original message|forwarded message|ursprüngliche nachricht|message d'origine)\s*-{2,}\s*$`)
	outlookRE  = regexp.MustCompile(`(?i)^(from|von|de):\s.+$`)
	sentRE     = regexp.MustCompile(`(?i)^(sent|date|gesendet|envoyé):\s.+$`)
)

// StripQuotes removes quoted earlier messages from a plain-text body: lines
// starting with ">", the "On … wrote:" line above them, and everything after
// an "Original Message" separator or an Outlook-style header block. It
// returns the remaining text and how many lines it removed.
func StripQuotes(s string) (string, int) {
	lines := strings.Split(s, "\n")
	cut := len(lines)
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if originalRE.MatchString(t) {
			cut = i
			break
		}
		// Outlook: "From: …" directly followed by "Sent: …".
		if outlookRE.MatchString(t) && i+1 < len(lines) && sentRE.MatchString(strings.TrimSpace(lines[i+1])) {
			cut = i
			break
		}
	}
	removed := len(lines) - cut
	lines = lines[:cut]

	keep := make([]bool, len(lines))
	for i, l := range lines {
		keep[i] = !strings.HasPrefix(strings.TrimLeft(l, " \t"), ">")
	}
	// Drop the attribution line (or wrapped pair of lines) that introduces a
	// quoted block.
	for i := range lines {
		if keep[i] || (i > 0 && !keep[i-1]) {
			continue // not the first line of a quoted block
		}
		j := i - 1
		for j >= 0 && strings.TrimSpace(lines[j]) == "" {
			j--
		}
		if j < 0 {
			continue
		}
		t := strings.TrimSpace(lines[j])
		switch {
		case attributionRE.MatchString(t):
			keep[j] = false
		case wroteTailRE.MatchString(t) && j > 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(lines[j-1])), "on "):
			keep[j], keep[j-1] = false, false
		}
	}
	var out []string
	for i, l := range lines {
		if keep[i] {
			out = append(out, l)
		} else {
			removed++
		}
	}
	return Clean(strings.Join(out, "\n")), removed
}
