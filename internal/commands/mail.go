package commands

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
	"github.com/Rightbracket/pmx/internal/output"
	"github.com/Rightbracket/pmx/internal/refs"
)

// mailbox is an open Bridge session for one account, seen through a profile.
type mailbox struct {
	account string
	p       *config.Effective
	sess    *bridge.Session
	boxes   []bridge.Mailbox // every mailbox, hidden ones included
}

func (a *app) openMailbox(s *session, account string) (*mailbox, error) {
	sess, err := a.connect(s.cfg, account)
	if err != nil {
		return nil, err
	}
	boxes, err := sess.List()
	if err != nil {
		sess.Close()
		return nil, bridgeError(err)
	}
	return &mailbox{account: account, p: s.res.Profile, sess: sess, boxes: boxes}, nil
}

func (m *mailbox) close() { m.sess.Close() }

// has reports whether a mailbox exists and the profile may open it.
func (m *mailbox) has(path string) bool {
	for _, b := range m.boxes {
		if b.Path == path {
			return m.p.MailboxVisible(path)
		}
	}
	return false
}

// visible lists the mailboxes the profile may open.
func (m *mailbox) visible() []bridge.Mailbox {
	var out []bridge.Mailbox
	for _, b := range m.boxes {
		if m.p.MailboxVisible(b.Path) {
			out = append(out, b)
		}
	}
	return out
}

// denied lists the existing mailboxes that mailbox_deny names. A message in
// one of them is hidden everywhere, so the profile never learns it exists
// (DESIGN.md §7.2).
func (m *mailbox) denied() []string {
	var out []string
	for _, b := range m.boxes {
		if m.p.MailboxDenied(b.Path) {
			out = append(out, b.Path)
		}
	}
	return out
}

// pick turns the name a person or agent typed into a mailbox: a full IMAP
// path, a system mailbox in any case, or the bare name of a folder or label.
// kinds, when given, limits the search.
func (m *mailbox) pick(name string, kinds ...string) (bridge.Mailbox, error) {
	wantKind := func(b bridge.Mailbox) bool {
		if len(kinds) == 0 {
			return true
		}
		for _, k := range kinds {
			if b.Kind == k {
				return true
			}
		}
		return false
	}
	var exact, loose []bridge.Mailbox
	for _, b := range m.visible() {
		if !wantKind(b) {
			continue
		}
		switch {
		case b.Path == name:
			return b, nil
		case b.Name == name:
			exact = append(exact, b)
		case strings.EqualFold(b.Name, name) || strings.EqualFold(b.Path, name):
			loose = append(loose, b)
		}
	}
	found := exact
	if len(found) == 0 {
		found = loose
	}
	what := "mailbox"
	if len(kinds) == 1 {
		what = kinds[0]
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return bridge.Mailbox{}, output.Errorf(output.ExitNotFound, output.CodeNotFound, "there is no %s %q", what, name).
			WithHint("`pmx mailbox ls` lists the names")
	}
	var paths []string
	for _, b := range found {
		paths = append(paths, b.Path)
	}
	return bridge.Mailbox{}, usagef("%q is ambiguous: it could be %s; use the full name", name, strings.Join(paths, " or "))
}

func staleRef(ref string) *output.Error {
	return output.Errorf(output.ExitNotFound, output.CodeRefStale, "ref %s does not resolve to a message", ref).
		WithHint("search again to get a current ref")
}

// parseRef decodes a ref and checks that the profile may use its account
// for cap.
func (a *app) parseRef(s *session, text, cap string) (refs.Ref, error) {
	r, err := refs.Parse(text)
	if err != nil {
		return r, usagef("%v", err).WithHint("refs come from `pmx search`; pass them unchanged")
	}
	if a.flagAccount != "" && a.flagAccount != r.Account {
		return r, usagef("ref %s belongs to account %q, not %q", text, r.Account, a.flagAccount)
	}
	p := s.res.Profile
	if len(p.Accounts) == 0 && !s.initialized {
		return r, notInitialized()
	}
	if !p.Allows(r.Account, cap) {
		known := false
		for _, n := range p.Accounts {
			known = known || n == r.Account
		}
		if !known {
			return r, output.Errorf(output.ExitPermission, output.CodePermissionDenied,
				"profile %q has no access to account %q", p.Name, r.Account)
		}
		return r, denied(p.Name, cap)
	}
	return r, nil
}

