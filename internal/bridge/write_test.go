package bridge_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
)

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

var writeBoxes = []string{"Trash", "All Mail", "Archive", "Spam", "Folders/Receipts", "Labels/Taxes"}

func writeMessages() []bridgetest.Message {
	var out []bridgetest.Message
	for _, box := range []string{"INBOX", "All Mail", "Labels/Taxes"} {
		out = append(out, bridgetest.Message{Mailbox: box, InternalID: "aaa111==", Subject: "one"})
	}
	for _, box := range []string{"INBOX", "All Mail"} {
		out = append(out, bridgetest.Message{Mailbox: box, InternalID: "bbb222==", Subject: "two", Seen: true})
	}
	return out
}

// uidsIn lists the UIDs a mailbox holds.
func uidsIn(t *testing.T, s *bridge.Session, box string) []uint32 {
	t.Helper()
	if _, err := s.Examine(box); err != nil {
		t.Fatal(err)
	}
	uids, err := s.Search(bridge.Criteria{})
	if err != nil {
		t.Fatal(err)
	}
	return uids
}

func TestSetFlagsReportsTheStoreAnswer(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, writeMessages())
	s := login(t, srv)

	// Without a mailbox selected for changes nothing is sent.
	if _, err := s.Examine("All Mail"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlags([]uint32{1}, bridge.FlagChange{Read: yes()}); err == nil {
		t.Fatal("SetFlags worked on a mailbox opened read-only")
	}
	if _, err := s.Select("All Mail"); err != nil {
		t.Fatal(err)
	}
	got, err := s.SetFlags([]uint32{1, 2, 99}, bridge.FlagChange{Read: yes(), Star: yes()})
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint32]bridge.Flags{1: {Starred: true}, 2: {Starred: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("flags = %v, want %v (UID 99 does not exist)", got, want)
	}
	got, err = s.SetFlags([]uint32{1}, bridge.FlagChange{Read: no(), Star: no()})
	if err != nil || got[1] != (bridge.Flags{Unread: true}) {
		t.Errorf("flags = %v, %v", got, err)
	}
	// The flags belong to the message: the INBOX copy changed too.
	if _, err := s.Examine("INBOX"); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages([]uint32{1, 2})
	if err != nil || len(msgs) != 2 || !msgs[0].Unread || msgs[0].Starred || msgs[1].Unread || !msgs[1].Starred {
		t.Errorf("INBOX copies: %+v, %v", msgs, err)
	}
}

func TestCopyAndMoveFollowProtonRules(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, writeMessages())
	s := login(t, srv)

	// COPY needs SELECT, as on Bridge.
	if _, err := s.Examine("All Mail"); err != nil {
		t.Fatal(err)
	}
	if err := s.Copy([]uint32{2}, "Labels/Taxes"); err == nil {
		t.Fatal("COPY worked without a mailbox selected for changes")
	}
	if _, err := s.Select("All Mail"); err != nil {
		t.Fatal(err)
	}
	// MOVE is refused in All Mail.
	wantKind(t, s.Move([]uint32{2}, "Archive"), bridge.Protocol)
	// COPY into a label adds the label, once.
	for range 2 {
		if err := s.Copy([]uint32{1, 2}, "Labels/Taxes"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Select("All Mail"); err != nil {
			t.Fatal(err)
		}
	}
	if got := uidsIn(t, s, "Labels/Taxes"); len(got) != 2 {
		t.Errorf("Labels/Taxes holds %v, want two messages", got)
	}
	// COPY into a folder moves the message there: it leaves INBOX and keeps
	// its label and its place in All Mail.
	if _, err := s.Select("All Mail"); err != nil {
		t.Fatal(err)
	}
	if err := s.Copy([]uint32{1}, "Folders/Receipts"); err != nil {
		t.Fatal(err)
	}
	for box, want := range map[string]int{"INBOX": 1, "Folders/Receipts": 1, "Labels/Taxes": 2, "All Mail": 2} {
		if got := uidsIn(t, s, box); len(got) != want {
			t.Errorf("%s holds %v, want %d message(s)", box, got, want)
		}
	}
	// A plain MOVE works between folders.
	if _, err := s.Select("INBOX"); err != nil {
		t.Fatal(err)
	}
	if err := s.Move(uidsIn2(t, s), "Archive"); err != nil {
		t.Fatal(err)
	}
	if in, ar := uidsIn(t, s, "INBOX"), uidsIn(t, s, "Archive"); len(in) != 0 || len(ar) != 1 {
		t.Errorf("after MOVE: INBOX %v, Archive %v", in, ar)
	}
	if got := srv.Expunges(); len(got) != 0 {
		t.Errorf("moving and labelling expunged in %v", got)
	}
}

