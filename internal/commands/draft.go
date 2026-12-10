package commands

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
	"github.com/Rightbracket/pmx/internal/output"
	"github.com/Rightbracket/pmx/internal/refs"
)

// --- output -------------------------------------------------------------------

type draftFile struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
}

// draftResult is the outcome of a command that changes a draft.
type draftResult struct {
	Action string `json:"action"` // draft create, draft update or draft discard
	// Ref names the draft as it is now. Updating a draft replaces it, so the
	// ref changes; Replaces is the one that stopped working.
	Ref         string      `json:"ref"`
	Replaces    string      `json:"replaces,omitempty"`
	Mailbox     string      `json:"mailbox"`
	From        string      `json:"from,omitempty"`
	To          []string    `json:"to"`
	Cc          []string    `json:"cc"`
	Bcc         []string    `json:"bcc"`
	Subject     string      `json:"subject"`
	InReplyTo   string      `json:"in_reply_to,omitempty"`
	Attachments []draftFile `json:"attachments"`
	Size        int         `json:"size"`
	DryRun      bool        `json:"dry_run"`
}

func (r draftResult) RenderText(w io.Writer) {
	verb := map[string]string{"draft create": "Created draft", "draft update": "Updated draft", "draft discard": "Moved draft to Trash:"}[r.Action]
	if r.DryRun {
		verb = "Dry run, nothing was stored. Would have " + strings.ToLower(verb[:1]) + verb[1:]
	}
	if r.Ref == "" {
		// A dry run of create: there is no draft yet, so no ref.
		fmt.Fprintln(w, strings.Replace(verb, "created draft", "created this draft:", 1))
	} else {
		fmt.Fprintf(w, "%s %s\n", verb, r.Ref)
	}
	if r.Action == "draft discard" {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if r.Replaces != "" {
		fmt.Fprintf(tw, "Replaces:\t%s (now in Trash)\n", r.Replaces)
	}
	fmt.Fprintf(tw, "From:\t%s\n", r.From)
	fmt.Fprintf(tw, "To:\t%s\n", listOrDash(r.To))
	if len(r.Cc) > 0 {
		fmt.Fprintf(tw, "Cc:\t%s\n", strings.Join(r.Cc, ", "))
	}
	if len(r.Bcc) > 0 {
		fmt.Fprintf(tw, "Bcc:\t%s\n", strings.Join(r.Bcc, ", "))
	}
	fmt.Fprintf(tw, "Subject:\t%s\n", r.Subject)
	if r.InReplyTo != "" {
		fmt.Fprintf(tw, "In reply to:\t%s\n", r.InReplyTo)
	}
	for i, f := range r.Attachments {
		label := ""
		if i == 0 {
			label = "Attachments:"
		}
		fmt.Fprintf(tw, "%s\t[%d] %s (%s, %s)\n", label, f.Index, f.Name, f.Type, humanSize(f.Size))
	}
	tw.Flush()
	fmt.Fprintln(w, "Nothing has been sent.")
}

type draftRow struct {
	Ref         string `json:"ref"`
	Date        string `json:"date"`
	To          string `json:"to"`
	Subject     string `json:"subject"`
	Size        int64  `json:"size"`
	Attachments int    `json:"attachments"`
}

type draftList struct {
	Mailbox   string     `json:"mailbox"`
	Drafts    []draftRow `json:"drafts"`
	Total     int        `json:"total"`
	Untrusted []string   `json:"untrusted_fields"`
}

func (l draftList) RenderText(w io.Writer) {
	if len(l.Drafts) == 0 {
		fmt.Fprintln(w, "There are no drafts.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "REF\tDATE\tTO\tSIZE\tFILES\tSUBJECT")
	for _, d := range l.Drafts {
		date := strings.Replace(strings.TrimSuffix(d.Date, "Z"), "T", " ", 1)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", d.Ref, date, clip(dash(d.To), 32), humanSize(d.Size), d.Attachments, clip(d.Subject, 70))
	}
	tw.Flush()
	fmt.Fprintf(w, "\n%d of %s. Dates are UTC.\n", len(l.Drafts), plural(l.Total, "draft"))
}

type draftView struct {
	Ref            string          `json:"ref"`
	Date           string          `json:"date"`
	From           string          `json:"from"`
	To             []string        `json:"to"`
	Cc             []string        `json:"cc"`
	Bcc            []string        `json:"bcc"`
	Subject        string          `json:"subject"`
	InReplyTo      string          `json:"in_reply_to,omitempty"`
	Attachments    []attachmentRow `json:"attachments"`
	BodySource     string          `json:"body_source,omitempty"`
	BodyTruncated  bool            `json:"body_truncated"`
	BodyCharsTotal int             `json:"body_chars_total"`
	Body           string          `json:"body"`
	Untrusted      []string        `json:"untrusted_fields"`
}

func (v draftView) RenderText(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "Draft:\t%s\n", v.Ref)
	fmt.Fprintf(tw, "Saved:\t%s UTC\n", strings.Replace(strings.TrimSuffix(v.Date, "Z"), "T", " ", 1))
	fmt.Fprintf(tw, "From:\t%s\n", v.From)
	fmt.Fprintf(tw, "To:\t%s\n", listOrDash(v.To))
	if len(v.Cc) > 0 {
		fmt.Fprintf(tw, "Cc:\t%s\n", strings.Join(v.Cc, ", "))
	}
	if len(v.Bcc) > 0 {
		fmt.Fprintf(tw, "Bcc:\t%s\n", strings.Join(v.Bcc, ", "))
	}
	fmt.Fprintf(tw, "Subject:\t%s\n", v.Subject)
	if v.InReplyTo != "" {
		fmt.Fprintf(tw, "In reply to:\t%s\n", v.InReplyTo)
	}
	for i, at := range v.Attachments {
		label := ""
		if i == 0 {
			label = "Attachments:"
		}
		fmt.Fprintf(tw, "%s\t[%d] %s (%s, %s)\n", label, at.Index, at.Name, at.Type, humanSize(at.Size))
	}
	tw.Flush()
	fmt.Fprintf(w, "\n%s\n", v.Body)
	if v.BodyTruncated {
		fmt.Fprintf(w, "\nShowing %d of %d characters.\n", bodyChars(v.Body), v.BodyCharsTotal)
	}
}

// --- shared pieces --------------------------------------------------------------

func addrStrings(list []mail.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, mail.OneLine(a.Addr))
	}
	return out
}

