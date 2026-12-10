package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/keychain"
	"github.com/Rightbracket/pmx/internal/output"
)

const minPassphraseLen = 8

// --- init --------------------------------------------------------------------

type initResult struct {
	Initialized bool     `json:"initialized"`
	Config      string   `json:"config"`
	Next        []string `json:"next"`
}

func (r initResult) RenderText(w io.Writer) {
	fmt.Fprintf(w, "pmx is initialized.\nConfig: %s (sealed)\n\nNext steps:\n", r.Config)
	for i, n := range r.Next {
		fmt.Fprintf(w, "  %d. %s\n", i+1, n)
	}
}

func (a *app) cmdInit() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Create the sealed config and set the admin passphrase (terminal only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !a.env.Prompter.Interactive() {
				return output.Errorf(output.ExitPermission, output.CodeAdminTTYRequired,
					"`pmx init` needs an interactive terminal").WithHint("ask the user to run it themselves")
			}
			// Refuse if any part of an earlier setup exists. Otherwise a second
			// init could replace the passphrase or the seal key.
			for _, item := range []string{keychain.AdminPassphrase, keychain.SealKey} {
				if _, err := a.env.Keyring.Get(item); !errors.Is(err, keychain.ErrNotFound) {
					return alreadyInitialized("the Keychain already holds pmx's " + item)
				}
			}
			for _, f := range []string{a.paths.ConfigFile, a.paths.SealFile} {
				if _, err := os.Lstat(f); err == nil {
					return alreadyInitialized(f + " already exists")
				}
			}

			pass, err := a.env.Prompter.Secret("Choose an admin passphrase (protects profiles, accounts and the config seal): ")
			if err != nil {
				return internal(err)
			}
			if len(pass) < minPassphraseLen {
				return usagef("the admin passphrase must have at least %d characters", minPassphraseLen)
			}
			again, err := a.env.Prompter.Secret("Repeat the admin passphrase: ")
			if err != nil {
				return internal(err)
			}
			if again != pass {
				return usagef("the two passphrases do not match; nothing was changed")
			}
			hash, err := config.HashSecret(pass, a.env.HashParams)
			if err != nil {
				return internal(err)
			}
			if err := a.env.Keyring.Set(keychain.AdminPassphrase, hash); err != nil {
				return internal(fmt.Errorf("cannot store the admin passphrase hash in the Keychain: %w", err))
			}
			if err := config.NewSealKey(a.env.Keyring); err != nil {
				return internal(fmt.Errorf("cannot store the seal key in the Keychain: %w", err))
			}
			if err := a.save(config.Builtin()); err != nil {
				return err
			}
			return a.emit(initResult{Initialized: true, Config: a.paths.ConfigFile, Next: []string{
				"pmx auth set <account>     store a Bridge login, for example: pmx auth set me",
				"pmx doctor --pin           pin Bridge's TLS certificate",
				"pmx profile edit default   give the read-only default profile an account, or",
				"pmx profile create <name> --allow … --accounts …   create a profile with an access code",
				"pmx doctor                 check everything",
			}})
		},
	}
}

func alreadyInitialized(why string) *output.Error {
	return output.Errorf(output.ExitUsage, output.CodeAlreadyInit, "pmx is already initialized: %s", why).
		WithHint("to change settings use `pmx profile …`, `pmx auth …` or `pmx config seal`")
}

// --- auth --------------------------------------------------------------------

type authResult struct {
	Account        string `json:"account"`
	BridgeUser     string `json:"bridge_user"`
	PasswordStored bool   `json:"password_stored"`
	// Addresses are the addresses mail may be written from.
	Addresses []string `json:"addresses"`
	Removed   bool     `json:"removed,omitempty"`
}

func (r authResult) RenderText(w io.Writer) {
	if r.Removed {
		fmt.Fprintf(w, "Account %q removed. Its Bridge password was deleted from the Keychain.\n", r.Account)
		return
	}
	stored := "stored in the Keychain"
	if !r.PasswordStored {
		stored = "NOT stored (run `pmx auth set " + r.Account + "`)"
	}
	fmt.Fprintf(w, "Account:         %s\nBridge user:     %s\nBridge password: %s\nSends from:      %s\n", r.Account, r.BridgeUser, stored, listOrDash(r.Addresses))
}