// uidsIn2 lists the UIDs of the selected mailbox without re-opening it.
func uidsIn2(t *testing.T, s *bridge.Session) []uint32 {
	t.Helper()
	uids, err := s.Search(bridge.Criteria{})
	if err != nil {
		t.Fatal(err)
	}
	return uids
}

// TestUnlabelOnlyExpungesInLabels guards the rule that cost another project
// its users' mail: an expunge outside Labels/ removes the message, not a
// label (DESIGN.md §3).
func TestUnlabelOnlyExpungesInLabels(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, writeMessages())
	s := login(t, srv)

	for _, box := range []string{"INBOX", "Trash", "Spam", "Archive", "Folders/Receipts", "All Mail"} {
		if _, err := s.Select(box); err != nil {
			t.Fatal(err)
		}
		err := s.Unlabel([]uint32{1})
		if !errors.Is(err, bridge.ErrExpungeForbidden) {
			t.Errorf("Unlabel in %s: %v, want ErrExpungeForbidden", box, err)
		}
	}
	if got := srv.Expunges(); len(got) != 0 {
		t.Fatalf("an expunge reached the server: %v", got)
	}
	if got := uidsIn(t, s, "INBOX"); len(got) != 2 {
		t.Fatalf("INBOX lost messages: %v", got)
	}

	// Deleting for good is fenced the same way: Trash only.
	for _, box := range []string{"INBOX", "Labels/Taxes", "Archive", "Folders/Receipts"} {
		if _, err := s.Select(box); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteFromTrash([]uint32{1}); !errors.Is(err, bridge.ErrExpungeForbidden) {
			t.Errorf("DeleteFromTrash in %s: %v, want ErrExpungeForbidden", box, err)
		}
	}
	if got := srv.Expunges(); len(got) != 0 {
		t.Fatalf("an expunge reached the server: %v", got)
	}

	// In a label mailbox it removes that label and nothing else, by UID.
	if _, err := s.Select("Labels/Taxes"); err != nil {
		t.Fatal(err)
	}
	if err := s.Unlabel([]uint32{1}); err != nil {
		t.Fatal(err)
	}
	if got := srv.Expunges(); !reflect.DeepEqual(got, []string{"Labels/Taxes"}) {
		t.Errorf("expunges = %v, want one UID EXPUNGE in Labels/Taxes", got)
	}
	for box, want := range map[string]int{"Labels/Taxes": 0, "INBOX": 2, "All Mail": 2} {
		if got := uidsIn(t, s, box); len(got) != want {
			t.Errorf("%s holds %v, want %d", box, got, want)
		}
	}
}

func TestMailboxManagement(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, nil)
	s := login(t, srv)
	names := func() map[string]bool {
		list, err := s.List()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, b := range list {
			out[b.Path] = true
		}
		return out
	}
	if err := s.CreateMailbox("Labels/New"); err != nil {
		t.Fatal(err)
	}
	// Folders and labels share their names.
	wantKind(t, s.CreateMailbox("Folders/New"), bridge.Protocol)
	wantKind(t, s.CreateMailbox("Labels/Receipts"), bridge.Protocol)
	if _, err := s.Select("Labels/New"); err != nil {
		t.Fatal(err)
	}
	if err := s.RenameMailbox("Labels/New", "Labels/Newer"); err != nil {
		t.Fatal(err)
	}
	if got := names(); got["Labels/New"] || !got["Labels/Newer"] {
		t.Errorf("after rename: %v", got)
	}
	if err := s.DeleteMailbox("Labels/Newer"); err != nil {
		t.Fatal(err)
	}
	if names()["Labels/Newer"] {
		t.Error("the label is still there after DELETE")
	}
	wantKind(t, s.DeleteMailbox("Labels/Nope"), bridge.Protocol)
}

