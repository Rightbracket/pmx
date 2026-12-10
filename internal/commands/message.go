package commands

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/textproto"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
)

// --- read --------------------------------------------------------------------

type attachmentRow struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	Inline bool   `json:"inline"`
}

type headerRow struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type readResult struct {
	Ref       string   `json:"ref"`
	Date      string   `json:"date"`
	From      string   `json:"from"`
	FromName  string   `json:"from_name"`
	To        []string `json:"to"`
	Cc        []string `json:"cc"`
	ReplyTo   []string `json:"reply_to,omitempty"`
	Subject   string   `json:"subject"`
	Flags     string   `json:"flags"`
	Size      int64    `json:"size"`
	MessageID string   `json:"message_id"`
	// Mailboxes and Labels are only present with --labels.
	Mailboxes *[]string `json:"mailboxes,omitempty"`
	Labels    *[]string `json:"labels,omitempty"`
	// Attachments lists the files; it needs the attachment.list capability.
	AttachmentCount int              `json:"attachment_count"`
	Attachments     *[]attachmentRow `json:"attachments,omitempty"`
	Headers         []headerRow      `json:"headers,omitempty"`

	BodyFormat         string `json:"body_format"` // text, html or none
	BodySource         string `json:"body_source,omitempty"`
	BodyOffset         int    `json:"body_offset,omitempty"`
	BodyTruncated      bool   `json:"body_truncated"`
	BodyCharsTotal     int    `json:"body_chars_total"`
	QuotedLinesRemoved int    `json:"quoted_lines_removed,omitempty"`
	Body               string `json:"body"`

	Untrusted []string `json:"untrusted_fields"`
}

func (r readResult) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	from := r.From
	if r.FromName != "" {
		from = r.FromName + " <" + r.From + ">"
	}
	fmt.Fprintf(tw, "Ref:\t%s\n", r.Ref)
	fmt.Fprintf(tw, "Date:\t%s UTC\n", strings.Replace(strings.TrimSuffix(r.Date, "Z"), "T", " ", 1))
	fmt.Fprintf(tw, "From:\t%s\n", from)
	fmt.Fprintf(tw, "To:\t%s\n", listOrDash(r.To))
	if len(r.Cc) > 0 {
		fmt.Fprintf(tw, "Cc:\t%s\n", strings.Join(r.Cc, ", "))
	}
	if len(r.ReplyTo) > 0 {
		fmt.Fprintf(tw, "Reply-To:\t%s\n", strings.Join(r.ReplyTo, ", "))
	}
	fmt.Fprintf(tw, "Subject:\t%s\n", r.Subject)
	fmt.Fprintf(tw, "Flags:\t%s\n", dash(strings.ReplaceAll(r.Flags, "|", ", ")))
	if r.Mailboxes != nil {
		fmt.Fprintf(tw, "In:\t%s\n", listOrDash(*r.Mailboxes))
		fmt.Fprintf(tw, "Labels:\t%s\n", listOrDash(*r.Labels))
	}
	switch {
	case r.Attachments != nil && len(*r.Attachments) > 0:
		for i, at := range *r.Attachments {
			label := ""
			if i == 0 {
				label = "Attachments:"
			}
			fmt.Fprintf(tw, "%s\t[%d] %s (%s, %s)\n", label, at.Index, at.Name, at.Type, humanSize(at.Size))
		}
	case r.AttachmentCount > 0:
		fmt.Fprintf(tw, "Attachments:\t%d\n", r.AttachmentCount)
	}
	tw.Flush()
	for _, h := range r.Headers {
		fmt.Fprintf(w, "  %s: %s\n", h.Name, h.Value)
	}
	if r.BodyFormat == bodyNone {
		return
	}
	fmt.Fprintf(w, "\n%s\n", r.Body)
	if r.BodyTruncated {
		next := r.BodyOffset + bodyChars(r.Body)
		fmt.Fprintf(w, "\nShowing characters %d to %d of %d. Continue with --offset %d.\n", r.BodyOffset+1, next, r.BodyCharsTotal, next)
	}
	if r.QuotedLinesRemoved > 0 {
		fmt.Fprintf(w, "%s removed.\n", plural(r.QuotedLinesRemoved, "quoted line"))
	}
}

// bodyChars counts the characters of a wrapped body, without the sentinels.
func bodyChars(wrapped string) int {
	inner := strings.TrimPrefix(wrapped, mail.UntrustedOpen+"\n")
	inner = strings.TrimSuffix(inner, mail.UntrustedClose)
	inner = strings.TrimSuffix(inner, "\n")
	_, total, _ := mail.Window(inner, 0, 0)
	return total
}

