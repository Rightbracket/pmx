package commands

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/keychain"
	"github.com/Rightbracket/pmx/internal/tty"
)

const adminPass = "correct horse battery"

var cheapHash = config.HashParams{MemoryKiB: 64, Time: 1, Threads: 1}

// world is one user's machine: a home directory, a Keychain, a fake Bridge.
type world struct {
	t    *testing.T
	home string
	cwd  string
	kc   *keychain.Mem
	srv  *bridgetest.Server
	smtp string
	env  map[string]string
	// seen collects everything pmx ever printed, to check for leaked secrets.
	seen   bytes.Buffer
	editor func(path string) error
	// stdin is what the next run reads from standard input.
	stdin string
	// now, when set, is the clock pmx sees.
	now func() time.Time
}

type result struct {
	out, errOut string
	exit        int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t,
		[]string{"Trash", "All Mail", "Sent", "Drafts", "Archive", "Spam", "Starred",
			"Folders/Receipts", "Folders/Private", "Labels/Taxes", "Labels/AI-todo"},
		[]bridgetest.Message{
			{Mailbox: "INBOX", Seen: true, InternalID: "aaa111==", Subject: "one"},
			{Mailbox: "INBOX", InternalID: "bbb222==", Subject: "two"},
			{Mailbox: "Labels/Taxes", InternalID: "bbb222==", Subject: "two"},
		})
}

// newWorldWith builds a world whose fake Bridge holds the given mail.
func newWorldWith(t *testing.T, mailboxes []string, messages []bridgetest.Message) *world {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, home: filepath.Join(root, "home"), kc: keychain.NewMem(), env: map[string]string{}}
	w.cwd = filepath.Join(w.home, "work")
	if err := os.MkdirAll(w.cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	w.srv = bridgetest.Start(t, mailboxes, messages)
	w.smtp = w.srv.SMTPAddr
	return w
}

// run executes pmx without a terminal, as an agent would.
func (w *world) run(args ...string) result { return w.runTTY(nil, args...) }

// runTTY executes pmx at a terminal where the person types the given answers.
func (w *world) runTTY(answers []string, args ...string) result {
	w.t.Helper()
	var out, errOut bytes.Buffer
	script := &tty.Script{TTY: answers != nil, Answers: answers}
	var stdin io.Reader
	if w.stdin != "" {
		stdin, w.stdin = strings.NewReader(w.stdin), ""
	}
	exit := Run(&Env{
		Args: args, Stdin: stdin, Stdout: &out, Stderr: &errOut,
		Getenv: func(k string) string { return w.env[k] },
		Home:   w.home, Cwd: w.cwd, Keyring: w.kc, Prompter: script,
		Editor: w.editor, HashParams: cheapHash, Now: w.now,
	})
	if len(script.Answers) != 0 {
		w.t.Errorf("pmx %s: %d typed answer(s) were never asked for", strings.Join(args, " "), len(script.Answers))
	}
	w.seen.Write(out.Bytes())
	w.seen.Write(errOut.Bytes())
	return result{out.String(), errOut.String(), exit}
}

func (w *world) admin(args ...string) result { return w.runTTY([]string{adminPass}, args...) }

func (r result) want(t *testing.T, exit int, substrs ...string) result {
	t.Helper()
	if r.exit != exit {
		t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", r.exit, exit, r.out, r.errOut)
	}
	for _, s := range substrs {
		if !strings.Contains(r.out, s) {
			t.Fatalf("stdout lacks %q:\n%s", s, r.out)
		}
	}
	return r
}

func (r result) json(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(r.out), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.out)
	}
	return v
}

func (w *world) paths() config.Paths { return config.DefaultPaths(w.home) }