func TestAppendAndDeleteFromTrash(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, writeMessages())
	s := login(t, srv)
	uid, err := s.Append("Folders/Receipts", []byte("From: a@pmx.invalid\r\nSubject: appended\r\nMessage-ID: <app-1@pmx.invalid>\r\n\r\nbody\r\n"), true)
	if err != nil || uid == 0 {
		t.Fatalf("Append = %d, %v", uid, err)
	}
	// It is in the folder and in All Mail, with a Proton ID.
	all := uidsIn(t, s, "All Mail")
	msgs, err := s.Messages(all[len(all)-1:])
	if err != nil || len(msgs) != 1 || msgs[0].InternalID == "" || msgs[0].Subject != "appended" || msgs[0].Unread {
		t.Fatalf("All Mail copy: %+v, %v", msgs, err)
	}
	// To Trash, then gone for good, from every mailbox.
	if _, err := s.Select("All Mail"); err != nil {
		t.Fatal(err)
	}
	if err := s.Copy([]uint32{msgs[0].UID}, "Trash"); err != nil {
		t.Fatal(err)
	}
	if got := uidsIn(t, s, "Folders/Receipts"); len(got) != 0 {
		t.Errorf("still in the folder after going to Trash: %v", got)
	}
	trashed := uidsIn(t, s, "Trash")
	if _, err := s.Select("Trash"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFromTrash(trashed); err != nil {
		t.Fatal(err)
	}
	for box, want := range map[string]int{"Trash": 0, "All Mail": 2, "Folders/Receipts": 0} {
		if got := uidsIn(t, s, box); len(got) != want {
			t.Errorf("%s holds %v, want %d", box, got, want)
		}
	}
	if got := srv.Expunges(); !reflect.DeepEqual(got, []string{"Trash"}) {
		t.Errorf("expunges = %v", got)
	}
}

// TestSearchJoinsLongOrLists: a list of alternatives longer than one SEARCH
// command carries is searched in several and joined.
func TestSearchJoinsLongOrLists(t *testing.T) {
	srv := bridgetest.Start(t, writeBoxes, writeMessages())
	s := login(t, srv)
	if _, err := s.Examine("All Mail"); err != nil {
		t.Fatal(err)
	}
	var terms []bridge.HeaderMatch
	for i := 0; i < 2*bridge.MaxOrTerms+50; i++ {
		terms = append(terms, bridge.HeaderMatch{Key: bridge.InternalIDHeader, Value: "nothing-" + string(rune('a'+i%26))})
	}
	// One real ID in the first batch, the same one again and another in the last.
	terms[3].Value = "aaa111=="
	terms[len(terms)-2].Value = "aaa111=="
	terms[len(terms)-1].Value = "bbb222=="
	got, err := s.Search(bridge.Criteria{AnyHeader: terms})
	if err != nil || !reflect.DeepEqual(got, []uint32{1, 2}) {
		t.Errorf("Search = %v, %v; want the two messages once each, in order", got, err)
	}
	if got, err := s.Search(bridge.Criteria{AnyHeader: terms, Unread: true}); err != nil || !reflect.DeepEqual(got, []uint32{1}) {
		t.Errorf("Search with a flag = %v, %v", got, err)
	}
	// Several senders.
	if got, err := s.Search(bridge.Criteria{From: []string{"nobody@", "a@example.invalid"}}); err != nil || len(got) != 2 {
		t.Errorf("Search by senders = %v, %v", got, err)
	}
}
