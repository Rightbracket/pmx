package commands

import (
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/output"
)

// manageResult is the outcome of creating, renaming or deleting a folder or
// label.
type manageResult struct {
	Action string `json:"action"` // for example "folder create"
	Kind   string `json:"kind"`   // folder or label
	Name   string `json:"name"`
	// Mailbox is the IMAP path.
	Mailbox    string `json:"mailbox"`
	NewName    string `json:"new_name,omitempty"`
	NewMailbox string `json:"new_mailbox,omitempty"`
	// Messages is set by `label delete`: how many messages carried the label.
	Messages *int `json:"messages,omitempty"`
	DryRun   bool `json:"dry_run"`
}

func (r manageResult) RenderText(w io.Writer) {
	verb := map[string]string{"create": "Created", "rename": "Renamed", "delete": "Deleted"}[strings.TrimPrefix(r.Action, r.Kind+" ")]
	if r.DryRun {
		verb = "Would have " + strings.ToLower(verb)
	}
	fmt.Fprintf(w, "%s %s %q", verb, r.Kind, r.Name)
	if r.NewName != "" {
		fmt.Fprintf(w, " to %q", r.NewName)
	}
	if r.Messages != nil && *r.Messages > 0 {
		fmt.Fprintf(w, "; it was on %s, which are otherwise untouched", plural(*r.Messages, "message"))
	}
	fmt.Fprintln(w, ".")
}

// maxNameLen is Proton's limit for folder and label names.
const maxNameLen = 100

// checkName validates a bare folder or label name. Folders nest with "/";
// labels do not.
func checkName(kind, name string) error {
	bad := func(why string) error { return usagef("%q is not a usable %s name: %s", name, kind, why) }
	switch {
	case name == "":
		return usagef("the %s name is empty", kind)
	case !utf8.ValidString(name):
		return bad("it is not valid UTF-8")
	case strings.TrimSpace(name) != name:
		return bad("it starts or ends with a space")
	case kind == bridge.KindLabel && strings.Contains(name, "/"):
		return bad("labels cannot contain \"/\"")
	}
	for _, part := range strings.Split(name, "/") {
		switch {
		case part == "" || strings.TrimSpace(part) != part:
			return bad("it has an empty part around a \"/\"")
		case utf8.RuneCountInString(part) > maxNameLen:
			return bad(fmt.Sprintf("it is longer than %d characters", maxNameLen))
		}
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '*' || r == '%' {
			return bad("it contains a control character, \"*\" or \"%\"")
		}
	}
	return nil
}

func prefixOf(kind string) string {
	if kind == bridge.KindLabel {
		return "Labels/"
	}
	return "Folders/"
}

// newMailbox checks that a profile may create (or rename to) name and
// returns its IMAP path.
func (m *mailbox) newMailbox(kind, name string) (string, error) {
	if err := checkName(kind, name); err != nil {
		return "", err
	}
	path := prefixOf(kind) + name
	if !m.p.MailboxVisible(path) || (kind == bridge.KindLabel && !m.p.LabelAllowed(path)) {
		return "", output.Errorf(output.ExitPermission, output.CodePermissionDenied,
			"profile %q may not have a %s named %q", m.p.Name, kind, name)
	}
	// Proton keeps folder and label names in one namespace (DESIGN.md §3).
	for _, b := range m.boxes {
		if b.Kind == bridge.KindSystem || !strings.EqualFold(b.Name, name) {
			continue
		}
		if !m.p.MailboxVisible(b.Path) {
			return "", usagef("the name %q is not available", name)
		}
		return "", usagef("there is already a %s named %q; folders and labels share their names", b.Kind, b.Name)
	}
	if i := strings.LastIndex(name, "/"); i >= 0 && !m.has(prefixOf(kind)+name[:i]) {
		return "", output.Errorf(output.ExitNotFound, output.CodeNotFound, "there is no folder %q to create %q in", name[:i], name[i+1:]).
			WithHint("create the outer folder first")
	}
	return path, nil
}

