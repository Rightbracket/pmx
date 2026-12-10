package commands

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
	"github.com/Rightbracket/pmx/internal/output"
)

// A proposal is a configuration change an agent asks for and the owner
// approves (DESIGN.md §7.6.1). It is a request stored as data: nothing in it
// is trusted, and what the owner reviews is computed by pmx from the real
// configuration, not supplied by whoever asked.

const (
	proposalTTL = 7 * 24 * time.Hour
	maxPending  = 20
)

// Proposal kinds.
const (
	kindProfile = "profile"
	kindAccount = "account"
	kindBridge  = "bridge"
)

type keyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type proposal struct {
	ID      string `json:"id"`
	Created string `json:"created"`
	// By and Parent say who asked: the active profile and the process that
	// started pmx.
	By     string `json:"by"`
	Parent string `json:"parent"`
	Reason string `json:"reason"`

	Kind   string `json:"kind"`
	Target string `json:"target,omitempty"`

	// A profile change.
	Create     bool       `json:"create,omitempty"`
	Delete     bool       `json:"delete,omitempty"`
	RotateCode bool       `json:"rotate_code,omitempty"`
	Extends    *string    `json:"extends,omitempty"`
	Allow      *[]string  `json:"allow,omitempty"`
	Accounts   *[]string  `json:"accounts,omitempty"`
	Set        []keyValue `json:"set,omitempty"`
	Unset      []string   `json:"unset,omitempty"`

	// An account change.
	Addresses *[]string `json:"addresses,omitempty"`

	// A Bridge change.
	IMAP string `json:"imap,omitempty"`
	SMTP string `json:"smtp,omitempty"`
	Pin  bool   `json:"pin,omitempty"`
}

// request says in one line what was asked for.
func (p *proposal) request() string {
	var parts []string
	add := func(format string, args ...any) { parts = append(parts, fmt.Sprintf(format, args...)) }
	switch p.Kind {
	case kindProfile:
		switch {
		case p.Delete:
			return fmt.Sprintf("delete profile %s", p.Target)
		case p.Create:
			add("create profile %s", p.Target)
		default:
			add("profile %s:", p.Target)
		}
		if p.Extends != nil {
			add("extends %s", *p.Extends)
		}
		if p.Allow != nil {
			add("allow %s", strings.Join(*p.Allow, ","))
		}
		if p.Accounts != nil {
			add("accounts %s", strings.Join(*p.Accounts, ","))
		}
		for _, kv := range p.Set {
			add("set %s=%s", kv.Key, kv.Value)
		}
		for _, k := range p.Unset {
			add("unset %s", k)
		}
		if p.RotateCode {
			add("new access code")
		}
	case kindAccount:
		add("account %s: sender addresses %s", p.Target, listOrDash(*p.Addresses))
	case kindBridge:
		add("bridge:")
		if p.IMAP != "" {
			add("imap %s", p.IMAP)
		}
		if p.SMTP != "" {
			add("smtp %s", p.SMTP)
		}
		if p.Pin {
			add("pin the certificate Bridge presents")
		}
	}
	return mail.OneLine(strings.Join(parts, " "))
}

// --- storage --------------------------------------------------------------------

func (a *app) proposalsDir() string {
	return filepath.Join(filepath.Dir(a.paths.AuditFile), "proposals")
}

func validProposalID(id string) bool {
	if len(id) < 4 || len(id) > 16 || !strings.HasPrefix(id, "p-") {
		return false
	}
	for _, r := range id[2:] {
		if !(r >= 'a' && r <= 'z') && !(r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}

func newProposalID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "p-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])), nil
}

func proposalMissing(id string) *output.Error {
	return output.Errorf(output.ExitNotFound, output.CodeNotFound, "there is no proposal %s", mail.OneLine(id)).
		WithHint("`pmx proposal ls` lists the waiting ones; they expire after seven days")
}

func (a *app) loadProposal(id string) (*proposal, error) {
	if !validProposalID(id) {
		return nil, proposalMissing(id)
	}
	data, err := os.ReadFile(filepath.Join(a.proposalsDir(), id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, proposalMissing(id)
	}
	if err != nil {
		return nil, internal(err)
	}
	var p proposal
	if err := json.Unmarshal(data, &p); err != nil || p.ID != id {
		return nil, output.Errorf(output.ExitUsage, output.CodeUsage, "proposal %s cannot be read; reject it with `pmx proposal reject %s`", id, id)
	}
	if a.expired(&p) {
		os.Remove(filepath.Join(a.proposalsDir(), id+".json"))
		return nil, proposalMissing(id)
	}
	return &p, nil
}

func (a *app) expired(p *proposal) bool {
	t, err := time.Parse(time.RFC3339, p.Created)
	return err != nil || a.env.Now().After(t.Add(proposalTTL))
}

// pending lists the proposals that are waiting, oldest first, and removes
// the ones that have expired.
func (a *app) pending() ([]*proposal, error) {
	entries, err := os.ReadDir(a.proposalsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, internal(err)
	}
	var out []*proposal
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validProposalID(id) {
			continue
		}
		if p, err := a.loadProposal(id); err == nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out, nil
}

func (a *app) saveProposal(p *proposal) error {
	dir := a.proposalsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return internal(err)
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return internal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, p.ID+".json"), data, 0o600); err != nil {
		return internal(err)
	}
	return nil
}

// --- applying a proposal to a configuration ---------------------------------------