func attachmentRows(msg *bridge.Message) []attachmentRow {
	rows := []attachmentRow{}
	for i, p := range mail.Attachments(msg.Parts) {
		rows = append(rows, attachmentRow{
			Index: i, Name: mail.OneLine(p.Filename), Type: mail.OneLine(p.Type),
			Size: p.DecodedSize(), Inline: p.Disposition == "inline" || (p.Disposition == "" && p.ContentID != ""),
		})
	}
	return rows
}

// parseHeaders turns a raw header block into decoded name/value rows.
func parseHeaders(raw []byte) []headerRow {
	rows := []headerRow{}
	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		line, err := r.ReadContinuedLine()
		if err != nil || line == "" {
			return rows
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		rows = append(rows, headerRow{Name: mail.OneLine(name), Value: mail.OneLine(mail.DecodeHeader(strings.TrimSpace(value)))})
	}
}

func (a *app) cmdRead() *cobra.Command {
	var (
		format                           string
		maxChars, offset                 int
		stripQuotes, headers, withLabels bool
		fullLinks                        bool
	)
	cmd := &cobra.Command{
		Use:   "read <ref>",
		Short: "Show one message: who, when, and its text",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch format {
			case bodyText, bodyHTML, bodyNone:
			default:
				return usagef("--body must be text, html or none, not %q", format)
			}
			if maxChars < 0 || offset < 0 {
				return usagef("--max-chars and --offset cannot be negative")
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapMailRead)
			if err != nil {
				return err
			}
			m, err := a.openMailbox(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			loc, err := m.resolve(ref)
			if err != nil {
				return err
			}
			msg := loc.msg
			from, fromName := firstAddr(msg.From)
			out := readResult{
				Ref: loc.ref, Date: stamp(msg), From: from, FromName: fromName,
				To: addrList(msg.To), Cc: addrList(msg.Cc), Subject: mail.OneLine(msg.Subject),
				Flags: flagWords(msg), Size: msg.Size, MessageID: mail.OneLine(msg.MessageID),
				BodyFormat: format,
				Untrusted:  []string{"from", "from_name", "to", "cc", "reply_to", "subject", "message_id", "body"},
			}
			// Servers fill an absent Reply-To with the sender; only a
			// different one is worth showing.
			if reply := addrList(msg.ReplyTo); len(reply) > 0 && !(len(reply) == 1 && reply[0] == from) {
				out.ReplyTo = reply
			}
			rows := attachmentRows(msg)
			out.AttachmentCount = len(rows)
			if m.p.Allows(ref.Account, config.CapAttachmentList) {
				out.Attachments = &rows
				out.Untrusted = append(out.Untrusted, "attachments")
			}
			if headers {
				raw, err := m.sess.Header(msg.UID)
				if err != nil {
					return bridgeError(err)
				}
				out.Headers = parseHeaders(raw)
				out.Untrusted = append(out.Untrusted, "headers")
			}
			if format != bodyNone {
				maxLink := mail.ShortLink
				if fullLinks {
					maxLink = 0
				}
				b, err := m.body(msg, format, stripQuotes && format == bodyText, maxLink)
				if err != nil {
					return err
				}
				limit, capped := bodyLimit(m.p, maxChars)
				if capped {
					fmt.Fprintf(a.env.Stderr, "pmx: note: this profile caps --max-chars at %d; use --offset to read on\n", limit)
				}
				text, total, truncated := mail.Window(b.text, offset, limit)
				out.Body, out.BodyCharsTotal, out.BodyTruncated = mail.Wrap(text), total, truncated || b.cut
				out.BodySource, out.BodyOffset, out.QuotedLinesRemoved = b.source, offset, b.removed
			}
			// Last, because it opens other mailboxes.
			if withLabels {
				folders, labels, err := m.where(msg)
				if err != nil {
					return err
				}
				out.Mailboxes, out.Labels = &folders, &labels
				out.Untrusted = append(out.Untrusted, "mailboxes", "labels")
			}
			return a.emit(out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&format, "body", bodyText, "body to return: text, html (the HTML source) or none")
	f.IntVar(&maxChars, "max-chars", 0, "return at most this many characters of the body (default and ceiling: the profile's max_body_chars)")
	f.IntVar(&offset, "offset", 0, "skip this many characters of the body, to read on after a truncated one")
	f.BoolVar(&stripQuotes, "strip-quotes", false, "leave out quoted earlier messages")
	f.BoolVar(&fullLinks, "full-links", false, fmt.Sprintf("show whole link addresses in converted HTML (by default they are cut to %d characters)", mail.ShortLink))
	f.BoolVar(&headers, "headers", false, "add every header of the message")
	f.BoolVar(&withLabels, "labels", false, "add the message's folders and labels (slower: looks in every mailbox)")
	return cmd
}

// --- thread ------------------------------------------------------------------

const (
	threadMaxMessages  = 50
	threadDefaultChars = 2000
)

type threadMessage struct {
	Ref            string `json:"ref"`
	Date           string `json:"date"`
	From           string `json:"from"`
	FromName       string `json:"from_name"`
	To             string `json:"to"`
	Subject        string `json:"subject"`
	Flags          string `json:"flags"`
	BodyTruncated  bool   `json:"body_truncated"`
	BodyCharsTotal int    `json:"body_chars_total"`
	Body           string `json:"body"`
}

type threadResult struct {
	Ref string `json:"ref"`
	// Mailbox is where the thread was looked for.
	Mailbox string `json:"mailbox"`
	Count   int    `json:"count"`
	// Omitted counts older messages left out when a thread is very long.
	Omitted   int             `json:"omitted,omitempty"`
	Messages  []threadMessage `json:"messages"`
	Untrusted []string        `json:"untrusted_fields"`
}

func (r threadResult) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Thread of %s: %s, oldest first. Dates are UTC.\n", r.Ref, plural(r.Count, "message"))
	if r.Omitted > 0 {
		fmt.Fprintf(w, "The %d oldest are not shown.\n", r.Omitted)
	}
	for i, m := range r.Messages {
		from := m.From
		if m.FromName != "" {
			from = m.FromName + " <" + m.From + ">"
		}
		fmt.Fprintf(w, "\n[%d/%d] %s  %s\n", i+1+r.Omitted, r.Count, strings.Replace(strings.TrimSuffix(m.Date, "Z"), "T", " ", 1), m.Ref)
		fmt.Fprintf(w, "From: %s\nTo: %s\nSubject: %s\n", from, dash(m.To), m.Subject)
		if m.Flags != "" {
			fmt.Fprintf(w, "Flags: %s\n", strings.ReplaceAll(m.Flags, "|", ", "))
		}
		fmt.Fprintf(w, "%s\n", m.Body)
		if m.BodyTruncated {
			fmt.Fprintf(w, "(%d of %d characters; `pmx read %s` shows the rest)\n", bodyChars(m.Body), m.BodyCharsTotal, m.Ref)
		}
	}
}

func (a *app) cmdThread() *cobra.Command {
	var (
		maxChars   int
		keepQuotes bool
	)
	cmd := &cobra.Command{
		Use:   "thread <ref>",
		Short: "Show the whole conversation a message belongs to, oldest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxChars < 0 {
				return usagef("--max-chars cannot be negative")
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapMailRead)
			if err != nil {
				return err
			}
			m, err := a.openMailbox(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			loc, err := m.resolve(ref)
			if err != nil {
				return err
			}
			if maxChars == 0 {
				maxChars = threadDefaultChars
			}
			limit, _ := bodyLimit(m.p, maxChars)

			// The conversation is looked for in All Mail, where every
			// message of it is, wherever it was filed.
			target := loc.mailbox
			if m.has(bridge.AllMail) {
				target = bridge.AllMail
			}
			msgs, target, err := m.thread(target, loc)
			if err != nil {
				return err
			}
			open, err := m.sess.Examine(target)
			if err != nil {
				return bridgeError(err)
			}
			out := threadResult{Ref: loc.ref, Mailbox: target, Count: len(msgs), Messages: []threadMessage{},
				Untrusted: []string{"from", "from_name", "to", "subject", "body"}}
			if len(msgs) > threadMaxMessages {
				out.Omitted = len(msgs) - threadMaxMessages
				msgs = msgs[out.Omitted:]
			}
			refsByUID, err := m.refsFor(open, msgs)
			if err != nil {
				return err
			}
			if _, err := m.sess.Examine(target); err != nil {
				return bridgeError(err)
			}
			for _, msg := range msgs {
				b, err := m.body(msg, bodyText, !keepQuotes, mail.ShortLink)
				if err != nil {
					return err
				}
				text, total, truncated := mail.Window(b.text, 0, limit)
				from, fromName := firstAddr(msg.From)
				out.Messages = append(out.Messages, threadMessage{
					Ref: refsByUID[msg.UID], Date: stamp(msg), From: from, FromName: fromName,
					To: strings.Join(addrList(msg.To), ", "), Subject: mail.OneLine(msg.Subject), Flags: flagWords(msg),
					BodyTruncated: truncated || b.cut, BodyCharsTotal: total, Body: mail.Wrap(text),
				})
			}
			return a.emit(out)
		},
	}
	f := cmd.Flags()
	f.IntVar(&maxChars, "max-chars", 0, fmt.Sprintf("characters of each message's body (default %d; ceiling: the profile's max_body_chars)", threadDefaultChars))
	f.BoolVar(&keepQuotes, "keep-quotes", false, "keep quoted earlier messages in each body (they are removed by default, since the thread already shows them)")
	return cmd
}

