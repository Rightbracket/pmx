package bridgetest

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// The plain in-memory server treats every mailbox as an independent pile of
// messages. Bridge does not: one Proton message shows in its folder, under
// each of its labels and in All Mail, and what a command does depends on
// which of those it is run in (DESIGN.md §3 and §12.1). The types below make
// the fake behave the same way for the commands pmx uses, and refuse what
// Bridge refuses, so a test fails when pmx does something that would go
// wrong against the real thing.
//
// Copies of one message are tied together by X-Pm-Internal-Id. A message
// loaded without one stands alone.

const (
	kindFolder = iota // exclusive: INBOX, Archive, Trash, Spam, Folders/*, …
	kindLabel
	kindView // All Mail and Starred: a view, never a destination
)

func kindOf(mailbox string) int {
	switch {
	case strings.HasPrefix(mailbox, "Labels/"):
		return kindLabel
	case mailbox == "All Mail" || mailbox == "Starred":
		return kindView
	}
	return kindFolder
}

func no(text string) error {
	return &imap.Error{Type: imap.StatusResponseTypeNo, Text: text}
}

// world is the state shared by every connection to one fake Bridge.
type world struct {
	mu   sync.Mutex
	user *imapmemserver.User
	// keys maps mailbox → UID → X-Pm-Internal-Id ("" for a message without).
	keys map[string]map[imap.UID]string
	// expunges lists every EXPUNGE that was run, as "<mailbox>" for a
	// UID EXPUNGE and "PLAIN <mailbox>" for an EXPUNGE without UIDs.
	expunges []string
	// log lists every command that changed something.
	log      []string
	appended int
	sent     []Sent
	// headerSearches counts SEARCH commands in All Mail that read headers.
	headerSearches int
}

func keyFor(n int) string { return fmt.Sprintf("APPENDED%08d-fake-proton-id==", n) }

func (w *world) box(mailbox string) map[imap.UID]string {
	if w.keys[mailbox] == nil {
		w.keys[mailbox] = map[imap.UID]string{}
	}
	return w.keys[mailbox]
}

// on opens a mailbox on the server side. The caller closes the result.
func (w *world) on(mailbox string) (*imapmemserver.UserSession, error) {
	h := imapmemserver.NewUserSession(w.user)
	if _, err := h.Select(mailbox, nil); err != nil {
		return nil, err
	}
	return h, nil
}

