package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/keychain"
	"github.com/Rightbracket/pmx/internal/output"
)

func auditAdmin(command string) audit.Entry {
	return audit.Entry{Event: audit.EventAdmin, Command: command, Result: "ok"}
}

// --- whoami ------------------------------------------------------------------

type whoami struct {
	Profile         string   `json:"profile"`
	ProfileSource   string   `json:"profile_source"`
	CodeSource      string   `json:"code_source"`
	Capabilities    []string `json:"capabilities"`
	Accounts        []string `json:"accounts"`
	DefaultAccount  string   `json:"default_account"`
	InteractiveOnly bool     `json:"interactive_only"`
	DryRun          bool     `json:"dry_run"`
	MaxBodyChars    int      `json:"max_body_chars"`
	// Limits are the profile's scopes: a capability in the list above only
	// reaches as far as these allow. Hidden mailboxes are not listed.
	Limits       whoamiLimits `json:"limits"`
	Format       string       `json:"format"`
	FormatSource string       `json:"format_source"`
	Initialized  bool         `json:"initialized"`
}

// whoamiLimits says how far the profile's capabilities reach. "any" stands
// for no limit, so that an empty list is never mistaken for one.
type whoamiLimits struct {
	MoveTargets    []string    `json:"move_targets"`
	LabelScope     []string    `json:"label_scope"`
	AttachDirs     []string    `json:"attach_dirs"`
	AttachmentsDir string      `json:"attachments_dir"`
	Send           *whoamiSend `json:"send,omitempty"`
}

type whoamiSend struct {
	RecipientsAllow []string `json:"recipients_allow"`
	MaxPerDay       int      `json:"max_per_day"`
	RequireDraft    bool     `json:"require_draft"`
	Attachments     bool     `json:"attachments"`
}

func limitsOf(p *config.Effective) whoamiLimits {
	anyOr := func(l []string) []string {
		if len(l) == 0 {
			return []string{"any"}
		}
		return l
	}
	l := whoamiLimits{
		MoveTargets: anyOr(p.MoveTargets), LabelScope: anyOr(p.LabelScope),
		AttachDirs: orEmpty(p.InputDirs()), AttachmentsDir: p.AttachmentsDir,
	}
	if p.Send != nil {
		l.Send = &whoamiSend{RecipientsAllow: orEmpty(p.Send.RecipientsAllow), MaxPerDay: p.Send.MaxPerDay,
			RequireDraft: p.Send.RequireDraft, Attachments: p.Send.Attachments}
	}
	return l
}

func (r whoami) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	code := "none needed"
	if r.CodeSource != config.SourceNone {
		code = "accepted (from " + r.CodeSource + ")"
	}
	fmt.Fprintf(tw, "Profile:\t%s (from %s)\n", r.Profile, r.ProfileSource)
	fmt.Fprintf(tw, "Access code:\t%s\n", code)
	fmt.Fprintf(tw, "Capabilities:\t%s\n", listOrDash(r.Capabilities))
	fmt.Fprintf(tw, "Accounts:\t%s\n", listOrDash(r.Accounts))
	if r.DefaultAccount != "" {
		fmt.Fprintf(tw, "Default account:\t%s\n", r.DefaultAccount)
	}
	if r.DryRun {
		fmt.Fprintf(tw, "Dry run:\tforced\n")
	}
	fmt.Fprintf(tw, "Max body chars:\t%d\n", r.MaxBodyChars)
	has := func(cap string) bool {
		for _, c := range r.Capabilities {
			if c == cap {
				return true
			}
		}
		return false
	}
	if has(config.CapMove) {
		fmt.Fprintf(tw, "Moves to:\t%s\n", strings.Join(r.Limits.MoveTargets, ", "))
	}
	if has(config.CapLabelApply) || has(config.CapLabelManage) {
		fmt.Fprintf(tw, "Labels:\t%s\n", strings.Join(r.Limits.LabelScope, ", "))
	}
	if has(config.CapAttachmentSave) {
		fmt.Fprintf(tw, "Saves files to:\t%s\n", dash(r.Limits.AttachmentsDir))
	}
	if has(config.CapDraft) || has(config.CapSendDirect) {
		from := "nowhere"
		if len(r.Limits.AttachDirs) > 0 {
			from = strings.Join(r.Limits.AttachDirs, ", ")
		}
		fmt.Fprintf(tw, "Reads files from:\t%s\n", from)
	}
	if has(config.CapSend) || has(config.CapSendDirect) {
		switch s := r.Limits.Send; {
		case s == nil:
			fmt.Fprintf(tw, "Sends to:\tnobody (the profile has no [send] table)\n")
		default:
			to := "nobody"
			if len(s.RecipientsAllow) > 0 {
				to = strings.Join(s.RecipientsAllow, ", ")
			}
			limit := "no daily limit"
			if s.MaxPerDay > 0 {
				limit = fmt.Sprintf("at most %d in 24 hours", s.MaxPerDay)
			}
			fmt.Fprintf(tw, "Sends to:\t%s; %s; drafts only: %v; attachments: %v\n", to, limit, s.RequireDraft, s.Attachments)
		}
	}
	fmt.Fprintf(tw, "Output format:\t%s (from %s)\n", r.Format, r.FormatSource)
	tw.Flush()
	if !r.Initialized {
		fmt.Fprintln(w, "\npmx is not initialized yet: run `pmx init` from a terminal.")
	}
}

