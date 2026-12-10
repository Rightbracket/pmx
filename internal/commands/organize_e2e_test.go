package commands

import (
	"fmt"
	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/config"
)

// organizer selects a profile that may read, flag, label, move and manage.
func (w *world) organizer(edit func(p *config.Profile)) {
	w.t.Helper()
	code := w.createProfile("triage", "--extends", "default", "--accounts", "me",
		"--allow", "+flag,+label.apply,+move,+folder.manage,+label.manage")
	if edit != nil {
		w.mutate(func(c *config.Config) { edit(c.Profiles["triage"]) })
	}
	w.as("triage", code)
}

// refOf finds the ref of the message with a subject.
func (w *world) refOf(subject string, args ...string) string {
	w.t.Helper()
	for _, row := range rows(w.t, w.search(append([]string{"--limit", "50"}, args...)...), "results") {
		if row["subject"] == subject {
			return row["ref"].(string)
		}
	}
	w.t.Fatalf("search %v did not list %q", args, subject)
	return ""
}

// flagsOf reads a message's flags from a listing of a mailbox.
func (w *world) flagsOf(subject, in string) string {
	w.t.Helper()
	for _, row := range rows(w.t, w.search("--limit", "50", "--in", in), "results") {
		if row["subject"] == subject {
			return row["flags"].(string)
		}
	}
	w.t.Fatalf("%s does not list %q", in, subject)
	return ""
}

func (w *world) auditLog() string {
	w.t.Helper()
	log, err := os.ReadFile(w.paths().AuditFile)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(log)
}

const (
	sInvoice = "Your December invoice"
	sLunch3  = "Re: Lunch?" // the reply in Archive (t3) and the one in Sent (t2) share it
)

