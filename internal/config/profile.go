package config

import (
	"path"
	"sort"
	"strings"
)

// Capabilities (DESIGN.md §7.2).
const (
	CapMailRead        = "mail.read"
	CapAttachmentList  = "attachment.list"
	CapAttachmentSave  = "attachment.save"
	CapFlag            = "flag"
	CapLabelApply      = "label.apply"
	CapMove            = "move"
	CapFolderManage    = "folder.manage"
	CapLabelManage     = "label.manage"
	CapDraft           = "draft"
	CapSend            = "send"
	CapSendDirect      = "send.direct"
	CapTrash           = "trash"
	CapDeletePermanent = "delete.permanent"
	CapAll             = "*"
)

// AllCapabilities lists every real capability (not the "*" wildcard).
var AllCapabilities = []string{
	CapMailRead, CapAttachmentList, CapAttachmentSave, CapFlag, CapLabelApply, CapMove,
	CapFolderManage, CapLabelManage, CapDraft, CapSend, CapSendDirect, CapTrash, CapDeletePermanent,
}

func knownCap(c string) bool { return contains(AllCapabilities, c) }

// CapSet is a set of granted capabilities, always fully expanded (no "*").
type CapSet map[string]bool

// Has reports whether cap is granted.
func (s CapSet) Has(cap string) bool { return s[cap] }

// List returns the granted capabilities in the canonical order.
func (s CapSet) List() []string {
	out := []string{}
	for _, c := range AllCapabilities {
		if s[c] {
			out = append(out, c)
		}
	}
	return out
}

// applyAllow applies one allow list to a parent set.
// A plain list replaces the parent's; a list of "+cap"/"-cap" edits it.
func applyAllow(profile string, parent CapSet, allow []string) (CapSet, error) {
	edits, plain := 0, 0
	for _, a := range allow {
		if strings.HasPrefix(a, "+") || strings.HasPrefix(a, "-") {
			edits++
		} else {
			plain++
		}
	}
	if edits > 0 && plain > 0 {
		return nil, invalid("profile %q: allow mixes plain capabilities with +/- edits", profile)
	}
	out := CapSet{}
	if edits > 0 {
		for c := range parent {
			out[c] = true
		}
	}
	for _, a := range allow {
		add := true
		name := a
		if edits > 0 {
			add = a[0] == '+'
			name = a[1:]
		}
		var caps []string
		switch {
		case name == CapAll:
			caps = AllCapabilities
		case knownCap(name):
			caps = []string{name}
		default:
			return nil, invalid("profile %q: unknown capability %q", profile, name)
		}
		for _, c := range caps {
			if add {
				out[c] = true
			} else {
				delete(out, c)
			}
		}
	}
	return out, nil
}

// Effective is a profile with inheritance applied.
type Effective struct {
	Name           string
	Caps           CapSet
	AccountCaps    map[string]CapSet // per-account replacement of Caps
	Accounts       []string
	DefaultAccount string
	MailboxAllow   []string
	MailboxDeny    []string
	MaxBodyChars   int
	MoveTargets    []string
	LabelScope     []string
	AttachmentsDir string
	// AttachDirs are the directories --attach and --body-file may read
	// from. AttachDirsSet is false when no profile in the chain set them,
	// which means the working directory (DESIGN.md §7.2).
	AttachDirs      []string
	AttachDirsSet   bool
	InteractiveOnly bool
	DryRun          bool
	Send            *Send
	CodeHash        string // this profile's own hash; never inherited
}

