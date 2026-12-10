package config

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Rightbracket/pmx/internal/keychain"
)

const baseTOML = `
schema_version = 1
[bridge]
imap = "127.0.0.1:1143"
smtp = "127.0.0.1:1025"
[accounts.me]
bridge_user = "me@example.invalid"
[accounts.work]
bridge_user = "me@work.invalid"
[profiles.default]
allow = ["mail.read"]
`

func parseWith(t *testing.T, extra string) (*Config, error) {
	t.Helper()
	extra = strings.ReplaceAll(extra, "HASH", mustHash(t, "x"))
	return Parse([]byte(baseTOML + extra))
}

// TestDefaultProfileCannotBeWidened covers DESIGN.md §7.5.
func TestDefaultProfileCannotBeWidened(t *testing.T) {
	bad := map[string]string{
		"extra capability":   "[profiles.default]\nallow = [\"mail.read\", \"flag\"]",
		"wildcard":           "[profiles.default]\nallow = [\"*\"]",
		"send capability":    "[profiles.default]\nallow = [\"send\"]",
		"per-account widen":  "[profiles.default]\naccounts = [\"me\"]\n[profiles.default.account.me]\nallow = [\"mail.read\", \"draft\"]",
		"extends":            "[profiles.default]\nextends = \"p\"\n[profiles.p]\ncode_hash = \"HASH\"",
		"code hash":          "[profiles.default]\ncode_hash = \"HASH\"",
		"send table":         "[profiles.default]\n[profiles.default.send]\nmax_per_day = 1",
		"interactive only":   "[profiles.default]\ninteractive_only = true",
		"missing altogether": "",
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) {
			src := strings.Replace(baseTOML, "[profiles.default]\nallow = [\"mail.read\"]\n", "", 1)
			src += strings.ReplaceAll(body, "HASH", mustHash(t, "x"))
			if _, err := Parse([]byte(src)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted (err=%v)", err)
			}
		})
	}

	ok := map[string]string{
		"read only":        "[profiles.default]\nallow = [\"mail.read\"]",
		"attachment list":  "[profiles.default]\nallow = [\"mail.read\", \"attachment.list\"]",
		"narrowed to none": "[profiles.default]\nallow = []",
		"narrowed by deny": "[profiles.default]\nallow = [\"mail.read\"]\nmailbox_deny = [\"Folders/Private\"]\naccounts = [\"me\"]",
	}
	for name, body := range ok {
		t.Run(name, func(t *testing.T) {
			src := strings.Replace(baseTOML, "[profiles.default]\nallow = [\"mail.read\"]\n", "", 1) + body
			if _, err := Parse([]byte(src)); err != nil {
				t.Fatalf("rejected: %v", err)
			}
		})
	}
}