func splitList(value string) []string {
	out := []string{}
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// profileKeys are the settings `--set` and `--unset` know, for error messages.
const profileKeys = "extends, default_account, accounts, allow, mailbox_allow, mailbox_deny, max_body_chars, move_targets, label_scope, " +
	"attachments_dir, attach_dirs, interactive_only, dry_run, send.recipients_allow, send.max_per_day, send.require_draft, send.attachments, account.<name>.allow"

// setKey changes one setting of a profile. unset removes it, so that the
// profile inherits it again or falls back to the default.
func setKey(p *config.Profile, key, value string, unset bool) error {
	list := func(dst **[]string) error {
		if unset {
			*dst = nil
			return nil
		}
		l := splitList(value)
		*dst = &l
		return nil
	}
	boolean := func(dst **bool) error {
		if unset {
			*dst = nil
			return nil
		}
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("%s takes true or false, not %q", key, value)
		}
		*dst = &b
		return nil
	}
	number := func() (int, error) {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s takes a number, not %q", key, value)
		}
		return n, nil
	}
	send := func() *config.Send {
		if p.Send == nil {
			p.Send = &config.Send{}
		}
		return p.Send
	}
	switch key {
	case "extends":
		p.Extends = map[bool]string{true: "", false: value}[unset]
	case "default_account":
		p.DefaultAccount = map[bool]string{true: "", false: value}[unset]
	case "attachments_dir":
		p.AttachmentsDir = map[bool]string{true: "", false: value}[unset]
	case "allow":
		return list(&p.Allow)
	case "accounts":
		return list(&p.Accounts)
	case "mailbox_allow":
		return list(&p.MailboxAllow)
	case "mailbox_deny":
		return list(&p.MailboxDeny)
	case "move_targets":
		return list(&p.MoveTargets)
	case "label_scope":
		return list(&p.LabelScope)
	case "attach_dirs":
		return list(&p.AttachDirs)
	case "interactive_only":
		return boolean(&p.InteractiveOnly)
	case "dry_run":
		return boolean(&p.DryRun)
	case "max_body_chars":
		if unset {
			p.MaxBodyChars = nil
			return nil
		}
		n, err := number()
		if err != nil {
			return err
		}
		p.MaxBodyChars = &n
	case "send":
		if !unset {
			return fmt.Errorf("set the keys of the send table one by one, for example send.recipients_allow=a@example.org")
		}
		p.Send = nil
	case "send.recipients_allow":
		send().RecipientsAllow = map[bool][]string{true: nil, false: splitList(value)}[unset]
	case "send.max_per_day":
		n := 0
		if !unset {
			var err error
			if n, err = number(); err != nil {
				return err
			}
		}
		send().MaxPerDay = n
	case "send.require_draft", "send.attachments":
		b := false
		if !unset {
			var err error
			if b, err = strconv.ParseBool(value); err != nil {
				return fmt.Errorf("%s takes true or false, not %q", key, value)
			}
		}
		if key == "send.require_draft" {
			send().RequireDraft = b
		} else {
			send().Attachments = b
		}
	default:
		name, ok := strings.CutPrefix(key, "account.")
		name, isAllow := strings.CutSuffix(name, ".allow")
		if !ok || !isAllow || !config.ValidName(name) {
			return fmt.Errorf("%q is not a profile setting; the settings are: %s", key, profileKeys)
		}
		if unset {
			delete(p.Account, name)
			return nil
		}
		if p.Account == nil {
			p.Account = map[string]config.AccountOverride{}
		}
		p.Account[name] = config.AccountOverride{Allow: splitList(value)}
	}
	return nil
}

// mergeAllow works a requested allow list into the one a profile has.
//
// A plain list replaces it. A list of +cap and -cap changes only those
// capabilities and keeps the rest: "-send" on a profile whose own list is
// ["+flag", "+send"] leaves ["+flag"], not a profile with nothing but
// "-send". Replacing in that case would silently drop every capability the
// request did not mention.
//
// The answer is nil when the edits cancel out everything the profile had of
// its own, so that it simply inherits again; an empty list would mean "no
// capabilities at all".
func mergeAllow(have *[]string, want []string) (*[]string, error) {
	edits := 0
	for _, w := range want {
		if strings.HasPrefix(w, "+") || strings.HasPrefix(w, "-") {
			edits++
		}
	}
	switch {
	case edits == 0:
		l := append([]string{}, want...)
		return &l, nil
	case edits != len(want):
		return nil, fmt.Errorf("--allow mixes plain capabilities with +/- edits; use one form")
	case have == nil:
		l := append([]string{}, want...)
		return &l, nil // edits of what is inherited
	}
	out := append([]string{}, *have...)
	// An empty list of its own means "no capabilities": a plain list.
	plain := len(out) == 0 || !strings.HasPrefix(out[0], "+") && !strings.HasPrefix(out[0], "-")
	drop := func(entry string) bool {
		for i, e := range out {
			if e == entry {
				out = append(out[:i], out[i+1:]...)
				return true
			}
		}
		return false
	}
	has := func(entry string) bool {
		for _, e := range out {
			if e == entry {
				return true
			}
		}
		return false
	}
	for _, w := range want {
		sign, cap := w[:1], w[1:]
		opposite := map[string]string{"+": "-", "-": "+"}[sign]
		switch {
		case plain && sign == "+":
			if !has(cap) && !has(config.CapAll) {
				out = append(out, cap)
			}
		case plain && has(config.CapAll):
			return nil, fmt.Errorf("profile allows %q; to take %s away, give the whole list of capabilities it should have", config.CapAll, cap)
		case plain:
			drop(cap)
		case drop(opposite + cap):
			// The profile's own +cap or -cap is undone; nothing to add.
		case !has(w):
			out = append(out, w)
		}
	}
	if len(out) == 0 && !plain && len(*have) > 0 {
		return nil, nil
	}
	return &out, nil
}

// applied is what applying a proposal needs from outside the configuration.
type applied struct {
	// codeHash is the hash of a new access code, for a created profile or a
	// rotated code.
	codeHash string
	// fingerprint is the certificate to pin.
	fingerprint string
}