// setup initializes pmx the way the owner would: init, point the config at
// Bridge by hand and re-seal, store the Bridge login, pin the certificate.
func (w *world) setup() {
	w.t.Helper()
	t := w.t
	w.runTTY([]string{adminPass, adminPass}, "init").want(t, 0, "pmx is initialized")

	p := w.paths()
	data, err := os.ReadFile(p.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.NewReplacer("127.0.0.1:1143", w.srv.Addr, "127.0.0.1:1025", w.smtp).Replace(string(data))
	if err := os.WriteFile(p.ConfigFile, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	w.run("whoami").want(t, 7, "CONFIG_SEAL_INVALID")
	w.admin("config", "seal").want(t, 0, "has been sealed")

	w.runTTY([]string{adminPass, bridgetest.User, bridgetest.Password}, "auth", "set", "me").want(t, 0, "stored in the Keychain")
	w.admin("doctor", "--pin").want(t, 0, w.srv.CertSHA256)
}

// createProfile makes a profile and returns its access code.
func (w *world) createProfile(name string, flags ...string) string {
	w.t.Helper()
	r := w.admin(append([]string{"profile", "create", name, "--format", "json"}, flags...)...).want(w.t, 0)
	code, _ := r.json(w.t)["access_code"].(string)
	if !strings.HasPrefix(code, config.CodePrefix) {
		w.t.Fatalf("no access code in %s", r.out)
	}
	return code
}

func (w *world) as(profile, code string) {
	w.env["PMX_PROFILE"], w.env["PMX_ACCESS_CODE"] = profile, code
}

func (w *world) mutate(f func(c *config.Config)) {
	w.t.Helper()
	c, err := config.Load(w.paths(), w.kc)
	if err != nil {
		w.t.Fatal(err)
	}
	f(c)
	if err := config.Save(w.paths(), w.kc, c); err != nil {
		w.t.Fatal(err)
	}
}

func TestBeforeInit(t *testing.T) {
	w := newWorld(t)
	w.run("whoami").want(t, 0, "Profile:", "default (from default)", "not initialized yet")
	if v := w.run("whoami", "--format", "json").want(t, 0).json(t); v["initialized"] != false || v["profile"] != "default" {
		t.Errorf("%v", v)
	}
	w.run("mailbox", "ls").want(t, 7, "NOT_INITIALIZED", "pmx init")
	w.run("doctor").want(t, 7, "FAIL", "pmx is not initialized")
	w.run("--profile", "owner", "whoami").want(t, 7, "PROFILE_AUTH")
	w.run("schema").want(t, 0, "--format toon")
	for _, cmd := range [][]string{{"auth", "show", "me"}, {"profile", "ls"}, {"config", "verify"}, {"config", "seal"}, {"doctor", "--pin"}} {
		w.runTTY([]string{}, cmd...).want(t, 7, "NOT_INITIALIZED") // refused before any prompt
	}
}

func TestInit(t *testing.T) {
	w := newWorld(t)
	w.run("init").want(t, 4, "ADMIN_TTY_REQUIRED")
	w.runTTY([]string{"short"}, "init").want(t, 2, "at least 8 characters")
	w.runTTY([]string{adminPass, adminPass + "x"}, "init").want(t, 2, "do not match")
	if _, err := os.Stat(w.paths().ConfigFile); err == nil {
		t.Fatal("a failed init left a config behind")
	}

	w.runTTY([]string{adminPass, adminPass}, "init").want(t, 0, "pmx is initialized", "Next steps")
	for _, f := range []string{w.paths().ConfigFile, w.paths().SealFile} {
		info, err := os.Stat(f)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, info, err)
		}
	}
	if hash, _ := w.kc.Get(keychain.AdminPassphrase); !strings.HasPrefix(hash, "$argon2id$") {
		t.Errorf("admin passphrase stored as %q", hash)
	}
	w.run("whoami", "--format", "toon").want(t, 0, "initialized: true")

	// A second init must not be able to replace the passphrase or the seal key.
	w.runTTY([]string{}, "init").want(t, 2, "ALREADY_INITIALIZED")
	os.Remove(w.paths().ConfigFile)
	os.Remove(w.paths().SealFile)
	w.runTTY([]string{}, "init").want(t, 2, "ALREADY_INITIALIZED")
}