// in lists the UIDs of a mailbox, in order, that a set names.
func (w *world) in(mailbox string, set imap.UIDSet) []imap.UID {
	var out []imap.UID
	for uid := range w.keys[mailbox] {
		if set.Contains(uid) {
			out = append(out, uid)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// drop removes one message from one mailbox.
func (w *world) drop(mailbox string, uid imap.UID) {
	if h, err := w.on(mailbox); err == nil {
		set := imap.UIDSetNum(uid)
		h.Store(nil, set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil)
		h.Expunge(nil, &set)
		h.Close()
	}
	delete(w.keys[mailbox], uid)
}

// leaveFolders takes a message out of every folder except keep: a Proton
// message is in one folder at most.
func (w *world) leaveFolders(key, keep string) {
	for mailbox, uids := range w.keys {
		if kindOf(mailbox) != kindFolder || mailbox == keep {
			continue
		}
		for uid, k := range uids {
			if k == key {
				w.drop(mailbox, uid)
			}
		}
	}
}

// resync forgets the messages that are no longer in a mailbox and returns
// their keys.
func (w *world) resync(mailbox string) []string {
	h, err := w.on(mailbox)
	if err != nil {
		return nil
	}
	defer h.Close()
	data, err := h.Search(imapserver.NumKindUID, &imap.SearchCriteria{}, &imap.SearchOptions{})
	if err != nil {
		return nil
	}
	present := map[imap.UID]bool{}
	for _, uid := range data.AllUIDs() {
		present[uid] = true
	}
	var gone []string
	for uid, key := range w.keys[mailbox] {
		if !present[uid] {
			gone = append(gone, key)
			delete(w.keys[mailbox], uid)
		}
	}
	return gone
}

// session is one connection.
type session struct {
	*imapmemserver.UserSession
	w        *world
	selected string
	readOnly bool
}

var _ imapserver.SessionMove = (*session)(nil)

func (s *session) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	data, err := s.UserSession.Select(mailbox, options)
	if err == nil {
		s.selected, s.readOnly = mailbox, options != nil && options.ReadOnly
	}
	return data, err
}

func (s *session) Unselect() error {
	s.selected = ""
	return s.UserSession.Unselect()
}

func (s *session) writable() error {
	if s.readOnly {
		return no("the mailbox is read-only")
	}
	return nil
}

// Store changes flags. \Seen and \Flagged belong to the message, so they
// change in every mailbox it shows in. All Mail has no \Deleted.
func (s *session) Store(fw *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	if err := s.writable(); err != nil {
		return err
	}
	var shared []imap.Flag
	for _, f := range flags.Flags {
		switch {
		case strings.EqualFold(string(f), string(imap.FlagDeleted)):
			if kindOf(s.selected) == kindView {
				return no("operation not allowed")
			}
		case strings.EqualFold(string(f), string(imap.FlagSeen)), strings.EqualFold(string(f), string(imap.FlagFlagged)):
			shared = append(shared, f)
		}
	}
	if err := s.UserSession.Store(fw, numSet, flags, options); err != nil {
		return err
	}
	set, ok := numSet.(imap.UIDSet)
	if !ok || len(shared) == 0 || flags.Op == imap.StoreFlagsSet {
		return nil
	}
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.log = append(s.w.log, "STORE "+s.selected)
	for _, uid := range s.w.in(s.selected, set) {
		key := s.w.keys[s.selected][uid]
		if key == "" {
			continue
		}
		for mailbox, uids := range s.w.keys {
			if mailbox == s.selected {
				continue
			}
			for other, k := range uids {
				if k != key {
					continue
				}
				if h, err := s.w.on(mailbox); err == nil {
					h.Store(nil, imap.UIDSetNum(other), &imap.StoreFlags{Op: flags.Op, Silent: true, Flags: shared}, nil)
					h.Close()
				}
			}
		}
	}
	return nil
}

// Copy into a label adds the label. Copy into a folder moves the message
// there, because a message has one folder. The source must be opened with
// SELECT.
func (s *session) Copy(numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	set, ok := numSet.(imap.UIDSet)
	if !ok {
		return nil, no("the fake Bridge only takes UID COPY")
	}
	if kindOf(dest) == kindView {
		return nil, no("operation not allowed")
	}
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if _, err := s.w.user.Status(dest, &imap.StatusOptions{}); err != nil {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeTryCreate, Text: "no such mailbox"}
	}
	s.w.log = append(s.w.log, "COPY "+s.selected+" -> "+dest)
	there := map[string]bool{}
	for _, key := range s.w.keys[dest] {
		there[key] = true
	}
	var todo imap.UIDSet
	var keys []string
	for _, uid := range s.w.in(s.selected, set) {
		key := s.w.keys[s.selected][uid]
		if key != "" && there[key] {
			continue // it already has this label, or is in this folder
		}
		todo.AddNum(uid)
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	data, err := s.UserSession.Copy(todo, dest)
	if err != nil {
		return nil, err
	}
	made, _ := data.DestUIDs.Nums()
	for i, uid := range made {
		if i < len(keys) {
			s.w.box(dest)[uid] = keys[i]
		}
	}
	if kindOf(dest) == kindFolder {
		for _, key := range keys {
			if key != "" {
				s.w.leaveFolders(key, dest)
			}
		}
	}
	return data, nil
}

// Move works between folders. Out of a label it also removes the label. Out
// of All Mail it is refused, and pmx never moves into a label (DESIGN.md §3).
func (s *session) Move(mw *imapserver.MoveWriter, numSet imap.NumSet, dest string) error {
	if err := s.writable(); err != nil {
		return err
	}
	set, ok := numSet.(imap.UIDSet)
	if !ok {
		return no("the fake Bridge only takes UID MOVE")
	}
	if kindOf(s.selected) == kindView || kindOf(dest) == kindView {
		return no("operation not allowed")
	}
	if kindOf(dest) == kindLabel {
		return no("the fake Bridge refuses MOVE into a label: labels are added with COPY")
	}
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	status, err := s.w.user.Status(dest, &imap.StatusOptions{UIDNext: true})
	if err != nil {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeTryCreate, Text: "no such mailbox"}
	}
	s.w.log = append(s.w.log, "MOVE "+s.selected+" -> "+dest)
	moved := s.w.in(s.selected, set)
	if err := s.UserSession.Move(mw, numSet, dest); err != nil {
		return err
	}
	for i, uid := range moved {
		key := s.w.keys[s.selected][uid]
		delete(s.w.keys[s.selected], uid)
		s.w.box(dest)[status.UIDNext+imap.UID(i)] = key
		if key != "" {
			s.w.leaveFolders(key, dest)
		}
	}
	return nil
}

// Append files a new message. Bridge gives it a Proton ID and it shows in
// All Mail as well.
func (s *session) Append(mailbox string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	if kindOf(mailbox) != kindFolder {
		return nil, no("operation not allowed")
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.appended++
	key := keyFor(s.w.appended)
	raw := append([]byte("X-Pm-Internal-Id: "+key+"\r\n"), body...)
	data, err := s.w.user.Append(mailbox, literal{bytes.NewReader(raw)}, options)
	if err != nil {
		return nil, err
	}
	s.w.log = append(s.w.log, "APPEND "+mailbox)
	s.w.box(mailbox)[data.UID] = key
	if all, err := s.w.user.Append("All Mail", literal{bytes.NewReader(raw)}, options); err == nil {
		s.w.box("All Mail")[all.UID] = key
	}
	return data, nil
}

// Expunge in a label removes the label, in a folder it leaves the message
// without a folder, and in Trash it deletes the message everywhere.
func (s *session) Expunge(ew *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if err := s.writable(); err != nil {
		return err
	}
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	entry := s.selected
	if uids == nil {
		entry = "PLAIN " + entry
	}
	s.w.expunges = append(s.w.expunges, entry)
	s.w.log = append(s.w.log, "EXPUNGE "+entry)
	if err := s.UserSession.Expunge(ew, uids); err != nil {
		return err
	}
	gone := s.w.resync(s.selected)
	if s.selected != "Trash" {
		return nil
	}
	for _, key := range gone {
		if key == "" {
			continue
		}
		for mailbox, list := range s.w.keys {
			for uid, k := range list {
				if k == key {
					s.w.drop(mailbox, uid)
				}
			}
		}
	}
	return nil
}

// Create refuses a label named like a folder and the reverse, as Proton does.
func (s *session) Create(mailbox string, options *imap.CreateOptions) error {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	twin := ""
	if name, ok := strings.CutPrefix(mailbox, "Labels/"); ok {
		twin = "Folders/" + name
	} else if name, ok := strings.CutPrefix(mailbox, "Folders/"); ok {
		twin = "Labels/" + name
	}
	if twin != "" {
		if _, err := s.w.user.Status(twin, &imap.StatusOptions{}); err == nil {
			return no("409 Conflict: Label or folder with this name already exists (Code=2500)")
		}
	}
	if err := s.UserSession.Create(mailbox, options); err != nil {
		return err
	}
	s.w.log = append(s.w.log, "CREATE "+mailbox)
	s.w.box(mailbox)
	return nil
}

func (s *session) Delete(mailbox string) error {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if err := s.UserSession.Delete(mailbox); err != nil {
		return err
	}
	s.w.log = append(s.w.log, "DELETE "+mailbox)
	delete(s.w.keys, mailbox)
	return nil
}

func (s *session) Rename(mailbox, newName string, options *imap.RenameOptions) error {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if err := s.UserSession.Rename(mailbox, newName, options); err != nil {
		return err
	}
	s.w.log = append(s.w.log, "RENAME "+mailbox+" -> "+newName)
	s.w.keys[newName] = s.w.keys[mailbox]
	delete(s.w.keys, mailbox)
	return nil
}

// Search counts the searches that make Bridge read every message of All
// Mail: the ones that look at headers. pmx should rarely need one.
func (s *session) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	if s.selected == "All Mail" && readsHeaders(criteria) {
		s.w.mu.Lock()
		s.w.headerSearches++
		s.w.mu.Unlock()
	}
	return s.UserSession.Search(kind, criteria, options)
}

func readsHeaders(c *imap.SearchCriteria) bool {
	if c == nil {
		return false
	}
	if len(c.Header) > 0 || len(c.Body) > 0 || len(c.Text) > 0 {
		return true
	}
	for i := range c.Not {
		if readsHeaders(&c.Not[i]) {
			return true
		}
	}
	for i := range c.Or {
		if readsHeaders(&c.Or[i][0]) || readsHeaders(&c.Or[i][1]) {
			return true
		}
	}
	return false
}

// HeaderSearches is how many searches so far made the fake read every
// message of All Mail.
func (s *Server) HeaderSearches() int {
	s.world.mu.Lock()
	defer s.world.mu.Unlock()
	return s.world.headerSearches
}

// Expunges lists every EXPUNGE run so far: the mailbox name for a
// UID EXPUNGE, "PLAIN <mailbox>" for one without UIDs. pmx must only ever
// expunge by UID, and only in Labels/* and Trash (DESIGN.md §3).
func (s *Server) Expunges() []string {
	s.world.mu.Lock()
	defer s.world.mu.Unlock()
	return append([]string{}, s.world.expunges...)
}

// Writes lists every command that changed something, for example
// "COPY All Mail -> Labels/Taxes".
func (s *Server) Writes() []string {
	s.world.mu.Lock()
	defer s.world.mu.Unlock()
	return append([]string{}, s.world.log...)
}