// apply changes cfg as the proposal asks. It does not save or validate.
func (p *proposal) apply(cfg *config.Config, in applied) error {
	switch p.Kind {
	case kindProfile:
		old, exists := cfg.Profiles[p.Target]
		switch {
		case p.Create && exists:
			return fmt.Errorf("profile %q already exists", p.Target)
		case !p.Create && !exists:
			return fmt.Errorf("profile %q does not exist", p.Target)
		case p.Delete:
			if p.Target == config.DefaultProfile {
				return fmt.Errorf("the default profile cannot be deleted")
			}
			delete(cfg.Profiles, p.Target)
			return nil
		}
		prof := old
		if p.Create {
			prof = &config.Profile{CodeHash: in.codeHash}
			cfg.Profiles[p.Target] = prof
		}
		if p.Extends != nil {
			prof.Extends = *p.Extends
		}
		if p.Allow != nil {
			l, err := mergeAllow(prof.Allow, *p.Allow)
			if err != nil {
				return err
			}
			prof.Allow = l
		}
		if p.Accounts != nil {
			l := append([]string{}, *p.Accounts...)
			prof.Accounts = &l
		}
		for _, kv := range p.Set {
			if err := setKey(prof, kv.Key, kv.Value, false); err != nil {
				return err
			}
		}
		for _, k := range p.Unset {
			if err := setKey(prof, k, "", true); err != nil {
				return err
			}
		}
		if p.RotateCode {
			if p.Target == config.DefaultProfile {
				return fmt.Errorf("the default profile has no access code")
			}
			prof.CodeHash = in.codeHash
		}
	case kindAccount:
		acct, ok := cfg.Accounts[p.Target]
		if !ok {
			return fmt.Errorf("account %q is not configured; adding one takes its Bridge password, which only the user can give (`pmx auth set %s`)", p.Target, p.Target)
		}
		acct.Addresses = append([]string{}, *p.Addresses...)
		cfg.Accounts[p.Target] = acct
	case kindBridge:
		if p.IMAP != "" {
			cfg.Bridge.IMAP = p.IMAP
		}
		if p.SMTP != "" {
			cfg.Bridge.SMTP = p.SMTP
		}
		if p.Pin {
			cfg.Bridge.CertSHA256 = in.fingerprint
		}
	default:
		return fmt.Errorf("unknown kind of proposal %q", p.Kind)
	}
	return nil
}

func cloneConfig(cfg *config.Config) (*config.Config, error) {
	data, err := cfg.Encode()
	if err != nil {
		return nil, err
	}
	return config.Parse(data)
}

// --- the diff ----------------------------------------------------------------------

// A snapshot is every setting that matters, as lists of strings, keyed by
// where it is ("profile triage") and what it is ("capabilities").
type snapshot map[string]map[string][]string

var settingOrder = []string{"exists", "extends", "access_code", "capabilities", "accounts", "default_account", "mailbox_allow", "mailbox_deny",
	"max_body_chars", "move_targets", "label_scope", "attachments_dir", "attach_dirs", "interactive_only", "dry_run",
	"send", "send.recipients_allow", "send.max_per_day", "send.require_draft", "send.attachments",
	"bridge_user", "addresses", "imap", "smtp", "certificate"}