func (a *app) cmdAuth() *cobra.Command {
	var user string
	set := &cobra.Command{
		Use:   "set <account>",
		Short: "Store a Bridge login in the Keychain (admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !config.ValidName(name) || name == "all" {
				return usagef("account name %q: use lowercase letters, digits, - and _ (and not \"all\")", name)
			}
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			bridgeUser := user
			if bridgeUser == "" {
				bridgeUser = cfg.Accounts[name].BridgeUser
			}
			if bridgeUser == "" {
				if bridgeUser, err = a.env.Prompter.Line("Bridge username (the address Bridge shows under Mailbox details): "); err != nil {
					return internal(err)
				}
			}
			bridgeUser = strings.TrimSpace(bridgeUser)
			if bridgeUser == "" {
				return usagef("the Bridge username must not be empty")
			}
			password, err := a.env.Prompter.Secret(fmt.Sprintf("Bridge password for %s (the one Bridge generated, not your Proton password): ", bridgeUser))
			if err != nil {
				return internal(err)
			}
			if password == "" {
				return usagef("the Bridge password must not be empty; nothing was changed")
			}
			if err := a.env.Keyring.Set(keychain.BridgePassword(name), password); err != nil {
				return internal(fmt.Errorf("cannot store the Bridge password in the Keychain: %w", err))
			}
			acct := cfg.Accounts[name]
			acct.BridgeUser = bridgeUser
			cfg.Accounts[name] = acct
			if err := a.save(cfg); err != nil {
				return err
			}
			return a.emit(authResult{Account: name, BridgeUser: bridgeUser, PasswordStored: true, Addresses: orEmpty(acct.Senders())})
		},
	}
	set.Flags().StringVar(&user, "user", "", "Bridge username; asked for when omitted")

	show := &cobra.Command{
		Use:   "show <account>",
		Short: "Show an account's Bridge user and whether a password is stored (admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			acct, ok := cfg.Accounts[args[0]]
			if !ok {
				return output.Errorf(output.ExitNotFound, output.CodeNotFound, "account %q is not configured", args[0])
			}
			_, kerr := a.env.Keyring.Get(keychain.BridgePassword(args[0]))
			return a.emit(authResult{Account: args[0], BridgeUser: acct.BridgeUser, PasswordStored: kerr == nil, Addresses: orEmpty(acct.Senders())})
		},
	}

	clear := &cobra.Command{
		Use:   "clear <account>",
		Short: "Remove an account and delete its Bridge password (admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			acct, ok := cfg.Accounts[args[0]]
			if !ok {
				return output.Errorf(output.ExitNotFound, output.CodeNotFound, "account %q is not configured", args[0])
			}
			delete(cfg.Accounts, args[0])
			// Saving first means a profile that still uses the account stops
			// the removal before the password is gone.
			if err := a.save(cfg); err != nil {
				return err
			}
			if err := a.env.Keyring.Delete(keychain.BridgePassword(args[0])); err != nil && !errors.Is(err, keychain.ErrNotFound) {
				return internal(fmt.Errorf("account removed, but its password could not be deleted from the Keychain: %w", err))
			}
			return a.emit(authResult{Account: args[0], BridgeUser: acct.BridgeUser, Removed: true, Addresses: []string{}})
		},
	}

	addresses := &cobra.Command{
		Use:   "addresses <account> [address...]",
		Short: "Set the account's other addresses that mail may be written from (admin)",
		Long:  "Set the account's other addresses that mail may be written from.\nThe list replaces the old one; with no address it is cleared. The Bridge user always counts.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, addr := range args[1:] {
				if !config.ValidAddress(addr) {
					return usagef("%q is not an email address; nothing was changed", addr)
				}
			}
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			acct, ok := cfg.Accounts[args[0]]
			if !ok {
				return output.Errorf(output.ExitNotFound, output.CodeNotFound, "account %q is not configured", args[0])
			}
			acct.Addresses = append([]string{}, args[1:]...)
			cfg.Accounts[args[0]] = acct
			if err := a.save(cfg); err != nil {
				return err
			}
			_, kerr := a.env.Keyring.Get(keychain.BridgePassword(args[0]))
			return a.emit(authResult{Account: args[0], BridgeUser: acct.BridgeUser, PasswordStored: kerr == nil, Addresses: orEmpty(acct.Senders())})
		},
	}
	return group("auth", "Bridge credentials in the Keychain, per account (admin)", set, show, clear, addresses)
}

// --- profile -----------------------------------------------------------------

