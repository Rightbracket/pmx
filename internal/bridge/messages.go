package bridge

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/Rightbracket/pmx/internal/mail"
)

// System mailbox names (DESIGN.md §3).
const (
	Inbox   = "INBOX"
	AllMail = "All Mail"
	Starred = "Starred"
	Trash   = "Trash"
	Spam    = "Spam"
	Archive = "Archive"
	Drafts  = "Drafts"
	Sent    = "Sent"
)

// MessageIDHeader is the fallback identity of a message that has no
// X-Pm-Internal-Id.
const MessageIDHeader = "Message-Id"

// MailboxState is what opening a mailbox reports.
type MailboxState struct {
	Name        string
	UIDValidity uint32
	Messages    uint32
}

// Examine opens a mailbox read-only, so reading never changes \Seen
// (CLAUDE.md safety rule 4). Opening the mailbox that is already open is free.
func (s *Session) Examine(mailbox string) (MailboxState, error) {
	if s.open != nil && s.open.Name == mailbox && !s.writable {
		return *s.open, nil
	}
	s.open, s.writable = nil, false
	data, err := s.c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return MailboxState{}, protoErr("EXAMINE "+mailbox, err)
	}
	s.open = &MailboxState{Name: mailbox, UIDValidity: data.UIDValidity, Messages: data.NumMessages}
	return *s.open, nil
}

// Forget drops what the session remembers about the open mailbox, so the
// next Examine or Select opens it anew and sees what has arrived since.
func (s *Session) Forget() { s.open, s.writable = nil, false }

// HeaderMatch asks for a header that contains Value. Bridge matches
// substrings and ignores case.
type HeaderMatch struct{ Key, Value string }

// Criteria is a search. All set fields must match.
type Criteria struct {
	To, Subject, Text string
	// From matches a message whose sender contains any one of these.
	From []string
	// Since is inclusive and Before exclusive; both look at the day a
	// message arrived.
	Since, Before   time.Time
	Unread, Starred bool
	// AnyHeader matches a message with at least one of these headers.
	AnyHeader []HeaderMatch
}

func (c Criteria) imap() *imap.SearchCriteria {
	out := &imap.SearchCriteria{Since: c.Since, Before: c.Before}
	add := func(key, value string) {
		if value != "" {
			out.Header = append(out.Header, imap.SearchCriteriaHeaderField{Key: key, Value: value})
		}
	}
	if len(c.From) > 0 {
		senders := make([]HeaderMatch, len(c.From))
		for i, f := range c.From {
			senders[i] = HeaderMatch{Key: "From", Value: f}
		}
		out.And(anyHeader(senders))
	}
	add("To", c.To)
	add("Subject", c.Subject)
	if c.Text != "" {
		out.Text = []string{c.Text}
	}
	if c.Unread {
		out.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	if c.Starred {
		out.Flag = []imap.Flag{imap.FlagFlagged}
	}
	if len(c.AnyHeader) > 0 {
		out.And(anyHeader(c.AnyHeader))
	}
	return out
}

// anyHeader builds a balanced OR tree, so a long list does not nest deeply.
func anyHeader(list []HeaderMatch) *imap.SearchCriteria {
	if len(list) == 1 {
		return &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: list[0].Key, Value: list[0].Value}}}
	}
	mid := len(list) / 2
	return &imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{*anyHeader(list[:mid]), *anyHeader(list[mid:])}}}
}

// MaxOrTerms is how many alternatives one SEARCH command carries. A longer
// AnyHeader list is searched in several commands and the results joined, so
// that no single command grows without bound.
const MaxOrTerms = 200