// located is a message found from a ref.
type located struct {
	ref     string
	mailbox string // the mailbox it was found in, which is open
	msg     *bridge.Message
}

// resolve finds the message a ref names.
//
// A header ref is looked up with a header search. Bridge answers that by
// scanning every message of the mailbox, about 2 s for All Mail at 35,000
// messages. So the ref's hint is tried first: fetching the All Mail UID it
// names takes a millisecond, and the message found there is only accepted if
// its ID is the ref's. Without a usable hint INBOX is searched before All
// Mail, because it is small.
//
// The ref in the result carries the hint whenever the message was found in
// All Mail, so a caller that passed a stale or bare ref gets a fast one back.
func (m *mailbox) resolve(r refs.Ref) (*located, error) {
	text := r.String()
	var loc *located
	if r.Scheme == refs.SchemeAllMail {
		if !m.has(bridge.AllMail) {
			return nil, staleRef(text)
		}
		st, err := m.sess.Examine(bridge.AllMail)
		if err != nil {
			return nil, bridgeError(err)
		}
		if st.UIDValidity != r.UIDValidity {
			return nil, staleRef(text)
		}
		msgs, err := m.sess.Messages([]uint32{r.UID})
		if err != nil {
			return nil, bridgeError(err)
		}
		if len(msgs) == 0 {
			return nil, staleRef(text)
		}
		loc = &located{ref: text, mailbox: bridge.AllMail, msg: msgs[0]}
	} else {
		if r.UID != 0 && m.has(bridge.AllMail) {
			if _, err := m.sess.Examine(bridge.AllMail); err != nil {
				return nil, bridgeError(err)
			}
			msgs, err := m.sess.Messages([]uint32{r.UID})
			if err != nil {
				return nil, bridgeError(err)
			}
			if len(msgs) == 1 && r.Matches(msgs[0].InternalID) {
				loc = &located{ref: text, mailbox: bridge.AllMail, msg: msgs[0]}
			}
		}
		var order []string
		if loc == nil {
			if m.has(bridge.Inbox) {
				order = append(order, bridge.Inbox)
			}
			if m.has(bridge.AllMail) {
				order = append(order, bridge.AllMail)
			} else {
				for _, b := range m.visible() {
					if b.Path != bridge.Inbox {
						order = append(order, b.Path)
					}
				}
			}
		}
		for _, path := range order {
			found, err := m.lookup(path, bridge.InternalIDHeader, r.ID, r.Matches)
			if err != nil {
				return nil, err
			}
			if len(found) > 1 {
				return nil, output.Errorf(output.ExitNotFound, output.CodeRefAmbiguous,
					"ref %s matches %d messages", text, len(found)).WithHint("search again and use the ref it returns")
			}
			if len(found) == 1 {
				loc = &located{ref: text, mailbox: path, msg: found[0]}
				break
			}
		}
		if loc == nil {
			return nil, staleRef(text)
		}
		loc.ref = canonical(r, loc)
	}
	if err := m.unhide(loc, text); err != nil {
		return nil, err
	}
	if _, err := m.sess.Examine(loc.mailbox); err != nil {
		return nil, bridgeError(err)
	}
	return loc, nil
}

// canonical is the ref to answer with: it carries the All Mail UID exactly
// when the message was found there.
func canonical(r refs.Ref, loc *located) string {
	hint := uint32(0)
	if loc.mailbox == bridge.AllMail {
		hint = loc.msg.UID
	}
	return r.WithUID(hint).String()
}

// unhide answers REF_STALE for a message in a denied mailbox, exactly as for
// one that does not exist.
func (m *mailbox) unhide(loc *located, given string) error {
	hidden, err := m.hidden(loc.msg)
	if err != nil {
		return err
	}
	if hidden {
		return staleRef(given)
	}
	return nil
}

