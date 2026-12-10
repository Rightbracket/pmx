package commands

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// commandReference renders the schema registry as the command reference the
// pmx skill ships with. It is generated so that it cannot drift from the
// commands themselves.
func commandReference() string {
	var b strings.Builder
	b.WriteString("# pmx command reference\n\n")
	b.WriteString("<!-- Generated from pmx's schema registry by `make docs`. Do not edit by hand. -->\n\n")
	b.WriteString("This lists every command with its flags, output fields and error codes.\n")
	b.WriteString("`pmx schema <command> --format toon` gives the same for one command, and also says whether the active profile may run it.\n\n")
	b.WriteString("## Contents\n\n")
	for _, admin := range []bool{false, true} {
		var names []string
		for _, c := range registry() {
			if (c.Capability == capAdmin) == admin {
				names = append(names, "`"+c.Command+"`")
			}
		}
		title := "Commands an agent can run"
		if admin {
			title = "Admin commands"
		}
		fmt.Fprintf(&b, "- %s: %s\n", title, strings.Join(names, ", "))
	}
	b.WriteString("\nSearch this file for `### <command>` to jump to one.\n\n")
	b.WriteString("Global flags, accepted by every command:\n\n")
	for _, f := range globalFlags {
		fmt.Fprintf(&b, "- `%s` (default: %s): %s.\n", f.Name, f.Default, f.Description)
	}
	b.WriteString("\nExit codes:\n\n")
	for _, e := range exitCodes {
		fmt.Fprintf(&b, "- `%d`: %s.\n", e.Code, e.Meaning)
	}
	section := func(title, intro string, admin bool) {
		fmt.Fprintf(&b, "\n## %s\n\n%s\n", title, intro)
		for _, c := range registry() {
			if (c.Capability == capAdmin) != admin {
				continue
			}
			fmt.Fprintf(&b, "\n### %s\n\n```\n%s\n```\n\n", c.Command, c.Synopsis)
			summary := strings.ToUpper(c.Summary[:1]) + c.Summary[1:]
			fmt.Fprintf(&b, "%s.\n", strings.TrimSuffix(summary, "."))
			switch c.Capability {
			case "":
				b.WriteString("Needs no capability.\n")
			case capAdmin:
			default:
				fmt.Fprintf(&b, "Capability: `%s`.\n", c.Capability)
			}
			if len(c.Flags) > 0 {
				b.WriteString("\nFlags:\n\n")
				for _, f := range c.Flags {
					def := ""
					if f.Default != "" && f.Default != "false" {
						def = " (default: " + f.Default + ")"
					}
					fmt.Fprintf(&b, "- `%s`%s: %s.\n", f.Name, def, strings.TrimSuffix(f.Description, "."))
				}
			}
			fmt.Fprintf(&b, "\nOutput: %s.\n", strings.TrimSuffix(c.Output, "."))
			if !admin {
				fmt.Fprintf(&b, "\nErrors: %s.\n", strings.Join(c.Errors, ", "))
			}
			fmt.Fprintf(&b, "\nExample: `%s`\n", c.Example)
		}
	}
	section("Commands an agent can run", "Each needs the capability named with it, granted by the active profile.", false)
	section("Admin commands", "Only the user can run these: each needs an interactive terminal and the admin passphrase.\nAn agent that needs one asks the user to run it.", true)
	return b.String()
}