func one(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// snap describes a configuration. Access-code hashes are left out: a profile
// only says whether it has a code.
func snap(cfg *config.Config) snapshot {
	out := snapshot{}
	for _, name := range cfg.ProfileNames() {
		eff, err := cfg.Effective(name)
		if err != nil {
			continue
		}
		m := map[string][]string{
			"exists": one("yes"), "extends": one(cfg.Profiles[name].Extends), "capabilities": eff.Caps.List(), "accounts": eff.Accounts,
			"default_account": one(eff.DefaultAccount), "mailbox_allow": eff.MailboxAllow, "mailbox_deny": eff.MailboxDeny,
			"max_body_chars": one(strconv.Itoa(eff.MaxBodyChars)), "move_targets": eff.MoveTargets, "label_scope": eff.LabelScope,
			"attachments_dir": one(eff.AttachmentsDir), "attach_dirs": eff.InputDirs(),
			"interactive_only": one(strconv.FormatBool(eff.InteractiveOnly)), "dry_run": one(strconv.FormatBool(eff.DryRun)),
		}
		if s := eff.Send; s != nil {
			m["send"] = one("yes")
			m["send.recipients_allow"] = s.RecipientsAllow
			m["send.max_per_day"] = one(strconv.Itoa(s.MaxPerDay))
			m["send.require_draft"] = one(strconv.FormatBool(s.RequireDraft))
			m["send.attachments"] = one(strconv.FormatBool(s.Attachments))
		}
		for acct, caps := range eff.AccountCaps {
			m["account."+acct+".capabilities"] = caps.List()
		}
		out["profile "+name] = m
	}
	for _, name := range cfg.AccountNames() {
		acct := cfg.Accounts[name]
		out["account "+name] = map[string][]string{"bridge_user": one(acct.BridgeUser), "addresses": acct.Senders()}
	}
	out["bridge"] = map[string][]string{"imap": one(cfg.Bridge.IMAP), "smtp": one(cfg.Bridge.SMTP), "certificate": one(cfg.Bridge.CertSHA256)}
	return out
}

// Effects.
const (
	effectWidens  = "widens"
	effectNarrows = "narrows"
	effectChanges = "changes"
)

type proposalChange struct {
	// Where is the profile, account or Bridge section the setting belongs to.
	Where   string `json:"where"`
	Setting string `json:"setting"`
	Before  string `json:"before"`
	After   string `json:"after"`
	// Effect is widens, narrows or changes: whether the change gives more
	// access, less, or cannot be said to do either.
	Effect string `json:"effect"`
}

func setOf(l []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range l {
		m[s] = true
	}
	return m
}

func subset(a, b []string) bool {
	in := setOf(b)
	for _, s := range a {
		if !in[s] {
			return false
		}
	}
	return true
}

// grows judges a list where more entries mean more access.
func grows(before, after []string) string {
	switch {
	case subset(after, before):
		return effectNarrows
	case subset(before, after):
		return effectWidens
	}
	return effectChanges
}

// scoped judges a list where an empty one means "no limit".
func scoped(before, after []string) string {
	switch {
	case len(after) == 0:
		return effectWidens
	case len(before) == 0:
		return effectNarrows
	}
	return grows(before, after)
}

func flip(effect string) string {
	switch effect {
	case effectWidens:
		return effectNarrows
	case effectNarrows:
		return effectWidens
	}
	return effect
}

func first(l []string) string {
	if len(l) == 0 {
		return ""
	}
	return l[0]
}

// effectOf says what a change to one setting does to access. When in doubt
// it answers "changes", which the review shows as something to read.
func effectOf(setting string, before, after []string) string {
	num := func(l []string) int { n, _ := strconv.Atoi(first(l)); return n }
	on := func(l []string) bool { return first(l) == "true" }
	switch {
	case setting == "exists", setting == "send":
		if len(after) > 0 {
			return effectWidens
		}
		return effectNarrows
	case setting == "capabilities", setting == "accounts", setting == "addresses", setting == "send.recipients_allow",
		setting == "attach_dirs", strings.HasSuffix(setting, ".capabilities"):
		return grows(before, after)
	case setting == "mailbox_deny":
		return flip(grows(before, after))
	case setting == "mailbox_allow", setting == "move_targets", setting == "label_scope":
		return scoped(before, after)
	case setting == "max_body_chars":
		if num(after) > num(before) {
			return effectWidens
		}
		return effectNarrows
	case setting == "send.max_per_day":
		switch {
		case num(after) == 0, num(before) != 0 && num(after) > num(before):
			return effectWidens
		}
		return effectNarrows
	case setting == "interactive_only", setting == "dry_run", setting == "send.require_draft":
		if on(before) && !on(after) {
			return effectWidens
		}
		return effectNarrows
	case setting == "send.attachments":
		if on(after) {
			return effectWidens
		}
		return effectNarrows
	case setting == "attachments_dir" && len(before) == 0:
		return effectWidens
	}
	return effectChanges
}

func rank(setting string) int {
	for i, s := range settingOrder {
		if s == setting {
			return i
		}
	}
	return len(settingOrder)
}

func shown(setting string, l []string) string {
	if len(l) == 0 {
		switch setting {
		case "mailbox_allow", "move_targets", "label_scope":
			return "any"
		}
		return "-"
	}
	return strings.Join(l, ", ")
}

// diff lists every setting that differs between two configurations.
func diff(before, after snapshot) []proposalChange {
	places := map[string]bool{}
	for w := range before {
		places[w] = true
	}
	for w := range after {
		places[w] = true
	}
	var order []string
	for w := range places {
		order = append(order, w)
	}
	sort.Strings(order)
	var out []proposalChange
	for _, where := range order {
		b, a := before[where], after[where]
		// A profile that appears or disappears is one line, not one per setting.
		if strings.HasPrefix(where, "profile ") && (b == nil) != (a == nil) {
			if a == nil {
				out = append(out, proposalChange{Where: where, Setting: "profile", Before: "exists", After: "deleted", Effect: effectNarrows})
				continue
			}
			out = append(out, proposalChange{Where: where, Setting: "profile", Before: "-", After: "new", Effect: effectWidens})
		}
		keys := map[string]bool{}
		for k := range b {
			keys[k] = true
		}
		for k := range a {
			keys[k] = true
		}
		var list []string
		for k := range keys {
			if k != "exists" {
				list = append(list, k)
			}
		}
		sort.Slice(list, func(i, j int) bool {
			if ri, rj := rank(list[i]), rank(list[j]); ri != rj {
				return ri < rj
			}
			return list[i] < list[j]
		})
		created := b == nil && a != nil
		for _, k := range list {
			same := strings.Join(b[k], "\x00") == strings.Join(a[k], "\x00")
			switch {
			case strings.HasPrefix(k, "send.") && len(a["send"]) == 0:
				continue // the table is going: one line for it says so
			case created && k == "attach_dirs":
				// Always part of the picture of a new profile.
			case created && first(a[k]) == "false":
				continue // a switch that is off is not news
			case same:
				continue
			}
			out = append(out, proposalChange{Where: where, Setting: k, Before: shown(k, b[k]), After: shown(k, a[k]), Effect: effectOf(k, b[k], a[k])})
		}
	}
	return out
}

// --- reviewing --------------------------------------------------------------------

type proposalView struct {
	ID      string `json:"id"`
	Created string `json:"created"`
	Expires string `json:"expires"`
	By      string `json:"by"`
	Parent  string `json:"parent"`
	// Request is what was asked for; Reason is why, in the asker's words.
	Request string `json:"request"`
	Reason  string `json:"reason"`
	// Valid is false when the request cannot be applied to the configuration
	// as it is now; Problem says why.
	Valid   bool             `json:"valid"`
	Problem string           `json:"problem,omitempty"`
	Widens  int              `json:"widens"`
	Changes []proposalChange `json:"changes"`
	// DiffHidden is true when the changes are not shown to this caller: an
	// agent sees the computed diff only for the profile it runs under. The
	// user sees all of it in `pmx proposal approve`.
	DiffHidden bool `json:"diff_hidden,omitempty"`
	// Approve is the command the user runs at a terminal to apply it.
	Approve   string   `json:"approve"`
	Untrusted []string `json:"untrusted_fields"`
}

func (v proposalView) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Proposal %s, asked by profile %q (%s) on %s UTC.\n", v.ID, v.By, dash(v.Parent),
		strings.Replace(strings.TrimSuffix(v.Created, "Z"), "T", " ", 1))
	fmt.Fprintf(w, "Request: %s\n", v.Request)
	if v.DiffHidden {
		fmt.Fprintln(w, "\nWhat this would change is not shown here: it concerns settings outside the profile you are running under.\nThe user sees the full before-and-after when they run the approve command.")
	} else {
		renderChanges(w, v.Changes, v.Widens)
	}
	if !v.Valid {
		fmt.Fprintf(w, "\nThis cannot be applied as things stand: %s\n", v.Problem)
	}
	if v.Reason != "" {
		fmt.Fprintf(w, "\nReason given by whoever asked (their words, not checked): %s\n", v.Reason)
	}
	fmt.Fprintf(w, "\nNothing has been changed. To apply it, the user runs in a terminal:\n  %s\nTo discard it: pmx proposal reject %s\n", v.Approve, v.ID)
}