func fromBridge(list []bridge.Address) []mail.Address {
	var out []mail.Address
	for _, a := range list {
		out = append(out, mail.Address{Name: a.Name, Addr: a.Addr})
	}
	return out
}

// draftSession is an open mailbox for an account whose Drafts the profile
// may work in.
func (a *app) draftSession(s *session, account string) (*mailbox, error) {
	m, err := a.openMailbox(s, account)
	if err != nil {
		return nil, err
	}
	if !m.has(bridge.Drafts) {
		m.close()
		return nil, output.Errorf(output.ExitPermission, output.CodePermissionDenied, "profile %q cannot open Drafts", s.res.Profile.Name)
	}
	return m, nil
}

// findDraft looks a ref up in Drafts and leaves Drafts open. A ref that
// names something else, or nothing, is not a draft.
func (m *mailbox) findDraft(r refs.Ref) (*bridge.Message, error) {
	text := r.String()
	missing := output.Errorf(output.ExitNotFound, output.CodeNotFound, "there is no draft %s", text).WithHint("`pmx draft ls` lists the drafts")
	var found []*bridge.Message
	if r.Scheme == refs.SchemeHeader {
		var err error
		if found, err = m.lookup(bridge.Drafts, bridge.InternalIDHeader, r.ID, r.Matches); err != nil {
			return nil, err
		}
	} else {
		loc, err := m.resolve(r)
		if err != nil {
			return nil, missing
		}
		again, err := m.lookupKey(bridge.Drafts, loc.msg)
		if err != nil {
			return nil, err
		}
		if again != nil {
			found = []*bridge.Message{again}
		}
	}
	switch {
	case len(found) == 0:
		return nil, missing
	case len(found) > 1:
		return nil, output.Errorf(output.ExitNotFound, output.CodeRefAmbiguous, "ref %s matches %d drafts", text, len(found))
	}
	if hidden, err := m.hidden(found[0]); err != nil {
		return nil, err
	} else if hidden {
		return nil, missing
	}
	if _, err := m.sess.Examine(bridge.Drafts); err != nil {
		return nil, bridgeError(err)
	}
	return found[0], nil
}