// Search returns the UIDs in the open mailbox that match, in ascending order.
func (s *Session) Search(c Criteria) ([]uint32, error) {
	if s.open == nil {
		return nil, &Error{Kind: Protocol, Msg: "SEARCH with no mailbox open"}
	}
	if s.open.Messages == 0 {
		return nil, nil
	}
	if len(c.AnyHeader) <= MaxOrTerms {
		return s.search(c)
	}
	seen := map[uint32]bool{}
	var out []uint32
	for i := 0; i < len(c.AnyHeader); i += MaxOrTerms {
		part := c
		part.AnyHeader = c.AnyHeader[i:min(i+MaxOrTerms, len(c.AnyHeader))]
		uids, err := s.search(part)
		if err != nil {
			return nil, err
		}
		for _, u := range uids {
			if !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (s *Session) search(c Criteria) ([]uint32, error) {
	data, err := s.c.UIDSearch(c.imap(), nil).Wait()
	if err != nil {
		return nil, protoErr("SEARCH in "+s.open.Name, err)
	}
	uids := data.AllUIDs()
	out := make([]uint32, len(uids))
	for i, u := range uids {
		out[i] = uint32(u)
	}
	return out, nil
}

// Address is one mailbox of an address header.
type Address struct {
	Name string
	Addr string
}

// Message is the metadata of one message.
type Message struct {
	UID  uint32
	Date time.Time // when the message arrived (INTERNALDATE)
	Size int64

	Unread, Starred, Answered, Draft bool

	Subject     string
	From, To    []Address
	Cc, ReplyTo []Address
	Bcc         []Address
	Sent        time.Time // the Date header
	MessageID   string
	InReplyTo   []string
	References  []string
	InternalID  string // X-Pm-Internal-Id; empty when Bridge did not add one

	Parts []mail.Part
}

// Key identifies the message across mailboxes: Proton's ID when there is
// one, otherwise the Message-ID.
func (m *Message) Key() string {
	if m.InternalID != "" {
		return m.InternalID
	}
	if m.MessageID != "" {
		return "mid:" + m.MessageID
	}
	return ""
}

// Stamp is a message's UID and arrival time, for sorting.
type Stamp struct {
	UID  uint32
	Date time.Time
}

func uidSet(uids []uint32) imap.UIDSet {
	var set imap.UIDSet
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
	return set
}

// Stamps fetches the arrival time of each UID in the open mailbox. Bridge
// has no SORT, so pmx sorts with these (DESIGN.md §3.1).
func (s *Session) Stamps(uids []uint32) ([]Stamp, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	msgs, err := s.c.Fetch(uidSet(uids), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	out := make([]Stamp, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, Stamp{UID: uint32(m.UID), Date: m.InternalDate})
	}
	return out, nil
}

// StampsRange fetches the arrival time of every message of the open mailbox
// whose UID is between first and last.
func (s *Session) StampsRange(first, last uint32) ([]Stamp, error) {
	var set imap.UIDSet
	set.AddRange(imap.UID(first), imap.UID(last))
	msgs, err := s.c.Fetch(set, &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	out := make([]Stamp, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, Stamp{UID: uint32(m.UID), Date: m.InternalDate})
	}
	return out, nil
}

var identityFields = []string{InternalIDHeader, "References", MessageIDHeader}

// Keys fetches only the identity of each UID in the open mailbox.
func (s *Session) Keys(uids []uint32) (map[uint32]string, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: identityFields, Peek: true}
	msgs, err := s.c.Fetch(uidSet(uids), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	out := make(map[uint32]string, len(msgs))
	for _, m := range msgs {
		var msg Message
		for _, b := range m.BodySection {
			msg.readIdentity(b.Bytes)
		}
		out[uint32(m.UID)] = msg.Key()
	}
	return out, nil
}

// Messages fetches the metadata of each UID in the open mailbox, without
// bodies and without marking anything read. The result is in UID order.
func (s *Session) Messages(uids []uint32) ([]*Message, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: identityFields, Peek: true}
	msgs, err := s.c.Fetch(uidSet(uids), &imap.FetchOptions{
		UID: true, Flags: true, InternalDate: true, RFC822Size: true, Envelope: true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	out := make([]*Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, convert(m))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out, nil
}

func convert(m *imapclient.FetchMessageBuffer) *Message {
	msg := &Message{UID: uint32(m.UID), Date: m.InternalDate.UTC(), Size: m.RFC822Size, Unread: true}
	for _, f := range m.Flags {
		switch strings.ToLower(string(f)) {
		case strings.ToLower(string(imap.FlagSeen)):
			msg.Unread = false
		case strings.ToLower(string(imap.FlagFlagged)):
			msg.Starred = true
		case strings.ToLower(string(imap.FlagAnswered)):
			msg.Answered = true
		case strings.ToLower(string(imap.FlagDraft)):
			msg.Draft = true
		}
	}
	if e := m.Envelope; e != nil {
		msg.Subject = mail.DecodeHeader(e.Subject)
		msg.From, msg.To = addresses(e.From), addresses(e.To)
		msg.Cc, msg.ReplyTo, msg.Bcc = addresses(e.Cc), addresses(e.ReplyTo), addresses(e.Bcc)
		msg.Sent = e.Date.UTC()
		msg.MessageID = strings.Trim(e.MessageID, "<> ")
		for _, id := range e.InReplyTo {
			msg.InReplyTo = append(msg.InReplyTo, strings.Trim(id, "<> "))
		}
	}
	for _, b := range m.BodySection {
		msg.readIdentity(b.Bytes)
	}
	if m.BodyStructure != nil {
		flatten(m.BodyStructure, nil, &msg.Parts)
	}
	return msg
}

func addresses(list []imap.Address) []Address {
	var out []Address
	for _, a := range list {
		if addr := a.Addr(); addr != "" {
			out = append(out, Address{Name: mail.DecodeHeader(a.Name), Addr: addr})
		}
	}
	return out
}

// readIdentity reads X-Pm-Internal-Id, References and Message-Id from a
// fetched header block.
func (m *Message) readIdentity(raw []byte) {
	h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw))).ReadMIMEHeader()
	if err != nil && len(h) == 0 {
		return
	}
	if v := strings.TrimSpace(h.Get(InternalIDHeader)); v != "" {
		m.InternalID = v
	}
	if v := h.Get("References"); v != "" {
		m.References = nil
		for _, id := range strings.Fields(v) {
			if id = strings.Trim(id, "<>,"); id != "" {
				m.References = append(m.References, id)
			}
		}
	}
	if v := strings.Trim(strings.TrimSpace(h.Get(MessageIDHeader)), "<>"); v != "" && m.MessageID == "" {
		m.MessageID = v
	}
}

// flatten lists the leaves of a MIME tree with their IMAP section numbers.
// An attached message (message/rfc822) is one leaf: its inner parts are not
// the outer message's text.
func flatten(bs imap.BodyStructure, path []int, out *[]mail.Part) {
	switch b := bs.(type) {
	case *imap.BodyStructureMultiPart:
		for i, child := range b.Children {
			flatten(child, append(append([]int{}, path...), i+1), out)
		}
	case *imap.BodyStructureSinglePart:
		p := mail.Part{
			Path: path, Type: b.MediaType(), Encoding: strings.ToLower(b.Encoding), Size: int64(b.Size),
			Filename: mail.DecodeHeader(b.Filename()), ContentID: strings.Trim(b.ID, "<>"),
		}
		if len(p.Path) == 0 {
			p.Path = []int{1} // a message that is a single part is section 1
		}
		for k, v := range b.Params {
			if strings.EqualFold(k, "charset") {
				p.Charset = v
			}
		}
		if d := b.Disposition(); d != nil {
			p.Disposition = strings.ToLower(d.Value)
		}
		*out = append(*out, p)
	}
}

// ErrTooLarge is returned when a part is larger than the caller allows.
var ErrTooLarge = errors.New("part is larger than the limit")

// Part streams the raw (still transfer-encoded) bytes of one MIME part of a
// message in the open mailbox to w, without marking the message read. It
// stops with ErrTooLarge once more than limit bytes have arrived; limit <= 0
// means no limit. found is false when the UID is not in the mailbox.
func (s *Session) Part(uid uint32, path []int, w io.Writer, limit int64) (found bool, err error) {
	section := &imap.FetchItemBodySection{Part: path, Peek: true}
	cmd := s.c.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	var copyErr error
	for {
		msg := cmd.Next()
		if msg == nil {
			break
		}
		for {
			item := msg.Next()
			if item == nil {
				break
			}
			body, ok := item.(imapclient.FetchItemDataBodySection)
			if !ok || body.Literal == nil || found {
				continue
			}
			found = true
			var r io.Reader = body.Literal
			if limit > 0 {
				r = io.LimitReader(r, limit+1)
			}
			n, cerr := io.Copy(w, r)
			if cerr != nil {
				copyErr = cerr
			} else if limit > 0 && n > limit {
				copyErr = ErrTooLarge
			}
		}
	}
	if err := cmd.Close(); err != nil {
		return found, protoErr("FETCH in "+s.open.Name, err)
	}
	return found, copyErr
}

// Starts fetches the first size bytes of one MIME part, still
// transfer-encoded, for each UID in the open mailbox, in one command and
// without marking anything read. A message that lacks the part is left out.
func (s *Session) Starts(uids []uint32, path []int, size int64) (map[uint32][]byte, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	section := &imap.FetchItemBodySection{Part: path, Peek: true, Partial: &imap.SectionPartial{Offset: 0, Size: size}}
	msgs, err := s.c.Fetch(uidSet(uids), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	out := make(map[uint32][]byte, len(msgs))
	for _, m := range msgs {
		for _, b := range m.BodySection {
			out[uint32(m.UID)] = b.Bytes
			break
		}
	}
	return out, nil
}

// Header fetches the whole header block of a message in the open mailbox.
func (s *Session) Header(uid uint32) ([]byte, error) {
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	msgs, err := s.c.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, protoErr("FETCH in "+s.open.Name, err)
	}
	for _, m := range msgs {
		for _, b := range m.BodySection {
			return b.Bytes, nil
		}
	}
	return nil, nil
}