// resolveAll finds the messages of many refs. Refs with a good hint cost one
// fetch for all of them; the rest are looked up one by one. The two results
// are parallel to the input: each ref has a location or an error. No
// particular mailbox is open afterwards.
func (m *mailbox) resolveAll(list []refs.Ref) ([]*located, []error) {
	locs, errs := make([]*located, len(list)), make([]error, len(list))
	if m.has(bridge.AllMail) {
		var uids []uint32
		for _, r := range list {
			if r.Scheme == refs.SchemeHeader && r.UID != 0 {
				uids = append(uids, r.UID)
			}
		}
		if len(uids) > 0 {
			byUID := map[uint32]*bridge.Message{}
			if _, err := m.sess.Examine(bridge.AllMail); err == nil {
				if msgs, err := m.sess.Messages(uids); err == nil {
					for _, msg := range msgs {
						byUID[msg.UID] = msg
					}
				}
			}
			for i, r := range list {
				if msg := byUID[r.UID]; msg != nil && r.Scheme == refs.SchemeHeader && r.Matches(msg.InternalID) {
					loc := &located{mailbox: bridge.AllMail, msg: msg}
					loc.ref = canonical(r, loc)
					if err := m.unhide(loc, r.String()); err != nil {
						errs[i] = err
					} else {
						locs[i] = loc
					}
				}
			}
		}
	}
	for i, r := range list {
		if locs[i] == nil && errs[i] == nil {
			locs[i], errs[i] = m.resolve(r)
		}
	}
	return locs, errs
}

// lookup opens a mailbox and returns the distinct messages whose header
// contains value and pass ok. Bridge's header search ignores case and
// matches substrings, so ok makes the final, exact decision.
func (m *mailbox) lookup(path, header, value string, ok func(id string) bool) ([]*bridge.Message, error) {
	if _, err := m.sess.Examine(path); err != nil {
		return nil, bridgeError(err)
	}
	uids, err := m.sess.Search(bridge.Criteria{AnyHeader: []bridge.HeaderMatch{{Key: header, Value: value}}})
	if err != nil {
		return nil, bridgeError(err)
	}
	msgs, err := m.sess.Messages(uids)
	if err != nil {
		return nil, bridgeError(err)
	}
	var out []*bridge.Message
	seen := map[string]bool{}
	for _, msg := range msgs {
		id := msg.InternalID
		if header == bridge.MessageIDHeader {
			id = msg.MessageID
		}
		if !ok(id) || seen[msg.Key()] {
			continue
		}
		seen[msg.Key()] = true
		out = append(out, msg)
	}
	return out, nil
}

// identity is the header search that finds one message in any mailbox.
func identity(msg *bridge.Message) (bridge.HeaderMatch, bool) {
	switch {
	case msg.InternalID != "":
		return bridge.HeaderMatch{Key: bridge.InternalIDHeader, Value: msg.InternalID}, true
	case msg.MessageID != "":
		return bridge.HeaderMatch{Key: bridge.MessageIDHeader, Value: msg.MessageID}, true
	}
	return bridge.HeaderMatch{}, false
}

// in reports whether a message is in a mailbox.
func (m *mailbox) in(path string, msg *bridge.Message) (bool, error) {
	match, ok := identity(msg)
	if !ok {
		return false, nil
	}
	if _, err := m.sess.Examine(path); err != nil {
		return false, bridgeError(err)
	}
	uids, err := m.sess.Search(bridge.Criteria{AnyHeader: []bridge.HeaderMatch{match}})
	if err != nil {
		return false, bridgeError(err)
	}
	keys, err := m.sess.Keys(uids)
	if err != nil {
		return false, bridgeError(err)
	}
	for _, k := range keys {
		if k == msg.Key() {
			return true, nil
		}
	}
	return false, nil
}

