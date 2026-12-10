package bridge

import (
	"errors"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// Select opens a mailbox for changes. Reading commands use Examine; only a
// command that is about to change something selects.
func (s *Session) Select(mailbox string) (MailboxState, error) {
	if s.open != nil && s.open.Name == mailbox && s.writable {
		return *s.open, nil
	}
	s.open, s.writable = nil, false
	data, err := s.c.Select(mailbox, nil).Wait()
	if err != nil {
		return MailboxState{}, protoErr("SELECT "+mailbox, err)
	}
	s.open, s.writable = &MailboxState{Name: mailbox, UIDValidity: data.UIDValidity, Messages: data.NumMessages}, true
	return *s.open, nil
}

func (s *Session) selected(what string) error {
	if s.open == nil || !s.writable {
		return &Error{Kind: Protocol, Msg: what + " with no mailbox selected for changes"}
	}
	return nil
}

// Flags is the state of the two flags a profile may change.
type Flags struct{ Unread, Starred bool }

// FlagChange says what to do with each flag; nil leaves it alone.
type FlagChange struct{ Read, Star *bool }

// SetFlags changes \Seen and \Flagged on messages of the selected mailbox
// and returns the flags Bridge reported for each UID in reply. A read made
// right after a write can be stale on Bridge, so this answer is the one to
// show (DESIGN.md §3). A UID that is not in the mailbox is absent from the
// result.
func (s *Session) SetFlags(uids []uint32, change FlagChange) (map[uint32]Flags, error) {
	if err := s.selected("STORE"); err != nil {
		return nil, err
	}
	var add, del []imap.Flag
	sortFlag := func(flag imap.Flag, on *bool) {
		switch {
		case on == nil:
		case *on:
			add = append(add, flag)
		default:
			del = append(del, flag)
		}
	}
	sortFlag(imap.FlagSeen, change.Read)
	sortFlag(imap.FlagFlagged, change.Star)
	out := map[uint32]Flags{}
	store := func(op imap.StoreFlagsOp, flags []imap.Flag) error {
		if len(flags) == 0 {
			return nil
		}
		msgs, err := s.c.Store(uidSet(uids), &imap.StoreFlags{Op: op, Flags: flags}, nil).Collect()
		if err != nil {
			return protoErr("STORE in "+s.open.Name, err)
		}
		for _, m := range msgs {
			msg := convert(m)
			out[msg.UID] = Flags{Unread: msg.Unread, Starred: msg.Starred}
		}
		return nil
	}
	if err := store(imap.StoreFlagsAdd, add); err != nil {
		return nil, err
	}
	if err := store(imap.StoreFlagsDel, del); err != nil {
		return nil, err
	}
	return out, nil
}

// Copy copies messages of the selected mailbox into dest. On Bridge that
// adds a label when dest is a label, and moves the message when dest is a
// folder (DESIGN.md §3). Bridge refuses COPY from a mailbox opened with
// Examine.
func (s *Session) Copy(uids []uint32, dest string) error {
	if err := s.selected("COPY"); err != nil {
		return err
	}
	if len(uids) == 0 {
		return nil
	}
	if _, err := s.c.Copy(uidSet(uids), dest).Wait(); err != nil {
		return protoErr("COPY from "+s.open.Name+" to "+dest, err)
	}
	return nil
}

// Move moves messages of the selected mailbox into dest with UID MOVE.
// Bridge refuses it in All Mail.
func (s *Session) Move(uids []uint32, dest string) error {
	if err := s.selected("MOVE"); err != nil {
		return err
	}
	if len(uids) == 0 {
		return nil
	}
	if !s.HasCap("MOVE") {
		return &Error{Kind: Protocol, Msg: "Bridge does not offer MOVE"}
	}
	if _, err := s.c.Move(uidSet(uids), dest).Wait(); err != nil {
		return protoErr("MOVE from "+s.open.Name+" to "+dest, err)
	}
	return nil
}

// ErrExpungeForbidden is returned for an expunge anywhere pmx must not run
// one.
var ErrExpungeForbidden = errors.New("pmx only expunges inside Labels/ and in Trash")

// Unlabel removes messages from the selected label mailbox, which takes the
// label off them and nothing else. It refuses any mailbox outside Labels/.
func (s *Session) Unlabel(uids []uint32) error {
	return s.expunge(uids, func(mailbox string) bool { return strings.HasPrefix(mailbox, labelPrefix) })
}

// DeleteFromTrash deletes messages for good. On Bridge that is what an
// expunge in Trash does, and only there (DESIGN.md §12.1). It refuses any
// mailbox but Trash.
func (s *Session) DeleteFromTrash(uids []uint32) error {
	return s.expunge(uids, func(mailbox string) bool { return mailbox == Trash })
}

// expunge is the only place pmx expunges, and it is fenced on purpose: the
// same two commands remove a label in Labels/*, delete for good in Trash and
// Drafts, and leave a message without any folder anywhere else (DESIGN.md
// §3, §12.1). It always names the UIDs, because a plain EXPUNGE would also
// remove whatever another client had flagged \Deleted.
func (s *Session) expunge(uids []uint32, allowed func(mailbox string) bool) error {
	if err := s.selected("EXPUNGE"); err != nil {
		return err
	}
	if !allowed(s.open.Name) {
		return &Error{Kind: Protocol, Msg: "refusing to expunge in " + s.open.Name, Err: ErrExpungeForbidden}
	}
	if len(uids) == 0 {
		return nil
	}
	if !s.HasCap("UIDPLUS") {
		return &Error{Kind: Protocol, Msg: "Bridge does not offer UIDPLUS, so messages cannot be expunged one by one"}
	}
	set := uidSet(uids)
	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := s.c.Store(set, deleted, nil).Close(); err != nil {
		return protoErr("STORE \\Deleted in "+s.open.Name, err)
	}
	if _, err := s.c.UIDExpunge(set).Collect(); err != nil {
		// Do not leave the messages marked for a later expunge by anyone.
		deleted.Op = imap.StoreFlagsDel
		s.c.Store(set, deleted, nil).Close()
		return protoErr("UID EXPUNGE in "+s.open.Name, err)
	}
	return nil
}

// Append adds a message to a mailbox and returns its UID there.
func (s *Session) Append(mailbox string, raw []byte, seen bool) (uint32, error) {
	opts := &imap.AppendOptions{}
	if seen {
		opts.Flags = []imap.Flag{imap.FlagSeen}
	}
	return s.append(mailbox, raw, opts)
}

// AppendDraft stores a message in Drafts, which makes it a Proton draft
// (DESIGN.md §12.1, item 4), and returns its UID there.
func (s *Session) AppendDraft(raw []byte) (uint32, error) {
	return s.append(Drafts, raw, &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen}})
}