// renderChanges prints a diff with what widens access first.
func renderChanges(w io.Writer, changes []proposalChange, widens int) {
	if len(changes) == 0 {
		fmt.Fprintln(w, "\nIt would change nothing.")
		return
	}
	print := func(title string, want func(c proposalChange) bool) {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		n := 0
		for _, c := range changes {
			if !want(c) {
				continue
			}
			if n == 0 {
				fmt.Fprintf(w, "\n%s\n", title)
			}
			n++
			fmt.Fprintf(tw, "  %s\t%s\t%s\t->\t%s\n", c.Where, c.Setting, c.Before, c.After)
		}
		tw.Flush()
	}
	if widens > 0 {
		print(fmt.Sprintf("WIDENS ACCESS (%d):", widens), func(c proposalChange) bool { return c.Effect == effectWidens })
	}
	print("Changes, to be read (pmx cannot say whether they widen access):", func(c proposalChange) bool { return c.Effect == effectChanges })
	print("Narrows access:", func(c proposalChange) bool { return c.Effect == effectNarrows })
	if widens == 0 {
		fmt.Fprintln(w, "\nNothing here is known to widen access.")
	}
}

// previewHash stands in for a new access code while a proposal is only
// being looked at.
func previewHash() string {
	h, _ := config.HashSecret("preview", config.HashParams{MemoryKiB: 64, Time: 1, Threads: 1})
	return h
}

// review applies a proposal to a copy of the configuration and reports what
// would change. A proposal that cannot be applied is reported, not refused.
func (a *app) review(cfg *config.Config, p *proposal, in applied) (proposalView, *config.Config) {
	v := proposalView{
		ID: p.ID, Created: p.Created, By: p.By, Parent: p.Parent, Request: p.request(), Reason: mail.OneLine(p.Reason),
		Changes: []proposalChange{}, Approve: "pmx proposal approve " + p.ID, Untrusted: []string{"reason", "parent"},
	}
	if t, err := time.Parse(time.RFC3339, p.Created); err == nil {
		v.Expires = t.Add(proposalTTL).UTC().Format(time.RFC3339)
	}
	next, err := cloneConfig(cfg)
	if err == nil {
		err = p.apply(next, in)
	}
	if err == nil {
		err = next.Validate()
	}
	if err != nil {
		v.Problem = strings.TrimPrefix(err.Error(), "invalid config: ")
		return v, nil
	}
	v.Valid = true
	v.Changes = append(v.Changes, diff(snap(cfg), snap(next))...)
	if p.Kind == kindProfile && p.RotateCode && !p.Create {
		v.Changes = append(v.Changes, proposalChange{Where: "profile " + p.Target, Setting: "access_code", Before: "current code",
			After: "a new code; the old one stops working", Effect: effectChanges})
	}
	if p.Kind == kindProfile && p.Create {
		v.Changes = append(v.Changes, proposalChange{Where: "profile " + p.Target, Setting: "access_code", Before: "-",
			After: "a new code, shown only to the user on approval", Effect: effectChanges})
	}
	for _, c := range v.Changes {
		if c.Effect == effectWidens {
			v.Widens++
		}
	}
	return v, next
}

// own reports whether a proposal only concerns the profile the caller runs
// under, so that the caller may see what it does.
//
// A change to the caller's own profile that names another profile or an
// account does not count. `extends` would put the new parent's capabilities,
// scopes and recipients into the "after" column, and whether `extends` or an
// account name is accepted says whether it exists. Such a proposal is
// handled like one about somebody else's settings: only its form is checked,
// and the user sees what it does.
func (p *proposal) own(viewer string) bool {
	if p.Kind != kindProfile || p.Target != viewer || p.Create || p.Extends != nil || p.Accounts != nil {
		return false
	}
	names := func(key string) bool {
		return key == "extends" || key == "accounts" || key == "default_account" || strings.HasPrefix(key, "account.")
	}
	for _, kv := range p.Set {
		if names(strings.TrimSpace(kv.Key)) {
			return false
		}
	}
	for _, k := range p.Unset {
		if names(strings.TrimSpace(k)) {
			return false
		}
	}
	return true
}