type profileView struct {
	Name            string       `json:"name"`
	Extends         string       `json:"extends"`
	Capabilities    []string     `json:"capabilities"`
	Accounts        []string     `json:"accounts"`
	DefaultAccount  string       `json:"default_account"`
	NeedsCode       bool         `json:"needs_code"`
	InteractiveOnly bool         `json:"interactive_only"`
	DryRun          bool         `json:"dry_run"`
	MaxBodyChars    int          `json:"max_body_chars"`
	MailboxAllow    []string     `json:"mailbox_allow"`
	MailboxDeny     []string     `json:"mailbox_deny"`
	MoveTargets     []string     `json:"move_targets"`
	LabelScope      []string     `json:"label_scope"`
	AttachmentsDir  string       `json:"attachments_dir"`
	AttachDirs      []string     `json:"attach_dirs"`
	Send            *config.Send `json:"send"`
}

func orEmpty(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func viewProfile(cfg *config.Config, name string) (profileView, error) {
	eff, err := cfg.Effective(name)
	if err != nil {
		return profileView{}, err
	}
	return profileView{
		Name: name, Extends: cfg.Profiles[name].Extends, Capabilities: eff.Caps.List(),
		Accounts: orEmpty(eff.Accounts), DefaultAccount: eff.DefaultAccount,
		NeedsCode: name != config.DefaultProfile, InteractiveOnly: eff.InteractiveOnly, DryRun: eff.DryRun,
		MaxBodyChars: eff.MaxBodyChars, MailboxAllow: orEmpty(eff.MailboxAllow), MailboxDeny: orEmpty(eff.MailboxDeny),
		MoveTargets: orEmpty(eff.MoveTargets), LabelScope: orEmpty(eff.LabelScope),
		AttachmentsDir: eff.AttachmentsDir, AttachDirs: orEmpty(eff.InputDirs()), Send: eff.Send,
	}, nil
}

func listOrDash(l []string) string {
	if len(l) == 0 {
		return "-"
	}
	return strings.Join(l, ", ")
}

func (v profileView) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	row := func(k, val string) { fmt.Fprintf(tw, "%s\t%s\n", k, val) }
	row("Profile:", v.Name)
	if v.Extends != "" {
		row("Extends:", v.Extends)
	}
	row("Capabilities:", listOrDash(v.Capabilities))
	row("Accounts:", listOrDash(v.Accounts))
	if v.DefaultAccount != "" {
		row("Default account:", v.DefaultAccount)
	}
	switch {
	case !v.NeedsCode:
		row("Access code:", "none needed")
	case v.InteractiveOnly:
		row("Access code:", "required, terminal prompt only")
	default:
		row("Access code:", "required")
	}
	if v.DryRun {
		row("Dry run:", "forced")
	}
	row("Max body chars:", fmt.Sprint(v.MaxBodyChars))
	for _, kv := range []struct {
		k string
		l []string
	}{{"Mailbox allow:", v.MailboxAllow}, {"Mailbox deny:", v.MailboxDeny}, {"Move targets:", v.MoveTargets}, {"Label scope:", v.LabelScope}} {
		if len(kv.l) > 0 {
			row(kv.k, strings.Join(kv.l, ", "))
		}
	}
	if v.AttachmentsDir != "" {
		row("Attachments dir:", v.AttachmentsDir)
	}
	switch {
	case len(v.AttachDirs) == 0:
		row("Attach from:", "nowhere (attach_dirs is empty)")
	case len(v.AttachDirs) == 1 && v.AttachDirs[0] == ".":
		row("Attach from:", "the working directory")
	default:
		row("Attach from:", strings.Join(v.AttachDirs, ", "))
	}
	if v.Send != nil {
		row("Send:", fmt.Sprintf("to %s; max %d per day; require draft: %v; attachments: %v", listOrDash(v.Send.RecipientsAllow), v.Send.MaxPerDay, v.Send.RequireDraft, v.Send.Attachments))
	}
	tw.Flush()
}

type profileRow struct {
	Name         string `json:"name"`
	Extends      string `json:"extends"`
	Capabilities string `json:"capabilities"`
	Accounts     string `json:"accounts"`
	Code         string `json:"code"`
}

type profileList struct {
	Profiles []profileRow `json:"profiles"`
}

