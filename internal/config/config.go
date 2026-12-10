// Package config loads the sealed pmx configuration, resolves profiles and
// answers capability questions (DESIGN.md §7).
package config

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// SchemaVersion is the config file schema this build understands.
const SchemaVersion = 1

// DefaultProfile is the built-in profile that needs no access code.
const DefaultProfile = "default"

// DefaultMaxBodyChars is the body cap for profiles that don't set one.
const DefaultMaxBodyChars = 8000

// Config is the content of config.toml.
type Config struct {
	SchemaVersion int                 `toml:"schema_version"`
	Bridge        Bridge              `toml:"bridge"`
	Accounts      map[string]Account  `toml:"accounts,omitempty"`
	Profiles      map[string]*Profile `toml:"profiles"`
}

// Bridge is where Proton Mail Bridge listens and which certificate it must present.
type Bridge struct {
	IMAP       string `toml:"imap"`
	SMTP       string `toml:"smtp"`
	CertSHA256 string `toml:"cert_sha256,omitempty"`
}

// Account is one Bridge login. Its password lives in the Keychain.
type Account struct {
	BridgeUser string `toml:"bridge_user"`
	// Addresses are the account's other addresses that mail may be written
	// from (DESIGN.md §4.1). The bridge_user, when it is an address, always
	// counts and comes first.
	Addresses []string `toml:"addresses,omitempty"`
}

// ValidAddress reports whether s is one bare email address.
func ValidAddress(s string) bool {
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" {
		return false
	}
	_, domain, _ := strings.Cut(s, "@")
	return strings.Contains(domain, ".")
}

// Senders lists the addresses mail of this account may be written from.
func (a Account) Senders() []string {
	var out []string
	seen := map[string]bool{}
	for _, addr := range append([]string{strings.TrimSpace(a.BridgeUser)}, a.Addresses...) {
		if key := strings.ToLower(addr); ValidAddress(addr) && !seen[key] {
			seen[key] = true
			out = append(out, addr)
		}
	}
	return out
}

// Profile is one named set of permissions as written in the file.
//
// List fields are pointers so that "not set" (inherit from the parent) and
// "set to empty" (override with nothing) stay distinct.
type Profile struct {
	Extends         string                     `toml:"extends,omitempty"`
	CodeHash        string                     `toml:"code_hash,omitempty"`
	Allow           *[]string                  `toml:"allow,omitempty"`
	Accounts        *[]string                  `toml:"accounts,omitempty"`
	DefaultAccount  string                     `toml:"default_account,omitempty"`
	MailboxAllow    *[]string                  `toml:"mailbox_allow,omitempty"`
	MailboxDeny     *[]string                  `toml:"mailbox_deny,omitempty"`
	MaxBodyChars    *int                       `toml:"max_body_chars,omitempty"`
	MoveTargets     *[]string                  `toml:"move_targets,omitempty"`
	LabelScope      *[]string                  `toml:"label_scope,omitempty"`
	AttachmentsDir  string                     `toml:"attachments_dir,omitempty"`
	AttachDirs      *[]string                  `toml:"attach_dirs,omitempty"`
	InteractiveOnly *bool                      `toml:"interactive_only,omitempty"`
	DryRun          *bool                      `toml:"dry_run,omitempty"`
	Send            *Send                      `toml:"send,omitempty"`
	Account         map[string]AccountOverride `toml:"account,omitempty"`
}

// Send holds a profile's sending limits. No table means no sending at all.
type Send struct {
	RecipientsAllow []string `toml:"recipients_allow,omitempty"`
	MaxPerDay       int      `toml:"max_per_day,omitempty"`
	RequireDraft    bool     `toml:"require_draft,omitempty"`
	// Attachments lets `send` send a draft that carries files. Off by
	// default (DESIGN.md §7.2).
	Attachments bool `toml:"attachments,omitempty"`
}

// AccountOverride replaces a profile's allow list for one account
// ([profiles.<p>.account.<name>], DESIGN.md §4.1).
type AccountOverride struct {
	Allow []string `toml:"allow"`
}

// List is a convenience for building pointer list fields.
func List(items ...string) *[]string {
	l := append([]string{}, items...)
	return &l
}

// Builtin is the configuration used before `pmx init` and written by it:
// a read-only default profile and no accounts.
func Builtin() *Config {
	max := DefaultMaxBodyChars
	return &Config{
		SchemaVersion: SchemaVersion,
		Bridge:        Bridge{IMAP: "127.0.0.1:1143", SMTP: "127.0.0.1:1025"},
		Accounts:      map[string]Account{},
		Profiles: map[string]*Profile{
			DefaultProfile: {
				Allow:        List(CapMailRead),
				Accounts:     List(),
				MailboxDeny:  List(),
				MaxBodyChars: &max,
			},
		},
	}
}