// visible cuts a review down to what a caller who is not the admin may see
// (DESIGN.md §7.6.1). The diff's "before" column is real configuration, and
// anyone may propose anything, so a full diff for any target would let any
// agent read any profile, hidden mailbox names included. An agent therefore
// sees the diff only for its own profile, and only that profile's lines. For
// everything else it sees the request it made and nothing computed from the
// configuration, not even whether the request is valid.
func visible(v proposalView, p *proposal, viewer string) proposalView {
	if !p.own(viewer) {
		v.Changes, v.Widens, v.Valid, v.Problem, v.DiffHidden = []proposalChange{}, 0, true, "", true
		return v
	}
	kept := []proposalChange{}
	v.Widens = 0
	for _, c := range v.Changes {
		if c.Where != "profile "+viewer {
			continue // a child profile the change ripples into is someone else's
		}
		// The names of mailboxes a profile must not see are what it must
		// not learn, wherever they are set: on the profile itself or on a
		// parent it inherits them from. The agent is told that the setting
		// changes and in which direction, never what it holds.
		if c.Setting == "mailbox_deny" || c.Setting == "mailbox_allow" {
			c.Before, c.After = notShown, notShown
		}
		kept = append(kept, c)
		if c.Effect == effectWidens {
			v.Widens++
		}
	}
	v.Changes = kept
	return v
}

// notShown stands in for a value an agent may not read.
const notShown = "(not shown)"

// wellFormed checks a request for another profile, an account or Bridge
// without looking at the real configuration, so that the answer cannot be
// used to find out what exists: unknown settings, bad values and unknown
// capabilities are refused, and everything else waits for the user's review.
func (p *proposal) wellFormed() error {
	scratch := config.Builtin()
	capsOK := func(list []string) error {
		for _, c := range list {
			name := strings.TrimLeft(c, "+-")
			known := name == config.CapAll
			for _, k := range config.AllCapabilities {
				known = known || k == name
			}
			if !known {
				return fmt.Errorf("unknown capability %q", name)
			}
		}
		return nil
	}
	switch p.Kind {
	case kindProfile:
		if p.Allow != nil {
			if err := capsOK(*p.Allow); err != nil {
				return err
			}
			if _, err := mergeAllow(nil, *p.Allow); err != nil {
				return err
			}
		}
		for _, kv := range p.Set {
			if kv.Key == "allow" || strings.HasSuffix(kv.Key, ".allow") {
				if err := capsOK(splitList(kv.Value)); err != nil {
					return err
				}
			}
		}
		// Apply to a stand-in, which checks the keys and values and nothing else.
		stand := *p
		stand.Create, stand.Delete, stand.RotateCode, stand.Target, stand.Allow = true, false, false, "stand-in", nil
		return stand.apply(scratch, applied{codeHash: previewHash()})
	case kindAccount:
		return nil // the addresses were checked when the command was read
	case kindBridge:
		if err := p.apply(scratch, applied{fingerprint: strings.Repeat("0", 64)}); err != nil {
			return err
		}
		return scratch.Validate()
	}
	return fmt.Errorf("unknown kind of proposal %q", p.Kind)
}

// --- commands ------------------------------------------------------------------------

// submit checks and stores a proposal and answers with its review.
func (a *app) submit(p *proposal) error {
	s, err := a.resolve()
	if err != nil {
		return err
	}
	if !s.initialized {
		return notInitialized()
	}
	p.Reason = strings.TrimSpace(p.Reason)
	if p.Reason == "" {
		return usagef("say why with --reason \"…\": the user reads it when deciding")
	}
	if len(p.Reason) > 500 {
		return usagef("--reason is %d characters; keep it under 500", len(p.Reason))
	}
	waiting, err := a.pending()
	if err != nil {
		return err
	}
	if len(waiting) >= maxPending {
		return usagef("%d proposals are already waiting; the user should approve or reject some first (`pmx proposal ls`)", len(waiting))
	}
	if p.ID, err = newProposalID(); err != nil {
		return internal(err)
	}
	p.Created, p.By = a.env.Now().UTC().Format(time.RFC3339), s.res.Profile.Name
	in := applied{codeHash: previewHash(), fingerprint: "the certificate Bridge presents when the user approves"}
	view, _ := a.review(s.cfg, p, in)
	if p.own(p.By) {
		// The caller's own profile: it may know what this does, so say so now.
		if !view.Valid {
			return usagef("this cannot be proposed: %s", view.Problem).WithHint("nothing was recorded")
		}
		if len(view.Changes) == 0 {
			return usagef("this would change nothing, so there is nothing to propose")
		}
	} else if err := p.wellFormed(); err != nil {
		return usagef("this cannot be proposed: %s", strings.TrimPrefix(err.Error(), "invalid config: ")).WithHint("nothing was recorded")
	}
	view = visible(view, p, p.By)
	a.auditWarn(audit.Entry{Event: audit.EventProposal, Profile: p.By, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
		Command: a.command, Result: "created", Detail: p.ID + ": " + view.Request})
	// The audit entry also fills in who started pmx; keep that with the proposal.
	p.Parent = audit.Parent()
	view.Parent = p.Parent
	if err := a.saveProposal(p); err != nil {
		return err
	}
	return a.emit(view)
}

func pickAddr(proposed, current string) string {
	if proposed != "" {
		return proposed
	}
	return current
}