func (l profileList) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PROFILE\tEXTENDS\tACCOUNTS\tCODE\tCAPABILITIES")
	for _, r := range l.Profiles {
		dash := func(s string) string {
			if s == "" {
				return "-"
			}
			return strings.ReplaceAll(s, "|", ", ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, dash(r.Extends), dash(r.Accounts), r.Code, dash(r.Capabilities))
	}
	tw.Flush()
}

type codeResult struct {
	Profile    string `json:"profile"`
	AccessCode string `json:"access_code"`
	Note       string `json:"note"`
}

func (r codeResult) RenderText(w io.Writer) {
	fmt.Fprintf(w, "Profile %q is ready.\n\n  Access code: %s\n\n%s\n", r.Profile, r.AccessCode, r.Note)
}

const codeNote = "This code is shown once and only its hash is stored.\n" +
	"Give it to the agent as PMX_ACCESS_CODE, or put it in a .pmx.env file (mode 600, git-ignored)\n" +
	"at the top of the folder tree where this profile should apply."

type deletedResult struct {
	Profile string `json:"profile"`
	Deleted bool   `json:"deleted"`
}

func (r deletedResult) RenderText(w io.Writer) { fmt.Fprintf(w, "Profile %q deleted.\n", r.Profile) }

func profileNotFound(name string) *output.Error {
	return output.Errorf(output.ExitNotFound, output.CodeNotFound, "profile %q does not exist", name)
}

func (a *app) newCode() (code, hash string, err error) {
	if code, err = config.GenerateCode(); err != nil {
		return "", "", err
	}
	hash, err = config.HashSecret(code, a.env.HashParams)
	return code, hash, err
}

func (a *app) cmdProfile() *cobra.Command {
	ls := &cobra.Command{
		Use: "ls", Short: "List profiles (admin)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			out := profileList{Profiles: []profileRow{}}
			for _, name := range cfg.ProfileNames() {
				v, err := viewProfile(cfg, name)
				if err != nil {
					return internal(err)
				}
				code := "none"
				switch {
				case v.NeedsCode && v.InteractiveOnly:
					code = "prompt-only"
				case v.NeedsCode:
					code = "required"
				}
				out.Profiles = append(out.Profiles, profileRow{Name: name, Extends: v.Extends,
					Capabilities: strings.Join(v.Capabilities, "|"), Accounts: strings.Join(v.Accounts, "|"), Code: code})
			}
			return a.emit(out)
		},
	}

	show := &cobra.Command{
		Use: "show <name>", Short: "Show a profile with inheritance applied (admin)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[args[0]]; !ok {
				return profileNotFound(args[0])
			}
			v, err := viewProfile(cfg, args[0])
			if err != nil {
				return internal(err)
			}
			return a.emit(v)
		},
	}

	var (
		extends, defaultAccount  string
		allow, accounts          []string
		interactiveOnly, dryRun  bool
		allowSet, accountsSetVar bool
	)
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a profile and print its access code once (admin)",
		Args:  cobra.ExactArgs(1),
		PreRun: func(cmd *cobra.Command, args []string) {
			allowSet = cmd.Flags().Changed("allow")
			accountsSetVar = cmd.Flags().Changed("accounts")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !config.ValidName(name) {
				return usagef("profile name %q: use lowercase letters, digits, - and _", name)
			}
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			if _, exists := cfg.Profiles[name]; exists {
				return usagef("profile %q already exists", name)
			}
			code, hash, err := a.newCode()
			if err != nil {
				return internal(err)
			}
			p := &config.Profile{Extends: extends, CodeHash: hash, DefaultAccount: defaultAccount}
			if allowSet {
				p.Allow = config.List(allow...)
			}
			if accountsSetVar {
				p.Accounts = config.List(accounts...)
			}
			if interactiveOnly {
				p.InteractiveOnly = &interactiveOnly
			}
			if dryRun {
				p.DryRun = &dryRun
			}
			cfg.Profiles[name] = p
			if err := a.save(cfg); err != nil {
				return err
			}
			return a.emit(codeResult{Profile: name, AccessCode: code, Note: codeNote})
		},
	}
	cf := create.Flags()
	cf.StringVar(&extends, "extends", "", "parent profile to inherit from")
	cf.StringSliceVar(&allow, "allow", nil, "capabilities, comma separated; with --extends, +cap and -cap edit the parent's list")
	cf.StringSliceVar(&accounts, "accounts", nil, "accounts this profile may use, comma separated")
	cf.StringVar(&defaultAccount, "default-account", "", "account used when --account is omitted")
	cf.BoolVar(&interactiveOnly, "interactive-only", false, "accept the access code only from a terminal prompt")
	cf.BoolVar(&dryRun, "dry-run", false, "force every mutation by this profile into dry-run mode")

	edit := &cobra.Command{
		Use: "edit <name>", Short: "Edit a profile in $EDITOR and re-seal (admin)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			old, ok := cfg.Profiles[name]
			if !ok {
				return profileNotFound(name)
			}
			body, err := config.EncodeProfile(old)
			if err != nil {
				return internal(err)
			}
			header := fmt.Sprintf("# Profile %q. Save and quit to apply; the config is re-sealed.\n"+
				"# Keys: extends, allow, accounts, default_account, mailbox_allow, mailbox_deny, max_body_chars,\n"+
				"#       move_targets, label_scope, attachments_dir, attach_dirs, interactive_only, dry_run, [send], [account.<name>]\n"+
				"# Capabilities: %s, *\n# Accounts: %s\n\n",
				name, strings.Join(config.AllCapabilities, ", "), listOrDash(cfg.AccountNames()))
			tmp, err := os.CreateTemp(a.paths.ConfigDir, ".profile-"+name+"-*.toml")
			if err != nil {
				return internal(err)
			}
			defer os.Remove(tmp.Name())
			if _, err := tmp.WriteString(header + string(body)); err != nil {
				tmp.Close()
				return internal(err)
			}
			tmp.Close()
			editor := a.env.Editor
			if editor == nil {
				editor = defaultEditor
			}
			if err := editor(tmp.Name()); err != nil {
				return internal(fmt.Errorf("editor failed: %w", err))
			}
			edited, err := os.ReadFile(tmp.Name())
			if err != nil {
				return internal(err)
			}
			p, err := config.ParseProfile(edited)
			if err != nil {
				return output.Errorf(output.ExitUsage, output.CodeConfigInvalid, "%v", err).WithHint("nothing was changed")
			}
			p.CodeHash = old.CodeHash
			cfg.Profiles[name] = p
			if err := a.save(cfg); err != nil {
				return err
			}
			v, err := viewProfile(cfg, name)
			if err != nil {
				return internal(err)
			}
			return a.emit(v)
		},
	}

	rotate := &cobra.Command{
		Use: "rotate-code <name>", Short: "Replace a profile's access code and print the new one once (admin)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[name]; !ok {
				return profileNotFound(name)
			}
			if name == config.DefaultProfile {
				return usagef("the default profile has no access code")
			}
			code, hash, err := a.newCode()
			if err != nil {
				return internal(err)
			}
			cfg.Profiles[name].CodeHash = hash
			if err := a.save(cfg); err != nil {
				return err
			}
			return a.emit(codeResult{Profile: name, AccessCode: code, Note: "The old code no longer works.\n" + codeNote})
		},
	}

	del := &cobra.Command{
		Use: "delete <name>", Short: "Delete a profile (admin)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[name]; !ok {
				return profileNotFound(name)
			}
			if name == config.DefaultProfile {
				return usagef("the default profile cannot be deleted; narrow it with `pmx profile edit default` instead")
			}
			delete(cfg.Profiles, name)
			if err := a.save(cfg); err != nil {
				return err
			}
			return a.emit(deletedResult{Profile: name, Deleted: true})
		},
	}
	return group("profile", "Manage permission profiles (admin)", ls, show, create, edit, rotate, del)
}

