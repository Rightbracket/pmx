package commands

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
)

// writer selects a profile that may read and draft.
func (w *world) writer(edit func(p *config.Profile)) {
	w.t.Helper()
	code := w.createProfile("writer", "--extends", "default", "--accounts", "me", "--allow", "+draft")
	if edit != nil {
		w.mutate(func(c *config.Config) { edit(c.Profiles["writer"]) })
	}
	w.as("writer", code)
}

func (w *world) file(name, content string) string {
	w.t.Helper()
	path := filepath.Join(w.cwd, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return path
}

func strs(v any) string {
	var out []string
	list, _ := v.([]any)
	for _, s := range list {
		out = append(out, s.(string))
	}
	return strings.Join(out, " ")
}

func TestDraftCreateShowUpdateDiscard(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	w.run("draft", "create", "--to", "ann@example.org", "--subject", "x", "--body", "y").want(t, 4, "PERMISSION_DENIED", `"draft"`)
	w.run("draft", "ls").want(t, 4, "PERMISSION_DENIED")

	w.writer(nil)
	w.run("draft", "ls").want(t, 0, "There are no drafts.")
	w.file("notes.txt", "attached notes\n")
	v := w.run("draft", "create", "--to", "Ann Lee <ann@example.org>, bob@example.org", "--cc", "carol@example.org", "--bcc", "dan@example.org",
		"--subject", "Lunch on Friday", "--body", "Hello Ann,\n\nNoon?", "--attach", "notes.txt", "--format", "json").want(t, 0).json(t)
	first, _ := v["ref"].(string)
	files := rows(t, v, "attachments")
	if v["action"] != "draft create" || !strings.HasPrefix(first, "me.h_") || v["mailbox"] != "Drafts" || v["from"] != bridgetest.User ||
		strs(v["to"]) != "ann@example.org bob@example.org" || strs(v["cc"]) != "carol@example.org" || strs(v["bcc"]) != "dan@example.org" ||
		v["subject"] != "Lunch on Friday" || v["dry_run"] != false || len(files) != 1 || files[0]["name"] != "notes.txt" ||
		files[0]["type"] != "text/plain" || files[0]["size"] != 15.0 {
		t.Fatalf("draft create = %v", v)
	}
	if got := w.srv.Writes(); !reflect.DeepEqual(got, []string{"APPEND Drafts"}) {
		t.Errorf("writes = %v", got)
	}

	list := w.run("draft", "ls", "--format", "json").want(t, 0).json(t)
	if d := rows(t, list, "drafts"); list["total"] != 1.0 || d[0]["ref"] != first || d[0]["subject"] != "Lunch on Friday" ||
		d[0]["to"] != "ann@example.org, bob@example.org" || d[0]["attachments"] != 1.0 {
		t.Errorf("draft ls = %v", list)
	}
	w.run("draft", "ls").want(t, 0, "REF", first, "Lunch on Friday", "1 of 1 draft.")

	show := w.run("draft", "show", first, "--format", "json").want(t, 0).json(t)
	if show["ref"] != first || strs(show["to"]) != "ann@example.org bob@example.org" || strs(show["cc"]) != "carol@example.org" ||
		strs(show["bcc"]) != "dan@example.org" || show["body"] != mail.Wrap("Hello Ann,\n\nNoon?") || show["body_source"] != "text/plain" ||
		rows(t, show, "attachments")[0]["name"] != "notes.txt" {
		t.Errorf("draft show = %v", show)
	}
	w.run("draft", "show", first).want(t, 0, "Draft:", "Subject:", "Lunch on Friday", "[0] notes.txt", "Noon?")
	// It is a message like any other for the reading commands.
	w.run("read", first).want(t, 0, "Lunch on Friday", "Noon?")
	if got := w.flagsOf("Lunch on Friday", "Drafts"); got != "draft" {
		t.Errorf("flags of the draft: %q", got)
	}

	// Changing one thing keeps the rest, and gives the draft a new ref.
	v = w.run("draft", "update", first, "--subject", "Lunch on Thursday", "--format", "json").want(t, 0).json(t)
	second, _ := v["ref"].(string)
	if v["action"] != "draft update" || second == first || !strings.HasPrefix(second, "me.h_") || v["replaces"] != first || v["subject"] != "Lunch on Thursday" ||
		strs(v["to"]) != "ann@example.org bob@example.org" || strs(v["bcc"]) != "dan@example.org" || len(rows(t, v, "attachments")) != 1 {
		t.Fatalf("draft update = %v", v)
	}
	show = w.run("draft", "show", second, "--format", "json").want(t, 0).json(t)
	if show["body"] != mail.Wrap("Hello Ann,\n\nNoon?") || show["subject"] != "Lunch on Thursday" || rows(t, show, "attachments")[0]["name"] != "notes.txt" {
		t.Errorf("after the update: %v", show)
	}
	w.run("attachment", "ls", second).want(t, 4) // the writer has no attachment.list; drafts are no way around it
	if list = w.run("draft", "ls", "--format", "json").want(t, 0).json(t); list["total"] != 1.0 || rows(t, list, "drafts")[0]["ref"] != second {
		t.Errorf("draft ls after the update = %v", list)
	}
	// The old one is in Trash, not gone, and nothing was expunged.
	w.run("draft", "show", first).want(t, 3, "NOT_FOUND", "there is no draft")
	if s := w.subjects("--in", "Trash"); s != "Lunch on Friday" {
		t.Errorf("Trash holds %q", s)
	}
	if got := w.srv.Writes(); !reflect.DeepEqual(got[1:], []string{"APPEND Drafts", "MOVE Drafts -> Trash"}) {
		t.Errorf("writes = %v", got)
	}

	// Body, recipients and files in one go.
	w.file("new-body.txt", "A new body.\nSecond line.\n")
	w.file("data.bin", "\x00\x01\x02")
	v = w.run("draft", "update", second, "--body-file", "new-body.txt", "--to", "zoe@example.org", "--cc", "", "--remove-attachment", "0",
		"--attach", "data.bin", "--format", "json").want(t, 0).json(t)
	third := v["ref"].(string)
	if files = rows(t, v, "attachments"); strs(v["to"]) != "zoe@example.org" || strs(v["cc"]) != "" || strs(v["bcc"]) != "dan@example.org" ||
		len(files) != 1 || files[0]["name"] != "data.bin" || files[0]["type"] != "application/octet-stream" {
		t.Errorf("second update = %v", v)
	}
	w.run("draft", "show", third).want(t, 0, "A new body.\nSecond line.", "zoe@example.org", "[0] data.bin")
	w.stdin = "Typed on standard input.\n"
	fourth := w.run("draft", "update", third, "--body", "-", "--format", "json").want(t, 0).json(t)["ref"].(string)
	w.run("draft", "show", fourth).want(t, 0, "Typed on standard input.")

	// Refusals change nothing.
	before := len(w.srv.Writes())
	w.run("draft", "update", fourth).want(t, 2, "USAGE", "say what to change")
	w.run("draft", "update", fourth, "--remove-attachment", "5").want(t, 3, "NOT_FOUND", "no attachment 5")
	w.run("draft", "update", fourth, "--to", "not an address").want(t, 2, "USAGE", "--to")
	w.run("draft", "update", first, "--subject", "x").want(t, 3, "NOT_FOUND")
	w.run("draft", "update", w.refOf(sInvoice), "--subject", "hijack").want(t, 3, "NOT_FOUND", "there is no draft")
	w.run("draft", "discard", w.refOf(sInvoice)).want(t, 3, "NOT_FOUND", "there is no draft")
	w.run("draft", "show", "nonsense").want(t, 2, "USAGE")
	if got := w.srv.Writes(); len(got) != before {
		t.Errorf("refused commands wrote: %v", got[before:])
	}
	if s := w.subjects("--in", "INBOX"); !strings.Contains(s, sInvoice) {
		t.Errorf("INBOX: %s", s)
	}

	// Discard moves to Trash.
	w.run("draft", "discard", fourth, "--dry-run").want(t, 0, "Dry run")
	v = w.run("draft", "discard", fourth, "--format", "json").want(t, 0).json(t)
	if v["action"] != "draft discard" || v["ref"] != fourth || v["mailbox"] != "Trash" {
		t.Errorf("draft discard = %v", v)
	}
	w.run("draft", "ls").want(t, 0, "There are no drafts.")
	w.run("draft", "discard", fourth).want(t, 3, "NOT_FOUND")
	if n := len(rows(t, w.search("--in", "Trash"), "results")); n != 4 {
		t.Errorf("Trash holds %d messages, want the 4 versions of the draft", n)
	}
	if got := w.srv.Expunges(); len(got) != 0 {
		t.Errorf("drafts were expunged in %v; pmx only moves them to Trash", got)
	}
	log := w.auditLog()
	if strings.Count(log, `"command":"draft update","refs":["me.h_`) != 3 || !strings.Contains(log, `"command":"draft discard"`) ||
		!strings.Contains(log, `"result":"dry_run:ok"`) || !strings.Contains(log, `"detail":"to ann@example.org,bob@example.org,carol@example.org,dan@example.org"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

func TestDraftCreateInputs(t *testing.T) {
	w := mailWorld(t)
	w.writer(nil)
	base := []string{"draft", "create", "--to", "ann@example.org", "--subject", "s"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }

	w.run(base...).want(t, 2, "USAGE", "needs a body")
	w.file("b.txt", "from a file")
	w.run(with("--body", "x", "--body-file", "b.txt")...).want(t, 2, "USAGE", "exclude each other")
	w.run(with("--body", "-")...).want(t, 2, "USAGE", "standard input")
	w.run(with("--body-file", "missing.txt")...).want(t, 3, "NOT_FOUND", "does not exist")
	w.run(with("--body", "x", "--attach", "missing.pdf")...).want(t, 3, "NOT_FOUND", "the attachment")
	w.run(with("--body", "x", "--attach", ".")...).want(t, 2, "USAGE", "not a regular file")
	w.run("draft", "create", "--subject", "s", "--body", "x").want(t, 2, "USAGE", "--to and --subject")
	w.run("draft", "create", "--to", "ann@example.org", "--body", "x").want(t, 2, "USAGE", "--to and --subject")
	w.run("draft", "create", "--to", "ann", "--subject", "s", "--body", "x").want(t, 2, "USAGE", "--to", "not a")
	w.run(with("--body", "x", "--cc", "a@example.org\nBcc: evil@example.net")...).want(t, 2, "USAGE", "--cc")
	w.run(with("--body", "x", "--reply-all")...).want(t, 2, "USAGE", "--reply-to")
	w.file("big.txt", strings.Repeat("x", mail.MaxBodyBytes+1))
	w.run(with("--body-file", "big.txt")...).want(t, 2, "USAGE", "the limit is")
	if got := w.srv.Writes(); len(got) != 0 {
		t.Fatalf("refused commands wrote: %v", got)
	}

	// A dry run composes and stores nothing.
	v := w.run(with("--body-file", "b.txt", "--dry-run", "--format", "json")...).want(t, 0).json(t)
	if v["dry_run"] != true || v["ref"] != "" || v["size"].(float64) < 100 {
		t.Errorf("dry run = %v", v)
	}
	w.run(with("--body", "x", "--dry-run")...).want(t, 0, "Dry run, nothing was stored.")
	if got := w.srv.Writes(); len(got) != 0 {
		t.Fatalf("dry runs wrote: %v", got)
	}

	// The body from a file, and from standard input; a subject cannot smuggle a header in.
	one := w.run(with("--body-file", "b.txt", "--format", "json")...).want(t, 0).json(t)["ref"].(string)
	w.run("draft", "show", one).want(t, 0, "from a file")
	w.stdin = "piped body\n"
	two := w.run("draft", "create", "--to", "ann@example.org", "--subject", "s\nBcc: evil@example.net", "--body", "-", "--format", "json").want(t, 0).json(t)
	show := w.run("draft", "show", two["ref"].(string), "--format", "json").want(t, 0).json(t)
	if show["body"] != mail.Wrap("piped body") || strs(show["bcc"]) != "" || show["subject"] != "s Bcc: evil@example.net" {
		t.Errorf("draft from standard input = %v", show)
	}

	// A profile that cannot see Drafts cannot draft.
	deny := []string{"Drafts"}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].MailboxDeny = &deny })
	w.run(with("--body", "x")...).want(t, 4, "PERMISSION_DENIED", "cannot open Drafts")
	w.run("draft", "ls").want(t, 4, "PERMISSION_DENIED")
}

func TestDraftReply(t *testing.T) {
	w := mailWorld(t)
	w.writer(nil)
	t3 := w.refOf(sLunch3, "--in", "Archive")

	// A reply takes its recipient, subject and thread headers from the original.
	v := w.run("draft", "create", "--reply-to", t3, "--body", "See you there.", "--format", "json").want(t, 0).json(t)
	draft := v["ref"].(string)
	if strs(v["to"]) != "alice@example.org" || v["subject"] != "Re: Lunch?" || v["in_reply_to"] != "t3@example.org" {
		t.Errorf("reply = %v", v)
	}
	headers := w.run("read", draft, "--headers", "--body", "none", "--format", "json").want(t, 0).json(t)
	got := map[string]string{}
	for _, h := range rows(t, headers, "headers") {
		got[strings.ToLower(h["name"].(string))] = h["value"].(string)
	}
	if got["in-reply-to"] != "<t3@example.org>" || got["references"] != "<t1@example.org> <t2@example.org> <t3@example.org>" {
		t.Errorf("thread headers: In-Reply-To %q, References %q", got["in-reply-to"], got["references"])
	}
	// So the draft is part of the conversation.
	thread := w.run("thread", t3, "--format", "json").want(t, 0).json(t)
	if msgs := rows(t, thread, "messages"); thread["count"] != 5.0 || msgs[4]["ref"] == "" || msgs[4]["flags"] != "draft" {
		t.Errorf("thread = %v", thread)
	}
	w.run("draft", "show", draft).want(t, 0, "In reply to:", "t3@example.org")
	// An update keeps the thread headers.
	v = w.run("draft", "update", draft, "--body", "On second thought, 1pm.", "--format", "json").want(t, 0).json(t)
	if v["in_reply_to"] != "t3@example.org" || v["subject"] != "Re: Lunch?" {
		t.Errorf("updated reply = %v", v)
	}

	// Reply-To wins over From; --reply-all copies the others; given values win.
	invoice := w.refOf(sInvoice)
	v = w.run("draft", "create", "--reply-to", invoice, "--reply-all", "--body", "Paid.", "--format", "json").want(t, 0).json(t)
	if strs(v["to"]) != "help@example.com" || strs(v["cc"]) != "me@example.org accounts@example.org" || v["subject"] != "Re: Your December invoice" {
		t.Errorf("reply-all = %v", v)
	}
	v = w.run("draft", "create", "--reply-to", invoice, "--to", "boss@example.org", "--subject", "Fwd: invoice", "--body", "FYI", "--format", "json").want(t, 0).json(t)
	if strs(v["to"]) != "boss@example.org" || v["subject"] != "Fwd: invoice" || v["in_reply_to"] != "inv-1@example.com" {
		t.Errorf("reply with its own recipient = %v", v)
	}
	// What cannot be read cannot be answered.
	w.run("draft", "create", "--reply-to", "me.h_AAAAAAAAAAAAAAAA", "--body", "x").want(t, 3, "REF_STALE")
	w.run("draft", "create", "--reply-to", "work.h_AAAAAAAAAAAAAAAA", "--body", "x").want(t, 4, "PERMISSION_DENIED")
	deny := []string{"Folders/Private"}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].MailboxDeny = &deny })
	w.run("draft", "create", "--reply-to", ref(idSecret), "--body", "x").want(t, 3, "REF_STALE")
}

func TestSchemaListsM3Commands(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	w.run("schema").want(t, 0, "[ ] draft create", "[ ] draft ls", "[ ] draft show", "[ ] draft update", "[ ] draft discard")
	w.writer(nil)
	w.run("schema").want(t, 0, "[x] draft create", "[x] draft discard")
	v := w.run("schema", "draft", "update", "--format", "json").want(t, 0).json(t)
	if v["allowed"] != true || v["capability"] != "draft" || !strings.Contains(v["output"].(string), "replaces") {
		t.Errorf("schema draft update = %v", v)
	}
}

// TestDraftFileInputRules covers DESIGN.md §7.2: --attach and --body-file
// read only inside the profile's attach_dirs, by real path.
func TestDraftFileInputRules(t *testing.T) {
	w := mailWorld(t)
	w.writer(nil)
	write := func(path, content string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secret := write(filepath.Join(w.home, "secret.txt"), "the secret")
	write(filepath.Join(w.home, ".ssh", "id_rsa"), "a private key")
	write(filepath.Join(w.cwd, "ok.txt"), "fine")
	write(filepath.Join(w.cwd, "sub", "deep", "ok.txt"), "fine too")
	write(filepath.Join(w.cwd, ".env"), "TOKEN=1")
	write(filepath.Join(w.cwd, ".git", "config"), "x")
	write(filepath.Join(w.cwd, "sub", ".hidden", "f.txt"), "x")
	if err := os.Symlink(secret, filepath.Join(w.cwd, "innocent.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(w.home, ".ssh"), filepath.Join(w.cwd, "keys")); err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(w.home, "outbox")
	write(filepath.Join(outbox, "report.txt"), "report")

	create := func(flag, path string) result {
		args := []string{"draft", "create", "--to", "ann@example.org", "--subject", "s", "--dry-run"}
		if flag == "--attach" {
			args = append(args, "--body", "x")
		}
		return w.run(append(args, flag, path)...)
	}
	for _, flag := range []string{"--attach", "--body-file"} {
		// By default: the working directory and below.
		for _, ok := range []string{"ok.txt", "./sub/deep/ok.txt", filepath.Join(w.cwd, "ok.txt"), "sub/../ok.txt"} {
			create(flag, ok).want(t, 0, "Dry run")
		}
		for _, outside := range []string{secret, "../secret.txt", "sub/../../secret.txt", "innocent.txt", "keys/id_rsa",
			filepath.Join(w.home, ".ssh", "id_rsa"), "../nothing-here.txt", "/etc/hosts"} {
			create(flag, outside).want(t, 4, "PERMISSION_DENIED", "outside the directories", "working directory")
		}
		for _, hidden := range []string{".env", ".git/config", "sub/.hidden/f.txt"} {
			create(flag, hidden).want(t, 4, "PERMISSION_DENIED", "hidden part")
		}
		create(flag, "missing.txt").want(t, 3, "NOT_FOUND")
		create(flag, "sub").want(t, 2, "USAGE", "not a regular file")
	}
	// Nothing of a refused file is in the answer.
	if out := create("--body-file", "innocent.txt").out; strings.Contains(out, "the secret") {
		t.Errorf("a refused file leaked: %s", out)
	}

	// attach_dirs replaces the default.
	dirs := []string{"~/outbox"}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].AttachDirs = &dirs })
	create("--attach", filepath.Join(outbox, "report.txt")).want(t, 0, "report.txt")
	create("--attach", "ok.txt").want(t, 4, "PERMISSION_DENIED", "~/outbox")
	w.admin("profile", "show", "writer").want(t, 0, "Attach from:", "~/outbox")
	dirs = []string{".", "~/outbox", "~/.ssh", "~/missing-dir"}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].AttachDirs = &dirs })
	create("--attach", "ok.txt").want(t, 0)
	create("--attach", filepath.Join(w.home, ".ssh", "id_rsa")).want(t, 0) // a hidden directory the owner listed
	create("--attach", "keys/id_rsa").want(t, 0)
	create("--attach", secret).want(t, 4, "PERMISSION_DENIED")

	// pmx's own files are never read, whatever is listed.
	dirs = []string{"~", "/"}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].AttachDirs = &dirs })
	create("--attach", secret).want(t, 0)
	create("--body-file", w.paths().ConfigFile).want(t, 4, "PERMISSION_DENIED")
	create("--body-file", w.paths().AuditFile).want(t, 4, "PERMISSION_DENIED")
	create("--attach", filepath.Join(w.home, ".ssh", "id_rsa")).want(t, 4, "PERMISSION_DENIED", "hidden part")

	// An empty list switches file input off; text still works.
	dirs = []string{}
	w.mutate(func(c *config.Config) { c.Profiles["writer"].AttachDirs = &dirs })
	create("--attach", "ok.txt").want(t, 4, "PERMISSION_DENIED", "attach_dirs is empty")
	w.run("draft", "create", "--to", "ann@example.org", "--subject", "s", "--body", "text", "--dry-run").want(t, 0)
	w.admin("profile", "show", "writer").want(t, 0, "Attach from:", "nowhere")

	// A bad entry is a config error.
	dirs = []string{"relative/dir"}
	c, err := config.Load(w.paths(), w.kc)
	if err != nil {
		t.Fatal(err)
	}
	c.Profiles["writer"].AttachDirs = &dirs
	if err := config.Save(w.paths(), w.kc, c); err == nil || !strings.Contains(err.Error(), "attach_dirs") {
		t.Errorf("a relative attach_dirs entry was saved: %v", err)
	}

	// The audit log names every file that went into a draft.
	w.mutate(func(c *config.Config) { c.Profiles["writer"].AttachDirs = nil })
	w.run("draft", "create", "--to", "ann@example.org", "--subject", "s", "--body-file", "ok.txt", "--attach", "sub/deep/ok.txt").want(t, 0)
	log := w.auditLog()
	for _, want := range []string{`"files":[{"path":"` + filepath.Join(w.cwd, "ok.txt") + `","size":4,"sha256":"`, `{"path":"` + filepath.Join(w.cwd, "sub", "deep", "ok.txt") + `","size":8,`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log lacks %s:\n%s", want, log[strings.LastIndex(strings.TrimSpace(log), "\n")+1:])
		}
	}
	if got := w.srv.Writes(); len(got) != 1 {
		t.Errorf("writes = %v, want the one real draft", got)
	}
}