func (s *Session) append(mailbox string, raw []byte, opts *imap.AppendOptions) (uint32, error) {
	cmd := s.c.Append(mailbox, int64(len(raw)), opts)
	if _, err := cmd.Write(raw); err != nil {
		return 0, protoErr("APPEND to "+mailbox, err)
	}
	if err := cmd.Close(); err != nil {
		return 0, protoErr("APPEND to "+mailbox, err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return 0, protoErr("APPEND to "+mailbox, err)
	}
	return uint32(data.UID), nil
}

// CreateMailbox, DeleteMailbox and RenameMailbox manage folders and labels.
// A mailbox that is open is closed first.

func (s *Session) CreateMailbox(path string) error {
	if err := s.c.Create(path, nil).Wait(); err != nil {
		return protoErr("CREATE "+path, err)
	}
	return nil
}

func (s *Session) DeleteMailbox(path string) error {
	if err := s.unselect(); err != nil {
		return err
	}
	if err := s.c.Delete(path).Wait(); err != nil {
		return protoErr("DELETE "+path, err)
	}
	return nil
}

func (s *Session) RenameMailbox(from, to string) error {
	if err := s.unselect(); err != nil {
		return err
	}
	if err := s.c.Rename(from, to, nil).Wait(); err != nil {
		return protoErr("RENAME "+from, err)
	}
	return nil
}

func (s *Session) unselect() error {
	if s.open == nil {
		return nil
	}
	s.open, s.writable = nil, false
	if !s.HasCap("UNSELECT") {
		return nil // nothing is open as far as pmx tracks; DELETE works regardless
	}
	if err := s.c.Unselect().Wait(); err != nil {
		return protoErr("UNSELECT", err)
	}
	return nil
}