// draftRef builds the ref of a draft. Drafts are looked up in Drafts itself,
// which is small, so the ref carries no All Mail hint.
func (m *mailbox) draftRef(msg *bridge.Message) string {
	if msg.InternalID == "" {
		return ""
	}
	return refs.Header(m.account, msg.InternalID).String()
}

// sender is the address a message of an account is written from.
//
// An account writes from its Bridge address unless told otherwise. want, when
// not empty, picks another: it must be one of the account's own addresses,
// which the owner lists with `pmx auth addresses`. prefer are addresses to
// use if one of them is the account's, for example the recipients of the
// message a reply answers.
func sender(cfg *config.Config, account, want string, prefer ...string) (mail.Address, error) {
	own := cfg.Accounts[account].Senders()
	if len(own) == 0 {
		return mail.Address{}, output.Errorf(output.ExitUsage, output.CodeConfigInvalid,
			"account %q has no sender address: its bridge_user is not an email address", account).
			WithHint("ask the user to run `pmx auth addresses %s <address>`", account)
	}
	find := func(addr string) (string, bool) {
		for _, o := range own {
			if strings.EqualFold(o, strings.TrimSpace(addr)) {
				return o, true
			}
		}
		return "", false
	}
	if want != "" {
		if addr, ok := find(want); ok {
			return mail.Address{Addr: addr}, nil
		}
		return mail.Address{}, output.Errorf(output.ExitPermission, output.CodePermissionDenied,
			"%s is not an address of account %q", mail.OneLine(want), account).
			WithHint("it sends from: %s. The user adds one with `pmx auth addresses %s`", strings.Join(own, ", "), account)
	}
	for _, p := range prefer {
		if addr, ok := find(p); ok {
			return mail.Address{Addr: addr}, nil
		}
	}
	return mail.Address{Addr: own[0]}, nil
}