func TestAdminGate(t *testing.T) {
	w := newWorld(t)
	w.setup()
	gated := [][]string{
		{"auth", "set", "x"}, {"auth", "show", "me"}, {"auth", "clear", "me"},
		{"profile", "ls"}, {"profile", "show", "default"}, {"profile", "create", "x"}, {"profile", "edit", "default"},
		{"profile", "rotate-code", "x"}, {"profile", "delete", "x"},
		{"config", "seal"}, {"config", "verify"}, {"doctor", "--pin"},
	}
	before, _ := os.ReadFile(w.paths().ConfigFile)
	for _, cmd := range gated {
		name := strings.Join(cmd, " ")
		// No terminal: refused, whatever the environment says.
		w.env["PMX_ADMIN_PASSPHRASE"], w.env["PMX_ACCESS_CODE"] = adminPass, adminPass
		if r := w.run(cmd...); r.exit != 4 || !strings.Contains(r.out, "ADMIN_TTY_REQUIRED") {
			t.Errorf("%s without a TTY: exit %d\n%s", name, r.exit, r.out)
		}
		delete(w.env, "PMX_ADMIN_PASSPHRASE")
		delete(w.env, "PMX_ACCESS_CODE")
		// Terminal but wrong passphrase.
		if r := w.runTTY([]string{"wrong passphrase"}, cmd...); r.exit != 7 || !strings.Contains(r.out, "ADMIN_AUTH") {
			t.Errorf("%s with a wrong passphrase: exit %d\n%s", name, r.exit, r.out)
		}
	}
	after, _ := os.ReadFile(w.paths().ConfigFile)
	if !bytes.Equal(before, after) {
		t.Error("a refused admin command changed the config")
	}
	audit, _ := os.ReadFile(w.paths().AuditFile)
	if n := strings.Count(string(audit), `"event":"admin_auth_failed"`); n != len(gated) {
		t.Errorf("%d failed admin attempts in the audit log, want %d", n, len(gated))
	}
}

func TestProfilesAndCodes(t *testing.T) {
	w := newWorld(t)
	w.setup()
	reader := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	triage := w.createProfile("triage", "--extends", "reader", "--allow", "+flag,+move")

	w.as("reader", reader)
	v := w.run("whoami", "--format", "json").want(t, 0).json(t)
	if v["profile"] != "reader" || v["profile_source"] != "env" || v["code_source"] != "env" || v["default_account"] != "me" {
		t.Errorf("%v", v)
	}
	w.as("triage", triage)
	w.run("whoami", "--format", "toon").want(t, 0, "capabilities[3]: mail.read,flag,move")

	// Fail closed, never fall back to default.
	w.as("triage", reader)
	w.run("whoami").want(t, 7, "PROFILE_AUTH", "wrong access code")
	w.as("triage", "")
	w.run("whoami").want(t, 7, "PROFILE_AUTH", "needs an access code")
	w.run("mailbox", "ls").want(t, 7, "PROFILE_AUTH")
	w.as("nosuch", triage)
	w.run("whoami").want(t, 7, "PROFILE_AUTH", "does not exist")
	audit, _ := os.ReadFile(w.paths().AuditFile)
	for _, reason := range []string{"code_wrong", "code_missing", "unknown_profile"} {
		if !strings.Contains(string(audit), `"result":"`+reason+`"`) {
			t.Errorf("audit log lacks %s:\n%s", reason, audit)
		}
	}
	if strings.Contains(string(audit), reader) || strings.Contains(string(audit), triage) {
		t.Error("an access code was written to the audit log")
	}

	// --profile beats the environment; the code still comes from the environment.
	w.as("reader", triage)
	w.run("--profile", "triage", "whoami", "--format", "toon").want(t, 0, "profile: triage", "profile_source: flag")

	// Rotation invalidates the old code.
	w.as("", "")
	rotated, _ := w.admin("profile", "rotate-code", "reader", "--format", "json").want(t, 0).json(t)["access_code"].(string)
	w.as("reader", reader)
	w.run("whoami").want(t, 7, "wrong access code")
	w.as("reader", rotated)
	w.run("whoami").want(t, 0)
	w.as("", "")

	// The interactive-only profile takes its code from the prompt alone.
	owner := w.createProfile("owner", "--allow", "*", "--accounts", "me", "--interactive-only")
	w.as("owner", owner)
	w.run("whoami").want(t, 7, "interactive_only")
	w.as("", "")
	w.runTTY([]string{owner}, "--profile", "owner", "whoami").want(t, 0, "accepted (from prompt)", "delete.permanent")
	w.runTTY([]string{"pmc_nope"}, "--profile", "owner", "whoami").want(t, 7, "wrong access code")
	// A pasted code may carry whitespace or bracketed-paste markers.
	w.runTTY([]string{"  " + owner + " \t"}, "--profile", "owner", "whoami").want(t, 0, "accepted (from prompt)")
	w.runTTY([]string{"\x1b[200~" + owner + "\x1b[201~"}, "--profile", "owner", "whoami").want(t, 0, "accepted (from prompt)")
	w.runTTY([]string{"   "}, "--profile", "owner", "whoami").want(t, 7, "none was entered")

	w.admin("profile", "ls").want(t, 0, "PROFILE", "reader", "prompt-only", "mail.read, flag, move")
	w.admin("profile", "show", "triage").want(t, 0, "Extends:", "reader", "Access code:", "required")
	w.admin("profile", "show", "ghost").want(t, 3, "NOT_FOUND")

	// Structural protections.
	w.admin("profile", "delete", "reader").want(t, 2, "CONFIG_INVALID", "extends unknown profile")
	w.admin("profile", "delete", "default").want(t, 2, "cannot be deleted")
	w.admin("profile", "rotate-code", "default").want(t, 2, "no access code")
	w.admin("profile", "create", "reader").want(t, 2, "already exists")
	w.runTTY([]string{}, "profile", "create", "Bad Name").want(t, 2, "lowercase")
	w.admin("profile", "create", "x", "--allow", "mail.write").want(t, 2, "unknown capability")
	w.admin("profile", "create", "x", "--accounts", "ghost").want(t, 2, "unknown account")
	w.admin("profile", "delete", "triage").want(t, 0, "deleted")
	w.admin("profile", "delete", "reader").want(t, 0, "deleted")
}