// --- config ------------------------------------------------------------------

type sealResult struct {
	Config   string `json:"config"`
	Valid    bool   `json:"valid"`
	Sealed   bool   `json:"sealed"`
	Profiles int    `json:"profiles"`
	Accounts int    `json:"accounts"`
}

func (r sealResult) RenderText(w io.Writer) {
	verb := "is valid and its seal matches"
	if r.Sealed {
		verb = "is valid and has been sealed"
	}
	fmt.Fprintf(w, "%s %s (%s, %s).\n", r.Config, verb, plural(r.Profiles, "profile"), plural(r.Accounts, "account"))
}

func (a *app) cmdConfig() *cobra.Command {
	seal := &cobra.Command{
		Use: "seal", Short: "Validate config.toml after a hand edit and re-seal it (admin)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.admin(); err != nil {
				return err
			}
			if err := config.Seal(a.paths, a.env.Keyring); err != nil {
				if errors.Is(err, config.ErrInvalid) {
					return output.Errorf(output.ExitUsage, output.CodeConfigInvalid, "%v", err).WithHint("fix the file and run `pmx config seal` again; the seal was not changed")
				}
				return internal(err)
			}
			cfg, _, err := a.loadConfig()
			if err != nil {
				return err
			}
			a.auditWarn(auditAdmin(a.command))
			return a.emit(sealResult{Config: a.paths.ConfigFile, Valid: true, Sealed: true, Profiles: len(cfg.Profiles), Accounts: len(cfg.Accounts)})
		},
	}
	verify := &cobra.Command{
		Use: "verify", Short: "Check that config.toml is valid and matches its seal (admin)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.adminConfig()
			if err != nil {
				return err
			}
			return a.emit(sealResult{Config: a.paths.ConfigFile, Valid: true, Profiles: len(cfg.Profiles), Accounts: len(cfg.Accounts)})
		},
	}
	return group("config", "Seal and verify the config file (admin)", seal, verify)
}