// hidden reports whether a message is in a mailbox the profile is denied.
func (m *mailbox) hidden(msg *bridge.Message) (bool, error) {
	deniedBoxes := m.denied()
	if len(deniedBoxes) == 0 {
		return false, nil
	}
	if _, ok := identity(msg); !ok {
		// It cannot be proved to be outside the denied mailboxes.
		return true, nil
	}
	for _, path := range deniedBoxes {
		found, err := m.in(path, msg)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// where finds the folders and labels of a message by looking in every
// mailbox the profile may open. All Mail and Starred are views, not places,
// so they are left out.
func (m *mailbox) where(msg *bridge.Message) (folders, labels []string, err error) {
	folders, labels = []string{}, []string{}
	for _, b := range m.visible() {
		if b.Path == bridge.AllMail || b.Path == bridge.Starred {
			continue
		}
		found, err := m.in(b.Path, msg)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case !found:
		case b.Kind == bridge.KindLabel:
			labels = append(labels, b.Name)
		default:
			folders = append(folders, b.Name)
		}
	}
	return folders, labels, nil
}

// refsFor builds the ref of each message listed from the open mailbox, and
// leaves All Mail or that mailbox open. A message that cannot be referenced
// at all gets "".
//
// Refs carry the message's All Mail UID: as a hint next to X-Pm-Internal-Id,
// or as the whole ref for a message without that header (DESIGN.md §4).
// Messages listed from All Mail have it already. For a page listed from
// another mailbox the UIDs are looked up in All Mail (allMailUIDs).
func (m *mailbox) refsFor(open bridge.MailboxState, msgs []*bridge.Message) (map[uint32]string, error) {
	out := make(map[uint32]string, len(msgs))
	if open.Name == bridge.AllMail {
		for _, msg := range msgs {
			if msg.InternalID != "" {
				out[msg.UID] = refs.Header(m.account, msg.InternalID).WithUID(msg.UID).String()
			} else {
				out[msg.UID] = refs.AllMail(m.account, open.UIDValidity, msg.UID).String()
			}
		}
		return out, nil
	}
	known := false
	for _, msg := range msgs {
		out[msg.UID] = ""
		if msg.InternalID != "" {
			out[msg.UID] = refs.Header(m.account, msg.InternalID).String()
		}
		known = known || msg.Key() != ""
	}
	if !known || !m.has(bridge.AllMail) {
		return out, nil
	}
	st, err := m.sess.Examine(bridge.AllMail)
	if err != nil {
		return nil, bridgeError(err)
	}
	uidOf, err := m.allMailUIDs(msgs)
	if err != nil {
		return nil, err
	}
	for _, msg := range msgs {
		uid, ok := uidOf[msg.Key()]
		switch {
		case !ok || msg.Key() == "":
		case msg.InternalID != "":
			out[msg.UID] = refs.Header(m.account, msg.InternalID).WithUID(uid).String()
		default:
			out[msg.UID] = refs.AllMail(m.account, st.UIDValidity, uid).String()
		}
	}
	return out, nil
}

// maxTwins is the most All Mail messages with one arrival time that are
// checked for a listed message before it is left to the header search.
const maxTwins = 50

// allMailUIDs finds the All Mail UID of each message by its key. All Mail
// must be open. A key that belongs to two All Mail messages names neither
// and is left out.
//
// A header search would do it, but Bridge answers one by reading every
// message of the mailbox: about 4 s for 200 IDs at 35,000 messages, so 34 s
// for a 2,400-message inbox. A message's arrival time, though, is the same
// in every mailbox, and Bridge lists arrival times without opening the
// messages (1.3 s for all 35,000). So the times are fetched for the days the
// listed messages span, each message is paired with the All Mail messages
// that arrived in the same second, and the ID of only those is fetched to
// settle it: exact, and about 1.7 s for that same inbox. What this does not
// find, such as a message All Mail does not list yet, is looked up by header
// as before.
func (m *mailbox) allMailUIDs(msgs []*bridge.Message) (map[string]uint32, error) {
	uidOf := map[string]uint32{}
	twice := map[string]bool{}
	note := func(found map[uint32]string) {
		for uid, key := range found {
			if key == "" {
				continue
			}
			if old, dup := uidOf[key]; dup && old != uid {
				twice[key] = true
			}
			uidOf[key] = uid
		}
	}

	var lo, hi time.Time
	for _, msg := range msgs {
		if msg.Key() == "" {
			continue
		}
		if lo.IsZero() || msg.Date.Before(lo) {
			lo = msg.Date
		}
		if msg.Date.After(hi) {
			hi = msg.Date
		}
	}
	// A day to spare on each side: SEARCH compares dates, not instants.
	day := func(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
	near, err := m.sess.Search(bridge.Criteria{Since: day(lo).AddDate(0, 0, -1), Before: day(hi).AddDate(0, 0, 2)})
	if err != nil {
		return nil, bridgeError(err)
	}
	if len(near) > 0 {
		var stamps []bridge.Stamp
		if len(near) <= 500 {
			stamps, err = m.sess.Stamps(near)
		} else {
			// Many UIDs: one range is quicker to ask for than a long list.
			stamps, err = m.sess.StampsRange(near[0], near[len(near)-1])
		}
		if err != nil {
			return nil, bridgeError(err)
		}
		at := map[int64][]uint32{}
		for _, s := range stamps {
			at[s.Date.Unix()] = append(at[s.Date.Unix()], s.UID)
		}
		var candidates []uint32
		seen := map[uint32]bool{}
		for _, msg := range msgs {
			twins := at[msg.Date.Unix()]
			if msg.Key() == "" || len(twins) > maxTwins {
				continue
			}
			for _, uid := range twins {
				if !seen[uid] {
					seen[uid] = true
					candidates = append(candidates, uid)
				}
			}
		}
		keys, err := m.sess.Keys(candidates)
		if err != nil {
			return nil, bridgeError(err)
		}
		note(keys)
	}

	var wanted []bridge.HeaderMatch
	for _, msg := range msgs {
		if _, found := uidOf[msg.Key()]; found {
			continue
		}
		if match, ok := identity(msg); ok {
			wanted = append(wanted, match)
		}
	}
	if len(wanted) > 0 {
		uids, err := m.sess.Search(bridge.Criteria{AnyHeader: wanted})
		if err != nil {
			return nil, bridgeError(err)
		}
		keys, err := m.sess.Keys(uids)
		if err != nil {
			return nil, bridgeError(err)
		}
		note(keys)
	}
	for key := range twice {
		delete(uidOf, key)
	}
	return uidOf, nil
}

// --- shared output pieces ------------------------------------------------------

func flagWords(msg *bridge.Message) string {
	var f []string
	if msg.Unread {
		f = append(f, "unread")
	}
	if msg.Starred {
		f = append(f, "starred")
	}
	if msg.Answered {
		f = append(f, "answered")
	}
	if msg.Draft {
		f = append(f, "draft")
	}
	return strings.Join(f, "|")
}

func firstAddr(list []bridge.Address) (addr, name string) {
	if len(list) == 0 {
		return "", ""
	}
	return mail.OneLine(list[0].Addr), mail.OneLine(list[0].Name)
}

func addrList(list []bridge.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, mail.OneLine(a.Addr))
	}
	return out
}

