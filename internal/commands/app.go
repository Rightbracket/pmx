// Package commands is the pmx command line: one cobra tree, built per run
// around an Env so tests can drive the real commands with fakes.
package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/keychain"
	"github.com/Rightbracket/pmx/internal/output"
	"github.com/Rightbracket/pmx/internal/tty"
)

// Version is the pmx version, set at build time with -ldflags.
var Version = "0.1.0-dev"

// Env is everything a pmx run takes from the outside world.
type Env struct {
	Args []string
	// Stdin is where "-" reads refs from. Nil means there is none.
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	Getenv   func(string) string
	Home     string
	Cwd      string
	Keyring  keychain.Store
	Prompter tty.Prompter
	// Editor opens a file for `pmx profile edit`. Nil means $VISUAL/$EDITOR.
	Editor func(path string) error
	// Discover finds the .pmx.env for a directory. Nil means the real walk.
	Discover func(cwd string) *config.EnvFile
	// HashParams are the argon2id costs for new hashes. Zero means the default.
	HashParams config.HashParams
	Now        func() time.Time
}

// SystemEnv returns the Env of the real process.
func SystemEnv() (*Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return &Env{
		Args: os.Args[1:], Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv,
		Home: home, Cwd: cwd, Keyring: keychain.System{}, Prompter: tty.Terminal{},
	}, nil
}

type app struct {
	env   *Env
	paths config.Paths
	audit *audit.Log

	flagFormat  string
	flagProfile string
	flagAccount string
	flagDryRun  bool
	flagMaxRefs int

	command string // full command path, for the audit log
	// inputs are the local files this run read into a message, for the audit log.
	inputs []audit.File

	envFile     *config.EnvFile
	envFileDone bool
}

// exitOnly ends the run with a status but prints no error envelope, for
// commands that already wrote their own report (doctor).
type exitOnly struct{ code int }

func (e exitOnly) Error() string { return fmt.Sprintf("exit %d", e.code) }

// Run executes pmx and returns the process exit status.
func Run(env *Env) int {
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.HashParams == (config.HashParams{}) {
		env.HashParams = config.DefaultHashParams
	}
	if env.Getenv == nil {
		env.Getenv = func(string) string { return "" }
	}
	a := &app{env: env, paths: config.DefaultPaths(env.Home)}
	a.audit = &audit.Log{Path: a.paths.AuditFile, Now: env.Now}

	root := a.root()
	root.SetArgs(env.Args)
	err := root.Execute()
	if err == nil {
		return output.ExitOK
	}
	var eo exitOnly
	if errors.As(err, &eo) {
		return eo.code
	}
	var oe *output.Error
	if !errors.As(err, &oe) {
		// Anything cobra itself rejects is a usage problem.
		oe = output.Errorf(output.ExitUsage, output.CodeUsage, "%s", err.Error()).WithHint("run `pmx schema` for the command list")
	}
	if a.flagFormat == "" {
		// cobra can fail before it parses flags (an unknown command, say).
		// The error must still come out in the format that was asked for.
		a.flagFormat = formatFromArgs(env.Args)
	}
	format, _, ferr := a.format()
	if ferr != nil {
		format = output.Text
	}
	output.WriteError(env.Stdout, format, oe)
	return oe.Exit
}