// thread collects the conversation around a located message, oldest first,
// looking in the mailbox path. It returns the mailbox the messages' UIDs
// belong to. Bridge has no THREAD command, so pmx follows the Message-ID,
// References and In-Reply-To headers itself (DESIGN.md §3.1).
func (m *mailbox) thread(path string, loc *located) ([]*bridge.Message, string, error) {
	start := loc.msg
	if start.MessageID == "" && len(start.References) == 0 && len(start.InReplyTo) == 0 {
		return []*bridge.Message{start}, loc.mailbox, nil // nothing to follow
	}
	if _, err := m.sess.Examine(path); err != nil {
		return nil, "", bridgeError(err)
	}
	ids := map[string]bool{}   // Message-IDs known to be in the thread
	asked := map[string]bool{} // Message-IDs already searched for
	note := func(msg *bridge.Message) {
		for _, id := range append(append([]string{msg.MessageID}, msg.References...), msg.InReplyTo...) {
			if id != "" {
				ids[id] = true
			}
		}
	}
	note(start)
	found := map[string]*bridge.Message{}

	// Each round is one scan of the mailbox, so a compliant thread (every
	// reply lists the whole chain in References) takes exactly one round.
	// Another round only runs when the last one turned up IDs that had not
	// been searched for.
	for round := 0; round < 3; round++ {
		var terms []bridge.HeaderMatch
		var fresh []string
		for id := range ids {
			if !asked[id] {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			break
		}
		sort.Strings(fresh)
		if len(fresh) > 40 {
			fresh = fresh[:40]
		}
		for _, id := range fresh {
			asked[id] = true
			terms = append(terms,
				bridge.HeaderMatch{Key: bridge.MessageIDHeader, Value: id},
				bridge.HeaderMatch{Key: "References", Value: id},
				bridge.HeaderMatch{Key: "In-Reply-To", Value: id})
		}
		uids, err := m.sess.Search(bridge.Criteria{AnyHeader: terms})
		if err != nil {
			return nil, "", bridgeError(err)
		}
		msgs, err := m.sess.Messages(uids)
		if err != nil {
			return nil, "", bridgeError(err)
		}
		for _, msg := range msgs {
			// The search matches substrings; keep real members only.
			member := ids[msg.MessageID]
			for _, id := range append(append([]string{}, msg.References...), msg.InReplyTo...) {
				member = member || ids[id]
			}
			if !member || msg.Key() == "" || found[msg.Key()] != nil {
				continue
			}
			found[msg.Key()] = msg
			note(msg)
		}
	}
	if k := start.Key(); k != "" && found[k] == nil {
		// The start message always belongs, even if the scan missed it.
		if path == loc.mailbox {
			found[k] = start
		} else if again, err := m.lookupKey(path, start); err != nil {
			return nil, "", err
		} else if again != nil {
			found[k] = again
		}
	}
	var out []*bridge.Message
	for _, msg := range found {
		hidden, err := m.hidden(msg)
		if err != nil {
			return nil, "", err
		}
		if !hidden {
			out = append(out, msg)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Date.Equal(out[j].Date) {
			return out[i].Date.Before(out[j].Date)
		}
		return out[i].UID < out[j].UID
	})
	return out, path, nil
}

// lookupKey finds a message, known from another mailbox, in path.
func (m *mailbox) lookupKey(path string, msg *bridge.Message) (*bridge.Message, error) {
	match, ok := identity(msg)
	if !ok {
		return nil, nil
	}
	want := msg.Key()
	found, err := m.lookup(path, match.Key, match.Value, func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		if f.Key() == want {
			return f, nil
		}
	}
	return nil, nil
}