// inputRoots resolves the directories a profile may read files from.
// Directories that do not exist are left out.
func (a *app) inputRoots(p *config.Effective) []string {
	var roots []string
	for _, dir := range p.InputDirs() {
		switch {
		case dir == ".":
			dir = a.env.Cwd
		case dir == "~" || strings.HasPrefix(dir, "~/"):
			dir = filepath.Join(a.env.Home, strings.TrimPrefix(dir, "~"))
		}
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			roots = append(roots, real)
		}
	}
	return roots
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// readInput reads a file named by --attach or --body-file, under the rules
// of DESIGN.md §7.2: its real path must be inside one of the profile's
// attach_dirs, with no hidden part below that directory, and it is never one
// of pmx's own files. Each file read is noted for the audit log.
func (a *app) readInput(p *config.Effective, path, what string, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.env.Cwd, path)
	}
	refuse := func(format string, args ...any) ([]byte, error) {
		dirs := p.InputDirs()
		hint := "this profile reads files from: " + strings.Join(dirs, ", ") + " (\".\" is the working directory)"
		if len(dirs) == 0 {
			hint = "this profile's attach_dirs is empty, so it reads no files; pass the body with --body"
		}
		return nil, output.Errorf(output.ExitPermission, output.CodePermissionDenied, format, args...).WithHint("%s", hint)
	}
	roots := a.inputRoots(p)
	// Resolve links first: what counts is where the file really is.
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		// Do not say whether a file exists where the profile may not look.
		for _, root := range roots {
			if within(filepath.Clean(path), root) {
				return nil, output.Errorf(output.ExitNotFound, output.CodeNotFound, "%s %s does not exist", what, path)
			}
		}
		return refuse("%s %s is outside the directories this profile may read", what, path)
	}
	if err != nil {
		return nil, usagef("cannot read %s %s: %v", what, path, err)
	}
	var root string
	for _, r := range roots {
		if within(real, r) && len(r) > len(root) {
			root = r
		}
	}
	if root == "" {
		return refuse("%s %s is outside the directories this profile may read", what, path)
	}
	for _, own := range []string{a.paths.ConfigDir, filepath.Dir(a.paths.AuditFile)} {
		if ownReal, err := filepath.EvalSymlinks(own); err == nil && within(real, ownReal) {
			return refuse("%s %s is one of pmx's own files", what, path)
		}
	}
	rel, _ := filepath.Rel(root, real)
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") && part != "." {
			return refuse("%s %s has a hidden part in its path (%s); pmx does not read hidden files", what, path, part)
		}
	}
	info, err := os.Stat(real)
	switch {
	case err != nil:
		return nil, usagef("cannot read %s %s: %v", what, path, err)
	case !info.Mode().IsRegular():
		return nil, usagef("%s %s is not a regular file", what, path)
	case info.Size() > limit:
		return nil, usagef("%s %s is %s; the limit is %s", what, path, humanSize(info.Size()), humanSize(limit))
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return nil, usagef("cannot read %s %s: %v", what, path, err)
	}
	sum := sha256.Sum256(data)
	a.inputs = append(a.inputs, audit.File{Path: real, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
	return data, nil
}

// draftInput is what the flags of create and update say.
type draftInput struct {
	to, cc, bcc         []string
	from                string
	subject             string
	body, bodyFile      string
	attach              []string
	hasBody, hasSubject bool
}

func (in *draftInput) flags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringArrayVar(&in.to, "to", nil, "recipient; repeat the flag or separate addresses with commas")
	f.StringArrayVar(&in.cc, "cc", nil, "copy recipient")
	f.StringArrayVar(&in.bcc, "bcc", nil, "hidden copy recipient")
	f.StringVar(&in.from, "from", "", "address to write from: one of the account's own (default: its Bridge address)")
	f.StringVar(&in.subject, "subject", "", "subject line")
	f.StringVar(&in.body, "body", "", "the body as text, or - to read it from standard input")
	f.StringVar(&in.bodyFile, "body-file", "", "file holding the body as plain text")
	f.StringArrayVar(&in.attach, "attach", nil, "file to attach; repeat the flag for more")
}

// text returns the body the flags give, if they give one.
func (a *app) bodyText(p *config.Effective, cmd *cobra.Command, in *draftInput) (string, bool, error) {
	fromFlag, fromFile := cmd.Flags().Changed("body"), cmd.Flags().Changed("body-file")
	switch {
	case fromFlag && fromFile:
		return "", false, usagef("--body and --body-file exclude each other")
	case fromFile:
		data, err := a.readInput(p, in.bodyFile, "the body file", mail.MaxBodyBytes)
		return string(data), true, err
	case fromFlag && in.body == "-":
		if a.env.Stdin == nil {
			return "", false, usagef("--body - reads the body from standard input, and there is none")
		}
		data, err := io.ReadAll(io.LimitReader(a.env.Stdin, mail.MaxBodyBytes+1))
		if err != nil {
			return "", false, internal(fmt.Errorf("reading the body from standard input: %w", err))
		}
		return string(data), true, nil
	case fromFlag:
		return in.body, true, nil
	}
	return "", false, nil
}

func (a *app) attachments(p *config.Effective, paths []string) ([]mail.File, error) {
	var out []mail.File
	total := int64(0)
	for _, path := range paths {
		data, err := a.readInput(p, path, "the attachment", mail.MaxAttachmentBytes)
		if err != nil {
			return nil, err
		}
		if total += int64(len(data)); total > mail.MaxAttachmentBytes {
			return nil, usagef("the attachments are larger than %s together", humanSize(mail.MaxAttachmentBytes))
		}
		name := mail.SafeFilename(filepath.Base(path), "attachment")
		out = append(out, mail.File{Name: name, Type: mail.TypeOf(name), Data: data})
	}
	return out, nil
}