// Effective resolves a profile through its extends chain.
func (c *Config) Effective(name string) (*Effective, error) {
	var chain []string
	seen := map[string]bool{}
	for n := name; n != ""; n = c.Profiles[n].Extends {
		if seen[n] {
			return nil, invalid("profile %q: extends forms a cycle", name)
		}
		seen[n] = true
		p, ok := c.Profiles[n]
		if !ok || p == nil {
			if n == name {
				return nil, invalid("profile %q does not exist", name)
			}
			return nil, invalid("profile %q extends unknown profile %q", chain[len(chain)-1], n)
		}
		chain = append(chain, n)
	}

	eff := &Effective{Name: name, Caps: CapSet{}, AccountCaps: map[string]CapSet{}, MaxBodyChars: DefaultMaxBodyChars}
	for i := len(chain) - 1; i >= 0; i-- { // root first
		p := c.Profiles[chain[i]]
		if p.Allow != nil {
			caps, err := applyAllow(chain[i], eff.Caps, *p.Allow)
			if err != nil {
				return nil, err
			}
			eff.Caps = caps
		}
		for acct, ov := range p.Account {
			caps, err := applyAllow(chain[i], eff.Caps, ov.Allow)
			if err != nil {
				return nil, err
			}
			eff.AccountCaps[acct] = caps
		}
		if p.Accounts != nil {
			eff.Accounts = append([]string{}, *p.Accounts...)
			eff.DefaultAccount = "" // a new account list resets the inherited default
		}
		if p.DefaultAccount != "" {
			eff.DefaultAccount = p.DefaultAccount
		}
		if p.MailboxAllow != nil {
			eff.MailboxAllow = *p.MailboxAllow
		}
		if p.MailboxDeny != nil {
			eff.MailboxDeny = *p.MailboxDeny
		}
		if p.MaxBodyChars != nil {
			eff.MaxBodyChars = *p.MaxBodyChars
		}
		if p.MoveTargets != nil {
			eff.MoveTargets = *p.MoveTargets
		}
		if p.LabelScope != nil {
			eff.LabelScope = *p.LabelScope
		}
		if p.AttachmentsDir != "" {
			eff.AttachmentsDir = p.AttachmentsDir
		}
		if p.AttachDirs != nil {
			eff.AttachDirs, eff.AttachDirsSet = append([]string{}, *p.AttachDirs...), true
		}
		if p.InteractiveOnly != nil {
			eff.InteractiveOnly = *p.InteractiveOnly
		}
		if p.DryRun != nil {
			eff.DryRun = *p.DryRun
		}
		if p.Send != nil {
			s := *p.Send
			eff.Send = &s
		}
	}
	eff.CodeHash = c.Profiles[name].CodeHash
	sort.Strings(eff.Accounts)
	if eff.DefaultAccount == "" && len(eff.Accounts) == 1 {
		eff.DefaultAccount = eff.Accounts[0]
	}
	return eff, nil
}

// Allows reports whether the profile grants cap on the given account.
// An empty account asks about the profile's general allow list.
func (e *Effective) Allows(account, cap string) bool {
	if account != "" {
		if !contains(e.Accounts, account) {
			return false
		}
		if s, ok := e.AccountCaps[account]; ok {
			return s.Has(cap)
		}
	}
	return e.Caps.Has(cap)
}

// AllowsAnywhere reports whether cap is granted generally or on any account.
func (e *Effective) AllowsAnywhere(cap string) bool {
	if len(e.Accounts) == 0 {
		return e.Caps.Has(cap)
	}
	for _, a := range e.Accounts {
		if e.Allows(a, cap) {
			return true
		}
	}
	return false
}

// MailboxVisible applies mailbox_allow and mailbox_deny to an IMAP mailbox
// path. Hidden mailboxes are filtered everywhere, so the profile never learns
// they exist.
func (e *Effective) MailboxVisible(mailbox string) bool {
	if len(e.MailboxAllow) > 0 && !matchAny(e.MailboxAllow, mailbox) {
		return false
	}
	return !matchAny(e.MailboxDeny, mailbox)
}

// MailboxDenied reports whether mailbox_deny names this mailbox. A message
// that is in a denied mailbox is hidden wherever else it also appears, for
// example in All Mail or under a label.
func (e *Effective) MailboxDenied(mailbox string) bool { return matchAny(e.MailboxDeny, mailbox) }

// RecipientAllowed reports whether recipients_allow lets mail go to an
// address. Patterns are globs matched without regard to case, such as
// "*@example.org". An empty list allows no one: sending to anyone at all
// takes an explicit "*".
func (s *Send) RecipientAllowed(addr string) bool {
	addr = strings.ToLower(strings.TrimSpace(addr))
	for _, p := range s.RecipientsAllow {
		if ok, _ := path.Match(strings.ToLower(p), addr); ok {
			return true
		}
	}
	return false
}

// InputDirs returns the directories the profile may read files from, as
// written: "." stands for the working directory.
func (e *Effective) InputDirs() []string {
	if !e.AttachDirsSet {
		return []string{"."}
	}
	return e.AttachDirs
}

// MoveAllowed reports whether move_targets lets the profile move messages
// into a mailbox. No move_targets means any folder.
func (e *Effective) MoveAllowed(mailbox string) bool {
	if len(e.MoveTargets) == 0 {
		return true
	}
	for _, p := range e.MoveTargets {
		// Proton's UI writes "Inbox"; the IMAP name is INBOX.
		if p == mailbox || (strings.EqualFold(p, "INBOX") && mailbox == "INBOX") {
			return true
		}
	}
	return matchAny(e.MoveTargets, mailbox)
}

// LabelAllowed reports whether label_scope lets the profile use a label
// mailbox. No label_scope means any label.
func (e *Effective) LabelAllowed(mailbox string) bool {
	return len(e.LabelScope) == 0 || matchAny(e.LabelScope, mailbox)
}

// matchAny matches glob patterns. "*" does not cross "/"; a trailing "/**"
// matches the mailbox itself and everything below it.
func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if base, ok := strings.CutSuffix(p, "/**"); ok {
			if name == base || strings.HasPrefix(name, base+"/") {
				return true
			}
			continue
		}
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}