// TestDocsAreCurrent keeps the shipped documentation in step with the
// commands. `make docs` rewrites the generated file.
func TestDocsAreCurrent(t *testing.T) {
	root := filepath.Join("..", "..")
	reference := filepath.Join(root, "skills", "pmx", "references", "commands.md")
	want := commandReference()
	if os.Getenv("PMX_UPDATE_DOCS") == "1" {
		if err := os.WriteFile(reference, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(reference)
	if err != nil {
		t.Fatalf("%v (run `make docs`)", err)
	}
	if string(got) != want {
		t.Errorf("%s is out of date; run `make docs`", reference)
	}

	// The hand-written guides must name every command an agent can run, and
	// every capability and profile key the configuration skill explains.
	read := func(parts ...string) string {
		data, err := os.ReadFile(filepath.Join(append([]string{root}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	agents, usage := read("docs", "AGENTS.md"), read("skills", "pmx", "SKILL.md")
	config := read("skills", "pmx-config", "SKILL.md") + read("skills", "pmx-config", "references", "profiles.md")
	for _, c := range registry() {
		if c.Capability == capAdmin {
			if !strings.Contains(config, "pmx "+c.Command) {
				t.Errorf("the pmx-config skill does not mention the admin command `pmx %s`", c.Command)
			}
			continue
		}
		if strings.HasPrefix(c.Command, "propos") {
			// Asking for configuration changes belongs to the configuration skill.
			if !strings.Contains(config, "pmx "+c.Command) {
				t.Errorf("the pmx-config skill does not mention `pmx %s`", c.Command)
			}
			continue
		}
		for name, text := range map[string]string{"docs/AGENTS.md": agents, "skills/pmx/SKILL.md": usage} {
			if !strings.Contains(text, c.Command) {
				t.Errorf("%s does not mention `pmx %s`", name, c.Command)
			}
		}
		if c.Capability != "" && !strings.Contains(config, "`"+c.Capability+"`") {
			t.Errorf("the pmx-config skill does not explain the capability %q", c.Capability)
		}
	}
	for _, key := range []string{"extends", "allow", "accounts", "default_account", "mailbox_allow", "mailbox_deny", "max_body_chars",
		"move_targets", "label_scope", "attachments_dir", "attach_dirs", "interactive_only", "dry_run",
		"recipients_allow", "max_per_day", "require_draft", "attachments"} {
		if !strings.Contains(config, "`"+key) {
			t.Errorf("the pmx-config skill does not explain the profile key %q", key)
		}
	}
}

// TestSpamSkillHelpers runs the helper scripts the pmx-spam skill ships with
// on a small listing, when python3 is there to run them.
func TestSpamSkillHelpers(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	dir := t.TempDir()
	listing, decisions, record := filepath.Join(dir, "inbox.json"), filepath.Join(dir, "decisions.txt"), filepath.Join(dir, "record.tsv")
	os.WriteFile(listing, []byte(`{"mailbox":"INBOX","results":[
		{"ref":"me.h_AAAAAAAAAAAAAAAA.1","date":"2026-12-01T10:00Z","from":"Deals@Shop.example","subject":"50% off today","flags":"unread","size":1,"snippet":"Everything must go.\tShop now"},
		{"ref":"me.h_BBBBBBBBBBBBBBBB.2","date":"2026-12-02T10:00Z","from":"deals@shop.example","subject":"Last chance","flags":"","size":1,"snippet":"Sale ends tonight"},
		{"ref":"me.h_CCCCCCCCCCCCCCCC.3","date":"2026-12-03T10:00Z","from":"deals@shop.example","subject":"Your order shipped","flags":"","size":1,"snippet":"Order 42 is on its way","my_thread":true},
		{"ref":"me.h_DDDDDDDDDDDDDDDD.4","date":"2026-11-01T10:00Z","from":"news@club.example","subject":"November digest","flags":"unread","size":1,"snippet":""}]}`), 0o600)
	run := func(status int, name string, args ...string) (string, string) {
		t.Helper()
		script := filepath.Join("..", "..", "skills", "pmx-spam", "scripts", name)
		if info, err := os.Stat(script); err != nil || info.Mode().Perm()&0o100 == 0 {
			t.Fatalf("%s is missing or not executable: %v", script, err)
		}
		cmd := exec.Command(python, append([]string{script}, args...)...)
		var out, errOut strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != status {
			t.Fatalf("%s %v: exit %d, want %d (%v)\n%s", name, args, got, status, err, errOut.String())
		}
		return out.String(), errOut.String()
	}

	out, _ := run(0, "senders.py", "summary", listing)
	if !strings.Contains(out, "4 messages from 2 senders") || !strings.Contains(out, "3\t1\t2026-12-01\t2026-12-03\tdeals@shop.example\t") {
		t.Errorf("summary:\n%s", out)
	}
	if out, _ := run(0, "senders.py", "summary", listing, "--min", "2", "--since", "2026-12-02"); strings.Contains(out, "news@") || !strings.Contains(out, "2\t0\t") {
		t.Errorf("summary --min --since:\n%s", out)
	}

	// Pages are numbered lines, one per message, whatever the mail contains.
	out, _ = run(0, "review.py", "page", listing, "--count", "3")
	if !strings.Contains(out, "Messages 1 to 3 of 4.") || !strings.Contains(out, "1\t2026-12-01\tunread\t-\tDeals@Shop.example\t50% off today\tEverything must go. Shop now\n") ||
		!strings.Contains(out, "Next: --start 4") || strings.Contains(out, "digest") {
		t.Errorf("page:\n%s", out)
	}
	if out, _ := run(0, "review.py", "page", listing, "--start", "4"); !strings.Contains(out, "4\t2026-11-01\tunread\t-\tnews@club.example\tNovember digest\t\n") || !strings.Contains(out, "last message") {
		t.Errorf("last page:\n%s", out)
	}

	// Decisions are per message: the shop's order mail stays although its promotions go.
	// Each names where its message goes.
	os.WriteFile(decisions, []byte("1 spam promotion\n2 TRASH sale # ends tonight\n\n# 3 is an order\n3 label:\"Garden Project\" order\n3 star order\n4 unsure newsletter\n"), 0o600)
	out, _ = run(0, "review.py", "actions", listing, decisions)
	for _, want := range []string{"1\tspam\tpmx move - --to Spam\n", "1\ttrash\tpmx trash -\n", "1\tlabel:Garden Project\tpmx label add 'Garden Project' -\n",
		"1\tstar\tpmx flag - --star\n", "1\tunsure\t", "4 messages: 4 with a decision, 0 kept"} {
		if !strings.Contains(out, want) {
			t.Errorf("actions lacks %q:\n%s", want, out)
		}
	}
	for action, want := range map[string]string{"spam": "me.h_AAAAAAAAAAAAAAAA.1\n", "trash": "me.h_BBBBBBBBBBBBBBBB.2\n",
		"label:Garden Project": "me.h_CCCCCCCCCCCCCCCC.3\n", "Star": "me.h_CCCCCCCCCCCCCCCC.3\n", "unsure": "me.h_DDDDDDDDDDDDDDDD.4\n", "folder:Nowhere": ""} {
		if out, _ := run(0, "review.py", "refs", listing, decisions, action); out != want {
			t.Errorf("refs %s = %q, want %q", action, out, want)
		}
	}
	if _, err := os.Stat(record); err == nil {
		t.Error("a record was written without --record")
	}
	// The record grows by one line per message and is private.
	run(0, "review.py", "refs", listing, decisions, "spam", "--record", record)
	run(0, "review.py", "refs", listing, decisions, "trash", "--record", record)
	run(0, "review.py", "refs", listing, decisions, "label:Garden Project", "--record", record)
	kept, _ := os.ReadFile(record)
	recorded := strings.Split(strings.TrimSpace(string(kept)), "\n")
	if len(recorded) != 4 || recorded[0] != "recorded\taction\tdate\tfrom\tsubject\twhy\tref" ||
		!strings.HasSuffix(recorded[2], "\ttrash\t2026-12-02T10:00Z\tdeals@shop.example\tLast chance\tsale\tme.h_BBBBBBBBBBBBBBBB.2") ||
		!strings.Contains(recorded[3], "\tlabel:Garden Project\t") {
		t.Errorf("record:\n%s", kept)
	}
	if info, _ := os.Stat(record); info.Mode().Perm() != 0o600 {
		t.Errorf("record mode is %v", info.Mode().Perm())
	}

	// Decisions that cannot be read, or that send one message two ways, stop everything.
	for _, bad := range []string{"9 spam no such message\n", "1 keep\n", "one spam\n", "1 spam\n1 trash\n", "1 star\n1 folder:X\n", "2\n", "2 label: x\n", "3 spam looks like an ad\n"} {
		os.WriteFile(decisions, []byte("2 trash fine\n"+bad), 0o600)
		for _, sub := range [][]string{{"actions", listing, decisions}, {"refs", listing, decisions, "trash"}} {
			if out, note := run(1, "review.py", sub...); out != "" || !strings.Contains(note, "nothing was written") {
				t.Errorf("decisions %q, %s: out %q, note %q", bad, sub[0], out, note)
			}
		}
	}

	// The example rules file ships with the skill.
	example, err := os.ReadFile(filepath.Join("..", "..", "skills", "pmx-spam", "assets", "mail-rules.example.md"))
	if err != nil || !strings.Contains(string(example), "never spam") {
		t.Errorf("example rules: %v", err)
	}
}