func (a *app) cmdWhoami() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show the active profile, where it was selected from, and what it may do",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			format, formatSrc, _ := a.format()
			p := s.res.Profile
			caps := []string{}
			for _, c := range config.AllCapabilities {
				if p.AllowsAnywhere(c) {
					caps = append(caps, c)
				}
			}
			return a.emit(whoami{
				Profile: p.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
				Capabilities: caps, Accounts: orEmpty(p.Accounts), DefaultAccount: p.DefaultAccount,
				InteractiveOnly: p.InteractiveOnly, DryRun: p.DryRun, MaxBodyChars: p.MaxBodyChars, Limits: limitsOf(p),
				Format: string(format), FormatSource: formatSrc, Initialized: s.initialized,
			})
		},
	}
}

// --- mailbox ls --------------------------------------------------------------

type mailboxRow struct {
	Account  string  `json:"account"`
	Kind     string  `json:"kind"`
	Name     string  `json:"name"`
	Mailbox  string  `json:"mailbox"`
	Messages *uint32 `json:"messages,omitempty"`
	Unseen   *uint32 `json:"unseen,omitempty"`
}

type mailboxList struct {
	Mailboxes []mailboxRow `json:"mailboxes"`
	// Counts says how far to trust the numbers: "approximate" (STATUS, which
	// Bridge may serve stale) or "exact".
	Counts string `json:"counts,omitempty"`
}

func (l mailboxList) RenderText(w io.Writer) {
	if len(l.Mailboxes) == 0 {
		fmt.Fprintln(w, "No mailboxes.")
		return
	}
	multi := false
	for _, m := range l.Mailboxes {
		multi = multi || m.Account != l.Mailboxes[0].Account
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	head := []string{"KIND", "NAME"}
	if multi {
		head = append([]string{"ACCOUNT"}, head...)
	}
	if l.Counts != "" {
		head = append(head, "MESSAGES", "UNSEEN")
	}
	fmt.Fprintln(tw, strings.Join(head, "\t"))
	for _, m := range l.Mailboxes {
		cols := []string{m.Kind, m.Name}
		if multi {
			cols = append([]string{m.Account}, cols...)
		}
		if l.Counts != "" {
			cols = append(cols, fmt.Sprint(*m.Messages), fmt.Sprint(*m.Unseen))
		}
		fmt.Fprintln(tw, strings.Join(cols, "\t"))
	}
	tw.Flush()
	if l.Counts == "approximate" {
		fmt.Fprintln(w, "\nCounts are approximate (Bridge can report stale numbers). Use --exact for exact counts.")
	}
}

func (a *app) cmdMailbox() *cobra.Command {
	var (
		kind          string
		counts, exact bool
	)
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List system mailboxes, folders and labels",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch kind {
			case "", bridge.KindSystem, bridge.KindFolder, bridge.KindLabel:
			default:
				return usagef("--kind must be system, folder or label, not %q", kind)
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			accounts, err := a.accounts(s, config.CapMailRead, true)
			if err != nil {
				return err
			}
			out := mailboxList{Mailboxes: []mailboxRow{}}
			switch {
			case exact:
				out.Counts = "exact"
			case counts:
				out.Counts = "approximate"
			}
			for _, account := range accounts {
				rows, err := a.listMailboxes(s, account, kind, out.Counts)
				if err != nil {
					return err
				}
				out.Mailboxes = append(out.Mailboxes, rows...)
			}
			return a.emit(out)
		},
	}
	ls.Flags().StringVar(&kind, "kind", "", "only this kind: system, folder or label")
	ls.Flags().BoolVar(&counts, "counts", false, "add message and unseen counts (approximate)")
	ls.Flags().BoolVar(&exact, "exact", false, "add exact counts (slower: opens every mailbox read-only)")
	return group("mailbox", "Mailboxes: system, folders and labels", ls)
}