func parseList(flag string, values []string) ([]mail.Address, error) {
	list, err := mail.ParseAddresses(values...)
	if err != nil {
		return nil, usagef("%s: %v", flag, err)
	}
	return list, nil
}

// store appends a composed draft and reports it. With dry it only reports.
func (a *app) store(s *session, m *mailbox, action string, o *mail.Outgoing, dry bool) (draftResult, error) {
	res := draftResult{
		Action: action, Mailbox: bridge.Drafts, From: o.From.Addr, DryRun: dry,
		To: addrStrings(o.To), Cc: addrStrings(o.Cc), Bcc: addrStrings(o.Bcc),
		Subject: mail.OneLine(o.Subject), InReplyTo: o.InReplyTo, Attachments: []draftFile{},
	}
	for i, f := range o.Files {
		res.Attachments = append(res.Attachments, draftFile{Index: i, Name: mail.SafeFilename(f.Name, "attachment"), Type: f.Type, Size: int64(len(f.Data))})
	}
	raw, err := o.Bytes()
	if err != nil {
		return res, usagef("%v", err)
	}
	res.Size = len(raw)
	if dry {
		return res, nil
	}
	uid, err := m.sess.AppendDraft(raw)
	if err != nil {
		return res, bridgeError(err)
	}
	// Bridge gives the stored draft its Proton ID, which the ref is made of.
	for try := 0; try < 10 && res.Ref == ""; try++ {
		if try > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		if _, err := m.sess.Select(bridge.Drafts); err != nil { // a fresh look at the mailbox
			return res, bridgeError(err)
		}
		if _, err := m.sess.Examine(bridge.Drafts); err != nil {
			return res, bridgeError(err)
		}
		msgs, err := m.sess.Messages([]uint32{uid})
		if err != nil {
			return res, bridgeError(err)
		}
		if len(msgs) == 1 {
			res.Ref = m.draftRef(msgs[0])
		}
	}
	if res.Ref == "" {
		return res, output.Errorf(output.ExitBridge, output.CodeBridgeProtocol,
			"the draft was stored, but Bridge has not given it an ID yet").WithHint("`pmx draft ls` will list it")
	}
	return res, nil
}

func (a *app) auditDraft(s *session, res draftResult, err error) {
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	if res.DryRun {
		outcome = "dry_run:" + outcome
	}
	var list []string
	for _, r := range []string{res.Ref, res.Replaces} {
		if r != "" {
			list = append(list, r)
		}
	}
	a.auditWarn(audit.Entry{
		Event: audit.EventMutation, Profile: s.res.Profile.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
		Command: a.command, Refs: list, Result: outcome, Detail: "to " + strings.Join(append(append(append([]string{}, res.To...), res.Cc...), res.Bcc...), ","), Files: a.inputs,
	})
}

// --- commands -------------------------------------------------------------------

func (a *app) cmdDraft() *cobra.Command {
	return group("draft", "Write, change and discard drafts; nothing here sends mail",
		a.cmdDraftCreate(), a.cmdDraftLs(), a.cmdDraftShow(), a.cmdDraftUpdate(), a.cmdDraftDiscard())
}

