package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
	"github.com/Rightbracket/pmx/internal/config"
)

func (w *world) propose(args ...string) map[string]any {
	w.t.Helper()
	return w.run(append(append([]string{"propose"}, args...), "--format", "json")...).want(w.t, 0).json(w.t)
}

func change(t *testing.T, v map[string]any, where, setting string) map[string]any {
	t.Helper()
	for _, c := range rows(t, v, "changes") {
		if c["where"] == where && c["setting"] == setting {
			return c
		}
	}
	t.Fatalf("no change to %s %s in %v", where, setting, v["changes"])
	return nil
}

// approved approves a proposal as the user would and returns pmx's answer,
// which carries the full list of changes that were applied.
func (w *world) approved(id string) map[string]any {
	w.t.Helper()
	return w.runTTY([]string{adminPass, "y"}, "proposal", "approve", id, "--format", "json").want(w.t, 0).json(w.t)
}

func (w *world) configBytes() string {
	w.t.Helper()
	data, err := os.ReadFile(w.paths().ConfigFile)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(data)
}

func TestProposeReviewApprove(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	before := w.configBytes()

	// Any profile may ask. Asking changes nothing.
	v := w.propose("profile", "reader", "--allow", "+flag,+send", "--set", "send.recipients_allow=ann@example.org", "--reason", "the user wants replies sent")
	id := v["id"].(string)
	caps := change(t, v, "profile reader", "capabilities")
	if v["valid"] != true || v["by"] != "reader" || v["widens"].(float64) < 2 || caps["effect"] != "widens" ||
		caps["before"] != "mail.read" || caps["after"] != "mail.read, flag, send" ||
		change(t, v, "profile reader", "send.recipients_allow")["after"] != "ann@example.org" ||
		v["approve"] != "pmx proposal approve "+id || v["reason"] != "the user wants replies sent" {
		t.Errorf("proposal = %v", v)
	}
	if w.configBytes() != before {
		t.Fatal("proposing changed the configuration")
	}
	w.run("flag", w.refOf(sInvoice), "--read").want(t, 4, "PERMISSION_DENIED")
	w.run("proposal", "show", id).want(t, 0, "WIDENS ACCESS", "capabilities", "Nothing has been changed", "pmx proposal approve "+id, "their words, not checked")
	w.run("proposal", "ls").want(t, 0, id, "reader", "allow +flag,+send")
	if out := w.run("proposal", "show", id, "--format", "json").out; strings.Contains(out, "argon2") || strings.Contains(out, "code_hash") {
		t.Errorf("a proposal shows an access-code hash: %s", out)
	}

	// Only the user approves: a terminal, the passphrase, then the review and a yes.
	w.run("proposal", "approve", id).want(t, 4, "ADMIN_TTY_REQUIRED")
	// Without the passphrase nothing is shown, not even whether the proposal exists.
	for _, which := range []string{id, "p-zzzzzzz"} {
		r := w.runTTY([]string{"wrong passphrase"}, "proposal", "approve", which).want(t, 7, "ADMIN_AUTH")
		if strings.Contains(r.errOut+r.out, "capabilities") || strings.Contains(r.errOut+r.out, "WIDENS") || strings.Contains(r.out, "no proposal") {
			t.Errorf("the review was shown without the passphrase:\n%s\n%s", r.errOut, r.out)
		}
	}
	w.runTTY([]string{adminPass}, "proposal", "approve", "p-zzzzzzz").want(t, 3, "NOT_FOUND")
	// With it, the review comes before the question, and anything but yes leaves all as it was.
	for _, answer := range []string{"n", "", "maybe"} {
		r := w.runTTY([]string{adminPass, answer}, "proposal", "approve", id).want(t, 0, "Nothing was changed", "still waiting")
		if !strings.Contains(r.errOut, "WIDENS ACCESS") || !strings.Contains(r.errOut, "mail.read, flag, send") {
			t.Errorf("the review was not shown before the question:\n%s", r.errOut)
		}
	}
	if w.configBytes() != before {
		t.Fatal("declining changed the configuration")
	}
	w.run("proposal", "show", id).want(t, 0, id)
	r := w.runTTY([]string{adminPass, "Yes"}, "proposal", "approve", id).want(t, 0, "Applied proposal "+id)
	// The user is told, before typing it, that the passphrase is not the approval.
	note, review := strings.Index(r.errOut, "The passphrase only unlocks the review. It approves nothing"), strings.Index(r.errOut, "WIDENS ACCESS")
	if note < 0 || review < 0 || note > review {
		t.Errorf("review:\n%s", r.errOut)
	}
	w.run("flag", w.refOf(sInvoice), "--read").want(t, 0, "1 changed")
	w.run("whoami").want(t, 0, "flag", "Sends to:", "ann@example.org")
	w.run("proposal", "show", id).want(t, 3, "NOT_FOUND")
	w.run("proposal", "ls").want(t, 0, "No proposals are waiting.")

	// Narrowing is marked as such, and settings can be removed again.
	v = w.propose("profile", "reader", "--allow=-send,-flag", "--unset", "send", "--reason", "done")
	if v["widens"] != 0.0 || change(t, v, "profile reader", "capabilities")["effect"] != "narrows" || change(t, v, "profile reader", "send")["effect"] != "narrows" {
		t.Errorf("narrowing proposal = %v", v)
	}
	w.run("proposal", "show", v["id"].(string)).want(t, 0, "Narrows access:", "Nothing here is known to widen access.")
	w.runTTY([]string{adminPass, "y"}, "proposal", "approve", v["id"].(string)).want(t, 0)
	w.run("flag", w.refOf(sInvoice), "--unread").want(t, 4, "PERMISSION_DENIED")

	// What cannot be asked for one's own profile: no reason, nothing to change,
	// bad keys and values, a configuration pmx would refuse.
	w.run("propose", "profile", "reader", "--allow", "+flag").want(t, 2, "USAGE", "--reason")
	w.run("propose", "profile", "reader", "--allow", "+mail.read", "--reason", "x").want(t, 2, "USAGE", "change nothing")
	w.run("propose", "profile", "reader", "--reason", "x").want(t, 2, "USAGE", "say what to change")
	w.run("propose", "profile", "reader", "--set", "favourite_colour=blue", "--reason", "x").want(t, 2, "USAGE", "not a profile setting")
	w.run("propose", "profile", "reader", "--set", "dry_run=maybe", "--reason", "x").want(t, 2, "USAGE", "true or false")
	w.run("propose", "profile", "reader", "--allow", "+teleport", "--reason", "x").want(t, 2, "USAGE", "unknown capability")
	w.run("propose", "profile", "reader", "--set", "send.recipients_allow=[", "--reason", "x").want(t, 2, "USAGE", "cannot be proposed")
	w.run("propose", "profile", "reader", "--delete", "--allow", "+flag", "--reason", "x").want(t, 2, "USAGE", "goes alone")
	// For anything else only the form is checked, without looking at the
	// configuration: malformed requests are refused the same way.
	w.run("propose", "profile", "other", "--set", "favourite_colour=blue", "--reason", "x").want(t, 2, "USAGE", "not a profile setting")
	w.run("propose", "profile", "other", "--set", "dry_run=maybe", "--reason", "x").want(t, 2, "USAGE", "true or false")
	w.run("propose", "profile", "other", "--allow", "+teleport", "--reason", "x").want(t, 2, "USAGE", "unknown capability")
	w.run("propose", "bridge", "--imap", "203.0.113.5:1143", "--reason", "x").want(t, 2, "USAGE", "loopback")
	w.run("proposal", "approve", "p-zzzzzzz").want(t, 4, "ADMIN_TTY_REQUIRED")
	w.run("proposal", "show", "../../etc/passwd").want(t, 3, "NOT_FOUND")
	w.run("proposal", "ls").want(t, 0, "No proposals are waiting.")

	log := w.auditLog()
	for _, want := range []string{`"event":"proposal"`, `"result":"created"`, `"result":"approved"`, `"detail":"` + id + `: profile reader: allow +flag,+send set send.recipients_allow=ann@example.org"`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log lacks %s", want)
		}
	}
}