func (a *app) listMailboxes(s *session, account, kind, counts string) ([]mailboxRow, error) {
	sess, err := a.connect(s.cfg, account)
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	boxes, err := sess.List()
	if err != nil {
		return nil, bridgeError(err)
	}
	var rows []mailboxRow
	for _, b := range boxes {
		// Hidden mailboxes are dropped here so a profile never learns of them.
		if (kind != "" && b.Kind != kind) || !s.res.Profile.MailboxVisible(b.Path) {
			continue
		}
		row := mailboxRow{Account: account, Kind: b.Kind, Name: b.Name, Mailbox: b.Path}
		if counts != "" {
			count := sess.StatusCounts
			if counts == "exact" {
				count = sess.ExactCounts
			}
			c, err := count(b.Path)
			if err != nil {
				return nil, bridgeError(err)
			}
			row.Messages, row.Unseen = &c.Messages, &c.Unseen
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// --- doctor ------------------------------------------------------------------

const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "fail"
	statusSkip = "skip"
)

type check struct {
	Check   string `json:"check"`
	Account string `json:"account"`
	Status  string `json:"status"`
	Detail  string `json:"detail"`
}

type doctorReport struct {
	OK        bool    `json:"ok"`
	Profile   string  `json:"profile"`
	RefScheme string  `json:"ref_scheme"`
	Checks    []check `json:"checks"`

	exit int
}

func (r doctorReport) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, c := range r.Checks {
		name := c.Check
		if c.Account != "" {
			name += " [" + c.Account + "]"
		}
		fmt.Fprintf(tw, "%-4s\t%s\t%s\n", strings.ToUpper(c.Status), name, c.Detail)
	}
	tw.Flush()
	fails, warns := 0, 0
	for _, c := range r.Checks {
		switch c.Status {
		case statusFail:
			fails++
		case statusWarn:
			warns++
		}
	}
	switch {
	case fails > 0:
		fmt.Fprintf(w, "\npmx doctor: %s failed.\n", plural(fails, "check"))
	case warns > 0:
		fmt.Fprintf(w, "\npmx doctor: passed with %s.\n", plural(warns, "warning"))
	default:
		fmt.Fprintln(w, "\npmx doctor: all checks passed.")
	}
}

// Capabilities pmx relies on (DESIGN.md §3.1).
var requiredCaps = []string{"IMAP4rev1", "MOVE", "UIDPLUS", "UNSELECT", "IDLE"}

const (
	refSchemeHeader   = "h (X-Pm-Internal-Id header)"
	refSchemeFallback = "m (All Mail UID fallback)"
)

type pinResult struct {
	Pinned     bool   `json:"pinned"`
	CertSHA256 string `json:"cert_sha256"`
	Previous   string `json:"previous"`
	Bridge     string `json:"bridge"`
}

func (r pinResult) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Pinned the certificate Bridge presents at %s.\n  SHA-256: %s\n", r.Bridge, r.CertSHA256)
	switch {
	case r.Previous == "":
	case r.Previous == r.CertSHA256:
		fmt.Fprintln(w, "This is the same certificate that was pinned before.")
	default:
		fmt.Fprintf(w, "This REPLACES the earlier pin %s.\n", r.Previous)
	}
	fmt.Fprintln(w, "pmx will refuse to talk to Bridge if it ever presents a different certificate.")
}