func stamp(msg *bridge.Message) string { return msg.Date.UTC().Format("2006-01-02T15:04Z") }

func humanSize(n int64) string {
	switch {
	case n >= 10<<20:
		return fmt.Sprintf("%dM", n>>20)
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%dk", n>>10)
	}
	return fmt.Sprintf("%dB", n)
}

// maxBodyBytes bounds how much of one body part pmx reads. Mail bodies are
// far smaller; this only stops a hostile message from filling memory.
const maxBodyBytes = 8 << 20

// body is the text of a message, before truncation.
type body struct {
	text    string
	source  string // the part it came from: "text/plain", "text/html" or ""
	removed int    // quoted lines removed
	cut     bool   // the part was larger than maxBodyBytes
}

const (
	bodyText = "text"
	bodyHTML = "html"
	bodyNone = "none"
)

// body reads and decodes the message text from the open mailbox. mode is
// bodyText (plain text, converting HTML when that is all there is) or
// bodyHTML (the HTML source). maxLink shortens link addresses in converted
// HTML; 0 keeps them whole.
func (m *mailbox) body(msg *bridge.Message, mode string, stripQuotes bool, maxLink int) (body, error) {
	plain, html := mail.Bodies(msg.Parts)
	fetch := func(p *mail.Part) (string, bool, error) {
		var buf bytes.Buffer
		_, err := m.sess.Part(msg.UID, p.Path, &buf, maxBodyBytes)
		cut := errors.Is(err, bridge.ErrTooLarge)
		if err != nil && !cut {
			return "", false, bridgeError(err)
		}
		return mail.DecodeText(buf.Bytes(), p.Encoding, p.Charset), cut, nil
	}
	if mode == bodyHTML {
		if html == nil {
			return body{}, nil
		}
		text, cut, err := fetch(html)
		return body{text: strings.ReplaceAll(text, "\r\n", "\n"), source: "text/html", cut: cut}, err
	}
	var out body
	if plain != nil {
		text, cut, err := fetch(plain)
		if err != nil {
			return body{}, err
		}
		out = body{text: mail.Clean(text), source: "text/plain", cut: cut}
	}
	// Some senders ship an empty text/plain next to the real HTML.
	if out.text == "" && html != nil {
		text, cut, err := fetch(html)
		if err != nil {
			return body{}, err
		}
		out = body{text: mail.HTMLToText(text, maxLink), source: "text/html", cut: cut}
	}
	if stripQuotes {
		out.text, out.removed = mail.StripQuotes(out.text)
	}
	return out, nil
}

// bodyLimit applies --max-chars to the profile's max_body_chars. The profile
// value is a ceiling: a flag can lower it, never raise it.
func bodyLimit(p *config.Effective, flag int) (limit int, capped bool) {
	limit = p.MaxBodyChars
	switch {
	case flag <= 0:
	case limit <= 0 || flag <= limit:
		return flag, false
	default:
		capped = true
	}
	return limit, capped
}