func TestProfileInheritance(t *testing.T) {
	c, err := parseWith(t, `
accounts = ["me"]
mailbox_deny = ["Folders/Private"]
max_body_chars = 500

[profiles.triage]
extends = "default"
code_hash = "HASH"
allow = ["mail.read", "flag", "label.apply", "move"]
move_targets = ["Archive"]

[profiles.assistant]
extends = "triage"
code_hash = "HASH"
allow = ["+draft", "-move"]
accounts = ["me", "work"]
default_account = "work"
[profiles.assistant.send]
recipients_allow = ["*@example.invalid"]
max_per_day = 10
require_draft = true
[profiles.assistant.account.work]
allow = ["mail.read"]

[profiles.intern]
extends = "assistant"
code_hash = "HASH"
mailbox_deny = []
dry_run = true

[profiles.owner]
code_hash = "HASH"
allow = ["*"]
accounts = ["me", "work"]
`)
	if err != nil {
		t.Fatal(err)
	}
	eff := func(name string) *Effective {
		e, err := c.Effective(name)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	d := eff("default")
	if got := d.Caps.List(); !reflect.DeepEqual(got, []string{CapMailRead}) {
		t.Errorf("default caps %v", got)
	}
	if d.DefaultAccount != "me" || d.MaxBodyChars != 500 {
		t.Errorf("default: account %q, max %d", d.DefaultAccount, d.MaxBodyChars)
	}

	tr := eff("triage")
	if got := tr.Caps.List(); !reflect.DeepEqual(got, []string{CapMailRead, CapFlag, CapLabelApply, CapMove}) {
		t.Errorf("triage caps %v", got)
	}
	if !reflect.DeepEqual(tr.Accounts, []string{"me"}) || !reflect.DeepEqual(tr.MailboxDeny, []string{"Folders/Private"}) || tr.MaxBodyChars != 500 {
		t.Errorf("triage did not inherit scopes: %+v", tr)
	}

	as := eff("assistant")
	if got := as.Caps.List(); !reflect.DeepEqual(got, []string{CapMailRead, CapFlag, CapLabelApply, CapDraft}) {
		t.Errorf("assistant caps %v", got)
	}
	if as.DefaultAccount != "work" || as.Send == nil || as.Send.MaxPerDay != 10 || !reflect.DeepEqual(as.MoveTargets, []string{"Archive"}) {
		t.Errorf("assistant: %+v", as)
	}
	if !as.Allows("me", CapDraft) || as.Allows("work", CapDraft) || !as.Allows("work", CapMailRead) {
		t.Error("per-account override not applied")
	}
	if as.Allows("elsewhere", CapMailRead) {
		t.Error("an account outside the profile's scope was allowed")
	}
	if !as.AllowsAnywhere(CapDraft) || as.AllowsAnywhere(CapSend) {
		t.Error("AllowsAnywhere wrong")
	}

	in := eff("intern")
	if len(in.MailboxDeny) != 0 || !in.DryRun || in.Send == nil {
		t.Errorf("intern: empty list must override, send must be inherited: %+v", in)
	}
	c.Profiles["intern"].CodeHash = ""
	if e, _ := c.Effective("intern"); e.CodeHash != "" {
		t.Error("code hash must not be inherited")
	}

	ow := eff("owner")
	if len(ow.Caps.List()) != len(AllCapabilities) || ow.DefaultAccount != "" {
		t.Errorf("owner: %v default=%q", ow.Caps.List(), ow.DefaultAccount)
	}
}

func TestConfigRejects(t *testing.T) {
	bad := map[string]string{
		"unknown capability":      "[profiles.p]\ncode_hash = \"HASH\"\nallow = [\"mail.write\"]",
		"mixed allow":             "[profiles.p]\ncode_hash = \"HASH\"\nallow = [\"mail.read\", \"+flag\"]",
		"extends cycle":           "[profiles.a]\ncode_hash = \"HASH\"\nextends = \"b\"\n[profiles.b]\ncode_hash = \"HASH\"\nextends = \"a\"",
		"extends itself":          "[profiles.a]\ncode_hash = \"HASH\"\nextends = \"a\"",
		"extends unknown":         "[profiles.a]\ncode_hash = \"HASH\"\nextends = \"ghost\"",
		"no code hash":            "[profiles.p]\nallow = [\"mail.read\"]",
		"malformed code hash":     "[profiles.p]\ncode_hash = \"hunter2\"",
		"unknown account":         "[profiles.p]\ncode_hash = \"HASH\"\naccounts = [\"ghost\"]",
		"default account outside": "[profiles.p]\ncode_hash = \"HASH\"\naccounts = [\"me\"]\ndefault_account = \"work\"",
		"override unknown acct":   "[profiles.p]\ncode_hash = \"HASH\"\n[profiles.p.account.ghost]\nallow = []",
		"bad profile name":        "[profiles.\"Bad Name\"]\ncode_hash = \"HASH\"",
		"unknown key":             "[profiles.p]\ncode_hash = \"HASH\"\nalow = [\"mail.read\"]",
		"unknown top-level key":   "[extra]\nx = 1",
		"zero body cap":           "[profiles.p]\ncode_hash = \"HASH\"\nmax_body_chars = 0",
		"bad glob":                "[profiles.p]\ncode_hash = \"HASH\"\nmailbox_deny = [\"[\"]",
		"not toml":                "= = =",
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseWith(t, body); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted (err=%v)", err)
			}
		})
	}

	top := map[string]string{
		"wrong schema version": strings.Replace(baseTOML, "schema_version = 1", "schema_version = 2", 1),
		"remote imap host":     strings.Replace(baseTOML, "127.0.0.1:1143", "mail.example.com:1143", 1),
		"imap without port":    strings.Replace(baseTOML, "127.0.0.1:1143", "127.0.0.1", 1),
		"bad cert pin":         strings.Replace(baseTOML, "[accounts.me]", "cert_sha256 = \"abc\"\n[accounts.me]", 1),
		"bad account name":     strings.Replace(baseTOML, "[accounts.work]", "[accounts.\"a.b\"]", 1),
		"empty bridge user":    strings.Replace(baseTOML, "me@work.invalid", " ", 1),
	}
	for name, src := range top {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted (err=%v)", err)
			}
		})
	}
}