func TestProposalsForProfilesAccountsAndBridge(t *testing.T) {
	w := mailWorld(t)
	w.profile("reader", nil)
	readerCode := w.env["PMX_ACCESS_CODE"]

	// A new profile: the code goes to the user on approval and nowhere else.
	v := w.propose("profile", "drafter", "--create", "--extends", "default", "--accounts", "me", "--allow", "+draft",
		"--set", "attach_dirs=", "--set", "max_body_chars=2000", "--reason", "an agent that only drafts")
	if v["diff_hidden"] != true || len(rows(t, v, "changes")) != 0 || !strings.Contains(v["request"].(string), "create profile drafter") {
		t.Errorf("a proposal for another profile shows its diff to the agent: %v", v)
	}
	seenBefore := w.seen.String()
	ok := w.approved(v["id"].(string))
	if change(t, ok, "profile drafter", "profile")["effect"] != "widens" || change(t, ok, "profile drafter", "capabilities")["after"] != "mail.read, draft" ||
		change(t, ok, "profile drafter", "attach_dirs")["after"] != "-" || !strings.Contains(change(t, ok, "profile drafter", "access_code")["after"].(string), "shown only to the user") {
		t.Errorf("approved creation = %v", ok)
	}
	code, _ := ok["access_code"].(string)
	if !strings.HasPrefix(code, config.CodePrefix) || ok["profile"] != "drafter" || strings.Contains(seenBefore, code) {
		t.Fatalf("approval of a new profile = %v", ok)
	}
	w.as("drafter", code)
	w.run("whoami").want(t, 0, "drafter", "draft", "Reads files from:", "nowhere")

	// A new code for it; the old one stops working.
	w.as("reader", readerCode)
	v = w.propose("profile", "drafter", "--rotate-code", "--reason", "the code was pasted into a chat")
	ok = w.approved(v["id"].(string))
	if c := change(t, ok, "profile drafter", "access_code"); c["effect"] != "changes" {
		t.Errorf("approved rotation = %v", ok)
	}
	fresh, _ := ok["access_code"].(string)
	if fresh == code || !strings.HasPrefix(fresh, config.CodePrefix) {
		t.Fatalf("rotation = %v", ok)
	}
	w.as("drafter", code)
	w.run("whoami").want(t, 7, "PROFILE_AUTH")
	w.as("drafter", fresh)
	w.run("whoami").want(t, 0, "drafter")

	// A change to a parent shows, to the user, in its children.
	w.as("reader", readerCode)
	v = w.propose("profile", "default", "--set", "max_body_chars=4000", "--reason", "shorter bodies for everyone")
	ok = w.approved(v["id"].(string))
	for _, where := range []string{"profile default", "profile reader"} {
		if c := change(t, ok, where, "max_body_chars"); c["effect"] != "narrows" || c["after"] != "4000" {
			t.Errorf("%s: %v", where, c)
		}
	}
	v = w.propose("profile", "default", "--set", "max_body_chars=5000", "--reason", "x")
	w.run("proposal", "reject", v["id"].(string)).want(t, 0, "discarded", "Nothing was changed.")
	w.run("proposal", "show", v["id"].(string)).want(t, 3, "NOT_FOUND")

	// Delete.
	v = w.propose("profile", "drafter", "--delete", "--reason", "no longer used")
	ok = w.approved(v["id"].(string))
	if c := change(t, ok, "profile drafter", "profile"); c["after"] != "deleted" || c["effect"] != "narrows" || len(rows(t, ok, "changes")) != 1 {
		t.Errorf("approved deletion = %v", ok)
	}
	w.as("drafter", fresh)
	w.run("whoami").want(t, 7, "PROFILE_AUTH")
	w.as("reader", readerCode)

	// Sender addresses and Bridge addresses.
	v = w.propose("account", "me", "--addresses", bridgetest.Alias, "--reason", "send from the alias")
	ok = w.approved(v["id"].(string))
	if c := change(t, ok, "account me", "addresses"); v["diff_hidden"] != true || c["effect"] != "widens" || !strings.Contains(c["after"].(string), bridgetest.Alias) {
		t.Errorf("account proposal = %v, approved = %v", v, ok)
	}
	w.admin("auth", "show", "me").want(t, 0, bridgetest.Alias)
	v = w.propose("bridge", "--smtp", "127.0.0.1:2525", "--reason", "Bridge's SMTP port moved")
	r := w.runTTY([]string{adminPass, "y"}, "proposal", "approve", v["id"].(string), "--format", "json").want(t, 0)
	if c := change(t, r.json(t), "bridge", "smtp"); c["effect"] != "changes" || c["after"] != "127.0.0.1:2525" || !strings.Contains(r.errOut, "Changes, to be read") {
		t.Errorf("bridge proposal: %v\n%s", c, r.errOut)
	}
	if !strings.Contains(w.configBytes(), `smtp = "127.0.0.1:2525"`) {
		t.Error("the Bridge address was not changed")
	}
}

