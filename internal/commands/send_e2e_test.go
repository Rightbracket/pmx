package commands

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
	"github.com/Rightbracket/pmx/internal/config"
)

// mailer selects a profile that may draft, send, trash and delete, with a
// [send] table.
func (w *world) mailer(send config.Send) {
	w.t.Helper()
	code := w.createProfile("mailer", "--extends", "default", "--accounts", "me",
		"--allow", "+draft,+send,+send.direct,+trash,+delete.permanent")
	w.mutate(func(c *config.Config) { c.Profiles["mailer"].Send = &send })
	w.as("mailer", code)
}

func (w *world) setSend(edit func(s *config.Send)) {
	w.t.Helper()
	w.mutate(func(c *config.Config) { edit(c.Profiles["mailer"].Send) })
}

func (w *world) draft(args ...string) string {
	w.t.Helper()
	v := w.run(append([]string{"draft", "create", "--format", "json", "--subject", "Hello", "--body", "Body text."}, args...)...).want(w.t, 0).json(w.t)
	return v["ref"].(string)
}

// TestPermissionMatrix is the M4 check of DESIGN.md §11: every command that
// needs a capability is refused without it, before anything is written or
// sent, and is not refused for that reason with it.
func TestPermissionMatrix(t *testing.T) {
	w := mailWorld(t)
	w.mailer(config.Send{RecipientsAllow: []string{"*"}, Attachments: true})
	draft := w.draft("--to", "ann@example.org")
	invoice := w.refOf(sInvoice)
	writes, sent := len(w.srv.Writes()), len(w.srv.SentMail())

	cases := []struct {
		cap  string
		args []string
	}{
		{config.CapMailRead, []string{"search"}},
		{config.CapMailRead, []string{"read", invoice}},
		{config.CapMailRead, []string{"thread", invoice}},
		{config.CapMailRead, []string{"mailbox", "ls"}},
		{config.CapAttachmentList, []string{"attachment", "ls", invoice}},
		{config.CapAttachmentSave, []string{"attachment", "get", invoice, "0"}},
		{config.CapFlag, []string{"flag", invoice, "--read"}},
		{config.CapLabelApply, []string{"label", "add", "Empty", invoice}},
		{config.CapLabelApply, []string{"label", "rm", "Taxes", invoice}},
		{config.CapMove, []string{"move", invoice, "--to", "Archive"}},
		{config.CapFolderManage, []string{"folder", "create", "New"}},
		{config.CapFolderManage, []string{"folder", "rename", "Receipts", "Paid"}},
		{config.CapFolderManage, []string{"folder", "delete", "Receipts"}},
		{config.CapLabelManage, []string{"label", "create", "New"}},
		{config.CapLabelManage, []string{"label", "rename", "Empty", "Void"}},
		{config.CapLabelManage, []string{"label", "delete", "Empty"}},
		{config.CapDraft, []string{"draft", "create", "--to", "ann@example.org", "--subject", "s", "--body", "b"}},
		{config.CapDraft, []string{"draft", "ls"}},
		{config.CapDraft, []string{"draft", "show", draft}},
		{config.CapDraft, []string{"draft", "update", draft, "--subject", "t"}},
		{config.CapDraft, []string{"draft", "discard", draft}},
		{config.CapSend, []string{"send", draft}},
		{config.CapSendDirect, []string{"send", "--to", "ann@example.org", "--subject", "s", "--body", "b"}},
		{config.CapTrash, []string{"trash", invoice}},
		{config.CapDeletePermanent, []string{"delete", invoice, "--permanent"}},
	}
	covered := map[string]bool{}
	for _, c := range cases {
		covered[c.cap] = true
	}
	for _, c := range config.AllCapabilities {
		if !covered[c] {
			t.Errorf("capability %q has no command in the matrix", c)
		}
	}

	send := config.Send{RecipientsAllow: []string{"*"}, Attachments: true}
	codes := map[string]string{}
	profile := func(name string, allow []string) {
		t.Helper()
		if codes[name] == "" {
			codes[name] = w.createProfile(name, "--accounts", "me", "--allow", strings.Join(allow, ","))
			w.mutate(func(c *config.Config) { c.Profiles[name].Send = &send })
		}
		w.as(name, codes[name])
	}
	for _, c := range cases {
		name := strings.Join(c.args[:min(2, len(c.args))], " ")
		// Without the capability, with every other one.
		var others []string
		for _, cap := range config.AllCapabilities {
			if cap != c.cap {
				others = append(others, cap)
			}
		}
		profile("no-"+strings.ReplaceAll(c.cap, ".", "-"), others)
		r := w.run(append(append([]string{}, c.args...), "--dry-run", "--format", "json")...)
		if r.exit != 4 {
			t.Errorf("%s without %s: exit %d, want 4\n%s", name, c.cap, r.exit, r.out)
			continue
		}
		if e := r.json(t)["error"].(map[string]any); e["code"] != "PERMISSION_DENIED" || e["needed"] != c.cap {
			t.Errorf("%s without %s: %v", name, c.cap, e)
		}
		// With it, the command is not refused for want of it.
		profile("everything", []string{"*"})
		r = w.run(append(append([]string{}, c.args...), "--dry-run", "--format", "json")...)
		if strings.Contains(r.out, `"needed"`) {
			t.Errorf("%s with every capability: %s", name, r.out)
		}
	}
	// The default profile, which needs no code, can only read.
	delete(w.env, "PMX_PROFILE")
	delete(w.env, "PMX_ACCESS_CODE")
	w.mutate(func(c *config.Config) { c.Profiles["default"].Accounts = config.List("me") })
	for _, c := range cases {
		r := w.run(append(append([]string{}, c.args...), "--dry-run")...)
		if readOnly := c.cap == config.CapMailRead; (r.exit == 4) == readOnly {
			t.Errorf("default profile, %v: exit %d", c.args, r.exit)
		}
	}
	if got := w.srv.Writes(); len(got) != writes {
		t.Errorf("the matrix wrote: %v", got[writes:])
	}
	if got := w.srv.SentMail(); len(got) != sent {
		t.Errorf("the matrix sent %d message(s)", len(got)-sent)
	}
}