func (a *app) cmdDraftCreate() *cobra.Command {
	var (
		in       draftInput
		replyTo  string
		replyAll bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Write a new draft, or a reply to a message, into Drafts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			var replyRef refs.Ref
			if replyTo != "" {
				// Replying means reading the original.
				if replyRef, err = a.parseRef(s, replyTo, config.CapMailRead); err != nil {
					return err
				}
				if a.flagAccount == "" {
					a.flagAccount = replyRef.Account
				}
			} else if replyAll {
				return usagef("--reply-all needs --reply-to <ref>")
			}
			accounts, err := a.accounts(s, config.CapDraft, false)
			if err != nil {
				return err
			}
			from, err := sender(s.cfg, accounts[0], in.from)
			if err != nil {
				return err
			}
			o := &mail.Outgoing{From: from, Subject: in.subject, Date: a.env.Now()}
			if o.To, err = parseList("--to", in.to); err != nil {
				return err
			}
			if o.Cc, err = parseList("--cc", in.cc); err != nil {
				return err
			}
			if o.Bcc, err = parseList("--bcc", in.bcc); err != nil {
				return err
			}
			text, ok, err := a.bodyText(s.res.Profile, cmd, &in)
			if err != nil {
				return err
			}
			if !ok {
				return usagef("a draft needs a body: --body <text>, --body - or --body-file <file>")
			}
			o.SetText(text)
			if o.Files, err = a.attachments(s.res.Profile, in.attach); err != nil {
				return err
			}
			if replyTo == "" && (len(o.To) == 0 || strings.TrimSpace(in.subject) == "") {
				return usagef("a new draft needs --to and --subject; a reply (--reply-to <ref>) takes them from the original")
			}

			m, err := a.draftSession(s, accounts[0])
			if err != nil {
				return err
			}
			defer m.close()
			if replyTo != "" {
				loc, err := m.resolve(replyRef)
				if err != nil {
					return err
				}
				if in.from == "" {
					// Answer from the address the original was written to.
					if o.From, err = sender(s.cfg, accounts[0], "", append(addrList(loc.msg.To), addrList(loc.msg.Cc)...)...); err != nil {
						return err
					}
				}
				reply(o, loc.msg, replyAll)
			}
			res, err := a.store(s, m, "draft create", o, a.flagDryRun || s.res.Profile.DryRun)
			a.auditDraft(s, res, err)
			if err != nil {
				return err
			}
			return a.emit(res)
		},
	}
	in.flags(cmd)
	cmd.Flags().StringVar(&replyTo, "reply-to", "", "ref of the message this draft answers; sets the recipient, the subject and the thread headers")
	cmd.Flags().BoolVar(&replyAll, "reply-all", false, "with --reply-to: also copy the original's other recipients")
	return cmd
}

// reply fills in what a reply takes from the message it answers: the thread
// headers always, and the recipient and subject where the caller gave none.
func reply(o *mail.Outgoing, orig *bridge.Message, all bool) {
	if orig.MessageID != "" {
		o.InReplyTo = orig.MessageID
		chain := orig.References
		if len(chain) == 0 {
			chain = orig.InReplyTo
		}
		seen := map[string]bool{}
		for _, id := range append(append([]string{}, chain...), orig.MessageID) {
			if id != "" && !seen[id] {
				seen[id] = true
				o.References = append(o.References, id)
			}
		}
	}
	if strings.TrimSpace(o.Subject) == "" {
		o.Subject = orig.Subject
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(orig.Subject)), "re:") {
			o.Subject = "Re: " + orig.Subject
		}
	}
	if len(o.To) == 0 {
		o.To = fromBridge(orig.ReplyTo)
		if len(o.To) == 0 {
			o.To = fromBridge(orig.From)
		}
	}
	if all {
		have := map[string]bool{strings.ToLower(o.From.Addr): true}
		for _, a := range append(append([]mail.Address{}, o.To...), o.Cc...) {
			have[strings.ToLower(a.Addr)] = true
		}
		for _, a := range append(fromBridge(orig.To), fromBridge(orig.Cc)...) {
			if !have[strings.ToLower(a.Addr)] {
				have[strings.ToLower(a.Addr)] = true
				o.Cc = append(o.Cc, a)
			}
		}
	}
}