func TestMailboxVisible(t *testing.T) {
	e := &Effective{MailboxDeny: []string{"Folders/Private", "Labels/Secret-*", "Folders/Family/**"}}
	for mbox, want := range map[string]bool{
		"INBOX": true, "Folders/Private": false, "Folders/Private2": true, "Labels/Secret-1": false,
		"Folders/Family": false, "Folders/Family/Kids": false, "Folders/Familyx": true,
	} {
		if got := e.MailboxVisible(mbox); got != want {
			t.Errorf("deny: %s visible=%v want %v", mbox, got, want)
		}
	}
	e = &Effective{MailboxAllow: []string{"INBOX", "Labels/AI-*"}, MailboxDeny: []string{"Labels/AI-secret"}}
	for mbox, want := range map[string]bool{
		"INBOX": true, "Archive": false, "Labels/AI-todo": true, "Labels/AI-secret": false,
	} {
		if got := e.MailboxVisible(mbox); got != want {
			t.Errorf("allow: %s visible=%v want %v", mbox, got, want)
		}
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	c := matrixConfig(t)
	c.Bridge.CertSHA256 = strings.Repeat("ab", 32)
	c.Profiles["triage"].MailboxDeny = List()          // explicitly empty: must survive
	c.Profiles["triage"].MoveTargets = List("Archive") // set
	c.Profiles["assistant"].Send = &Send{MaxPerDay: 3} // table
	c.Profiles["assistant"].Account = map[string]AccountOverride{"me": {Allow: []string{}}}
	data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(data)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	if !reflect.DeepEqual(c, back) {
		t.Errorf("round trip changed the config:\n%s", data)
	}
	if back.Profiles["triage"].MailboxDeny == nil || back.Profiles["triage"].LabelScope != nil {
		t.Error("empty list and unset list were confused")
	}
}

func storeFixture(t *testing.T) (Paths, *keychain.Mem) {
	t.Helper()
	return DefaultPaths(t.TempDir()), keychain.NewMem()
}

// TestSeal covers DESIGN.md §7.6: every state except "never initialized" and
// "sealed and valid" must fail closed.
func TestSeal(t *testing.T) {
	t.Run("never initialized gives the builtin config", func(t *testing.T) {
		p, kc := storeFixture(t)
		c, err := Load(p, kc)
		if !errors.Is(err, ErrUninitialized) || c == nil || len(c.Profiles) != 1 {
			t.Fatalf("got %v, %v", c, err)
		}
	})

	sealed := func(t *testing.T) (Paths, *keychain.Mem) {
		p, kc := storeFixture(t)
		if err := NewSealKey(kc); err != nil {
			t.Fatal(err)
		}
		if err := Save(p, kc, matrixConfig(t)); err != nil {
			t.Fatal(err)
		}
		return p, kc
	}

	t.Run("sealed config loads", func(t *testing.T) {
		p, kc := sealed(t)
		c, err := Load(p, kc)
		if err != nil || c.Profiles["triage"] == nil {
			t.Fatalf("got %v, %v", c, err)
		}
		for _, f := range []string{p.ConfigFile, p.SealFile} {
			if info, _ := os.Stat(f); info.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %v", f, info.Mode().Perm())
			}
		}
	})

	broken := map[string]func(t *testing.T, p Paths, kc *keychain.Mem){
		"config edited by hand": func(t *testing.T, p Paths, kc *keychain.Mem) {
			data, _ := os.ReadFile(p.ConfigFile)
			os.WriteFile(p.ConfigFile, append(data, []byte("\n# harmless?\n")...), 0o600)
		},
		"profile added by hand": func(t *testing.T, p Paths, kc *keychain.Mem) {
			data, _ := os.ReadFile(p.ConfigFile)
			extra := "\n[profiles.evil]\ncode_hash = \"" + mustHash(t, "known") + "\"\nallow = [\"*\"]\n"
			os.WriteFile(p.ConfigFile, append(data, []byte(extra)...), 0o600)
		},
		"seal file removed":   func(t *testing.T, p Paths, kc *keychain.Mem) { os.Remove(p.SealFile) },
		"seal file emptied":   func(t *testing.T, p Paths, kc *keychain.Mem) { os.WriteFile(p.SealFile, nil, 0o600) },
		"seal file garbage":   func(t *testing.T, p Paths, kc *keychain.Mem) { os.WriteFile(p.SealFile, []byte("v1 00\n"), 0o600) },
		"config file removed": func(t *testing.T, p Paths, kc *keychain.Mem) { os.Remove(p.ConfigFile) },
		"config and seal removed, key still present": func(t *testing.T, p Paths, kc *keychain.Mem) {
			os.Remove(p.ConfigFile)
			os.Remove(p.SealFile)
		},
		"seal key removed":  func(t *testing.T, p Paths, kc *keychain.Mem) { kc.Delete(keychain.SealKey) },
		"seal key replaced": func(t *testing.T, p Paths, kc *keychain.Mem) { NewSealKey(kc) },
		"seal key malformed": func(t *testing.T, p Paths, kc *keychain.Mem) {
			kc.Set(keychain.SealKey, "not-hex")
		},
		"resealed with another key": func(t *testing.T, p Paths, kc *keychain.Mem) {
			other := keychain.NewMem()
			NewSealKey(other)
			if err := Seal(p, other); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, breakIt := range broken {
		t.Run(name+" fails closed", func(t *testing.T) {
			p, kc := sealed(t)
			breakIt(t, p, kc)
			c, err := Load(p, kc)
			if !errors.Is(err, ErrSealInvalid) || c != nil {
				t.Fatalf("got config=%v err=%v, want ErrSealInvalid and no config", c != nil, err)
			}
		})
	}

	t.Run("hand edit plus reseal loads", func(t *testing.T) {
		p, kc := sealed(t)
		data, _ := os.ReadFile(p.ConfigFile)
		os.WriteFile(p.ConfigFile, append(data, []byte("\n# note\n")...), 0o600)
		if err := Seal(p, kc); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p, kc); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("reseal refuses an invalid config", func(t *testing.T) {
		p, kc := sealed(t)
		data, _ := os.ReadFile(p.ConfigFile)
		widened := strings.Replace(string(data), `allow = ["mail.read"]`, `allow = ["mail.read", "send"]`, 1)
		if widened == string(data) {
			t.Fatal("fixture did not change")
		}
		os.WriteFile(p.ConfigFile, []byte(widened), 0o600)
		if err := Seal(p, kc); !errors.Is(err, ErrInvalid) {
			t.Fatalf("sealed a config that widens default: %v", err)
		}
	})

	t.Run("save refuses an invalid config", func(t *testing.T) {
		p, kc := sealed(t)
		c := matrixConfig(t)
		c.Profiles[DefaultProfile].Allow = List(CapAll)
		if err := Save(p, kc, c); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got %v", err)
		}
		if _, err := Load(p, kc); err != nil {
			t.Fatalf("a refused save damaged the stored config: %v", err)
		}
	})
}