func TestProfileEdit(t *testing.T) {
	w := newWorld(t)
	w.setup()
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	rewrite := func(body string) {
		w.editor = func(path string) error {
			if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
				t.Errorf("edit file has mode %v", info.Mode().Perm())
			}
			return os.WriteFile(path, []byte(body), 0o600)
		}
	}

	rewrite("extends = \"default\"\naccounts = [\"me\"]\nmailbox_deny = [\"Folders/Private\", \"Labels/AI-*\"]\n")
	w.admin("profile", "edit", "reader").want(t, 0, "Mailbox deny:", "Folders/Private, Labels/AI-*")
	w.as("reader", code)
	r := w.run("mailbox", "ls", "--format", "toon").want(t, 0, "Receipts", "Taxes")
	if strings.Contains(r.out, "Private") || strings.Contains(r.out, "AI-todo") {
		t.Errorf("denied mailboxes were listed:\n%s", r.out)
	}
	w.as("", "")

	// The default profile cannot be widened through an edit.
	rewrite("allow = [\"mail.read\", \"send\"]\n")
	w.admin("profile", "edit", "default").want(t, 2, "CONFIG_INVALID", "may only allow")
	rewrite("allow = [\"*\"]\n")
	w.admin("profile", "edit", "default").want(t, 2, "CONFIG_INVALID")
	// Nor can an edit plant a known access code or use an unknown key.
	rewrite("code_hash = \"$argon2id$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA\"\n")
	w.admin("profile", "edit", "reader").want(t, 2, "code_hash cannot be edited")
	rewrite("alow = [\"mail.read\"]\n")
	w.admin("profile", "edit", "reader").want(t, 2, "unknown key")
	w.as("reader", code)
	w.run("whoami").want(t, 0) // still usable: failed edits changed nothing

	// Narrowing default and giving it an account is allowed.
	w.as("", "")
	rewrite("allow = [\"mail.read\"]\naccounts = [\"me\"]\nmailbox_deny = [\"Trash\"]\n")
	w.admin("profile", "edit", "default").want(t, 0)
	r = w.run("mailbox", "ls").want(t, 0, "INBOX")
	if strings.Contains(r.out, "Trash") {
		t.Errorf("Trash listed:\n%s", r.out)
	}
	leftovers, _ := filepath.Glob(filepath.Join(w.paths().ConfigDir, ".profile-*"))
	if len(leftovers) != 0 {
		t.Errorf("edit left temp files: %v", leftovers)
	}
}