// formatFromArgs finds a valid --format value in raw arguments.
func formatFromArgs(args []string) string {
	for i, arg := range args {
		value, ok := strings.CutPrefix(arg, "--format=")
		if !ok && arg == "--format" && i+1 < len(args) {
			value, ok = args[i+1], true
		}
		if ok {
			if _, err := output.ParseFormat(value); err == nil {
				return value
			}
		}
	}
	return ""
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{
		Use:           "pmx",
		Short:         "Proton Mail CLI for humans and LLM agents, through Proton Mail Bridge",
		Long:          "pmx gives humans and LLM agents gated access to Proton Mail through a locally running Proton Mail Bridge.\nAgents: run `pmx schema` first.",
		Version:       Version,
		SilenceErrors: true,
		SilenceUsage:  true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			a.command = strings.TrimPrefix(cmd.CommandPath(), "pmx ")
			_, _, err := a.format()
			return err
		},
	}
	root.SetOut(a.env.Stdout)
	root.SetErr(a.env.Stderr)
	root.CompletionOptions.DisableDefaultCmd = true
	pf := root.PersistentFlags()
	pf.StringVar(&a.flagFormat, "format", "", "output format: text, toon or json (default text; agents should use toon)")
	pf.StringVar(&a.flagProfile, "profile", "", "permission profile to use (default: PMX_PROFILE, .pmx.env, then \"default\")")
	pf.StringVar(&a.flagAccount, "account", "", "account to act on (default: the profile's default_account)")
	pf.BoolVar(&a.flagDryRun, "dry-run", false, "change nothing: commands that would change mail report what they would do")

	root.AddCommand(
		a.cmdInit(), a.cmdAuth(), a.cmdProfile(), a.cmdConfig(),
		a.cmdWhoami(), a.cmdDoctor(), a.cmdMailbox(), a.cmdSchema(),
		a.cmdSearch(), a.cmdRead(), a.cmdThread(), a.cmdAttachment(),
		a.cmdFlag(), a.cmdMove(), a.cmdLabel(), a.cmdFolder(), a.cmdDraft(),
		a.cmdSend(), a.cmdTrash(), a.cmdDelete(),
		a.cmdPropose(), a.cmdProposal(),
	)
	return root
}

// group builds a command that only holds subcommands.
func group(use, short string, subs ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{
		Use: use, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return usagef("%q needs a subcommand", cmd.CommandPath())
		},
	}
	c.AddCommand(subs...)
	return c
}

func usagef(format string, args ...any) *output.Error {
	return output.Errorf(output.ExitUsage, output.CodeUsage, format, args...)
}

func internal(err error) *output.Error {
	var oe *output.Error
	if errors.As(err, &oe) {
		return oe
	}
	return output.Errorf(output.ExitInternal, output.CodeInternal, "%v", err)
}

// --- format ---------------------------------------------------------------

func (a *app) discover() *config.EnvFile {
	if !a.envFileDone {
		a.envFileDone = true
		if a.env.Discover != nil {
			a.envFile = a.env.Discover(a.env.Cwd)
		} else {
			d := config.NewDiscoverer(a.env.Home, func(msg string) { fmt.Fprintln(a.env.Stderr, "pmx: warning: "+msg) })
			a.envFile = d.Discover(a.env.Cwd)
		}
	}
	return a.envFile
}

// format resolves the output format: --format, PMX_FORMAT, .pmx.env, text.
func (a *app) format() (output.Format, string, error) {
	pick := func(value, source string) (output.Format, string, error) {
		f, err := output.ParseFormat(value)
		if err != nil {
			return output.Text, source, usagef("%v (from %s)", err, source)
		}
		return f, source, nil
	}
	if a.flagFormat != "" {
		return pick(a.flagFormat, config.SourceFlag)
	}
	if v := a.env.Getenv("PMX_FORMAT"); v != "" {
		return pick(v, config.SourceEnv)
	}
	if ef := a.discover(); ef != nil && ef.Format != "" {
		return pick(ef.Format, "file:"+ef.Path)
	}
	return output.Text, config.SourceDefault, nil
}

func (a *app) emit(v any) error {
	f, _, err := a.format()
	if err != nil {
		return err
	}
	if err := output.Write(a.env.Stdout, f, v); err != nil {
		return internal(err)
	}
	return nil
}

// --- config and profile -----------------------------------------------------

// loadConfig returns the sealed config. Before `pmx init` it returns the
// built-in config with initialized=false.
func (a *app) loadConfig() (cfg *config.Config, initialized bool, err error) {
	cfg, lerr := config.Load(a.paths, a.env.Keyring)
	switch {
	case lerr == nil:
		return cfg, true, nil
	case errors.Is(lerr, config.ErrUninitialized):
		return cfg, false, nil
	case errors.Is(lerr, config.ErrSealInvalid):
		return nil, false, output.Errorf(output.ExitProfile, output.CodeConfigSeal, "%v", lerr).
			WithHint("if you edited the config yourself, run `pmx config seal` from a terminal")
	case errors.Is(lerr, config.ErrInvalid):
		return nil, false, output.Errorf(output.ExitProfile, output.CodeConfigInvalid, "%v", lerr)
	}
	return nil, false, internal(lerr)
}

