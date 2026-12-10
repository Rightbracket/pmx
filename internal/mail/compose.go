package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	netmail "net/mail"
	"path/filepath"
	"strings"
	"time"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
)

// Address is one mailbox of a header such as To.
type Address struct {
	Name string
	Addr string
}

func (a Address) String() string {
	if a.Name == "" {
		return a.Addr
	}
	return (&netmail.Address{Name: a.Name, Address: a.Addr}).String()
}

// ParseAddresses reads addresses as people type them: "a@example.org",
// "Ann <a@example.org>", several separated by commas. Every one must be a
// complete address.
func ParseAddresses(values ...string) ([]Address, error) {
	var out []Address
	seen := map[string]bool{}
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("address %q contains a line break", v)
		}
		list, err := netmail.ParseAddressList(v)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address: %s", v, strings.TrimPrefix(err.Error(), "mail: "))
		}
		for _, a := range list {
			local, domain, ok := strings.Cut(a.Address, "@")
			if !ok || local == "" || !strings.Contains(domain, ".") {
				return nil, fmt.Errorf("%q is not a complete address", a.Address)
			}
			key := strings.ToLower(a.Address)
			if !seen[key] {
				seen[key] = true
				out = append(out, Address{Name: OneLine(a.Name), Addr: a.Address})
			}
		}
	}
	return out, nil
}

// File is one attachment of an outgoing message.
type File struct {
	Name string
	Type string // media type, for example "application/pdf"
	Data []byte
}

// TypeOf guesses a file's media type from its name.
func TypeOf(name string) string {
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); t != "" {
		if base, _, err := mime.ParseMediaType(t); err == nil {
			return base
		}
	}
	return "application/octet-stream"
}

// part is a body part kept as it was found: its content headers and its
// decoded content.
type part struct {
	header message.Header
	body   []byte
}

// entity turns a part into something that can be written under a header.
// The body of a single part is its decoded content, which the writer encodes
// as the header says. A multipart body is kept as the stream it was, with
// its inner parts untouched.
func (p part) entity(h message.Header) (*message.Entity, error) {
	if typ, _, _ := h.ContentType(); strings.HasPrefix(strings.ToLower(typ), "multipart/") {
		e, err := message.New(h, bytes.NewReader(p.body))
		if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
			return nil, err
		}
		return e, nil
	}
	return &message.Entity{Header: h, Body: bytes.NewReader(p.body)}, nil
}

// Outgoing is a message being written: a draft before it is stored, or one
// read back to be changed.
type Outgoing struct {
	From        Address
	To, Cc, Bcc []Address
	Subject     string
	// InReplyTo and References thread a reply (message IDs without <>).
	InReplyTo  string
	References []string
	Date       time.Time

	// Text is the plain-text body. When HasText is false the body is kept,
	// whatever a mail program made of it (HTML, alternatives, inline images).
	Text    string
	HasText bool
	kept    []part

	Files []File
}

// SetText replaces the body with plain text.
func (o *Outgoing) SetText(text string) {
	o.Text, o.HasText, o.kept = text, true, nil
}

// Limits of what pmx writes. Proton's own limit for a message is 25 MB.
const (
	MaxBodyBytes       = 1 << 20
	MaxAttachmentBytes = 25 << 20
	MaxAttachments     = 100
)

func idList(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "<" + id + ">"
	}
	return strings.Join(out, " ")
}

func addrs(list []Address) []*gomail.Address {
	out := make([]*gomail.Address, len(list))
	for i, a := range list {
		out[i] = &gomail.Address{Name: a.Name, Address: a.Addr}
	}
	return out
}

// crlf gives text the line endings mail uses and exactly one at the end.
func crlf(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text = strings.TrimRight(text, "\n") + "\n"
	return strings.ReplaceAll(text, "\n", "\r\n")
}

// NewMessageID makes a Message-ID (without <>) under the sender's domain.
func NewMessageID(from string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	_, domain, ok := strings.Cut(from, "@")
	if !ok || domain == "" {
		domain = "pmx.invalid"
	}
	return hex.EncodeToString(b[:]) + "@" + domain, nil
}