func TestMailboxLs(t *testing.T) {
	w := newWorld(t)
	w.setup()

	w.run("mailbox", "ls").want(t, 4, "PERMISSION_DENIED", "has no accounts")
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.as("reader", code)

	w.run("mailbox", "ls", "--format", "toon").want(t, 0,
		"mailboxes[12]{account,kind,name,mailbox}:",
		"  me,system,INBOX,INBOX\n",
		"  me,system,All Mail,All Mail\n",
		"  me,folder,Receipts,Folders/Receipts\n",
		"  me,label,Taxes,Labels/Taxes\n")
	r := w.run("mailbox", "ls", "--kind", "label", "--counts", "--format", "toon").want(t, 0,
		"mailboxes[2]{account,kind,name,mailbox,messages,unseen}:", "me,label,Taxes,Labels/Taxes,1,1", "counts: approximate")
	if strings.Contains(r.out, "INBOX") {
		t.Errorf("--kind label listed INBOX:\n%s", r.out)
	}
	w.run("mailbox", "ls", "--kind", "system", "--exact", "--format", "toon").want(t, 0, "me,system,INBOX,INBOX,2,1", "counts: exact")

	v := w.run("mailbox", "ls", "--kind", "folder", "--format", "json").want(t, 0).json(t)
	rows := v["mailboxes"].([]any)
	if len(rows) != 2 || rows[0].(map[string]any)["name"] != "Private" || v["counts"] != nil {
		t.Errorf("%v", v)
	}

	w.run("mailbox", "ls").want(t, 0, "KIND", "NAME", "system", "INBOX", "label", "Taxes")
	w.run("mailbox", "ls", "--counts").want(t, 0, "MESSAGES", "UNSEEN", "Counts are approximate")
	w.run("mailbox", "ls", "--kind", "bogus").want(t, 2, "USAGE")
	w.run("mailbox", "ls", "--account", "all", "--format", "toon").want(t, 0, "mailboxes[12]")
	w.run("mailbox", "ls", "--account", "work").want(t, 4, "PERMISSION_DENIED", "no access to account")
	w.run("mailbox").want(t, 2, "needs a subcommand")

	// Listing must not have marked the unread message as read.
	w.run("mailbox", "ls", "--kind", "system", "--exact", "--format", "toon").want(t, 0, "me,system,INBOX,INBOX,2,1")

	// A profile without mail.read is refused with the capability it lacks.
	w.as("", "")
	none := w.createProfile("none", "--allow", "flag", "--accounts", "me")
	w.as("none", none)
	v = w.run("mailbox", "ls", "--format", "json").want(t, 4).json(t)["error"].(map[string]any)
	if v["code"] != "PERMISSION_DENIED" || v["needed"] != "mail.read" {
		t.Errorf("%v", v)
	}
}

func TestBridgeFailures(t *testing.T) {
	w := newWorld(t)
	w.setup()
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.as("reader", code)
	w.run("mailbox", "ls").want(t, 0)

	t.Run("wrong Bridge password", func(t *testing.T) {
		w.kc.Set(keychain.BridgePassword("me"), "stale-password")
		defer w.kc.Set(keychain.BridgePassword("me"), bridgetest.Password)
		w.run("mailbox", "ls").want(t, 5, "BRIDGE_AUTH", "pmx auth set")
		w.run("doctor").want(t, 5, "FAIL", "login [me]")
	})
	t.Run("no Bridge password", func(t *testing.T) {
		w.kc.Delete(keychain.BridgePassword("me"))
		defer w.kc.Set(keychain.BridgePassword("me"), bridgetest.Password)
		w.run("mailbox", "ls").want(t, 5, "BRIDGE_AUTH", "no Bridge password is stored")
		w.run("doctor").want(t, 5, "no Bridge password in the Keychain")
	})
	t.Run("certificate changed", func(t *testing.T) {
		other := bridgetest.Start(t, nil, nil)
		w.mutate(func(c *config.Config) { c.Bridge.IMAP = other.Addr })
		defer w.mutate(func(c *config.Config) { c.Bridge.IMAP = w.srv.Addr })
		w.run("mailbox", "ls").want(t, 5, "BRIDGE_TLS", "not the pinned one")
		w.run("doctor").want(t, 5, "FAIL", "tls pin", "SKIP", "needs a working TLS pin")
	})
	t.Run("no pin", func(t *testing.T) {
		w.mutate(func(c *config.Config) { c.Bridge.CertSHA256 = "" })
		defer w.mutate(func(c *config.Config) { c.Bridge.CertSHA256 = w.srv.CertSHA256 })
		w.run("mailbox", "ls").want(t, 5, "BRIDGE_NOT_PINNED", "pmx doctor --pin")
		w.run("doctor").want(t, 5, "no certificate is pinned")
	})
	t.Run("Bridge not running", func(t *testing.T) {
		w.mutate(func(c *config.Config) { c.Bridge.IMAP, c.Bridge.SMTP = "127.0.0.1:1", "127.0.0.1:1" })
		defer w.mutate(func(c *config.Config) { c.Bridge.IMAP, c.Bridge.SMTP = w.srv.Addr, w.smtp })
		w.run("mailbox", "ls").want(t, 5, "BRIDGE_UNREACHABLE", "is Proton Mail Bridge running?")
		w.run("doctor").want(t, 5, "FAIL", "bridge imap", "bridge smtp")
	})
	w.run("mailbox", "ls").want(t, 0)
}