func (a *app) cmdPropose() *cobra.Command {
	var reason string
	// profile
	var (
		create, del, rotate bool
		extends             string
		allow, accounts     []string
		set, unset          []string
	)
	profile := &cobra.Command{
		Use:   "profile <name>",
		Short: "Ask for a profile to be created, changed or deleted; the user approves",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := cmd.Flags().Changed
			if !config.ValidName(args[0]) {
				return usagef("profile name %q: use lowercase letters, digits, - and _", args[0])
			}
			p := &proposal{Kind: kindProfile, Target: args[0], Reason: reason, Create: create, Delete: del, RotateCode: rotate, Unset: unset}
			if changed("extends") {
				p.Extends = &extends
			}
			if changed("allow") {
				p.Allow = &allow
			}
			if changed("accounts") {
				p.Accounts = &accounts
			}
			for _, kv := range set {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return usagef("--set takes key=value, not %q", kv)
				}
				p.Set = append(p.Set, keyValue{Key: strings.TrimSpace(k), Value: v})
			}
			others := p.Extends != nil || p.Allow != nil || p.Accounts != nil || len(p.Set) > 0 || len(p.Unset) > 0 || rotate || create
			switch {
			case del && others:
				return usagef("--delete goes alone")
			case create && rotate:
				return usagef("a new profile gets a new access code anyway; leave --rotate-code out")
			case !del && !others:
				return usagef("say what to change: --allow, --accounts, --extends, --set, --unset, --rotate-code, --create or --delete")
			}
			return a.submit(p)
		},
	}
	pf := profile.Flags()
	pf.BoolVar(&create, "create", false, "the profile is new")
	pf.BoolVar(&del, "delete", false, "delete the profile")
	pf.BoolVar(&rotate, "rotate-code", false, "replace the profile's access code")
	pf.StringVar(&extends, "extends", "", "parent profile to inherit from")
	pf.StringSliceVar(&allow, "allow", nil, "capabilities: a plain list replaces the parent's, +cap and -cap edit it")
	pf.StringSliceVar(&accounts, "accounts", nil, "accounts the profile may use")
	pf.StringArrayVar(&set, "set", nil, "key=value for any other profile setting; lists are comma separated. Repeat the flag")
	pf.StringArrayVar(&unset, "unset", nil, "a profile setting to remove, so that it is inherited or default again. Repeat the flag")

	var addresses []string
	account := &cobra.Command{
		Use:   "account <name>",
		Short: "Ask for an account's sender addresses to be set; the user approves",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("addresses") {
				return usagef("say which addresses: --addresses a@example.org,b@example.org (empty to clear)")
			}
			for _, addr := range addresses {
				if !config.ValidAddress(addr) {
					return usagef("%q is not an email address", addr)
				}
			}
			l := append([]string{}, addresses...)
			return a.submit(&proposal{Kind: kindAccount, Target: args[0], Reason: reason, Addresses: &l})
		},
	}
	account.Flags().StringSliceVar(&addresses, "addresses", nil, "the account's other sender addresses; the list replaces the old one")

	var (
		imapAddr, smtpAddr string
		pin                bool
	)
	bridgeCmd := &cobra.Command{
		Use:   "bridge",
		Short: "Ask for the Bridge addresses or the pinned certificate to be changed; the user approves",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if imapAddr == "" && smtpAddr == "" && !pin {
				return usagef("say what to change: --imap, --smtp or --pin")
			}
			return a.submit(&proposal{Kind: kindBridge, Reason: reason, IMAP: imapAddr, SMTP: smtpAddr, Pin: pin})
		},
	}
	bf := bridgeCmd.Flags()
	bf.StringVar(&imapAddr, "imap", "", "Bridge's IMAP address, host:port on this machine")
	bf.StringVar(&smtpAddr, "smtp", "", "Bridge's SMTP address, host:port on this machine")
	bf.BoolVar(&pin, "pin", false, "pin the certificate Bridge presents at the moment the user approves")

	for _, c := range []*cobra.Command{profile, account, bridgeCmd} {
		c.Flags().StringVar(&reason, "reason", "", "why the change is wanted; the user reads this when deciding (required)")
	}
	return group("propose", "Ask for a configuration change; nothing changes until the user approves it", profile, account, bridgeCmd)
}

type proposalRow struct {
	ID      string `json:"id"`
	Created string `json:"created"`
	By      string `json:"by"`
	Request string `json:"request"`
	Valid   bool   `json:"valid"`
	Widens  int    `json:"widens"`
	Changes int    `json:"changes"`
	// DiffHidden: valid, widens and changes say nothing for this caller.
	DiffHidden bool `json:"diff_hidden"`
}

type proposalList struct {
	Proposals []proposalRow `json:"proposals"`
}

func (l proposalList) RenderText(w io.Writer) {
	if len(l.Proposals) == 0 {
		fmt.Fprintln(w, "No proposals are waiting.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tASKED\tBY\tWIDENS\tREQUEST")
	for _, p := range l.Proposals {
		widens := strconv.Itoa(p.Widens)
		switch {
		case p.DiffHidden:
			widens = "?"
		case !p.Valid:
			widens = "invalid"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.ID, strings.Replace(strings.TrimSuffix(p.Created, "Z"), "T", " ", 1), p.By, widens, clip(p.Request, 80))
	}
	tw.Flush()
	fmt.Fprintln(w, "\n`pmx proposal show <id>` shows what one would change. `pmx proposal approve <id>` applies it (terminal and passphrase).")
}

type approvedResult struct {
	Proposal string           `json:"proposal"`
	Applied  bool             `json:"applied"`
	Request  string           `json:"request"`
	Changes  []proposalChange `json:"changes"`
	// Profile and AccessCode are set when the proposal made a new code.
	Profile    string `json:"profile,omitempty"`
	AccessCode string `json:"access_code,omitempty"`
	Note       string `json:"note,omitempty"`
}

func (r approvedResult) RenderText(w io.Writer) {
	if !r.Applied {
		fmt.Fprintf(w, "Nothing was changed. Proposal %s is still waiting; `pmx proposal reject %s` discards it.\n", r.Proposal, r.Proposal)
		return
	}
	fmt.Fprintf(w, "Applied proposal %s: %s\n", r.Proposal, r.Request)
	if r.AccessCode != "" {
		fmt.Fprintf(w, "\nProfile %q has a new access code:\n\n  Access code: %s\n\n%s\n", r.Profile, r.AccessCode, r.Note)
	}
}

type rejectedResult struct {
	Proposal string `json:"proposal"`
	Rejected bool   `json:"rejected"`
	Request  string `json:"request"`
}

func (r rejectedResult) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Proposal %s discarded: %s\nNothing was changed.\n", r.Proposal, r.Request)
}