// Bytes renders the message for APPEND. Every call makes a new Message-ID:
// a stored draft is replaced, never edited, and two messages should not
// share an ID.
func (o *Outgoing) Bytes() ([]byte, error) {
	switch {
	case o.From.Addr == "":
		return nil, errors.New("the message has no sender")
	case len(o.Text) > MaxBodyBytes:
		return nil, fmt.Errorf("the body is %d bytes; pmx writes at most %d", len(o.Text), MaxBodyBytes)
	case len(o.Files) > MaxAttachments:
		return nil, fmt.Errorf("%d attachments; a message takes at most %d", len(o.Files), MaxAttachments)
	}
	total := 0
	for _, f := range o.Files {
		total += len(f.Data)
	}
	if total > MaxAttachmentBytes {
		return nil, fmt.Errorf("the attachments are %d bytes together; a message takes at most %d", total, MaxAttachmentBytes)
	}

	var h gomail.Header
	date := o.Date
	if date.IsZero() {
		date = time.Now()
	}
	h.SetDate(date)
	h.SetAddressList("From", addrs([]Address{o.From}))
	for key, list := range map[string][]Address{"To": o.To, "Cc": o.Cc, "Bcc": o.Bcc} {
		if len(list) > 0 {
			h.SetAddressList(key, addrs(list))
		}
	}
	h.SetSubject(OneLine(o.Subject))
	id, err := NewMessageID(o.From.Addr)
	if err != nil {
		return nil, err
	}
	h.SetMessageID(id)
	if o.InReplyTo != "" {
		h.Set("In-Reply-To", "<"+o.InReplyTo+">")
	}
	if len(o.References) > 0 {
		h.Set("References", idList(o.References))
	}
	h.Set("MIME-Version", "1.0")

	var parts []part
	if o.HasText || len(o.kept) == 0 {
		var ph message.Header
		ph.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
		parts = append(parts, part{header: ph, body: []byte(crlf(o.Text))})
	} else {
		parts = append(parts, o.kept...)
	}
	for _, f := range o.Files {
		var ph message.Header
		name := SafeFilename(f.Name, "attachment")
		typ := f.Type
		if typ == "" {
			typ = TypeOf(name)
		}
		ph.SetContentType(typ, map[string]string{"name": name})
		ph.SetContentDisposition("attachment", map[string]string{"filename": name})
		ph.Set("Content-Transfer-Encoding", "base64")
		parts = append(parts, part{header: ph, body: f.Data})
	}

	var root *message.Entity
	if len(parts) == 1 {
		// One part is the message itself: its content headers join the others.
		for f := parts[0].header.Fields(); f.Next(); {
			h.Set(f.Key(), f.Value())
		}
		if root, err = parts[0].entity(h.Header); err != nil {
			return nil, err
		}
	} else {
		entities := make([]*message.Entity, len(parts))
		for i, p := range parts {
			if entities[i], err = p.entity(p.header.Copy()); err != nil {
				return nil, err
			}
		}
		h.SetContentType("multipart/mixed", nil)
		if root, err = message.NewMultipart(h.Header, entities); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	if err := root.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fromGomail(list []*gomail.Address) []Address {
	var out []Address
	for _, a := range list {
		if a != nil && a.Address != "" {
			out = append(out, Address{Name: OneLine(a.Name), Addr: a.Address})
		}
	}
	return out
}

// contentHeader keeps only the headers that describe a part's content.
func contentHeader(h message.Header) message.Header {
	var out message.Header
	for f := h.Fields(); f.Next(); {
		if strings.HasPrefix(strings.ToLower(f.Key()), "content-") {
			out.Add(f.Key(), f.Value())
		}
	}
	return out
}

// ParseOutgoing reads a stored draft back, so that it can be written again
// with some of it changed. Attachments come back as files; everything else
// in the body is kept as it is until SetText replaces it.
func ParseOutgoing(raw []byte) (*Outgoing, error) {
	tolerate := func(err error) error {
		if err == nil || message.IsUnknownCharset(err) || message.IsUnknownEncoding(err) {
			return nil
		}
		return err
	}
	e, err := message.Read(bytes.NewReader(raw))
	if tolerate(err) != nil {
		return nil, err
	}
	h := gomail.Header{Header: e.Header}
	o := &Outgoing{}
	list := func(key string) []Address {
		l, _ := h.AddressList(key)
		return fromGomail(l)
	}
	if from := list("From"); len(from) > 0 {
		o.From = from[0]
	}
	o.To, o.Cc, o.Bcc = list("To"), list("Cc"), list("Bcc")
	o.Subject, _ = h.Subject()
	if ids, _ := h.MsgIDList("In-Reply-To"); len(ids) > 0 {
		o.InReplyTo = ids[0]
	}
	o.References, _ = h.MsgIDList("References")

	keep := func(ph message.Header, body io.Reader) error {
		data, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		kept := part{header: contentHeader(ph), body: data}
		// The reader has already turned a text part into UTF-8.
		if typ, params, err := kept.header.ContentType(); err == nil && strings.HasPrefix(strings.ToLower(typ), "text/") {
			params["charset"] = "utf-8"
			kept.header.SetContentType(typ, params)
		}
		o.kept = append(o.kept, kept)
		return nil
	}
	typ, _, _ := e.Header.ContentType()
	mr := e.MultipartReader()
	if mr == nil || !strings.EqualFold(typ, "multipart/mixed") {
		// The whole message is its body.
		return o, keep(e.Header, e.Body)
	}
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if tolerate(err) != nil {
			return nil, err
		}
		disp, dparams, _ := p.Header.ContentDisposition()
		ptype, tparams, _ := p.Header.ContentType()
		name := dparams["filename"]
		if name == "" {
			name = tparams["name"]
		}
		if strings.EqualFold(disp, "attachment") || (name != "" && !strings.HasPrefix(strings.ToLower(ptype), "multipart/")) {
			data, err := io.ReadAll(p.Body)
			if err != nil {
				return nil, err
			}
			o.Files = append(o.Files, File{Name: name, Type: ptype, Data: data})
			continue
		}
		if err := keep(p.Header, p.Body); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// KeptText returns the body as plain text when the kept body is a single
// text/plain part, which is what pmx itself writes.
func (o *Outgoing) KeptText() (string, bool) {
	if o.HasText {
		return o.Text, true
	}
	if len(o.kept) != 1 {
		return "", false
	}
	typ, _, _ := o.kept[0].header.ContentType()
	if typ != "" && !strings.EqualFold(typ, "text/plain") {
		return "", false
	}
	return strings.ToValidUTF8(string(o.kept[0].body), "�"), true
}