func notInitialized() *output.Error {
	return output.Errorf(output.ExitProfile, output.CodeNotInitialized, "pmx is not initialized").
		WithHint("run `pmx init` from a terminal")
}

// session is the resolved context of a non-admin command.
type session struct {
	cfg         *config.Config
	initialized bool
	res         *config.Resolution
}

// resolve loads the config and unlocks the selected profile. A failed unlock
// is written to the audit log and ends the command with exit 7.
func (a *app) resolve() (*session, error) {
	cfg, initialized, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	res, rerr := config.Resolve(cfg, config.Inputs{
		FlagProfile: a.flagProfile,
		Getenv:      a.env.Getenv,
		EnvFile:     a.discover(),
		Interactive: a.env.Prompter.Interactive(),
		PromptCode: func(profile string) (string, error) {
			return a.env.Prompter.Secret(fmt.Sprintf("Access code for profile %q: ", profile))
		},
	})
	if rerr != nil {
		a.auditWarn(audit.Entry{
			Event: audit.EventProfileUnlockFailed, Profile: rerr.Profile, ProfileSource: rerr.ProfileSource,
			CodeSource: rerr.CodeSource, Command: a.command, Result: rerr.Reason,
		})
		oe := output.Errorf(output.ExitProfile, output.CodeProfileAuth, "%s", rerr.Message)
		oe.Hint = rerr.Hint
		return nil, oe
	}
	return &session{cfg: cfg, initialized: initialized, res: res}, nil
}

func (a *app) auditWarn(e audit.Entry) {
	if err := a.audit.Append(e); err != nil {
		fmt.Fprintf(a.env.Stderr, "pmx: warning: could not write the audit log: %v\n", err)
	}
}

func denied(profile, cap string) *output.Error {
	oe := output.Errorf(output.ExitPermission, output.CodePermissionDenied, "profile %q does not allow %q", profile, cap)
	oe.Needed = cap
	oe.Hint = fmt.Sprintf("ask the user to grant %q to this profile", cap)
	return oe
}

// accounts returns the accounts a command should run against, from --account
// and the profile's scope. Every returned account grants cap.
func (a *app) accounts(s *session, cap string, allowAll bool) ([]string, error) {
	p := s.res.Profile
	if len(p.Accounts) == 0 {
		if !s.initialized {
			return nil, notInitialized()
		}
		return nil, output.Errorf(output.ExitPermission, output.CodePermissionDenied,
			"profile %q has no accounts", p.Name).WithHint("ask the user to add an account to this profile (`pmx profile edit %s`)", p.Name)
	}
	var names []string
	switch a.flagAccount {
	case "":
		if p.DefaultAccount == "" {
			return nil, usagef("profile %q has several accounts and no default_account; pass --account <name>", p.Name)
		}
		names = []string{p.DefaultAccount}
	case "all":
		if !allowAll {
			return nil, usagef("this command does not accept --account all")
		}
		for _, n := range p.Accounts {
			if p.Allows(n, cap) {
				names = append(names, n)
			}
		}
		if len(names) == 0 {
			return nil, denied(p.Name, cap)
		}
		return names, nil
	default:
		found := false
		for _, n := range p.Accounts {
			found = found || n == a.flagAccount
		}
		if !found {
			return nil, output.Errorf(output.ExitPermission, output.CodePermissionDenied,
				"profile %q has no access to account %q", p.Name, a.flagAccount)
		}
		names = []string{a.flagAccount}
	}
	for _, n := range names {
		if !p.Allows(n, cap) {
			return nil, denied(p.Name, cap)
		}
	}
	return names, nil
}

// --- Bridge ------------------------------------------------------------------

func bridgeError(err error) *output.Error {
	var be *bridge.Error
	if !errors.As(err, &be) {
		return internal(err)
	}
	switch be.Kind {
	case bridge.NotPinned:
		return output.Errorf(output.ExitBridge, output.CodeBridgeNotPinned, "%v", err).
			WithHint("ask the user to run `pmx doctor --pin` from a terminal")
	case bridge.PinMismatch:
		return output.Errorf(output.ExitBridge, output.CodeBridgeTLS, "%v", err).
			WithHint("if Bridge was reinstalled or reset, the user can re-pin with `pmx doctor --pin`")
	case bridge.TLS:
		return output.Errorf(output.ExitBridge, output.CodeBridgeTLS, "%v", err)
	case bridge.Auth:
		return output.Errorf(output.ExitBridge, output.CodeBridgeAuth, "%v", err).
			WithHint("the Bridge password may have changed; the user can update it with `pmx auth set <account>`")
	case bridge.Protocol:
		return output.Errorf(output.ExitBridge, output.CodeBridgeProtocol, "%v", err)
	}
	return output.Errorf(output.ExitBridge, output.CodeBridgeUnreach, "%v", err).
		WithHint("is Proton Mail Bridge running?")
}