func (a *app) cmdDoctor() *cobra.Command {
	var pin bool
	c := &cobra.Command{
		Use:   "doctor",
		Short: "Check the config seal, the profile, and the connection to Bridge",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if pin {
				return a.doctorPin()
			}
			r := a.doctor()
			if err := a.emit(r); err != nil {
				return err
			}
			if !r.OK {
				return exitOnly{r.exit}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&pin, "pin", false, "record the TLS certificate Bridge presents now and trust only it (admin)")
	return c
}

func (a *app) doctorPin() error {
	cfg, err := a.adminConfig()
	if err != nil {
		return err
	}
	fp, err := bridge.FetchCertFingerprint(cfg.Bridge.IMAP, bridge.DefaultTimeout)
	if err != nil {
		return bridgeError(err)
	}
	previous := cfg.Bridge.CertSHA256
	cfg.Bridge.CertSHA256 = fp
	if err := a.save(cfg); err != nil {
		return err
	}
	return a.emit(pinResult{Pinned: true, CertSHA256: fp, Previous: previous, Bridge: cfg.Bridge.IMAP})
}

func (a *app) doctor() doctorReport {
	r := doctorReport{Checks: []check{}, RefScheme: "unknown", exit: output.ExitBridge}
	add := func(name, account, status, format string, args ...any) {
		r.Checks = append(r.Checks, check{Check: name, Account: account, Status: status, Detail: fmt.Sprintf(format, args...)})
	}
	finish := func() doctorReport {
		r.OK = true
		for _, c := range r.Checks {
			if c.Status == statusFail {
				r.OK = false
			}
		}
		return r
	}

	// 1. Config and seal.
	cfg, initialized, err := a.loadConfig()
	switch {
	case err != nil:
		add("config", "", statusFail, "%s", errText(err))
		r.exit = output.ExitProfile
		cfg = nil
	case !initialized:
		add("config", "", statusFail, "pmx is not initialized; run `pmx init` from a terminal")
		r.exit = output.ExitProfile
	default:
		add("config", "", statusOK, "%s is sealed and valid (%s, %s)", a.paths.ConfigFile, plural(len(cfg.Profiles), "profile"), plural(len(cfg.Accounts), "account"))
	}
	bridgeCfg := config.Builtin().Bridge
	if cfg != nil {
		bridgeCfg = cfg.Bridge
	}

	// 2. Profile.
	var s *session
	if cfg != nil {
		var rerr error
		if s, rerr = a.resolve(); rerr != nil {
			add("profile", "", statusFail, "%s", errText(rerr))
			r.exit = output.ExitProfile
			s = nil
		} else {
			p := s.res.Profile
			r.Profile = p.Name
			add("profile", "", statusOK, "%q (from %s); capabilities: %s; accounts: %s",
				p.Name, s.res.ProfileSource, listOrDash(p.Caps.List()), listOrDash(p.Accounts))
		}
	} else {
		add("profile", "", statusSkip, "needs a valid config")
	}

	// 3. Bridge is listening.
	imapUp := tcpCheck(bridgeCfg.IMAP, "") == nil
	if imapUp {
		add("bridge imap", "", statusOK, "listening on %s", bridgeCfg.IMAP)
	} else {
		add("bridge imap", "", statusFail, "nothing is listening on %s; is Proton Mail Bridge running?", bridgeCfg.IMAP)
	}
	if err := tcpCheck(bridgeCfg.SMTP, "220"); err == nil {
		add("bridge smtp", "", statusOK, "listening on %s", bridgeCfg.SMTP)
	} else {
		add("bridge smtp", "", statusFail, "%s: %v", bridgeCfg.SMTP, err)
	}

	// 4. TLS pin.
	pinOK := false
	switch {
	case !imapUp:
		add("tls pin", "", statusSkip, "Bridge is not reachable")
	case bridgeCfg.CertSHA256 == "":
		add("tls pin", "", statusFail, "no certificate is pinned; run `pmx doctor --pin` from a terminal")
	default:
		sess, err := bridge.Dial(bridge.Options{Addr: bridgeCfg.IMAP, PinSHA256: bridgeCfg.CertSHA256})
		if err != nil {
			add("tls pin", "", statusFail, "%v", err)
		} else {
			add("tls pin", "", statusOK, "%s; the certificate matches the pin", sess.TLSVersion)
			sess.Close()
			pinOK = true
		}
	}

	// 5. Each account the profile may use.
	if s == nil {
		add("login", "", statusSkip, "needs a usable profile")
		return finish()
	}
	p := s.res.Profile
	accounts := p.Accounts
	if a.flagAccount != "" && a.flagAccount != "all" {
		accounts = nil
		for _, n := range p.Accounts {
			if n == a.flagAccount {
				accounts = []string{n}
			}
		}
		if accounts == nil {
			add("login", a.flagAccount, statusFail, "profile %q has no access to account %q", p.Name, a.flagAccount)
			r.exit = output.ExitPermission
			return finish()
		}
	}
	if len(accounts) == 0 {
		add("login", "", statusWarn, "profile %q has no accounts, so no login was tested; use --profile, or add an account with `pmx profile edit %s`", p.Name, p.Name)
		return finish()
	}
	for _, account := range accounts {
		if !pinOK {
			add("login", account, statusSkip, "needs a working TLS pin")
			continue
		}
		a.doctorAccount(&r, s, account, add)
	}
	return finish()
}

func (a *app) doctorAccount(r *doctorReport, s *session, account string, add func(name, account, status, format string, args ...any)) {
	if _, err := a.env.Keyring.Get(keychain.BridgePassword(account)); errors.Is(err, keychain.ErrNotFound) {
		add("login", account, statusFail, "no Bridge password in the Keychain; run `pmx auth set %s` from a terminal", account)
		return
	}
	sess, err := a.connect(s.cfg, account)
	if err != nil {
		add("login", account, statusFail, "%s", errText(err))
		return
	}
	defer sess.Close()
	server := "server did not identify itself"
	if name, version, ok := sess.ServerID(); ok {
		server = name + " " + version
	}
	add("login", account, statusOK, "logged in as %s; %s", s.cfg.Accounts[account].BridgeUser, server)

	var missing []string
	for _, c := range requiredCaps {
		if !sess.HasCap(c) {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		add("capabilities", account, statusWarn, "Bridge does not advertise %s", strings.Join(missing, ", "))
	} else {
		add("capabilities", account, statusOK, "%s", strings.Join(requiredCaps, " "))
	}

	// The ref check reads one header, so it needs read access to INBOX.
	p := s.res.Profile
	if !p.Allows(account, config.CapMailRead) || !p.MailboxVisible("INBOX") {
		add("ref scheme", account, statusSkip, "profile %q may not read INBOX on this account", p.Name)
		return
	}
	present, checked, err := sess.HasInternalID("INBOX")
	switch {
	case err != nil:
		add("ref scheme", account, statusWarn, "could not check: %v", err)
	case !checked:
		add("ref scheme", account, statusWarn, "INBOX is empty, so the %s header could not be checked", bridge.InternalIDHeader)
	case present:
		r.RefScheme = refSchemeHeader
		add("ref scheme", account, statusOK, "%s", refSchemeHeader)
	default:
		if r.RefScheme == "unknown" {
			r.RefScheme = refSchemeFallback
		}
		add("ref scheme", account, statusWarn, "Bridge did not return %s; falling back to %s", bridge.InternalIDHeader, refSchemeFallback)
	}
}

func errText(err error) string {
	var oe *output.Error
	if errors.As(err, &oe) {
		if oe.Hint != "" {
			return oe.Message + " (" + oe.Hint + ")"
		}
		return oe.Message
	}
	return err.Error()
}

// tcpCheck connects to addr. With a greeting prefix it also waits for the
// server's first line and checks it.
func tcpCheck(addr, greeting string) error {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return errors.New("nothing is listening; is Proton Mail Bridge running?")
	}
	defer conn.Close()
	if greeting == "" {
		return nil
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, greeting) {
		return fmt.Errorf("unexpected greeting %q", strings.TrimSpace(line))
	}
	return nil
}

// plural formats a count with its noun: "1 account", "2 accounts".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