func (a *app) cmdProposal() *cobra.Command {
	preview := func() applied {
		return applied{codeHash: previewHash(), fingerprint: "the certificate Bridge presents when the user approves"}
	}
	ls := &cobra.Command{
		Use: "ls", Short: "List the configuration changes waiting for the user's approval", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			waiting, err := a.pending()
			if err != nil {
				return err
			}
			out := proposalList{Proposals: []proposalRow{}}
			for _, p := range waiting {
				v, _ := a.review(s.cfg, p, preview())
				v = visible(v, p, s.res.Profile.Name)
				out.Proposals = append(out.Proposals, proposalRow{ID: p.ID, Created: p.Created, By: p.By, Request: v.Request,
					Valid: v.Valid, Widens: v.Widens, Changes: len(v.Changes), DiffHidden: v.DiffHidden})
			}
			return a.emit(out)
		},
	}
	show := &cobra.Command{
		Use: "show <id>", Short: "Show what a proposal would change", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			p, err := a.loadProposal(args[0])
			if err != nil {
				return err
			}
			v, _ := a.review(s.cfg, p, preview())
			return a.emit(visible(v, p, s.res.Profile.Name))
		},
	}
	reject := &cobra.Command{
		Use: "reject <id>", Short: "Discard a proposal; nothing is changed", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			p, err := a.loadProposal(args[0])
			if err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(a.proposalsDir(), p.ID+".json")); err != nil {
				return internal(err)
			}
			a.auditWarn(audit.Entry{Event: audit.EventProposal, Profile: s.res.Profile.Name, ProfileSource: s.res.ProfileSource,
				CodeSource: s.res.CodeSource, Command: a.command, Result: "rejected", Detail: p.ID + ": " + p.request()})
			return a.emit(rejectedResult{Proposal: p.ID, Rejected: true, Request: p.request()})
		},
	}
	approve := &cobra.Command{
		Use: "approve <id>", Short: "Review a proposal and apply it (admin)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return a.approve(args[0]) },
	}
	return group("proposal", "Configuration changes an agent asked for: list, show, approve, reject", ls, show, approve, reject)
}

// approve takes the admin passphrase, shows the owner what a proposal does
// to the configuration as it is now, and applies exactly that on their yes.
func (a *app) approve(id string) error {
	// The passphrase comes first. The review below shows the configuration
	// as it really is, hidden mailbox names included, and a terminal alone
	// proves nothing about who is looking: a program can give itself one.
	// Nothing about the proposal, not even whether it exists, is said before.
	if a.env.Prompter.Interactive() {
		// Typing the passphrase must not feel like saying yes.
		fmt.Fprintln(a.env.Stderr, "The passphrase only unlocks the review. It approves nothing: you will see the changes and be asked before anything is applied.")
	}
	if err := a.admin(); err != nil {
		return err
	}
	// Read once: what is reviewed below is what is applied.
	p, err := a.loadProposal(id)
	if err != nil {
		return err
	}
	cfg, initialized, err := a.loadConfig()
	if err != nil {
		return err
	}
	if !initialized {
		return notInitialized()
	}
	var in applied
	code := ""
	if p.Kind == kindProfile && (p.Create || p.RotateCode) {
		if code, in.codeHash, err = a.newCode(); err != nil {
			return internal(err)
		}
	}
	if p.Pin {
		if in.fingerprint, err = bridge.FetchCertFingerprint(pickAddr(p.IMAP, cfg.Bridge.IMAP), bridge.DefaultTimeout); err != nil {
			return bridgeError(err)
		}
	}
	view, next := a.review(cfg, p, in)
	w := a.env.Stderr
	fmt.Fprintf(w, "\nProposal %s, asked by profile %q (%s) on %s UTC.\nRequest: %s\n", view.ID, view.By, dash(view.Parent),
		strings.Replace(strings.TrimSuffix(view.Created, "Z"), "T", " ", 1), view.Request)
	if !view.Valid {
		return output.Errorf(output.ExitUsage, output.CodeConfigInvalid, "proposal %s cannot be applied to the configuration as it is now: %s", id, view.Problem).
			WithHint("nothing was changed; `pmx proposal reject %s` discards it", id)
	}
	if len(view.Changes) == 0 {
		return usagef("proposal %s would change nothing now", id).WithHint("`pmx proposal reject %s` discards it", id)
	}
	renderChanges(w, view.Changes, view.Widens)
	if view.Reason != "" {
		fmt.Fprintf(w, "\nReason given by whoever asked (their words, not checked): %s\n", view.Reason)
	}
	fmt.Fprintln(w)
	answer, err := a.env.Prompter.Line("Apply exactly this? [y/N]: ")
	if err != nil {
		return internal(err)
	}
	res := approvedResult{Proposal: p.ID, Request: view.Request, Changes: view.Changes}
	if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
		a.auditWarn(audit.Entry{Event: audit.EventProposal, Command: a.command, Result: "declined", Detail: p.ID + ": " + view.Request})
		return a.emit(res)
	}
	if err := a.save(next); err != nil {
		return err
	}
	os.Remove(filepath.Join(a.proposalsDir(), p.ID+".json"))
	a.auditWarn(audit.Entry{Event: audit.EventProposal, Command: a.command, Result: "approved", Detail: p.ID + ": " + view.Request})
	res.Applied = true
	if code != "" {
		res.Profile, res.AccessCode, res.Note = p.Target, code, codeNote
	}
	return a.emit(res)
}