func TestFlag(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	invoice, news := w.refOf(sInvoice), w.refOf("Weekly news")
	w.run("flag", invoice, "--read").want(t, 4, "PERMISSION_DENIED", `"flag"`)
	if got := w.srv.Writes(); len(got) != 0 {
		t.Fatalf("a read-only profile wrote: %v", got)
	}

	w.organizer(nil)
	v := w.run("flag", invoice, "--read", "--format", "json").want(t, 0).json(t)
	row := rows(t, v, "results")[0]
	if v["action"] != "flag read" || v["dry_run"] != false || v["changed"] != 1.0 || v["failed"] != 0.0 ||
		row["ref"] != invoice || row["ok"] != true || row["changed"] != true || row["flags"] != "" {
		t.Errorf("flag --read = %v", v)
	}
	// The flag belongs to the message: every mailbox shows it.
	for _, in := range []string{"INBOX", "All Mail", "Taxes"} {
		if got := w.flagsOf(sInvoice, in); got != "" {
			t.Errorf("%s shows flags %q after --read", in, got)
		}
	}
	// Doing it again changes nothing, and says so.
	v = w.run("flag", invoice, "--read", "--format", "json").want(t, 0).json(t)
	if v["changed"] != 0.0 || v["unchanged"] != 1.0 {
		t.Errorf("second --read = %v", v)
	}
	// Both flags at once, on several messages, one of them given twice.
	v = w.run("flag", invoice, news, invoice, "--unread", "--star", "--format", "json").want(t, 0).json(t)
	if list := rows(t, v, "results"); len(list) != 2 || list[0]["flags"] != "unread|starred" || list[1]["flags"] != "unread|starred" ||
		list[1]["changed"] != true || v["changed"] != 2.0 {
		t.Errorf("flag --unread --star = %v", v)
	}
	w.run("flag", invoice, "--unstar").want(t, 0, "flag unstar: 1 changed, 0 unchanged, 0 failed", "changed", "unread")

	// One ref that fails gives the plain error.
	w.run("flag", "me.h_AAAAAAAAAAAAAAAA", "--read").want(t, 3, "REF_STALE")
	// Among others it is one failed row, and the exit status says partial.
	r := w.run("flag", invoice, "me.h_AAAAAAAAAAAAAAAA", "--read", "--format", "json").want(t, 6)
	v = r.json(t)
	list := rows(t, v, "results")
	if v["changed"] != 1.0 || v["failed"] != 1.0 || list[1]["ok"] != false || list[1]["error"] != "REF_STALE" || list[0]["ok"] != true {
		t.Errorf("partial flag = %v", v)
	}
	w.run("flag", invoice, "me.h_AAAAAAAAAAAAAAAA", "--unread").want(t, 6, "FAILED", "REF_STALE", "1 changed, 0 unchanged, 1 failed")

	// Nothing is changed when a ref is malformed, however many are good.
	before := len(w.srv.Writes())
	w.run("flag", invoice, "nonsense", "--star").want(t, 2, "USAGE", "not a message ref")
	w.run("flag", invoice, "work.h_AAAAAAAAAAAAAAAA", "--star").want(t, 4, "PERMISSION_DENIED")
	w.run("flag", invoice).want(t, 2, "USAGE", "--read")
	w.run("flag", invoice, "--read", "--unread").want(t, 2, "USAGE")
	w.run("flag", "--read").want(t, 2, "USAGE")
	if got := w.srv.Writes(); len(got) != before {
		t.Errorf("refused commands wrote: %v", got[before:])
	}
	for _, write := range w.srv.Writes() {
		if write != "STORE All Mail" {
			t.Errorf("flag did %q; it should only STORE in All Mail", write)
		}
	}
	log := w.auditLog()
	if !strings.Contains(log, `"event":"mutation"`) || !strings.Contains(log, `"command":"flag"`) || !strings.Contains(log, `"refs":["`+invoice+`"]`) ||
		!strings.Contains(log, `"result":"partial"`) || !strings.Contains(log, `"detail":"read"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

func TestBulkFromStdinAndDryRun(t *testing.T) {
	w := mailWorld(t)
	w.organizer(nil)

	// The output of search goes straight into a bulk command.
	for _, format := range []string{"text", "toon"} {
		listing := w.run("search", "--in", "INBOX", "--format", format).want(t, 0).out
		w.stdin = listing
		v := w.run("flag", "-", "--star", "--format", "json").want(t, 0).json(t)
		if len(rows(t, v, "results")) != 3 {
			t.Errorf("flag - from %s search output: %v\n%s", format, v, listing)
		}
	}
	for _, s := range []string{sInvoice, "Weekly news", "Lunch?"} {
		if got := w.flagsOf(s, "INBOX"); !strings.Contains(got, "starred") {
			t.Errorf("%q is not starred after the bulk command: %q", s, got)
		}
	}
	// A line that looks like a ref and is not one stops everything.
	w.stdin = "me.h_short\n"
	w.run("flag", "-", "--unstar").want(t, 2, "USAGE", "not a message ref")
	w.stdin = "REF  DATE\n\n# nothing here\n"
	w.run("flag", "-", "--unstar").want(t, 2, "USAGE", "no refs given")
	w.run("flag", "-", "--unstar").want(t, 2, "USAGE", "standard input")
	w.stdin = strings.Repeat("me.h_AAAAAAAAAAAAAAAA.1\n", 2) + "me.h_BBBBBBBBBBBBBBBB\n"
	w.run("flag", "-", "--unstar").want(t, 6, "2 failed") // duplicates are one ref

	// --dry-run reports and changes nothing.
	invoice := w.refOf(sInvoice)
	before := len(w.srv.Writes())
	v := w.run("flag", invoice, "--unstar", "--read", "--dry-run", "--format", "json").want(t, 0).json(t)
	if row := rows(t, v, "results")[0]; v["dry_run"] != true || v["changed"] != 1.0 || row["changed"] != true || row["flags"] != "" {
		t.Errorf("dry run = %v", v)
	}
	w.run("flag", invoice, "--unstar", "--dry-run").want(t, 0, "would change", "Dry run: nothing was changed.")
	w.run("move", invoice, "--to", "Archive", "--dry-run").want(t, 0, "would change")
	w.run("label", "add", "Empty", invoice, "--dry-run").want(t, 0, "would change")
	w.run("label", "rm", "Taxes", invoice, "--dry-run").want(t, 0, "would change")
	w.run("label", "rm", "Empty", invoice, "--dry-run").want(t, 0, "unchanged")
	w.run("folder", "create", "Nope", "--dry-run").want(t, 0, "Would have created")
	w.run("label", "delete", "Empty", "--dry-run").want(t, 0, "Would have deleted")
	// A profile can force it.
	on := true
	w.mutate(func(c *config.Config) { c.Profiles["triage"].DryRun = &on })
	w.run("flag", invoice, "--unstar").want(t, 0, "would change", "Dry run")
	w.run("folder", "create", "Nope").want(t, 0, "Would have created")
	if got := w.srv.Writes(); len(got) != before {
		t.Errorf("dry runs wrote: %v", got[before:])
	}
	if got := w.flagsOf(sInvoice, "INBOX"); got != "unread|starred" {
		t.Errorf("flags after dry runs: %q", got)
	}
	w.run("mailbox", "ls").want(t, 0, "Empty")
	if log := w.auditLog(); strings.Count(log, `"result":"dry_run:ok"`) != 10 {
		t.Errorf("want 10 dry runs in the audit log:\n%s", log)
	}
}

func TestMove(t *testing.T) {
	w := mailWorld(t)
	w.organizer(nil)
	invoice := w.refOf(sInvoice)

	v := w.run("move", invoice, "--to", "Receipts", "--format", "json").want(t, 0).json(t)
	if v["action"] != "move to" || v["mailbox"] != "Folders/Receipts" || v["changed"] != 1.0 || rows(t, v, "results")[0]["ref"] != invoice {
		t.Errorf("move = %v", v)
	}
	if s := w.subjects("--in", "INBOX"); strings.Contains(s, sInvoice) {
		t.Errorf("the message is still in INBOX: %s", s)
	}
	if s := w.subjects("--in", "Receipts"); !strings.Contains(s, sInvoice) {
		t.Errorf("the message is not in Receipts: %s", s)
	}
	// It kept its label and its ref.
	got := w.run("read", invoice, "--labels", "--body", "none", "--format", "json").want(t, 0).json(t)
	if !reflect.DeepEqual(got["mailboxes"], []any{"Receipts"}) || !reflect.DeepEqual(got["labels"], []any{"Taxes"}) || got["ref"] != invoice {
		t.Errorf("after the move: in %v, labels %v, ref %v", got["mailboxes"], got["labels"], got["ref"])
	}
	// From All Mail a move is a COPY; MOVE is refused there (DESIGN.md §3).
	if got := w.srv.Writes(); !reflect.DeepEqual(got, []string{"COPY All Mail -> Folders/Receipts"}) {
		t.Errorf("writes = %v", got)
	}

	// A ref without a hint that is found in INBOX is moved from there.
	w.run("move", ref(idT1), "--to", "archive").want(t, 0, "move to Archive: 1 changed")
	if got := w.srv.Writes(); got[len(got)-1] != "MOVE INBOX -> Archive" {
		t.Errorf("writes = %v", got)
	}
	// Moving it to where it is changes nothing.
	w.run("move", ref(idT1), "--to", "INBOX").want(t, 0, "move to INBOX: 1 changed")
	w.run("move", ref(idT1), "--to", "Inbox").want(t, 0, "move to INBOX: 0 changed, 1 unchanged")

	// Several at once, one stale.
	w.run("move", invoice, w.refOf("Weekly news"), "me.h_AAAAAAAAAAAAAAAA", "--to", "Archive").want(t, 6, "2 changed, 0 unchanged, 1 failed")
	if s := w.subjects("--in", "Archive"); !strings.Contains(s, sInvoice) || !strings.Contains(s, "Weekly news") {
		t.Errorf("Archive: %s", s)
	}

	// Where mail may not be moved to.
	before := len(w.srv.Writes())
	w.run("move", invoice, "--to", "Trash").want(t, 2, "USAGE", "pmx trash")
	w.run("move", invoice, "--to", "Sent").want(t, 2, "USAGE", "not a place to move mail to")
	w.run("move", invoice, "--to", "All Mail").want(t, 2, "USAGE")
	w.run("move", invoice, "--to", "Taxes").want(t, 3, "NOT_FOUND") // a label is not a folder
	w.run("move", invoice, "--to", "Nowhere").want(t, 3, "NOT_FOUND")
	w.run("move", invoice).want(t, 2, "USAGE", "--to")
	// A profile's move_targets limit the choice.
	targets := []string{"Inbox", "Folders/Rec*"}
	w.mutate(func(c *config.Config) { c.Profiles["triage"].MoveTargets = &targets })
	w.run("move", invoice, "--to", "Archive").want(t, 4, "PERMISSION_DENIED", "may not move messages to Archive", "Folders/Rec*")
	if got := w.srv.Writes(); len(got) != before {
		t.Errorf("refused moves wrote: %v", got[before:])
	}
	w.run("move", invoice, "--to", "Receipts").want(t, 0, "1 changed")
	w.run("move", invoice, "--to", "INBOX").want(t, 0, "1 changed")
	// A folder the profile cannot see does not exist for it.
	deny := []string{"Folders/Private"}
	w.mutate(func(c *config.Config) {
		c.Profiles["triage"].MailboxDeny, c.Profiles["triage"].MoveTargets = &deny, nil
	})
	w.run("move", invoice, "--to", "Private").want(t, 3, "NOT_FOUND")
	w.run("move", ref(idSecret), "--to", "Archive").want(t, 3, "REF_STALE")

	if got := w.srv.Expunges(); len(got) != 0 {
		t.Errorf("move expunged in %v", got)
	}
	for _, write := range w.srv.Writes() {
		if strings.HasPrefix(write, "MOVE All Mail") || strings.Contains(write, "-> Labels/") {
			t.Errorf("move did %q", write)
		}
	}
}

func TestLabelAddAndRemove(t *testing.T) {
	w := mailWorld(t)
	w.organizer(nil)
	invoice, t3 := w.refOf(sInvoice), w.refOf(sLunch3, "--in", "Archive")

	v := w.run("label", "add", "Empty", invoice, t3, "--format", "json").want(t, 0).json(t)
	if v["action"] != "label add" || v["mailbox"] != "Labels/Empty" || v["changed"] != 2.0 {
		t.Errorf("label add = %v", v)
	}
	if s := w.subjects("--label", "Empty"); s != sInvoice+"; "+sLunch3 {
		t.Errorf("label Empty: %s", s)
	}
	// Adding it again does nothing.
	writes := len(w.srv.Writes())
	w.run("label", "add", "empty", invoice, t3).want(t, 0, "label add Labels/Empty: 0 changed, 2 unchanged")
	if got := w.srv.Writes(); len(got) != writes {
		t.Errorf("a label that was already there was added again: %v", got[writes:])
	}
	// The message is where it was, with both labels.
	got := w.run("read", invoice, "--labels", "--body", "none", "--format", "json").want(t, 0).json(t)
	if !reflect.DeepEqual(got["mailboxes"], []any{"INBOX"}) || !reflect.DeepEqual(got["labels"], []any{"Empty", "Taxes"}) {
		t.Errorf("after label add: in %v, labels %v", got["mailboxes"], got["labels"])
	}

	// Removing a label takes only the label.
	w.run("label", "rm", "Taxes", invoice, t3).want(t, 0, "label rm Labels/Taxes: 1 changed, 1 unchanged")
	got = w.run("read", invoice, "--labels", "--body", "none", "--format", "json").want(t, 0).json(t)
	if !reflect.DeepEqual(got["mailboxes"], []any{"INBOX"}) || !reflect.DeepEqual(got["labels"], []any{"Empty"}) {
		t.Errorf("after label rm: in %v, labels %v", got["mailboxes"], got["labels"])
	}
	if s := w.subjects("--label", "Taxes"); s != "Re: Lunch? (secret plan)" {
		t.Errorf("label Taxes now holds: %s", s)
	}
	if s := w.subjects("--in", "All Mail", "--subject", "December"); s != sInvoice {
		t.Errorf("the message left All Mail: %q", s)
	}
	if got := w.srv.Expunges(); !reflect.DeepEqual(got, []string{"Labels/Taxes"}) {
		t.Errorf("expunges = %v, want exactly one UID EXPUNGE in Labels/Taxes", got)
	}

	// The mistake that deleted another project's mail: a folder passed as a
	// label. pmx only accepts labels, so nothing is expunged anywhere.
	for _, name := range []string{"Trash", "INBOX", "Archive", "Receipts", "Folders/Receipts", "All Mail", "Nowhere"} {
		w.run("label", "rm", name, invoice).want(t, 3, "NOT_FOUND", "there is no label")
		w.run("label", "add", name, invoice).want(t, 3, "NOT_FOUND", "there is no label")
	}
	if got := w.srv.Expunges(); len(got) != 1 {
		t.Errorf("expunges = %v", got)
	}
	if s := w.subjects("--in", "INBOX"); !strings.Contains(s, sInvoice) {
		t.Errorf("INBOX: %s", s)
	}

	// label_scope limits the labels a profile may use.
	scope := []string{"Labels/Emp*"}
	w.mutate(func(c *config.Config) { c.Profiles["triage"].LabelScope = &scope })
	w.run("label", "add", "Taxes", invoice).want(t, 4, "PERMISSION_DENIED", "may not use the label Taxes", "Labels/Emp*")
	w.run("label", "rm", "Taxes", t3).want(t, 4, "PERMISSION_DENIED")
	w.run("label", "rm", "Empty", t3).want(t, 0, "1 changed")
	// Without the capability nothing works.
	w.profile("reader", nil)
	w.run("label", "add", "Empty", invoice).want(t, 4, "PERMISSION_DENIED", "label.apply")
	w.run("label", "rm", "Empty", invoice).want(t, 4, "PERMISSION_DENIED", "label.apply")

	for _, write := range w.srv.Writes() {
		if strings.HasPrefix(write, "MOVE") {
			t.Errorf("labelling did %q; labels are added with COPY", write)
		}
	}
}

func TestFolderAndLabelManagement(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	w.run("folder", "create", "X").want(t, 4, "PERMISSION_DENIED", "folder.manage")
	w.run("label", "delete", "Empty").want(t, 4, "PERMISSION_DENIED", "label.manage")

	w.organizer(nil)
	names := func() string {
		var out []string
		for _, row := range rows(t, w.run("mailbox", "ls", "--format", "json").want(t, 0).json(t), "mailboxes") {
			if row["kind"] != "system" {
				out = append(out, row["mailbox"].(string))
			}
		}
		return strings.Join(out, " ")
	}

	v := w.run("folder", "create", "Projects", "--format", "json").want(t, 0).json(t)
	if v["action"] != "folder create" || v["kind"] != "folder" || v["name"] != "Projects" || v["mailbox"] != "Folders/Projects" || v["dry_run"] != false {
		t.Errorf("folder create = %v", v)
	}
	w.run("folder", "create", "Projects/2026").want(t, 0, `Created folder "Projects/2026".`)
	w.run("label", "create", "Urgent").want(t, 0, `Created label "Urgent".`)
	if got := names(); !strings.Contains(got, "Folders/Projects Folders/Projects/2026") || !strings.Contains(got, "Labels/Urgent") {
		t.Errorf("mailboxes: %s", got)
	}

	// Names that cannot be.
	w.run("folder", "create", "Taxes").want(t, 2, "USAGE", "already a label")
	w.run("label", "create", "receipts").want(t, 2, "USAGE", "already a folder")
	w.run("folder", "create", "Projects").want(t, 2, "USAGE", "already a folder")
	w.run("label", "create", "a/b").want(t, 2, "USAGE", `cannot contain "/"`)
	w.run("folder", "create", "Missing/Inner").want(t, 3, "NOT_FOUND", "outer folder")
	for _, bad := range []string{"", " x", "a//b", "a/", "star*", "tab\there", strings.Repeat("x", 101)} {
		w.run("folder", "create", bad).want(t, 2, "USAGE")
	}

	// Rename.
	v = w.run("label", "rename", "Urgent", "Soon", "--format", "json").want(t, 0).json(t)
	if v["mailbox"] != "Labels/Urgent" || v["new_name"] != "Soon" || v["new_mailbox"] != "Labels/Soon" {
		t.Errorf("label rename = %v", v)
	}
	w.run("label", "rename", "Soon", "Taxes").want(t, 2, "USAGE", "already a label")
	w.run("label", "rename", "Nope", "Other").want(t, 3, "NOT_FOUND")
	w.run("folder", "rename", "Projects/2026", "Projects/Next").want(t, 0, "Renamed folder")
	if got := names(); !strings.Contains(got, "Labels/Soon") || strings.Contains(got, "Urgent") || !strings.Contains(got, "Folders/Projects/Next") {
		t.Errorf("mailboxes after renames: %s", got)
	}

	// Delete. A folder must be empty: its messages would be left without one.
	w.run("folder", "delete", "Receipts").want(t, 2, "USAGE", "still holds 1 message", "pmx move")
	w.run("folder", "delete", "Projects").want(t, 2, "USAGE", "folders inside it")
	w.run("folder", "delete", "Projects/Next").want(t, 0, "Deleted folder")
	w.run("folder", "delete", "Projects").want(t, 0, "Deleted folder")
	w.run("folder", "delete", "Archive").want(t, 3, "NOT_FOUND") // not a folder of the user's
	w.run("folder", "delete", "Taxes").want(t, 3, "NOT_FOUND")
	// A label that is in use needs --force, and only the label goes.
	w.run("label", "delete", "Taxes").want(t, 2, "USAGE", "is on 2 messages", "--force")
	v = w.run("label", "delete", "Taxes", "--force", "--format", "json").want(t, 0).json(t)
	if v["messages"] != 2.0 {
		t.Errorf("label delete = %v", v)
	}
	w.run("label", "delete", "Soon").want(t, 0, `Deleted label "Soon".`)
	if s := w.subjects("--in", "INBOX"); !strings.Contains(s, sInvoice) {
		t.Errorf("INBOX after deleting its label: %s", s)
	}
	if got := names(); got != "Folders/Private Folders/Receipts Labels/Empty" {
		t.Errorf("mailboxes at the end: %s", got)
	}

	// Scopes: a label outside label_scope cannot be made or removed, and a
	// hidden mailbox's name gives nothing away.
	scope, deny := []string{"Labels/AI-*"}, []string{"Folders/Private"}
	w.mutate(func(c *config.Config) {
		c.Profiles["triage"].LabelScope, c.Profiles["triage"].MailboxDeny = &scope, &deny
	})
	w.run("label", "create", "Mine").want(t, 4, "PERMISSION_DENIED")
	w.run("label", "create", "AI-todo").want(t, 0, "Created label")
	w.run("label", "rename", "AI-todo", "Todo").want(t, 4, "PERMISSION_DENIED")
	w.run("label", "delete", "Empty").want(t, 4, "PERMISSION_DENIED", "label_scope")
	w.run("folder", "create", "private").want(t, 2, "USAGE", "is not available")
	w.run("folder", "delete", "Private").want(t, 3, "NOT_FOUND")

	if got := w.srv.Expunges(); len(got) != 0 {
		t.Errorf("managing mailboxes expunged in %v", got)
	}
	log := w.auditLog()
	if !strings.Contains(log, `"command":"folder create"`) || !strings.Contains(log, `"detail":"Labels/Urgent to Labels/Soon"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

func TestSchemaListsM2Commands(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	w.run("schema").want(t, 0, "[ ] flag", "[ ] move", "[ ] label add", "[ ] label rm", "[ ] folder create", "[ ] label delete", "--dry-run")
	w.organizer(nil)
	w.run("schema").want(t, 0, "[x] flag", "[x] move", "[x] label add", "[x] label rm", "[x] folder delete", "[x] label rename")
	v := w.run("schema", "label", "rm", "--format", "json").want(t, 0).json(t)
	if v["allowed"] != true || v["capability"] != "label.apply" || !strings.Contains(v["output"].(string), "results[]{ref,ok,changed,error,message}") {
		t.Errorf("schema label rm = %v", v)
	}
}

// TestAgentsLearnTheirLimits covers what an agent reads before it acts: the
// short schema, the profile's scopes in whoami, and attachment names in a
// search, so that it does not have to find its limits by running into them.
func TestAgentsLearnTheirLimits(t *testing.T) {
	w := mailWorld(t)
	w.organizer(func(p *config.Profile) {
		p.MoveTargets, p.LabelScope = config.List("Archive", "Folders/Rec*"), config.List("Labels/Emp*")
	})

	full := w.run("schema", "--format", "toon").want(t, 0).out
	brief := w.run("schema", "--brief", "--format", "toon").want(t, 0, "commands[", "{command,allowed,needs,summary}", "pmx whoami").out
	if len(brief)*5 > len(full) {
		t.Errorf("the brief schema is %d bytes, the full one %d; it should be far smaller", len(brief), len(full))
	}
	v := w.run("schema", "--brief", "--format", "json").want(t, 0).json(t)
	allowed := map[string]bool{}
	for _, c := range rows(t, v, "commands") {
		allowed[c["command"].(string)] = c["allowed"].(bool)
	}
	if len(allowed) != len(registry()) || !allowed["move"] || allowed["send"] || allowed["profile create"] || !allowed["schema"] {
		t.Errorf("brief schema: %v", allowed)
	}
	w.run("schema", "--brief").want(t, 0, "[x] move", "[ ] send", "pmx schema <command>")
	w.run("schema").want(t, 0, "pmx schema --brief --format toon")

	who := w.run("whoami", "--format", "json").want(t, 0).json(t)
	limits := who["limits"].(map[string]any)
	if strs(limits["move_targets"]) != "Archive Folders/Rec*" || strs(limits["label_scope"]) != "Labels/Emp*" ||
		strs(limits["attach_dirs"]) != "." || limits["send"] != nil {
		t.Errorf("whoami limits = %v", limits)
	}
	w.run("whoami").want(t, 0, "Moves to:", "Archive, Folders/Rec*", "Labels:", "Labels/Emp*")
	// No limit reads as "any", and hidden mailboxes are never listed.
	deny := []string{"Folders/Private"}
	w.mutate(func(c *config.Config) {
		p := c.Profiles["triage"]
		p.MoveTargets, p.LabelScope, p.MailboxDeny = nil, nil, &deny
		p.Allow = config.List("+flag", "+label.apply", "+move", "+folder.manage", "+label.manage", "+draft", "+send")
		p.Send = &config.Send{RecipientsAllow: []string{"*@corp.example"}, MaxPerDay: 3, RequireDraft: true}
	})
	out := w.run("whoami", "--format", "json").want(t, 0)
	limits = out.json(t)["limits"].(map[string]any)
	send := limits["send"].(map[string]any)
	if strs(limits["move_targets"]) != "any" || strs(send["recipients_allow"]) != "*@corp.example" || send["max_per_day"] != 3.0 ||
		send["require_draft"] != true || send["attachments"] != false || strings.Contains(out.out, "Private") {
		t.Errorf("whoami limits = %s", out.out)
	}
	w.run("whoami").want(t, 0, "Sends to:", "*@corp.example; at most 3 in 24 hours; drafts only: true; attachments: false", "Reads files from:")

	// Attachment names come with the search, and can be searched for.
	v = w.search("--in", "INBOX", "--has-attachment")
	list := rows(t, v, "results")
	if len(list) != 1 || list[0]["attachments"] != "invoice-dec.pdf|../../evil.sh" || !strings.Contains(strs(v["untrusted_fields"]), "attachments") {
		t.Errorf("search --has-attachment = %v", v)
	}
	if s := w.subjects("--attachment-name", ".PDF"); s != sInvoice {
		t.Errorf("search --attachment-name .PDF = %q", s)
	}
	if s := w.subjects("--attachment-name", ".docx"); s != "" {
		t.Errorf("search --attachment-name .docx = %q", s)
	}
	if v := w.search("--in", "INBOX"); rows(t, v, "results")[0]["attachments"] != nil {
		t.Errorf("a plain search has an attachments column: %v", v)
	}
	w.run("search", "--in", "INBOX", "--has-attachment").want(t, 0, "ATTACHMENTS", "invoice-dec.pdf")
}

// TestWholeMailboxWork covers what a mailbox-wide job needs: every match in
// one answer, several senders in one search, and a bulk command that takes
// more than the default number of refs only when told to.
func TestWholeMailboxWork(t *testing.T) {
	w := mailWorld(t)
	w.organizer(nil)

	// Several senders: any one of them.
	if s := w.subjects("--in", "INBOX", "--from", "billing@example.com", "--from", "alice"); s != sInvoice+"; Lunch?" {
		t.Errorf("two senders in INBOX: %q", s)
	}
	if s := w.subjects("--from", "billing", "--from", "news@example.net", "--from", "nobody@nowhere.example", "--unread"); s != sInvoice {
		t.Errorf("senders with --unread: %q", s)
	}
	if s := w.subjects("--in", "INBOX", "--from", "alice"); s != "Lunch?" {
		t.Errorf("one sender: %q", s)
	}
	w.run("search", "--from", "").want(t, 2, "USAGE", "--from needs a value")
	var many []string
	for i := 0; i < 201; i++ {
		many = append(many, "--from", fmt.Sprintf("sender%d@example.org", i))
	}
	w.run(append([]string{"search"}, many...)...).want(t, 2, "USAGE", "at most 200")

	// --all: every match, no paging.
	paged := w.search("--in", "All Mail", "--limit", "5")
	all := w.search("--in", "All Mail", "--all")
	if paged["next_cursor"] == nil || all["next_cursor"] != nil || len(rows(t, all, "results")) != 13 || all["total"] != 13.0 {
		t.Errorf("--all: %d results, next_cursor %v", len(rows(t, all, "results")), all["next_cursor"])
	}
	if got := column(rows(t, w.search("--in", "INBOX", "--all"), "results"), "ref"); len(got) != 3 || strings.Count(got[0], ".") != 2 {
		t.Errorf("--all in INBOX: %v", got)
	}
	w.run("search", "--all", "--limit", "5").want(t, 2, "USAGE", "--all returns every match")
	w.run("search", "--all", "--cursor", "c_1_1").want(t, 2, "USAGE")
	w.run("search", "--limit", "500").want(t, 2, "USAGE", "--all returns every match")

	// Straight into a bulk command.
	w.stdin = w.run("search", "--in", "All Mail", "--all", "--from", "a@example.org", "--format", "toon").want(t, 0).out
	w.run("flag", "-", "--star").want(t, 0, "4 changed")

	// More refs than the guard allows is refused before anything happens,
	// and allowed when asked for.
	var refs []string
	for i := 0; i < maxRefs+1; i++ {
		refs = append(refs, fmt.Sprintf("me.h_AAAAAAAAAAAA%04d", i))
	}
	before := len(w.srv.Writes())
	w.stdin = strings.Join(refs, "\n")
	w.run("flag", "-", "--read").want(t, 2, "USAGE", "501 refs given", "--max-refs 501")
	w.stdin = strings.Join(refs, "\n")
	w.run("flag", "-", "--read", "--max-refs", "501").want(t, 6, "0 changed, 0 unchanged, 501 failed")
	w.run("flag", w.refOf(sInvoice), "--read", "--max-refs", "5001").want(t, 2, "USAGE", "between 1 and 5000")
	w.run("label", "add", "Empty", w.refOf(sInvoice), "--max-refs", "0").want(t, 2, "USAGE")
	w.run("move", w.refOf(sInvoice), w.refOf("Weekly news"), "--to", "Archive", "--max-refs", "1").want(t, 2, "USAGE", "at most 1")
	if got := w.srv.Writes(); len(got) != before {
		t.Errorf("refused commands wrote: %v", got[before:])
	}
	// Permanent deletion keeps its own, lower limit.
	w.run("delete", "--help").want(t, 0)
	if out := w.run("delete", "--help").out; strings.Contains(out, "max-refs") {
		t.Errorf("delete has --max-refs:\n%s", out)
	}
}

// TestHintsWithoutReadingAllMail: listing a mailbox finds each message's All
// Mail UID from arrival times, not with a header search that makes Bridge
// read every message of All Mail. The search remains for the rare message
// whose All Mail copy is not found that way.
func TestHintsWithoutReadingAllMail(t *testing.T) {
	type m = bridgetest.Message
	var msgs []m
	// Forty messages, several arriving in the same second, each in INBOX and All Mail.
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("HINTtestmessage%02dxTAIL", i)
		date := day(1).Add(time.Duration(i/4) * time.Hour)
		for _, box := range []string{"All Mail", "INBOX"} {
			msgs = append(msgs, m{Mailbox: box, InternalID: id, Subject: fmt.Sprintf("message %02d", i), Date: date})
		}
	}
	// One whose All Mail copy carries another arrival time.
	msgs = append(msgs, m{Mailbox: "All Mail", InternalID: "ODDtimemessage01xTAIL", Subject: "odd one", Date: day(3)},
		m{Mailbox: "INBOX", InternalID: "ODDtimemessage01xTAIL", Subject: "odd one", Date: day(4)})
	w := newWorldWith(t, []string{"All Mail", "Trash", "Spam", "Archive"}, msgs)
	w.setup()
	w.profile("reader", nil)

	hinted := func(v map[string]any) int {
		n := 0
		for _, row := range rows(t, v, "results") {
			if strings.Count(row["ref"].(string), ".") == 2 {
				n++
			}
		}
		return n
	}
	// The forty: every ref hinted, All Mail never read through.
	before := w.srv.HeaderSearches()
	v := w.search("--in", "INBOX", "--subject", "message", "--all")
	if n := len(rows(t, v, "results")); n != 40 || hinted(v) != 40 {
		t.Fatalf("%d results, %d hinted", n, hinted(v))
	}
	if got := w.srv.HeaderSearches() - before; got != 0 {
		t.Errorf("listing INBOX read All Mail through %d time(s)", got)
	}
	// The hints are right: each ref reads its own message, straight from All Mail.
	for _, row := range rows(t, v, "results")[:6] {
		before = w.srv.HeaderSearches()
		got := w.run("read", row["ref"].(string), "--body", "none", "--format", "json").want(t, 0).json(t)
		if got["subject"] != row["subject"] || got["ref"] != row["ref"] || w.srv.HeaderSearches() != before {
			t.Errorf("ref %v read %v (header searches: %d)", row["ref"], got["subject"], w.srv.HeaderSearches()-before)
		}
	}
	// The odd one is still found, by the one search that is left for such cases.
	before = w.srv.HeaderSearches()
	v = w.search("--in", "INBOX", "--subject", "odd")
	if hinted(v) != 1 || w.srv.HeaderSearches()-before != 1 {
		t.Errorf("odd message: %d hinted, %d header search(es)", hinted(v), w.srv.HeaderSearches()-before)
	}
}