func TestDoctor(t *testing.T) {
	w := newWorld(t)
	w.runTTY([]string{adminPass, adminPass}, "init").want(t, 0)
	w.mutate(func(c *config.Config) { c.Bridge.IMAP, c.Bridge.SMTP = w.srv.Addr, w.smtp })

	// Fresh install: reachable, but nothing pinned.
	w.run("doctor").want(t, 5, "OK    config", "OK    bridge imap", "OK    bridge smtp", "FAIL  tls pin", "pmx doctor --pin", "1 check failed")

	w.run("doctor", "--pin").want(t, 4, "ADMIN_TTY_REQUIRED")
	w.admin("doctor", "--pin").want(t, 0, "Pinned the certificate", w.srv.CertSHA256)
	w.admin("doctor", "--pin").want(t, 0, "same certificate that was pinned before")

	// Default profile has no accounts: everything it can check passes, with a warning.
	w.run("doctor").want(t, 0, "OK    tls pin", "the certificate matches the pin", "WARN  login", "passed with 1 warning")

	w.runTTY([]string{adminPass, bridgetest.Password}, "auth", "set", "me", "--user", bridgetest.User).want(t, 0)
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.as("reader", code)
	r := w.run("doctor").want(t, 0, "OK    login [me]", "logged in as "+bridgetest.User, "OK    ref scheme [me]", "X-Pm-Internal-Id")
	if strings.Contains(r.out, "FAIL") {
		t.Errorf("unexpected failure:\n%s", r.out)
	}
	v := w.run("doctor", "--format", "json").want(t, 0).json(t)
	if v["ok"] != true || v["profile"] != "reader" || v["ref_scheme"] != refSchemeHeader {
		t.Errorf("%v", v)
	}
	w.run("doctor", "--format", "toon").want(t, 0, "checks[", "{check,account,status,detail}:", "ok: true")
	w.run("doctor", "--account", "work").want(t, 4, "no access to account")

	// A broken seal is reported by doctor, not just a bare error.
	data, _ := os.ReadFile(w.paths().ConfigFile)
	os.WriteFile(w.paths().ConfigFile, append(data, '\n'), 0o600)
	w.run("doctor").want(t, 7, "FAIL  config", "pmx config seal", "SKIP  profile")
}

// TestTamperedConfig is the §7.6 threat: an agent edits config.toml to add a
// profile whose code it knows.
func TestTamperedConfig(t *testing.T) {
	w := newWorld(t)
	w.setup()
	known, _ := config.HashSecret("pmc_known", cheapHash)
	data, _ := os.ReadFile(w.paths().ConfigFile)
	evil := string(data) + "\n[profiles.evil]\ncode_hash = \"" + known + "\"\nallow = [\"*\"]\naccounts = [\"me\"]\n"
	os.WriteFile(w.paths().ConfigFile, []byte(evil), 0o600)

	w.as("evil", "pmc_known")
	for _, cmd := range [][]string{{"whoami"}, {"mailbox", "ls"}, {"schema"}} {
		w.run(cmd...).want(t, 7, "CONFIG_SEAL_INVALID")
	}
	w.as("", "")
	w.run("whoami").want(t, 7, "CONFIG_SEAL_INVALID") // even the default profile stops working
	w.run("config", "seal").want(t, 4, "ADMIN_TTY_REQUIRED")
	w.runTTY([]string{"guess"}, "config", "seal").want(t, 7, "ADMIN_AUTH")
	w.run("whoami").want(t, 7, "CONFIG_SEAL_INVALID")

	// Removing the files does not reset pmx to the open, uninitialized state.
	os.Remove(w.paths().ConfigFile)
	os.Remove(w.paths().SealFile)
	w.run("whoami").want(t, 7, "CONFIG_SEAL_INVALID")
}

