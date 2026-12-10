package mail

import (
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"path/filepath"
	"strings"

	"github.com/emersion/go-message/charset"
)

// Part is one leaf of a message's MIME tree.
type Part struct {
	// Path is the IMAP section number, for example [1 2] for part 1.2.
	Path []int
	// Type is the lower-case media type, for example "text/plain".
	Type        string
	Charset     string
	Encoding    string // Content-Transfer-Encoding
	Filename    string // decoded; empty when the part has none
	Disposition string // "attachment", "inline" or ""
	ContentID   string
	// Size is the encoded size in bytes, as the server reports it.
	Size int64
}

// IsAttachment reports whether a part is a file rather than message text.
// Inline images referenced from HTML count: they are files the sender chose
// to include.
func (p Part) IsAttachment() bool {
	if p.Disposition == "attachment" || p.Filename != "" {
		return true
	}
	return !strings.HasPrefix(p.Type, "text/") && !strings.HasPrefix(p.Type, "multipart/")
}

// DecodedSize estimates the size of the part's content after transfer
// decoding. Base64 mail is wrapped at 76 characters, so 78 bytes on the wire
// (with the line break) carry 57 bytes of content.
func (p Part) DecodedSize() int64 {
	if strings.EqualFold(p.Encoding, "base64") {
		return p.Size * 57 / 78
	}
	return p.Size
}

// Bodies picks the parts that carry the message text: the first text/plain
// and the first text/html part that are not attachments. Either may be nil.
func Bodies(parts []Part) (plain, html *Part) {
	for i := range parts {
		p := &parts[i]
		if p.IsAttachment() {
			continue
		}
		switch p.Type {
		case "text/plain":
			if plain == nil {
				plain = p
			}
		case "text/html":
			if html == nil {
				html = p
			}
		}
	}
	return plain, html
}

// Attachments returns the file parts, in message order. Their position in
// this list is the index `pmx attachment get` takes.
func Attachments(parts []Part) []Part {
	out := []Part{}
	for _, p := range parts {
		if p.IsAttachment() {
			out = append(out, p)
		}
	}
	return out
}

// TransferDecoder undoes a part's Content-Transfer-Encoding.
func TransferDecoder(r io.Reader, encoding string) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &skipWhitespace{r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// skipWhitespace drops line breaks and spaces, which base64 bodies contain
// and Go's decoder only partly tolerates.
type skipWhitespace struct{ r io.Reader }

func (s *skipWhitespace) Read(p []byte) (int, error) {
	for {
		n, err := s.r.Read(p)
		out := 0
		for _, c := range p[:n] {
			if c != '\r' && c != '\n' && c != ' ' && c != '\t' {
				p[out] = c
				out++
			}
		}
		if out > 0 || err != nil {
			return out, err
		}
	}
}

// DecodeText turns the raw bytes of a text part into UTF-8. An unknown
// charset is read as UTF-8 with invalid bytes replaced, and a transfer
// encoding error keeps whatever decoded before it.
func DecodeText(raw []byte, encoding, charsetName string) string {
	r := TransferDecoder(strings.NewReader(string(raw)), encoding)
	if charsetName != "" {
		if cr, err := charset.Reader(charsetName, r); err == nil {
			r = cr
		}
	}
	b, _ := io.ReadAll(r)
	return strings.ToValidUTF8(string(b), "�")
}

var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// DecodeHeader decodes RFC 2047 encoded words ("=?utf-8?B?…?="). Text that
// is not encoded, or cannot be decoded, comes back unchanged.
func DecodeHeader(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	if d, err := wordDecoder.DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// SafeFilename reduces a sender-chosen attachment name to something safe to
// create in a directory: no path, no leading dot, no control characters, a
// bounded length. An empty or unusable name becomes fallback.
func SafeFilename(name, fallback string) string {
	name = OneLine(name)
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', ':', '\x00':
			return '_'
		}
		return r
	}, name)
	name = strings.TrimLeft(name, ". ")
	name = strings.TrimSpace(name)
	if len(name) > 150 {
		ext := filepath.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		keep := 150 - len(ext)
		for keep > 0 && !isRuneStart(name[keep]) {
			keep--
		}
		name = name[:keep] + ext
	}
	if name == "" || name == "." || name == ".." {
		return fallback
	}
	return name
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