func TestSendDraft(t *testing.T) {
	w := mailWorld(t)
	w.mailer(config.Send{RecipientsAllow: []string{"ann@example.org", "*@corp.example"}})
	w.file("note.txt", "attached\n")

	ref := w.draft("--to", "Ann <Ann@Example.org>", "--cc", "boss@corp.example", "--bcc", "hidden@corp.example")
	w.run("send", ref, "--dry-run").want(t, 0, "Dry run, nothing was sent.", "3 recipients")
	if len(w.srv.SentMail()) != 0 {
		t.Fatal("a dry run sent mail")
	}
	v := w.run("send", ref, "--format", "json").want(t, 0).json(t)
	if v["action"] != "send" || v["sent"] != true || v["draft"] != ref || v["draft_removed"] != true || v["from"] != bridgetest.User ||
		strs(v["to"]) != "Ann@Example.org" || strs(v["bcc"]) != "hidden@corp.example" || v["sent_today"] != 1.0 || v["dry_run"] != false {
		t.Errorf("send = %v", v)
	}
	mails := w.srv.SentMail()
	if len(mails) != 1 {
		t.Fatalf("%d messages were sent", len(mails))
	}
	data := string(mails[0].Data)
	if mails[0].From != bridgetest.User || !reflect.DeepEqual(mails[0].To, []string{"Ann@Example.org", "boss@corp.example", "hidden@corp.example"}) {
		t.Errorf("envelope: from %s to %v", mails[0].From, mails[0].To)
	}
	// The hidden recipient is in the envelope and nowhere in the message.
	if strings.Contains(strings.ToLower(data), "bcc") || strings.Contains(data, "hidden@corp.example") ||
		!strings.Contains(data, "Subject: Hello") || !strings.Contains(data, "Body text.") || !strings.Contains(data, "boss@corp.example") {
		t.Errorf("message as sent:\n%s", data)
	}
	// The draft has left Drafts, the sent message is in Sent, nothing was expunged.
	w.run("draft", "ls").want(t, 0, "There are no drafts.")
	if s := w.subjects("--in", "Sent", "--subject", "Hello"); s != "Hello" {
		t.Errorf("Sent holds %q", s)
	}
	if got := w.srv.Expunges(); len(got) != 0 {
		t.Errorf("expunges: %v", got)
	}
	w.run("send", ref).want(t, 3, "NOT_FOUND")

	// One recipient outside the list stops the whole message.
	bad := w.draft("--to", "ann@example.org", "--cc", "stranger@elsewhere.example")
	w.run("send", bad).want(t, 4, "PERMISSION_DENIED", "may not send to stranger@elsewhere.example", "*@corp.example", "Nothing was sent")
	w.run("send", w.draft("--to", "ann@example.org", "--bcc", "x@evil.example")).want(t, 4, "x@evil.example")
	w.run("send", w.draft("--to", "ann@example.org.evil.example")).want(t, 4, "PERMISSION_DENIED")
	// Attachments are opt-in.
	withFile := w.draft("--to", "ann@example.org", "--attach", "note.txt")
	w.run("send", withFile).want(t, 4, "PERMISSION_DENIED", "may not send attachments")
	if len(w.srv.SentMail()) != 1 {
		t.Fatalf("a refused message was sent")
	}
	if list := w.run("draft", "ls", "--format", "json").want(t, 0).json(t); list["total"] != 4.0 {
		t.Errorf("refused drafts should stay in Drafts: %v", list["total"])
	}
	w.setSend(func(s *config.Send) { s.Attachments = true })
	w.run("send", withFile).want(t, 0, "Sent to 1 recipient.", "note.txt")
	if data := string(w.srv.SentMail()[1].Data); !strings.Contains(data, "note.txt") || !strings.Contains(data, "YXR0YWNoZWQK") {
		t.Errorf("the attachment did not go out:\n%s", data)
	}

	// An empty recipients_allow allows nobody; no [send] table, nothing at all.
	w.setSend(func(s *config.Send) { s.RecipientsAllow = nil })
	w.run("send", w.draft("--to", "ann@example.org")).want(t, 4, "PERMISSION_DENIED", "nobody")
	w.mutate(func(c *config.Config) { c.Profiles["mailer"].Send = nil })
	w.run("send", w.draft("--to", "ann@example.org")).want(t, 4, "PERMISSION_DENIED", "no [send] table")
	w.run("send", "--to", "ann@example.org", "--subject", "s", "--body", "b").want(t, 4, "no [send] table")

	// What is not a draft cannot be sent.
	w.mutate(func(c *config.Config) { c.Profiles["mailer"].Send = &config.Send{RecipientsAllow: []string{"*"}} })
	w.run("send", w.refOf(sInvoice)).want(t, 3, "NOT_FOUND", "there is no draft")
	w.run("send", bad, "--subject", "changed").want(t, 2, "USAGE", "draft update")
	w.run("send").want(t, 2, "USAGE")
	if len(w.srv.SentMail()) != 2 {
		t.Errorf("%d messages were sent in all, want 2", len(w.srv.SentMail()))
	}
	log := w.auditLog()
	if strings.Count(log, `"event":"send"`) < 8 || strings.Count(log, `"result":"started"`) != 2 || !strings.Contains(log, `"result":"refused"`) ||
		!strings.Contains(log, `"result":"dry_run:ok"`) || !strings.Contains(log, `"detail":"to Ann@Example.org,boss@corp.example,hidden@corp.example"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

func TestSendDirectLimitsAndSenders(t *testing.T) {
	w := mailWorld(t)
	clock := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }
	w.mailer(config.Send{RecipientsAllow: []string{"ann@example.org"}, MaxPerDay: 2})
	direct := []string{"send", "--to", "ann@example.org", "--subject", "Direct", "--body", "One step."}

	v := w.run(append(direct, "--format", "json")...).want(t, 0).json(t)
	if v["action"] != "send direct" || v["sent"] != true || v["sent_today"] != 1.0 || v["max_per_day"] != 2.0 || v["draft"] != nil {
		t.Errorf("send direct = %v", v)
	}
	if got := w.srv.Writes(); !reflect.DeepEqual(got, []string{"SEND ann@example.org"}) {
		t.Errorf("writes = %v; a direct send stores no draft", got)
	}
	// Refusals and dry runs do not use up the allowance.
	w.run("send", "--to", "other@example.org", "--subject", "s", "--body", "b").want(t, 4, "PERMISSION_DENIED")
	w.run(append(direct, "--dry-run")...).want(t, 0, "Dry run", "Sent in 24 h:", "1 of 2")
	w.run(direct...).want(t, 0, "2 of 2")
	// The third in a day is refused, from a draft as well.
	w.run(direct...).want(t, 4, "RATE_LIMITED", "its limit is 2", "nothing was sent")
	w.run("send", w.draft("--to", "ann@example.org")).want(t, 4, "RATE_LIMITED")
	if n := len(w.srv.SentMail()); n != 2 {
		t.Fatalf("%d messages were sent, want 2", n)
	}
	// A day later there is room again.
	clock = clock.Add(24*time.Hour + time.Minute)
	w.run(direct...).want(t, 0, "1 of 2")

	// require_draft forbids the one-step form only.
	w.setSend(func(s *config.Send) { s.RequireDraft, s.MaxPerDay = true, 0 })
	w.run(direct...).want(t, 4, "PERMISSION_DENIED", "require_draft", "pmx draft create")
	w.run("send", w.draft("--to", "ann@example.org")).want(t, 0, "Sent to 1 recipient.")
	w.setSend(func(s *config.Send) { s.RequireDraft = false })
	w.run("send", "--subject", "s", "--body", "b").want(t, 2, "USAGE", "--to and --subject")
	w.run("send", "--to", "ann@example.org", "--subject", "s").want(t, 2, "USAGE", "needs a body")

	// Senders: the Bridge address by default, another of the account's on request.
	sent := len(w.srv.SentMail())
	w.run(append(direct, "--from", bridgetest.Alias)...).want(t, 4, "PERMISSION_DENIED", "is not an address of account", "pmx auth addresses")
	w.run("draft", "create", "--to", "ann@example.org", "--subject", "s", "--body", "b", "--from", "ceo@corp.example").want(t, 4, "PERMISSION_DENIED")
	w.runTTY([]string{}, "auth", "addresses", "me", "not-an-address").want(t, 2, "USAGE")
	w.run("auth", "addresses", "me", bridgetest.Alias).want(t, 4, "ADMIN_TTY_REQUIRED")
	w.admin("auth", "addresses", "me", bridgetest.Alias, "me@example.org").want(t, 0, "Sends from:", bridgetest.User+", "+bridgetest.Alias+", me@example.org")
	w.admin("auth", "show", "me").want(t, 0, bridgetest.Alias)
	v = w.run(append(direct, "--from", strings.ToUpper(bridgetest.Alias), "--format", "json")...).want(t, 0).json(t)
	if last := w.srv.SentMail()[sent]; v["from"] != bridgetest.Alias || last.From != bridgetest.Alias || !strings.Contains(string(last.Data), "From: <"+bridgetest.Alias+">") && !strings.Contains(string(last.Data), "From: "+bridgetest.Alias) {
		t.Errorf("send --from: %v, envelope from %s\n%s", v["from"], last.From, last.Data)
	}
	// A draft keeps its sender through update and send; a reply answers from
	// the address the original was written to.
	d := w.run("draft", "create", "--to", "ann@example.org", "--subject", "From the alias", "--body", "b", "--from", bridgetest.Alias, "--format", "json").want(t, 0).json(t)
	u := w.run("draft", "update", d["ref"].(string), "--subject", "Still the alias", "--format", "json").want(t, 0).json(t)
	if d["from"] != bridgetest.Alias || u["from"] != bridgetest.Alias {
		t.Errorf("draft senders: %v then %v", d["from"], u["from"])
	}
	u = w.run("draft", "update", u["ref"].(string), "--from", bridgetest.User, "--format", "json").want(t, 0).json(t)
	if u["from"] != bridgetest.User {
		t.Errorf("draft update --from: %v", u["from"])
	}
	w.run("send", u["ref"].(string)).want(t, 0, "From:", bridgetest.User)
	r := w.run("draft", "create", "--reply-to", w.refOf(sInvoice), "--to", "ann@example.org", "--body", "b", "--format", "json").want(t, 0).json(t)
	if r["from"] != "me@example.org" {
		t.Errorf("a reply to mail for me@example.org is written from %v", r["from"])
	}
	// Setting the Bridge login again keeps the addresses.
	w.runTTY([]string{adminPass, bridgetest.Password}, "auth", "set", "me").want(t, 0, bridgetest.Alias)
	w.admin("auth", "addresses", "me").want(t, 0, "Sends from:", bridgetest.User)

	// If the audit log cannot count sends, nothing is sent.
	sent = len(w.srv.SentMail())
	if err := os.Remove(w.paths().AuditFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(w.paths().AuditFile, 0o700); err != nil {
		t.Fatal(err)
	}
	w.run(direct...).want(t, 1, "INTERNAL", "audit log")
	if len(w.srv.SentMail()) != sent {
		t.Error("a message was sent without an audit entry")
	}
}

func TestTrashAndDelete(t *testing.T) {
	w := mailWorld(t)
	w.mailer(config.Send{})
	invoice, t1, news := w.refOf(sInvoice), w.refOf("Lunch?"), w.refOf("Weekly news")

	// Trash: out of its folder, still in All Mail with its label, recoverable.
	v := w.run("trash", t1, "--format", "json").want(t, 0).json(t)
	if v["action"] != "trash" || v["mailbox"] != "Trash" || v["changed"] != 1.0 {
		t.Errorf("trash = %v", v)
	}
	if s := w.subjects("--in", "Trash"); s != "Lunch?" {
		t.Errorf("Trash holds %q", s)
	}
	listed := func(subject string, args ...string) bool {
		for _, s := range strings.Split(w.subjects(append([]string{"--limit", "50"}, args...)...), "; ") {
			if s == subject {
				return true
			}
		}
		return false
	}
	if listed("Lunch?", "--in", "INBOX") {
		t.Errorf("INBOX still holds the trashed message")
	}
	w.run("read", t1).want(t, 0, "Shall we have lunch")
	if got := w.srv.Writes(); !reflect.DeepEqual(got, []string{"COPY All Mail -> Trash"}) || len(w.srv.Expunges()) != 0 {
		t.Errorf("writes %v, expunges %v", got, w.srv.Expunges())
	}
	// A default search does not show trashed mail; a draft can be trashed too.
	if listed("Lunch?") || !listed("Lunch?", "--in", "All Mail") {
		t.Errorf("a default search should leave trashed mail out, and All Mail should still have it")
	}
	w.run("trash", w.draft("--to", "ann@example.org")).want(t, 0, "trash Trash: 1 changed")

	// Delete needs its flag, and deletes from every mailbox.
	w.run("delete", invoice).want(t, 2, "USAGE", "--permanent", "pmx trash")
	w.run("delete", invoice, "--permanent", "--dry-run").want(t, 0, "would change", "Dry run")
	if s := w.subjects("--in", "INBOX"); !strings.Contains(s, sInvoice) {
		t.Fatalf("a dry run deleted: %s", s)
	}
	v = w.run("delete", invoice, "--permanent", "--format", "json").want(t, 0).json(t)
	if v["action"] != "delete permanently" || v["changed"] != 1.0 || v["failed"] != 0.0 {
		t.Errorf("delete = %v", v)
	}
	for _, in := range []string{"INBOX", "All Mail", "Taxes", "Trash"} {
		if s := w.subjects("--in", in); strings.Contains(s, sInvoice) {
			t.Errorf("%s still holds the deleted message: %s", in, s)
		}
	}
	w.run("read", invoice).want(t, 3, "REF_STALE")
	// Only that message went: the one trashed before is still in Trash.
	if !listed("Lunch?", "--in", "Trash") {
		t.Errorf("Trash lost another message: %q", w.subjects("--in", "Trash"))
	}
	if got := w.srv.Expunges(); !reflect.DeepEqual(got, []string{"Trash"}) {
		t.Errorf("expunges = %v, want one UID EXPUNGE in Trash", got)
	}
	// A message already in Trash is deleted from there; several at once, one stale.
	w.run("delete", t1, news, "me.h_AAAAAAAAAAAAAAAA", "--permanent").want(t, 6, "2 changed, 0 unchanged, 1 failed")
	if listed("Weekly news", "--in", "All Mail") || listed("Lunch?", "--in", "All Mail") || listed("Lunch?", "--in", "Trash") {
		t.Errorf("All Mail after the second delete: %s", w.subjects("--in", "All Mail", "--limit", "50"))
	}
	for _, e := range w.srv.Expunges() {
		if e != "Trash" {
			t.Errorf("an expunge ran in %s", e)
		}
	}
	// Limits.
	var many []string
	for i := 0; i < maxDelete+1; i++ {
		many = append(many, "me.h_AAAAAAAAAAAAAA"+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	w.run(append(append([]string{"delete"}, many...), "--permanent")...).want(t, 2, "USAGE", "at most 100")
	deny := []string{"Trash"}
	w.mutate(func(c *config.Config) { c.Profiles["mailer"].MailboxDeny = &deny })
	w.run("trash", w.refOf("Re: Lunch?", "--in", "Sent")).want(t, 4, "PERMISSION_DENIED", "cannot open Trash")
	w.run("delete", w.refOf("Re: Lunch?", "--in", "Sent"), "--permanent").want(t, 4, "PERMISSION_DENIED")
	log := w.auditLog()
	if !strings.Contains(log, `"command":"delete","refs":["`+invoice+`"],"result":"ok","detail":"permanent Trash"`) || !strings.Contains(log, `"command":"trash"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

func TestSchemaListsM4Commands(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	w.run("schema").want(t, 0, "[ ] send", "[ ] trash", "[ ] delete", "auth addresses")
	w.mailer(config.Send{})
	w.run("schema").want(t, 0, "[x] send", "[x] trash", "[x] delete")
	v := w.run("schema", "send", "--format", "json").want(t, 0).json(t)
	if !strings.Contains(v["output"].(string), "recipients_allow") || !strings.Contains(strings.Join(func() []string {
		var out []string
		for _, e := range v["errors"].([]any) {
			out = append(out, e.(string))
		}
		return out
	}(), " "), "RATE_LIMITED") {
		t.Errorf("schema send = %v", v)
	}
}