func TestEnvFileAndFormat(t *testing.T) {
	w := newWorld(t)
	w.setup()
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	envPath := filepath.Join(w.home, ".pmx.env")
	write := func(mode os.FileMode, body string) {
		os.Remove(envPath)
		if err := os.WriteFile(envPath, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(envPath, mode)
	}

	// Found by walking up from the working directory to $HOME.
	write(0o600, "PMX_PROFILE=reader\nPMX_ACCESS_CODE="+code+"\nPMX_FORMAT=toon\n")
	w.run("whoami").want(t, 0, "profile: reader", "profile_source: \"file:"+envPath+"\"", "code_source: \"file:"+envPath+"\"", "format: toon")
	w.run("mailbox", "ls").want(t, 0, "mailboxes[12]{")

	// Format precedence: flag, then environment, then file.
	w.env["PMX_FORMAT"] = "json"
	w.run("whoami").want(t, 0, `"format":"json","format_source":"env"`)
	w.run("whoami", "--format", "text").want(t, 0, "Output format:", "text (from flag)")
	w.env["PMX_FORMAT"] = "yaml"
	w.run("whoami").want(t, 2, "USAGE", "unknown format")
	delete(w.env, "PMX_FORMAT")
	w.run("whoami", "--format", "yaml").want(t, 2, "USAGE")

	// Too-open permissions: the file is ignored with a warning, and pmx is back on default.
	write(0o644, "PMX_PROFILE=reader\nPMX_ACCESS_CODE="+code+"\n")
	r := w.run("whoami").want(t, 0, "default (from default)")
	if !strings.Contains(r.errOut, "too open") {
		t.Errorf("no warning on stderr: %q", r.errOut)
	}

	// A file that selects a profile but has the wrong code fails closed.
	write(0o600, "PMX_PROFILE=reader\nPMX_ACCESS_CODE=pmc_wrong\n")
	w.run("whoami").want(t, 7, "PROFILE_AUTH")
	// --profile default still works: default needs no code.
	w.run("--profile", "default", "whoami").want(t, 0, "default (from flag)")
}

func TestAuth(t *testing.T) {
	w := newWorld(t)
	w.setup()
	w.admin("auth", "show", "me").want(t, 0, bridgetest.User, "stored in the Keychain")
	w.admin("auth", "show", "ghost").want(t, 3, "NOT_FOUND")
	w.runTTY([]string{}, "auth", "set", "all").want(t, 2, "USAGE")
	w.runTTY([]string{adminPass, ""}, "auth", "set", "me").want(t, 2, "must not be empty")
	if pw, _ := w.kc.Get(keychain.BridgePassword("me")); pw != bridgetest.Password {
		t.Error("a refused auth set changed the stored password")
	}

	w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.admin("auth", "clear", "me").want(t, 2, "CONFIG_INVALID", "unknown account")
	if _, err := w.kc.Get(keychain.BridgePassword("me")); err != nil {
		t.Error("the password was deleted although the account is still in use")
	}
	w.admin("profile", "delete", "reader").want(t, 0)
	w.admin("auth", "clear", "me").want(t, 0, "removed")
	if _, err := w.kc.Get(keychain.BridgePassword("me")); err == nil {
		t.Error("the password is still in the Keychain")
	}
	w.admin("config", "verify").want(t, 0, "is valid and its seal matches", "0 accounts")
}

func TestSchema(t *testing.T) {
	w := newWorld(t)
	w.setup()

	text := w.run("schema").want(t, 0).out
	lines := strings.Split(text, "\n")
	if !strings.Contains(strings.Join(lines[:4], "\n"), "--format toon") {
		t.Errorf("the first lines must tell an agent to use --format toon:\n%s", text)
	}
	w.run("schema").want(t, 0, "pmx schema --format toon", "[ ] mailbox ls", "needs an account", "Admin commands")

	v := w.run("schema", "--format", "json").want(t, 0).json(t)
	if v["recommended_format"] != "toon" || v["format_rationale"] == "" || v["schema_version"] != float64(OutputSchemaVersion) || v["profile"] != "default" {
		t.Errorf("%v", v)
	}
	w.run("schema", "--format", "toon").want(t, 0, "recommended_format: toon", "- command: mailbox ls")

	one := w.run("schema", "mailbox", "ls", "--format", "json").want(t, 0).json(t)
	if one["allowed"] != false || one["capability"] != "mail.read" || one["example"] == "" || len(one["flags"].([]any)) != 3 {
		t.Errorf("%v", one)
	}
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.as("reader", code)
	if one = w.run("schema", "mailbox", "ls", "--format", "json").want(t, 0).json(t); one["allowed"] != true || one["missing"] != nil {
		t.Errorf("%v", one)
	}
	// Admin commands are never allowed for an agent without a terminal.
	if one = w.run("schema", "profile", "create", "--format", "json").want(t, 0).json(t); one["allowed"] != false {
		t.Errorf("%v", one)
	}
	w.run("schema", "mailbox", "ls").want(t, 0, "Allowed: yes (mail.read)", "--kind", "Example:")
	w.run("schema", "nosuch").want(t, 3, "NOT_FOUND")
}

// TestRegistryMatchesCommands keeps `pmx schema` honest: every runnable
// command and each of its flags is described, and nothing else is.
func TestRegistryMatchesCommands(t *testing.T) {
	a := &app{env: &Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}}
	real := map[string][]string{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if !c.HasSubCommands() {
			var flags []string
			c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) { flags = append(flags, "--"+f.Name) })
			sort.Strings(flags)
			real[strings.TrimPrefix(c.CommandPath(), "pmx ")] = flags
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(a.root())
	delete(real, "help")

	described := map[string][]string{}
	for _, s := range registry() {
		var flags []string
		for _, f := range s.Flags {
			flags = append(flags, f.Name)
		}
		sort.Strings(flags)
		described[s.Command] = flags
		if s.Synopsis == "" || s.Summary == "" || s.Output == "" || s.Example == "" || len(s.Errors) == 0 {
			t.Errorf("%s: incomplete schema entry", s.Command)
		}
	}
	for name, flags := range real {
		d, ok := described[name]
		if !ok {
			t.Errorf("command %q is missing from the schema registry", name)
			continue
		}
		if strings.Join(d, " ") != strings.Join(flags, " ") {
			t.Errorf("%s: schema flags %v, real flags %v", name, d, flags)
		}
	}
	for name := range described {
		if _, ok := real[name]; !ok {
			t.Errorf("schema describes %q, which is not a command", name)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	w := newWorld(t)
	w.run("bogus").want(t, 2, "USAGE")
	w.run("whoami", "--nope").want(t, 2, "USAGE")
	w.run("whoami", "extra").want(t, 2, "USAGE")
	if v := w.run("bogus", "--format", "json").want(t, 2).json(t)["error"].(map[string]any); v["code"] != "USAGE" {
		t.Errorf("%v", v)
	}
	w.run("bogus", "--format=toon").want(t, 2, "error:\n  code: USAGE")
	w.run("--version").want(t, 0, Version)
}

// TestNoSecretsInOutput runs a full session and checks that nothing pmx
// printed, and nothing it wrote besides the Keychain, contains a secret.
func TestNoSecretsInOutput(t *testing.T) {
	w := newWorld(t)
	w.setup()
	code := w.createProfile("reader", "--extends", "default", "--accounts", "me")
	w.as("reader", code)
	for _, cmd := range [][]string{{"whoami"}, {"doctor"}, {"mailbox", "ls", "--counts"}, {"schema"}, {"whoami", "--format", "json"}} {
		w.run(cmd...).want(t, 0)
	}
	w.as("reader", "pmc_wrongwrongwrong")
	w.run("whoami").want(t, 7)
	w.as("", "")
	w.admin("auth", "show", "me").want(t, 0)
	w.admin("profile", "show", "reader", "--format", "json").want(t, 0)
	w.admin("profile", "ls", "--format", "toon").want(t, 0)

	printed := w.seen.String()
	for name, secret := range map[string]string{"Bridge password": bridgetest.Password, "admin passphrase": adminPass, "wrong code": "pmc_wrongwrongwrong"} {
		if strings.Contains(printed, secret) {
			t.Errorf("the %s was printed", name)
		}
	}
	if n := strings.Count(printed, code); n != 1 {
		t.Errorf("the access code was printed %d times, want exactly once (at creation)", n)
	}
	if strings.Contains(printed, "$argon2id$") {
		t.Error("a hash was printed")
	}
	filepath.Walk(w.home, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, _ := os.ReadFile(path)
		for name, secret := range map[string]string{"Bridge password": bridgetest.Password, "admin passphrase": adminPass, "access code": code} {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s contains the %s", path, name)
			}
		}
		return nil
	})
}
