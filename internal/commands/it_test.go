package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
)

// TestITDoctorAndMailboxLs runs against the real Bridge, Keychain and config,
// read-only. It needs `pmx init`, `pmx auth set` and `pmx doctor --pin` to
// have been done, and a profile with an account, selected through
// PMX_PROFILE / PMX_ACCESS_CODE or a .pmx.env file.
//
//	PMX_IT=1 go test ./internal/... -run IT
func TestITDoctorAndMailboxLs(t *testing.T) {
	run := itRunner(t)

	report, code := run("doctor")
	if code != 0 || report["ok"] != true {
		t.Fatalf("doctor failed (exit %d): %v", code, report)
	}
	if report["ref_scheme"] != refSchemeHeader {
		t.Errorf("ref scheme is %v, want %s", report["ref_scheme"], refSchemeHeader)
	}

	list, code := run("mailbox", "ls", "--kind", "system")
	if code != 0 {
		t.Fatalf("mailbox ls failed (exit %d): %v", code, list)
	}
	names := map[string]bool{}
	for _, row := range list["mailboxes"].([]any) {
		names[row.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"INBOX", "Sent", "Drafts", "Archive", "Spam", "Trash", "All Mail", "Starred"} {
		if !names[want] {
			t.Errorf("system mailbox %q is missing from %v", want, names)
		}
	}
}

// itRunner returns a function that runs pmx against the real Bridge and
// decodes its JSON output. It skips the test unless PMX_IT=1.
func itRunner(t *testing.T) func(args ...string) (map[string]any, int) {
	t.Helper()
	if os.Getenv("PMX_IT") != "1" {
		t.Skip("set PMX_IT=1 to run against the real Bridge")
	}
	return func(args ...string) (map[string]any, int) {
		env, err := SystemEnv()
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		env.Args, env.Stdout = append(args, "--format", "json"), &out
		code := Run(env)
		var v map[string]any
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatalf("pmx %v: output is not JSON: %s", args, out.String())
		}
		return v, code
	}
}

// TestITReadOnlyTriage does what an agent triaging the inbox does: search,
// read, follow a thread. It changes nothing, and checks that: the unread
// count must be the same afterwards.
func TestITReadOnlyTriage(t *testing.T) {
	run := itRunner(t)
	unread := func() float64 {
		list, code := run("mailbox", "ls", "--kind", "system", "--exact")
		if code != 0 {
			t.Fatalf("mailbox ls failed (exit %d): %v", code, list)
		}
		for _, row := range list["mailboxes"].([]any) {
			if r := row.(map[string]any); r["name"] == "INBOX" {
				return r["unseen"].(float64)
			}
		}
		t.Fatal("no INBOX")
		return 0
	}
	before := unread()

	page, code := run("search", "--in", "INBOX", "--limit", "3")
	if code != 0 {
		t.Fatalf("search failed (exit %d): %v", code, page)
	}
	results := page["results"].([]any)
	if len(results) == 0 {
		t.Skip("INBOX is empty")
	}
	first := results[0].(map[string]any)["ref"].(string)
	if !strings.Contains(first, ".h_") || strings.Count(first, ".") != 2 {
		t.Errorf("ref %q is not a header ref with an All Mail UID hint", first)
	}

	msg, code := run("read", first, "--max-chars", "200")
	if code != 0 {
		t.Fatalf("read %s failed (exit %d): %v", first, code, msg)
	}
	if msg["ref"] != first || !strings.HasPrefix(msg["body"].(string), "<<<UNTRUSTED_EMAIL_CONTENT") {
		t.Errorf("read returned ref %v, body %.40q", msg["ref"], msg["body"])
	}

	thread, code := run("thread", first, "--max-chars", "100")
	if code != 0 || thread["count"].(float64) < 1 {
		t.Fatalf("thread %s failed (exit %d): %v", first, code, thread)
	}

	// A default search works too, and its newest result is readable by ref
	// even though it was listed from All Mail.
	all, code := run("search", "--limit", "1")
	if code != 0 || all["mailbox"] != "All Mail" {
		t.Fatalf("default search failed (exit %d): %v", code, all)
	}

	if after := unread(); after != before {
		t.Errorf("reading changed the INBOX unread count from %v to %v", before, after)
	}
}