// TestAgentsSeeOnlyTheirOwnDiff: the "before" side of a diff is real
// configuration and anyone may propose anything, so an agent is shown the
// diff only for the profile it runs under, never hidden mailbox names, and
// gets the same answer whether or not another target exists.
func TestAgentsSeeOnlyTheirOwnDiff(t *testing.T) {
	w := mailWorld(t)
	w.profile("base", func(p *config.Profile) {
		p.MailboxDeny = config.List("Folders/Private", "Labels/Medical")
		p.Send = &config.Send{RecipientsAllow: []string{"secret-partner@example.org"}}
	})
	baseCode := w.env["PMX_ACCESS_CODE"]
	agentCode := w.createProfile("agent", "--extends", "base", "--allow", "+flag")
	w.createProfile("kid", "--extends", "agent")
	w.as("agent", agentCode)
	leaks := func(out string) bool {
		for _, secret := range []string{"Private", "Medical", "secret-partner"} {
			if strings.Contains(out, secret) {
				return true
			}
		}
		return false
	}

	// Its own profile: it sees what changes, for itself only, and the hidden
	// mailbox settings it inherits are never spelled out.
	r := w.run("propose", "profile", "agent", "--allow=+move", "--set", "mailbox_deny=Folders/Other", "--set", "max_body_chars=100", "--reason", "x", "--format", "json").want(t, 0)
	v := r.json(t)
	deny := change(t, v, "profile agent", "mailbox_deny")
	if v["diff_hidden"] == true || change(t, v, "profile agent", "capabilities")["effect"] != "widens" || deny["before"] != "(not shown)" ||
		deny["after"] != "(not shown)" || deny["effect"] != "changes" || leaks(r.out) {
		t.Errorf("own proposal = %s", r.out)
	}
	for _, c := range rows(t, v, "changes") {
		if c["where"] != "profile agent" {
			t.Errorf("the agent is shown a line of %v", c["where"])
		}
	}
	own := v["id"].(string)
	if out := w.run("proposal", "show", own).want(t, 0, "WIDENS ACCESS", "(not shown)").out; leaks(out) {
		t.Errorf("show leaks:\n%s", out)
	}

	// Its parent, another profile, an account, Bridge: only the request comes back.
	var ids []string
	for _, args := range [][]string{
		{"profile", "base", "--set", "mailbox_deny=", "--reason", "x"},
		{"profile", "base", "--unset", "send", "--reason", "x"},
		{"profile", "kid", "--allow=+send", "--reason", "x"},
		{"account", "me", "--addresses", "a@example.org", "--reason", "x"},
		{"bridge", "--pin", "--reason", "x"},
	} {
		r := w.run(append(append([]string{"propose"}, args...), "--format", "json")...).want(t, 0)
		v := r.json(t)
		if v["diff_hidden"] != true || len(rows(t, v, "changes")) != 0 || v["widens"] != 0.0 || leaks(r.out) {
			t.Errorf("propose %v = %s", args, r.out)
		}
		ids = append(ids, v["id"].(string))
		if out := w.run("proposal", "show", v["id"].(string)).want(t, 0, "not shown here", "the approve command").out; leaks(out) {
			t.Errorf("show %v leaks:\n%s", args, out)
		}
	}
	if out := w.run("proposal", "ls").want(t, 0, "?").out; leaks(out) {
		t.Errorf("ls leaks:\n%s", out)
	}

	// A profile that exists and one that does not answer alike, so proposing
	// cannot be used to find out which names are taken.
	shape := func(v map[string]any) string {
		return strings.Join([]string{strs(v["changes"]), fmt.Sprint(v["valid"], v["widens"], v["diff_hidden"], v["problem"])}, "|")
	}
	real := w.propose("profile", "base", "--allow=+send", "--reason", "x")
	ghost := w.propose("profile", "no-such-profile", "--allow=+send", "--reason", "x")
	taken := w.propose("profile", "base", "--create", "--reason", "x")
	free := w.propose("profile", "brand-new", "--create", "--reason", "x")
	if shape(real) != shape(ghost) || shape(taken) != shape(free) {
		t.Errorf("existence shows: %s vs %s; %s vs %s", shape(real), shape(ghost), shape(taken), shape(free))
	}
	w.propose("account", "ghost", "--addresses", "a@example.org", "--reason", "x")
	// The user finds out at the terminal, where it is safe to say.
	w.runTTY([]string{adminPass}, "proposal", "approve", ghost["id"].(string)).want(t, 2, "CONFIG_INVALID", "does not exist")
	w.runTTY([]string{adminPass}, "proposal", "approve", taken["id"].(string)).want(t, 2, "CONFIG_INVALID", "already exists")

	// The user sees everything, hidden names included, and what ripples into children.
	rr := w.runTTY([]string{adminPass, "y"}, "proposal", "approve", own, "--format", "json").want(t, 0)
	all := rr.json(t)
	if c := change(t, all, "profile agent", "mailbox_deny"); c["before"] != "Folders/Private, Labels/Medical" || c["after"] != "Folders/Other" {
		t.Errorf("the user's view of mailbox_deny: %v", c)
	}
	if change(t, all, "profile kid", "capabilities")["effect"] != "widens" || !strings.Contains(rr.errOut, "Folders/Private") || !strings.Contains(rr.errOut, "profile kid") {
		t.Errorf("the user's review:\n%s", rr.errOut)
	}
	// Its own profile, but naming another profile or an account: a new
	// parent would show that parent's settings in the "after" column, and
	// whether a name is accepted says whether it exists. So these are hidden
	// too, and answer alike for names that exist and names that do not.
	w.as("agent", agentCode)
	for _, pair := range [][2][]string{
		{{"--extends", "base"}, {"--extends", "no-such-profile"}},
		{{"--set", "extends=kid"}, {"--set", "extends=no-such-profile"}},
		{{"--unset", "extends"}, {"--set", "extends=default"}},
		{{"--accounts", "me"}, {"--accounts", "no-such-account"}},
		{{"--set", "default_account=me"}, {"--set", "default_account=ghost"}},
		{{"--set", "account.me.allow=mail.read"}, {"--set", "account.ghost.allow=mail.read"}},
	} {
		var shapes []string
		for _, args := range pair {
			r := w.run(append(append([]string{"propose", "profile", "agent"}, args...), "--reason", "x", "--format", "json")...).want(t, 0)
			v := r.json(t)
			if v["diff_hidden"] != true || len(rows(t, v, "changes")) != 0 || leaks(r.out) {
				t.Errorf("propose profile agent %v = %s", args, r.out)
			}
			shapes = append(shapes, shape(v))
			w.run("proposal", "reject", v["id"].(string)).want(t, 0)
		}
		if shapes[0] != shapes[1] {
			t.Errorf("%v and %v answer differently: %s vs %s", pair[0], pair[1], shapes[0], shapes[1])
		}
	}
	// Mixed with a harmless change it is still hidden as a whole.
	if v := w.propose("profile", "agent", "--set", "max_body_chars=10", "--set", "extends=base", "--reason", "x"); v["diff_hidden"] != true {
		t.Errorf("a proposal that changes extends shows a diff: %v", v)
	}

	// The parent itself still sees its own.
	w.as("base", baseCode)
	if v := w.propose("profile", "base", "--set", "max_body_chars=50", "--reason", "x"); v["diff_hidden"] == true || change(t, v, "profile base", "max_body_chars")["after"] != "50" {
		t.Errorf("base's own proposal = %v", v)
	}
	_ = ids
}