// login returns an account and its Bridge password from the Keychain.
func (a *app) login(cfg *config.Config, account string) (config.Account, string, error) {
	acct, ok := cfg.Accounts[account]
	if !ok {
		return acct, "", output.Errorf(output.ExitNotFound, output.CodeNotFound, "account %q is not configured", account)
	}
	password, err := a.env.Keyring.Get(keychain.BridgePassword(account))
	if errors.Is(err, keychain.ErrNotFound) {
		return acct, "", output.Errorf(output.ExitBridge, output.CodeBridgeAuth, "no Bridge password is stored for account %q", account).
			WithHint("ask the user to run `pmx auth set %s` from a terminal", account)
	}
	if err != nil {
		return acct, "", output.Errorf(output.ExitBridge, output.CodeBridgeAuth, "cannot read the Bridge password for account %q from the Keychain: %v", account, err)
	}
	return acct, password, nil
}

// connect opens an authenticated Bridge session for an account.
func (a *app) connect(cfg *config.Config, account string) (*bridge.Session, error) {
	acct, password, err := a.login(cfg, account)
	if err != nil {
		return nil, err
	}
	s, err := bridge.Dial(bridge.Options{Addr: cfg.Bridge.IMAP, PinSHA256: cfg.Bridge.CertSHA256})
	if err != nil {
		return nil, bridgeError(err)
	}
	if err := s.Login(acct.BridgeUser, password); err != nil {
		s.Close()
		return nil, bridgeError(err)
	}
	return s, nil
}

// --- admin -------------------------------------------------------------------

// admin gates an admin command: it needs a real terminal and the admin
// passphrase, which is never accepted from the environment or a file
// (DESIGN.md §7.6).
func (a *app) admin() error {
	if !a.env.Prompter.Interactive() {
		return output.Errorf(output.ExitPermission, output.CodeAdminTTYRequired,
			"`pmx %s` is an admin command: it needs an interactive terminal and the admin passphrase", a.command).
			WithHint("ask the user to run it themselves")
	}
	hash, err := a.env.Keyring.Get(keychain.AdminPassphrase)
	if errors.Is(err, keychain.ErrNotFound) {
		return notInitialized()
	}
	if err != nil {
		return internal(fmt.Errorf("cannot read the admin passphrase hash from the Keychain: %w", err))
	}
	pass, err := a.env.Prompter.Secret("Admin passphrase: ")
	if err != nil {
		return internal(err)
	}
	if !config.VerifySecret(hash, pass) {
		a.auditWarn(audit.Entry{Event: audit.EventAdminAuthFailed, Command: a.command, Result: "wrong_passphrase"})
		return output.Errorf(output.ExitProfile, output.CodeAdminAuth, "wrong admin passphrase")
	}
	return nil
}

// adminConfig gates an admin command and loads the sealed config.
func (a *app) adminConfig() (*config.Config, error) {
	if err := a.admin(); err != nil {
		return nil, err
	}
	cfg, initialized, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	if !initialized {
		return nil, notInitialized()
	}
	return cfg, nil
}

// save writes and seals the config and records the admin action.
func (a *app) save(cfg *config.Config) error {
	if err := config.Save(a.paths, a.env.Keyring, cfg); err != nil {
		if errors.Is(err, config.ErrInvalid) {
			return output.Errorf(output.ExitUsage, output.CodeConfigInvalid, "%v", err).WithHint("nothing was changed")
		}
		return internal(err)
	}
	a.auditWarn(audit.Entry{Event: audit.EventAdmin, Command: a.command, Result: "ok"})
	return nil
}

func defaultEditor(path string) error {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command("sh", "-c", editor+` "$1"`, "sh", path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