// ErrInvalid wraps every config validation failure.
var ErrInvalid = errors.New("invalid config")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Parse decodes and validates config.toml. Unknown keys are errors, so a typo
// can't silently drop a restriction.
func Parse(data []byte) (*Config, error) {
	var c Config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, invalid("unknown key(s): %s", strings.Join(keys, ", "))
	}
	// An empty table is left out of the file, so it comes back as a nil map.
	if c.Accounts == nil {
		c.Accounts = map[string]Account{}
	}
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Encode renders the config as TOML.
func (c *Config) Encode() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# pmx configuration. This file is sealed: after a hand edit run `pmx config seal`.\n")
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidName reports whether s can name a profile or an account.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Validate checks the whole config, including every rule that protects the
// default profile (DESIGN.md §7.5).
func (c *Config) Validate() error {
	if c.SchemaVersion != SchemaVersion {
		return invalid("schema_version is %d, this pmx understands %d", c.SchemaVersion, SchemaVersion)
	}
	for what, addr := range map[string]string{"bridge.imap": c.Bridge.IMAP, "bridge.smtp": c.Bridge.SMTP} {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return invalid("%s %q is not host:port", what, addr)
		}
		// Bridge is a local service. Refusing other hosts means a bad config
		// can't send the Bridge password across the network.
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return invalid("%s %q must be a loopback address", what, addr)
		}
	}
	if fp := c.Bridge.CertSHA256; fp != "" {
		if b, err := hex.DecodeString(fp); err != nil || len(b) != 32 || fp != strings.ToLower(fp) {
			return invalid("bridge.cert_sha256 must be 64 lowercase hex characters")
		}
	}
	for name, a := range c.Accounts {
		if !ValidName(name) {
			return invalid("account name %q: use lowercase letters, digits, - and _", name)
		}
		if strings.TrimSpace(a.BridgeUser) == "" {
			return invalid("account %q has no bridge_user", name)
		}
		for _, addr := range a.Addresses {
			if !ValidAddress(addr) {
				return invalid("account %q: %q in addresses is not an email address", name, addr)
			}
		}
	}
	if _, ok := c.Profiles[DefaultProfile]; !ok {
		return invalid("profile %q is missing", DefaultProfile)
	}
	for _, name := range c.ProfileNames() {
		if err := c.validateProfile(name); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateProfile(name string) error {
	p := c.Profiles[name]
	if !ValidName(name) {
		return invalid("profile name %q: use lowercase letters, digits, - and _", name)
	}
	if p == nil {
		return invalid("profile %q is empty", name)
	}
	eff, err := c.Effective(name)
	if err != nil {
		return err
	}
	for _, a := range eff.Accounts {
		if _, ok := c.Accounts[a]; !ok {
			return invalid("profile %q grants unknown account %q", name, a)
		}
	}
	if eff.DefaultAccount != "" && !contains(eff.Accounts, eff.DefaultAccount) {
		return invalid("profile %q: default_account %q is not in its accounts", name, eff.DefaultAccount)
	}
	for a := range p.Account {
		if _, ok := c.Accounts[a]; !ok {
			return invalid("profile %q has an override for unknown account %q", name, a)
		}
	}
	if eff.MaxBodyChars <= 0 {
		return invalid("profile %q: max_body_chars must be positive", name)
	}
	for _, list := range [][]string{eff.MailboxAllow, eff.MailboxDeny, eff.MoveTargets, eff.LabelScope} {
		for _, pat := range list {
			if _, err := filepath.Match(pat, ""); err != nil {
				return invalid("profile %q: bad pattern %q", name, pat)
			}
		}
	}
	for _, dir := range eff.AttachDirs {
		if dir != "." && dir != "~" && !strings.HasPrefix(dir, "~/") && !filepath.IsAbs(dir) {
			return invalid("profile %q: attach_dirs entry %q must be an absolute path, start with ~/, or be \".\" for the working directory", name, dir)
		}
	}
	if eff.Send != nil {
		for _, pat := range eff.Send.RecipientsAllow {
			if _, err := filepath.Match(pat, ""); err != nil {
				return invalid("profile %q: bad pattern %q in send.recipients_allow", name, pat)
			}
		}
	}
	if eff.Send != nil && eff.Send.MaxPerDay < 0 {
		return invalid("profile %q: send.max_per_day must not be negative", name)
	}

	if name == DefaultProfile {
		// The default profile needs no code, so it must stay read-only.
		if p.Extends != "" {
			return invalid("profile %q must not extend another profile", name)
		}
		if p.CodeHash != "" {
			return invalid("profile %q must not have a code_hash", name)
		}
		if p.Send != nil {
			return invalid("profile %q must not have a send table", name)
		}
		if p.InteractiveOnly != nil && *p.InteractiveOnly {
			return invalid("profile %q cannot be interactive_only: it has no access code", name)
		}
		sets := []CapSet{eff.Caps}
		for _, s := range eff.AccountCaps {
			sets = append(sets, s)
		}
		for _, s := range sets {
			for _, cap := range s.List() {
				if cap != CapMailRead && cap != CapAttachmentList {
					return invalid("profile %q may only allow %q and %q, not %q; create a named profile instead",
						name, CapMailRead, CapAttachmentList, cap)
				}
			}
		}
		return nil
	}
	if p.CodeHash == "" {
		return invalid("profile %q has no code_hash; run `pmx profile rotate-code %s`", name, name)
	}
	if _, _, _, err := parsePHC(p.CodeHash); err != nil {
		return invalid("profile %q: code_hash: %v", name, err)
	}
	return nil
}

// ProfileNames returns the profile names, sorted.
func (c *Config) ProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// AccountNames returns the account names, sorted.
func (c *Config) AccountNames() []string {
	names := make([]string, 0, len(c.Accounts))
	for n := range c.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// EncodeProfile renders one profile for `pmx profile edit`. The code hash is
// left out: it is not editable.
func EncodeProfile(p *Profile) ([]byte, error) {
	cp := *p
	cp.CodeHash = ""
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(&cp); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ParseProfile reads back an edited profile. Unknown keys and a code_hash are
// refused. The result still has to pass Config.Validate.
func ParseProfile(data []byte) (*Profile, error) {
	var p Profile
	md, err := toml.Decode(string(data), &p)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, invalid("unknown key %q", und[0].String())
	}
	if p.CodeHash != "" {
		return nil, invalid("code_hash cannot be edited; use `pmx profile rotate-code`")
	}
	return &p, nil
}