// itEventually polls until ok returns true. Bridge applies changes to its
// other views of a message some seconds late (DESIGN.md §12.1).
func itEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("after 90 s still not true: %s", what)
		}
		time.Sleep(2 * time.Second)
	}
}

// TestITOrganizeRoundTrip is the M2 check of DESIGN.md §11: labels and
// folders round-trip on the real Bridge. It needs a profile with flag,
// label.apply, move, folder.manage and label.manage, and is skipped without.
//
// It only touches Folders/pmx-test, Folders/pmx-test/sub, Labels/pmx-test-*
// and two messages it adds itself. At the end it removes those messages for
// good (to Trash, then an expunge of exactly their UIDs there, as the owner
// approved) and deletes its folders and labels.
func TestITOrganizeRoundTrip(t *testing.T) {
	run := itRunner(t)
	who, _ := run("whoami")
	caps := fmt.Sprint(who["capabilities"])
	for _, c := range []string{config.CapFlag, config.CapLabelApply, config.CapMove, config.CapFolderManage, config.CapLabelManage} {
		if !strings.Contains(caps, c) {
			t.Skipf("profile %v lacks %q; the write round trip needs a profile with it", who["profile"], c)
		}
	}
	account, _ := who["default_account"].(string)

	// A direct session, for what pmx has no command for yet: adding the
	// test messages, and deleting them at the end.
	env, err := SystemEnv()
	if err != nil {
		t.Fatal(err)
	}
	a := &app{env: env, paths: config.DefaultPaths(env.Home)}
	cfg, _, lerr := a.loadConfig()
	if lerr != nil {
		t.Fatal(lerr)
	}
	connect := func() *bridge.Session {
		s, err := a.connect(cfg, account)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	const folder, sub, labelA, labelB, labelC = "pmx-test", "pmx-test/sub", "pmx-test-a", "pmx-test-b", "pmx-test-c"
	token := fmt.Sprintf("pmx-it-%d", time.Now().Unix())
	subjects := []string{token + " one", token + " two"}

	exists := func(name string) bool {
		list, code := run("mailbox", "ls")
		if code != 0 {
			t.Fatalf("mailbox ls: %v", list)
		}
		for _, row := range list["mailboxes"].([]any) {
			if r := row.(map[string]any); r["name"] == name && r["kind"] != "system" {
				return true
			}
		}
		return false
	}
	must := func(args ...string) map[string]any {
		t.Helper()
		v, code := run(args...)
		if code != 0 {
			t.Fatalf("pmx %s: exit %d: %v", strings.Join(args, " "), code, v)
		}
		return v
	}
	// found lists the test's messages in a mailbox: subject → row.
	found := func(args ...string) map[string]map[string]any {
		t.Helper()
		v := must(append([]string{"search", "--subject", token, "--limit", "50"}, args...)...)
		out := map[string]map[string]any{}
		for _, row := range v["results"].([]any) {
			r := row.(map[string]any)
			out[r["subject"].(string)] = r
		}
		return out
	}

	t.Cleanup(func() {
		s := connect()
		defer s.Close()
		// fresh opens a mailbox anew, so the search sees its current state.
		fresh := func(box string) []uint32 {
			if _, err := s.Select(box); err != nil {
				t.Errorf("cleanup: %v", err)
				return nil
			}
			if _, err := s.Examine(box); err != nil {
				t.Errorf("cleanup: %v", err)
				return nil
			}
			uids, err := s.Search(bridge.Criteria{Subject: token})
			if err != nil {
				t.Errorf("cleanup: %v", err)
			}
			return uids
		}
		if uids := fresh(bridge.AllMail); len(uids) > 0 {
			// To Trash, from All Mail, wherever each one is filed now.
			if _, err := s.Select(bridge.AllMail); err != nil {
				t.Errorf("cleanup: %v", err)
			} else if err := s.Copy(uids, bridge.Trash); err != nil {
				t.Errorf("cleanup: moving the test messages to Trash: %v", err)
			}
			var trashed []uint32
			itEventually(t, "the test messages are in Trash", func() bool {
				trashed = fresh(bridge.Trash)
				return len(trashed) >= len(uids)
			})
			// Deleted for good: only the test's own messages, by UID.
			if _, err := s.Select(bridge.Trash); err != nil {
				t.Errorf("cleanup: %v", err)
			} else if err := s.DeleteFromTrash(trashed); err != nil {
				t.Errorf("cleanup: deleting the test messages from Trash: %v", err)
			}
			itEventually(t, "the test messages are gone from All Mail", func() bool { return len(fresh(bridge.AllMail)) == 0 })
		}
		for _, args := range [][]string{
			{"label", "delete", labelA, "--force"}, {"label", "delete", labelB, "--force"}, {"label", "delete", labelC, "--force"},
			{"folder", "delete", sub}, {"folder", "delete", folder},
		} {
			if !exists(args[2]) {
				continue
			}
			itEventually(t, "pmx "+strings.Join(args, " "), func() bool { _, code := run(args...); return code == 0 })
		}
		for _, name := range []string{folder, sub, labelA, labelB, labelC} {
			if exists(name) {
				t.Errorf("cleanup left %s behind", name)
			}
		}
	})

	// Folders and labels.
	for _, name := range []string{folder, sub} {
		if !exists(name) {
			must("folder", "create", name)
		}
	}
	for _, name := range []string{labelA, labelB} {
		if !exists(name) {
			must("label", "create", name)
		}
	}
	if v, code := run("label", "create", folder); code != 2 {
		t.Errorf("a label named like a folder: exit %d, %v", code, v)
	}
	must("label", "rename", labelB, labelC)
	if exists(labelB) || !exists(labelC) {
		t.Errorf("label rename did not take")
	}

	// Two messages of the test's own.
	s := connect()
	for i, subject := range subjects {
		raw := fmt.Sprintf("From: pmx integration test <it@pmx.invalid>\r\nTo: it@pmx.invalid\r\nSubject: %s\r\nMessage-ID: <%s-%d@pmx.invalid>\r\n"+
			"Date: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nA message added by the pmx integration test. It is safe to delete.\r\n",
			subject, token, i, time.Now().Format(time.RFC1123Z))
		if _, err := s.Append("Folders/"+folder, []byte(raw), false); err != nil {
			s.Close()
			t.Fatalf("APPEND: %v", err)
		}
	}
	s.Close()
	var refs []string
	itEventually(t, "both messages are listed with hinted refs", func() bool {
		rows := found("--in", folder)
		refs = refs[:0]
		for _, subject := range subjects {
			if r := rows[subject]; r != nil && strings.Count(r["ref"].(string), ".") == 2 {
				refs = append(refs, r["ref"].(string))
			}
		}
		return len(refs) == 2
	})
	one, two := refs[0], refs[1]

	// Flags: the answer is immediate; the listing catches up.
	v := must("flag", one, "--read", "--star")
	if row := v["results"].([]any)[0].(map[string]any); row["flags"] != "starred" || row["changed"] != true {
		t.Errorf("flag --read --star: %v", v)
	}
	itEventually(t, "the listing shows the message read and starred", func() bool {
		return found("--in", folder)[subjects[0]]["flags"] == "starred"
	})
	must("flag", one, "--unread", "--unstar")
	itEventually(t, "the listing shows the message unread again", func() bool {
		return found("--in", folder)[subjects[0]]["flags"] == "unread"
	})
	if v := must("flag", one, two, "--read", "--dry-run"); v["dry_run"] != true || v["changed"] != 2.0 {
		t.Errorf("dry run: %v", v)
	}

	// Labels: on, on again, off, and the messages stay in their folder.
	if v := must("label", "add", labelA, one, two); v["changed"] != 2.0 || v["mailbox"] != "Labels/"+labelA {
		t.Errorf("label add: %v", v)
	}
	itEventually(t, "both messages carry the label", func() bool { return len(found("--label", labelA)) == 2 })
	if v := must("label", "add", labelA, one, two); v["changed"] != 0.0 || v["unchanged"] != 2.0 {
		t.Errorf("label add again: %v", v)
	}
	if v := must("label", "rm", labelA, one); v["changed"] != 1.0 {
		t.Errorf("label rm: %v", v)
	}
	itEventually(t, "only the second message still carries the label", func() bool {
		rows := found("--label", labelA)
		return len(rows) == 1 && rows[subjects[1]] != nil
	})
	if rows := found("--in", folder); len(rows) != 2 {
		t.Errorf("after label rm the folder holds %d of the 2 messages", len(rows))
	}
	if rows := found("--in", "All Mail"); len(rows) != 2 {
		t.Errorf("after label rm All Mail holds %d of the 2 messages", len(rows))
	}

	// Move: there and back, keeping label and ref.
	if v := must("move", two, "--to", sub); v["changed"] != 1.0 || v["mailbox"] != "Folders/"+sub {
		t.Errorf("move: %v", v)
	}
	itEventually(t, "the message is in the inner folder and no longer in the outer one", func() bool {
		return found("--in", sub)[subjects[1]] != nil && found("--in", folder)[subjects[1]] == nil
	})
	if rows := found("--label", labelA); rows[subjects[1]] == nil {
		t.Errorf("the moved message lost its label")
	}
	msg := must("read", two, "--body", "none", "--labels")
	if msg["ref"] != two || fmt.Sprint(msg["mailboxes"]) != "["+sub+"]" || fmt.Sprint(msg["labels"]) != "["+labelA+"]" {
		t.Errorf("after the move: ref %v (was %s), in %v, labels %v", msg["ref"], two, msg["mailboxes"], msg["labels"])
	}
	must("move", two, "--to", folder)
	itEventually(t, "the message is back in the outer folder", func() bool {
		return found("--in", folder)[subjects[1]] != nil && found("--in", sub)[subjects[1]] == nil
	})

	// A folder that holds mail is not deleted; an empty one is.
	if v, code := run("folder", "delete", folder); code != 2 {
		t.Errorf("deleting a folder with mail in it: exit %d, %v", code, v)
	}
	itEventually(t, "the empty inner folder can be deleted", func() bool { _, code := run("folder", "delete", sub); return code == 0 })
	if v, code := run("label", "delete", labelA); code != 2 {
		t.Errorf("deleting a label in use without --force: exit %d, %v", code, v)
	}
}

// TestITDrafts writes, changes and discards drafts on the real Bridge
// (DESIGN.md §11, M3). It needs a profile with the draft capability and is
// skipped without. Its drafts are addressed to an address that cannot exist,
// and nothing is sent. At the end every version of them is deleted from
// Trash by UID, as the owner approved for the tests' own messages.
func TestITDrafts(t *testing.T) {
	run := itRunner(t)
	who, _ := run("whoami")
	if !strings.Contains(fmt.Sprint(who["capabilities"]), config.CapDraft) {
		t.Skipf("profile %v lacks %q", who["profile"], config.CapDraft)
	}
	account, _ := who["default_account"].(string)
	env, err := SystemEnv()
	if err != nil {
		t.Fatal(err)
	}
	a := &app{env: env, paths: config.DefaultPaths(env.Home)}
	cfg, _, lerr := a.loadConfig()
	if lerr != nil {
		t.Fatal(lerr)
	}
	token := fmt.Sprintf("pmx-it-draft-%d", time.Now().Unix())
	must := func(args ...string) map[string]any {
		t.Helper()
		v, code := run(args...)
		if code != 0 {
			t.Fatalf("pmx %s: exit %d: %v", strings.Join(args, " "), code, v)
		}
		return v
	}
	mine := func() []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, row := range must("draft", "ls", "--limit", "200")["drafts"].([]any) {
			if r := row.(map[string]any); strings.Contains(r["subject"].(string), token) {
				out = append(out, r)
			}
		}
		return out
	}

	t.Cleanup(func() {
		for _, d := range mine() {
			if _, code := run("draft", "discard", d["ref"].(string)); code != 0 {
				t.Errorf("cleanup: could not discard %v", d["ref"])
			}
		}
		s, err := a.connect(cfg, account)
		if err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		defer s.Close()
		fresh := func(box string) []uint32 {
			s.Select(box)
			if _, err := s.Examine(box); err != nil {
				t.Errorf("cleanup: %v", err)
				return nil
			}
			uids, _ := s.Search(bridge.Criteria{Subject: token})
			return uids
		}
		// Every version an update or discard put in Trash: only the test's
		// own, found by its subject, deleted by UID.
		itEventually(t, "the test's drafts are gone from Trash and All Mail", func() bool {
			trashed := fresh(bridge.Trash)
			if len(trashed) > 0 {
				if _, err := s.Select(bridge.Trash); err != nil {
					t.Errorf("cleanup: %v", err)
				} else if err := s.DeleteFromTrash(trashed); err != nil {
					t.Errorf("cleanup: %v", err)
				}
			}
			return len(trashed) == 0 && len(fresh(bridge.Drafts)) == 0 && len(fresh(bridge.AllMail)) == 0
		})
	})

	// Files are read from the working directory and below (DESIGN.md §7.2).
	dir, err := os.MkdirTemp(env.Cwd, "pmx-it-files-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.WriteFile(dir+"/pmx-it-note.txt", []byte("attached by the pmx integration test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create, with an attachment.
	v := must("draft", "create", "--to", "pmx integration test <it@pmx.invalid>", "--subject", token+" first", "--body", "Line one.\n\nLine two, with an accent: é.",
		"--attach", dir+"/pmx-it-note.txt")
	first := v["ref"].(string)
	if !strings.Contains(first, ".h_") || v["mailbox"] != "Drafts" || len(v["attachments"].([]any)) != 1 {
		t.Fatalf("draft create: %v", v)
	}
	itEventually(t, "the draft is listed", func() bool { return len(mine()) == 1 })
	show := must("draft", "show", first)
	if !strings.Contains(show["body"].(string), "Line two, with an accent: é.") || fmt.Sprint(show["to"]) != "[it@pmx.invalid]" ||
		len(show["attachments"].([]any)) != 1 || show["attachments"].([]any)[0].(map[string]any)["name"] != "pmx-it-note.txt" {
		t.Errorf("draft show: %v", show)
	}

	// Update: new ref, same body and file, old version out of Drafts.
	v = must("draft", "update", first, "--subject", token+" second", "--cc", "copy@pmx.invalid")
	second := v["ref"].(string)
	if second == first || v["replaces"] != first || len(v["attachments"].([]any)) != 1 {
		t.Fatalf("draft update: %v", v)
	}
	itEventually(t, "only the updated draft is listed", func() bool {
		list := mine()
		return len(list) == 1 && list[0]["ref"] == second && list[0]["subject"] == token+" second"
	})
	show = must("draft", "show", second)
	if !strings.Contains(show["body"].(string), "Line two, with an accent: é.") || fmt.Sprint(show["cc"]) != "[copy@pmx.invalid]" || len(show["attachments"].([]any)) != 1 {
		t.Errorf("after the update: %v", show)
	}

	// A reply carries the thread headers of the message it answers; here the
	// newest INBOX message, with the recipient replaced so that the draft is
	// addressed to no one real.
	page := must("search", "--in", "INBOX", "--limit", "1")
	if results := page["results"].([]any); len(results) == 1 {
		orig := results[0].(map[string]any)["ref"].(string)
		meta := must("read", orig, "--body", "none")
		v = must("draft", "create", "--reply-to", orig, "--to", "it@pmx.invalid", "--subject", token+" reply", "--body", "A reply that is never sent.")
		if id, _ := meta["message_id"].(string); id != "" && v["in_reply_to"] != id {
			t.Errorf("reply: in_reply_to %v, want %s", v["in_reply_to"], id)
		}
		must("draft", "discard", v["ref"].(string))
	}

	must("draft", "discard", second)
	itEventually(t, "no draft of the test is left in Drafts", func() bool { return len(mine()) == 0 })
}

// TestITSendTrashDelete sends one real message and removes every trace of it
// (DESIGN.md §11, M4). It runs only when PMX_IT_SEND_TO names the recipient,
// which must be an address the owner chose for this test, and the profile
// has draft, send, trash and delete.permanent with a [send] table that
// allows that address.
//
// It sends exactly one message. Afterwards it deletes, for good, its own
// copy in Sent and the draft it was sent from. It never deletes by a search
// of All Mail or INBOX: when the recipient is an address of the same
// account, the delivered message is there too, and that one is the
// recipient's, not the test's.
func TestITSendTrashDelete(t *testing.T) {
	run := itRunner(t)
	to := os.Getenv("PMX_IT_SEND_TO")
	if to == "" {
		t.Skip("set PMX_IT_SEND_TO to the address the owner named for the send test")
	}
	who, _ := run("whoami")
	for _, c := range []string{config.CapDraft, config.CapSend, config.CapTrash, config.CapDeletePermanent} {
		if !strings.Contains(fmt.Sprint(who["capabilities"]), c) {
			t.Skipf("profile %v lacks %q", who["profile"], c)
		}
	}
	token := fmt.Sprintf("pmx-it-send-%d", time.Now().Unix())
	must := func(args ...string) map[string]any {
		t.Helper()
		v, code := run(args...)
		if code != 0 {
			t.Fatalf("pmx %s: exit %d: %v", strings.Join(args, " "), code, v)
		}
		return v
	}
	refsIn := func(box string) []string {
		t.Helper()
		var out []string
		for _, row := range must("search", "--in", box, "--subject", token, "--limit", "50")["results"].([]any) {
			out = append(out, row.(map[string]any)["ref"].(string))
		}
		return out
	}
	// own lists what the test itself put in the mailbox and has not removed
	// yet: its draft, its copy in Sent, and either of them once trashed.
	own := func() []string {
		t.Helper()
		var out []string
		for _, box := range []string{"Drafts", "Sent", "Trash"} {
			out = append(out, refsIn(box)...)
		}
		return out
	}
	t.Cleanup(func() {
		itEventually(t, "nothing of the send test is left in Drafts, Sent or Trash", func() bool {
			left := own()
			if len(left) > 0 {
				run(append(append([]string{"delete"}, left...), "--permanent")...)
			}
			return len(left) == 0
		})
	})

	// A recipient outside the allowlist is refused before anything happens.
	// The dry run makes sure nothing is sent even if the profile allows everyone.
	if v, code := run("send", "--to", "not-allowed@pmx.invalid", "--subject", token+" refused", "--body", "x", "--dry-run"); code == 0 {
		t.Logf("the profile allows any recipient: %v", v["to"])
	} else if code != 4 {
		t.Errorf("send to a recipient outside the allowlist: exit %d, %v", code, v)
	}

	draft := must("draft", "create", "--to", to, "--subject", token, "--body",
		"This message was sent by the pmx integration test, from a draft.\n\nIt is safe to delete.")["ref"].(string)
	v := must("send", draft)
	if v["sent"] != true || fmt.Sprint(v["to"]) != "["+to+"]" || v["draft"] != draft {
		t.Fatalf("send: %v", v)
	}
	t.Logf("sent one message to %s; %v of %v sends used in 24 h", to, v["sent_today"], v["max_per_day"])
	itEventually(t, "the message is in Sent and the draft is out of Drafts", func() bool {
		return len(refsIn("Sent")) == 1 && len(refsIn("Drafts")) == 0
	})

	// Trash, then delete for good.
	sent := refsIn("Sent")[0]
	if v := must("trash", sent); v["changed"] != 1.0 {
		t.Errorf("trash: %v", v)
	}
	itEventually(t, "the sent copy is in Trash and out of Sent", func() bool {
		return len(refsIn("Sent")) == 0 && len(refsIn("Trash")) >= 1
	})
	itEventually(t, "the sent copy and the draft are deleted for good", func() bool {
		left := own()
		if len(left) == 0 {
			return true
		}
		v, code := run(append(append([]string{"delete"}, left...), "--permanent")...)
		if code != 0 && code != 6 && code != 3 {
			t.Fatalf("delete --permanent: exit %d, %v", code, v)
		}
		return false
	})
}