func (a *app) cmdDraftLs() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List the drafts, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit < 1 || limit > maxLimit {
				return usagef("--limit must be between 1 and %d", maxLimit)
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			accounts, err := a.accounts(s, config.CapDraft, false)
			if err != nil {
				return err
			}
			m, err := a.draftSession(s, accounts[0])
			if err != nil {
				return err
			}
			defer m.close()
			if _, err := m.sess.Examine(bridge.Drafts); err != nil {
				return bridgeError(err)
			}
			uids, err := m.sess.Search(bridge.Criteria{})
			if err != nil {
				return bridgeError(err)
			}
			msgs, err := m.sess.Messages(uids)
			if err != nil {
				return bridgeError(err)
			}
			sort.Slice(msgs, func(i, j int) bool {
				if !msgs[i].Date.Equal(msgs[j].Date) {
					return msgs[i].Date.After(msgs[j].Date)
				}
				return msgs[i].UID > msgs[j].UID
			})
			out := draftList{Mailbox: bridge.Drafts, Drafts: []draftRow{}, Untrusted: []string{"to", "subject"}}
			for _, msg := range msgs {
				if hidden, err := m.hidden(msg); err != nil {
					return err
				} else if hidden {
					continue
				}
				out.Total++
				if len(out.Drafts) < limit {
					out.Drafts = append(out.Drafts, draftRow{
						Ref: m.draftRef(msg), Date: stamp(msg), To: strings.Join(addrList(msg.To), ", "),
						Subject: mail.OneLine(msg.Subject), Size: msg.Size, Attachments: len(mail.Attachments(msg.Parts)),
					})
				}
			}
			return a.emit(out)
		},
	}
	cmd.Flags().IntVar(&limit, "limit", defaultLimit, fmt.Sprintf("drafts to list, at most %d", maxLimit))
	return cmd
}

func (a *app) cmdDraftShow() *cobra.Command {
	var maxChars int
	cmd := &cobra.Command{
		Use:   "show <ref>",
		Short: "Show one draft: recipients, subject, attachments and text",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxChars < 0 {
				return usagef("--max-chars cannot be negative")
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapDraft)
			if err != nil {
				return err
			}
			m, err := a.draftSession(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			msg, err := m.findDraft(ref)
			if err != nil {
				return err
			}
			from, _ := firstAddr(msg.From)
			out := draftView{
				Ref: m.draftRef(msg), Date: stamp(msg), From: from, To: addrList(msg.To), Cc: addrList(msg.Cc), Bcc: addrList(msg.Bcc),
				Subject: mail.OneLine(msg.Subject), Attachments: attachmentRows(msg),
				Untrusted: []string{"to", "cc", "bcc", "subject", "attachments", "body"},
			}
			if len(msg.InReplyTo) > 0 {
				out.InReplyTo = mail.OneLine(msg.InReplyTo[0])
			}
			b, err := m.body(msg, bodyText, false, mail.ShortLink)
			if err != nil {
				return err
			}
			limit, _ := bodyLimit(m.p, maxChars)
			text, total, truncated := mail.Window(b.text, 0, limit)
			out.Body, out.BodyCharsTotal, out.BodyTruncated, out.BodySource = mail.Wrap(text), total, truncated || b.cut, b.source
			return a.emit(out)
		},
	}
	cmd.Flags().IntVar(&maxChars, "max-chars", 0, "return at most this many characters of the body (default and ceiling: the profile's max_body_chars)")
	return cmd
}

// maxDraftBytes bounds a draft read back for an update: the attachments
// Proton allows, base64-encoded, with room for the rest.
const maxDraftBytes = 40 << 20