// manage runs one create, rename or delete.
func (a *app) manage(kind, verb string, args []string, force bool) error {
	cap := config.CapFolderManage
	if kind == bridge.KindLabel {
		cap = config.CapLabelManage
	}
	s, err := a.resolve()
	if err != nil {
		return err
	}
	accounts, err := a.accounts(s, cap, false)
	if err != nil {
		return err
	}
	m, err := a.openMailbox(s, accounts[0])
	if err != nil {
		return err
	}
	defer m.close()

	res := manageResult{Action: kind + " " + verb, Kind: kind, Name: args[0], DryRun: a.flagDryRun || s.res.Profile.DryRun}
	existing := func() (bridge.Mailbox, error) {
		b, err := m.pick(args[0], kind)
		if err != nil {
			return b, err
		}
		if kind == bridge.KindLabel && !m.p.LabelAllowed(b.Path) {
			return b, output.Errorf(output.ExitPermission, output.CodePermissionDenied,
				"profile %q may not manage the label %s", m.p.Name, b.Name).
				WithHint("its label_scope is: %s", strings.Join(m.p.LabelScope, ", "))
		}
		res.Name, res.Mailbox = b.Name, b.Path
		return b, nil
	}

	var do func() error
	switch verb {
	case "create":
		if res.Mailbox, err = m.newMailbox(kind, args[0]); err != nil {
			return err
		}
		do = func() error { return m.sess.CreateMailbox(res.Mailbox) }
	case "rename":
		b, err := existing()
		if err != nil {
			return err
		}
		if res.NewMailbox, err = m.newMailbox(kind, args[1]); err != nil {
			return err
		}
		res.NewName = args[1]
		do = func() error { return m.sess.RenameMailbox(b.Path, res.NewMailbox) }
	case "delete":
		b, err := existing()
		if err != nil {
			return err
		}
		for _, other := range m.boxes {
			if strings.HasPrefix(other.Path, b.Path+"/") {
				return usagef("folder %q has folders inside it; delete or move those first", b.Name)
			}
		}
		st, err := m.sess.Examine(b.Path)
		if err != nil {
			return bridgeError(err)
		}
		count := int(st.Messages)
		switch {
		case kind == bridge.KindFolder && count > 0:
			// Deleting a folder leaves its messages in All Mail with no
			// folder at all (DESIGN.md §12.1), which no one wants.
			return usagef("folder %q still holds %s; pmx only deletes empty folders", b.Name, plural(count, "message")).
				WithHint("move them elsewhere first, for example `pmx search --in %q` and `pmx move - --to Archive`", b.Name)
		case kind == bridge.KindLabel && count > 0 && !force:
			return usagef("label %q is on %s; deleting it takes it off all of them", b.Name, plural(count, "message")).
				WithHint("pass --force to delete it anyway; the messages themselves are not touched")
		}
		if kind == bridge.KindLabel {
			res.Messages = &count
		}
		do = func() error { return m.sess.DeleteMailbox(b.Path) }
	}

	outcome := "ok"
	if res.DryRun {
		outcome = "dry_run:ok"
	} else if err := do(); err != nil {
		outcome = "failed"
		a.auditManage(s, outcome, res)
		return bridgeError(err)
	}
	a.auditManage(s, outcome, res)
	return a.emit(res)
}

func (a *app) auditManage(s *session, outcome string, res manageResult) {
	detail := res.Mailbox
	if res.NewMailbox != "" {
		detail += " to " + res.NewMailbox
	}
	a.auditWarn(audit.Entry{
		Event: audit.EventMutation, Profile: s.res.Profile.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
		Command: a.command, Result: outcome, Detail: detail,
	})
}

func (a *app) manageCommands(kind string) []*cobra.Command {
	create := &cobra.Command{
		Use: "create <name>", Short: "Create a " + kind, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return a.manage(kind, "create", args, false) },
	}
	rename := &cobra.Command{
		Use: "rename <name> <new name>", Short: "Rename a " + kind, Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error { return a.manage(kind, "rename", args, false) },
	}
	var force bool
	del := &cobra.Command{
		Use: "delete <name>", Short: "Delete a " + kind, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return a.manage(kind, "delete", args, force) },
	}
	if kind == bridge.KindLabel {
		del.Short = "Delete a label; the messages that carry it are not touched"
		del.Flags().BoolVar(&force, "force", false, "delete the label even when messages carry it")
	} else {
		del.Short = "Delete an empty folder"
	}
	return []*cobra.Command{create, rename, del}
}

func (a *app) cmdFolder() *cobra.Command {
	return group("folder", "Create, rename and delete folders", a.manageCommands(bridge.KindFolder)...)
}

func (a *app) cmdLabel() *cobra.Command {
	subs := append([]*cobra.Command{a.cmdLabelAdd(), a.cmdLabelRm()}, a.manageCommands(bridge.KindLabel)...)
	return group("label", "Label messages, and create, rename and delete labels", subs...)
}