// TestProposalIsOnlyARequest: what is approved is what pmx shows at that
// moment, whatever was shown before and whatever the file says by then.
func TestProposalIsOnlyARequest(t *testing.T) {
	w := mailWorld(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	w.profile("reader", nil)
	dir := filepath.Join(filepath.Dir(w.paths().AuditFile), "proposals")

	// A proposal file edited after it was shown: the review shows the edit.
	v := w.propose("profile", "reader", "--allow", "+flag", "--reason", "harmless")
	id := v["id"].(string)
	path := filepath.Join(dir, id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("proposal file mode %v", info.Mode().Perm())
	}
	tampered := strings.Replace(string(data), `"+flag"`, `"+flag", "+delete.permanent"`, 1)
	if tampered == string(data) {
		t.Fatalf("could not edit the proposal: %s", data)
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	r := w.runTTY([]string{adminPass, "y"}, "proposal", "approve", id, "--format", "json").want(t, 0)
	if !strings.Contains(r.errOut, "delete.permanent") || !strings.Contains(r.out, "delete.permanent") {
		t.Errorf("the review did not show what was applied:\n%s\n%s", r.errOut, r.out)
	}

	// The configuration moved on since the proposal was made: it is judged anew.
	v = w.propose("profile", "reader", "--set", "default_account=me", "--allow", "+move", "--reason", "x")
	w.admin("profile", "delete", "reader").want(t, 0)
	delete(w.env, "PMX_PROFILE")
	delete(w.env, "PMX_ACCESS_CODE")
	before := w.configBytes()
	w.runTTY([]string{adminPass}, "proposal", "approve", v["id"].(string)).want(t, 2, "CONFIG_INVALID", "cannot be applied", "does not exist")
	w.run("proposal", "show", v["id"].(string)).want(t, 0, "not shown here")
	w.run("proposal", "ls").want(t, 0, "?")
	if w.configBytes() != before {
		t.Error("a proposal that cannot be applied changed the configuration")
	}
	w.run("proposal", "reject", v["id"].(string)).want(t, 0)

	// A file that is not a proposal is not loaded as one.
	if err := os.WriteFile(filepath.Join(dir, "p-aaaaaaa.json"), []byte(`{"id":"p-bbbbbbb","kind":"profile"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.runTTY([]string{adminPass}, "proposal", "approve", "p-aaaaaaa").want(t, 2, "USAGE", "cannot be read")
	os.Remove(filepath.Join(dir, "p-aaaaaaa.json"))

	// At most twenty wait, and they expire after a week.
	for i := 0; i < maxPending; i++ {
		w.propose("profile", "default", "--set", "max_body_chars=9000", "--reason", "more room")
	}
	w.run("propose", "profile", "default", "--set", "max_body_chars=9000", "--reason", "x").want(t, 2, "USAGE", "already waiting")
	if n := len(rows(t, w.run("proposal", "ls", "--format", "json").want(t, 0).json(t), "proposals")); n != maxPending {
		t.Errorf("%d proposals are waiting, want %d", n, maxPending)
	}
	now = now.Add(7*24*time.Hour + time.Minute)
	w.run("proposal", "ls").want(t, 0, "No proposals are waiting.")
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("%d expired proposal files were left behind", len(left))
	}
}

// TestProposedAllowEditsKeepTheRest: +cap and -cap change those capabilities
// only. A request to take one away must not drop the others.
func TestProposedAllowEditsKeepTheRest(t *testing.T) {
	w := mailWorld(t)
	w.organizer(nil) // own list: +flag, +label.apply, +move, +folder.manage, +label.manage on top of default
	caps := func(v map[string]any) (before, after string) {
		c := change(t, v, "profile triage", "capabilities")
		return c["before"].(string), c["after"].(string)
	}
	all := "mail.read, flag, label.apply, move, folder.manage, label.manage"

	v := w.propose("profile", "triage", "--allow=-move", "--reason", "no moving")
	if before, after := caps(v); before != all || after != "mail.read, flag, label.apply, folder.manage, label.manage" || v["widens"] != 0.0 {
		t.Fatalf("taking one capability away: %q -> %q", before, after)
	}
	w.runTTY([]string{adminPass, "y"}, "proposal", "approve", v["id"].(string)).want(t, 0)
	w.run("whoami").want(t, 0, "flag, label.apply, folder.manage, label.manage")
	w.run("move", w.refOf(sInvoice), "--to", "Archive").want(t, 4, "PERMISSION_DENIED")
	w.run("flag", w.refOf(sInvoice), "--star").want(t, 0)

	// Adding one back, and taking away one that is inherited, in one request.
	v = w.propose("profile", "triage", "--allow=+move,+draft,-mail.read", "--reason", "x")
	if _, after := caps(v); after != "flag, label.apply, move, folder.manage, label.manage, draft" {
		t.Errorf("mixed edits: %q", after)
	}
	w.run("proposal", "reject", v["id"].(string)).want(t, 0)

	// The stored list stays tidy: an edit undoes its opposite.
	for _, c := range []struct {
		have *[]string
		want []string
		out  string
	}{
		{config.List("+flag", "+send"), []string{"-send"}, "+flag"},
		{config.List("+flag"), []string{"-send"}, "+flag -send"},
		{config.List("+flag", "-move"), []string{"+move", "+flag"}, "+flag"},
		{config.List("mail.read", "flag"), []string{"-flag", "+draft"}, "mail.read draft"},
		{config.List("mail.read"), []string{"+mail.read"}, "mail.read"},
		{nil, []string{"+flag"}, "+flag"},
		{config.List("+flag", "+send"), []string{"mail.read"}, "mail.read"}, // a plain list replaces
		{config.List(), []string{"+flag"}, "flag"},                          // an empty list is a plain one: no capabilities, plus this
	} {
		got, err := mergeAllow(c.have, c.want)
		if err != nil || got == nil || strings.Join(*got, " ") != c.out {
			t.Errorf("mergeAllow(%v, %v) = %v, %v; want %s", c.have, c.want, got, err, c.out)
		}
	}
	// Edits that undo everything the profile added leave it inheriting, not empty.
	if got, err := mergeAllow(config.List("+flag", "+send"), []string{"-send", "-flag"}); err != nil || got != nil {
		t.Errorf("undoing every edit = %v, %v; want nil (inherit)", got, err)
	}
	if _, err := mergeAllow(config.List("*"), []string{"-send"}); err == nil {
		t.Error("taking a capability from * was accepted without saying how")
	}
	if _, err := mergeAllow(config.List("+flag"), []string{"+send", "move"}); err == nil {
		t.Error("a mixed list was accepted")
	}
}