func (a *app) cmdDraftUpdate() *cobra.Command {
	var (
		in     draftInput
		remove []int
	)
	cmd := &cobra.Command{
		Use:   "update <ref>",
		Short: "Change a draft; what no flag names stays as it is",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := cmd.Flags().Changed
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapDraft)
			if err != nil {
				return err
			}
			text, hasText, err := a.bodyText(s.res.Profile, cmd, &in)
			if err != nil {
				return err
			}
			files, err := a.attachments(s.res.Profile, in.attach)
			if err != nil {
				return err
			}
			if !hasText && len(files) == 0 && len(remove) == 0 && !changed("to") && !changed("cc") && !changed("bcc") && !changed("subject") && !changed("from") {
				return usagef("say what to change: --from, --to, --cc, --bcc, --subject, --body, --body-file, --attach or --remove-attachment")
			}
			if _, err := sender(s.cfg, ref.Account, in.from); err != nil {
				return err
			}
			m, err := a.draftSession(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			old, err := m.findDraft(ref)
			if err != nil {
				return err
			}
			var raw bytes.Buffer
			if found, err := m.sess.Part(old.UID, nil, &raw, maxDraftBytes); err != nil {
				return bridgeError(err)
			} else if !found {
				return staleRef(ref.String())
			}
			o, err := mail.ParseOutgoing(raw.Bytes())
			if err != nil {
				return internal(fmt.Errorf("the stored draft could not be read: %w", err))
			}
			// The draft keeps its sender unless --from names another, or the
			// address is no longer one of the account's.
			if o.From, err = sender(s.cfg, ref.Account, in.from, o.From.Addr); err != nil {
				return err
			}
			o.Date = a.env.Now()
			if changed("to") {
				if o.To, err = parseList("--to", in.to); err != nil {
					return err
				}
			}
			if changed("cc") {
				if o.Cc, err = parseList("--cc", in.cc); err != nil {
					return err
				}
			}
			if changed("bcc") {
				if o.Bcc, err = parseList("--bcc", in.bcc); err != nil {
					return err
				}
			}
			if changed("subject") {
				o.Subject = in.subject
			}
			if hasText {
				o.SetText(text)
			}
			drop := map[int]bool{}
			for _, i := range remove {
				if i < 0 || i >= len(o.Files) {
					return output.Errorf(output.ExitNotFound, output.CodeNotFound, "the draft has no attachment %d (it has %d)", i, len(o.Files)).
						WithHint("`pmx draft show %s` lists them", ref.String())
				}
				drop[i] = true
			}
			var kept []mail.File
			for i, f := range o.Files {
				if !drop[i] {
					kept = append(kept, f)
				}
			}
			o.Files = append(kept, files...)

			dry := a.flagDryRun || s.res.Profile.DryRun
			res, err := a.store(s, m, "draft update", o, dry)
			res.Replaces = m.draftRef(old)
			if err == nil && !dry {
				// IMAP cannot edit a message. The new draft is stored first,
				// and only then does the old one go to Trash.
				if err = m.trashDraft(old.UID); err != nil {
					err = output.Errorf(output.ExitBridge, output.CodeBridgeProtocol,
						"the changed draft was stored as %s, but the old one could not be moved to Trash: %s", res.Ref, toError(err).Message).
						WithHint("`pmx draft discard %s` removes the old one", res.Replaces)
				}
			}
			if dry {
				res.Ref = res.Replaces
			}
			a.auditDraft(s, res, err)
			if err != nil {
				return err
			}
			return a.emit(res)
		},
	}
	in.flags(cmd)
	cmd.Flags().IntSliceVar(&remove, "remove-attachment", nil, "index of an attachment to take off, from `pmx draft show`; repeat the flag for more")
	return cmd
}

// trashDraft moves a draft to Trash. pmx never expunges in Drafts: that
// deletes for good (DESIGN.md §3, §12.1), and Trash keeps the way back open.
func (m *mailbox) trashDraft(uid uint32) error {
	if _, err := m.sess.Select(bridge.Drafts); err != nil {
		return err
	}
	return m.sess.Move([]uint32{uid}, bridge.Trash)
}

func (a *app) cmdDraftDiscard() *cobra.Command {
	return &cobra.Command{
		Use:   "discard <ref>",
		Short: "Move a draft to Trash",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ref, err := a.parseRef(s, args[0], config.CapDraft)
			if err != nil {
				return err
			}
			m, err := a.draftSession(s, ref.Account)
			if err != nil {
				return err
			}
			defer m.close()
			msg, err := m.findDraft(ref)
			if err != nil {
				return err
			}
			res := draftResult{
				Action: "draft discard", Ref: m.draftRef(msg), Mailbox: bridge.Trash, DryRun: a.flagDryRun || s.res.Profile.DryRun,
				To: addrList(msg.To), Cc: addrList(msg.Cc), Bcc: addrList(msg.Bcc), Subject: mail.OneLine(msg.Subject), Attachments: []draftFile{},
				Size: int(msg.Size),
			}
			if !res.DryRun {
				if err = m.trashDraft(msg.UID); err != nil {
					err = bridgeError(err)
				}
			}
			a.auditDraft(s, res, err)
			if err != nil {
				return err
			}
			return a.emit(res)
		},
	}
}
