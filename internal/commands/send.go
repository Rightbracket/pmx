package commands

import (
	"bytes"
	"fmt"
	"io"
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

type sendResult struct {
	Action string `json:"action"` // send or send direct
	// Sent is true once Bridge has accepted the message.
	Sent bool `json:"sent"`
	// Draft is the ref of the draft that was sent; it is in Trash afterwards
	// when DraftRemoved is true.
	Draft        string      `json:"draft,omitempty"`
	DraftRemoved bool        `json:"draft_removed,omitempty"`
	From         string      `json:"from"`
	To           []string    `json:"to"`
	Cc           []string    `json:"cc"`
	Bcc          []string    `json:"bcc"`
	Subject      string      `json:"subject"`
	InReplyTo    string      `json:"in_reply_to,omitempty"`
	Attachments  []draftFile `json:"attachments"`
	Size         int         `json:"size"`
	// SentToday counts this profile's sends in the last 24 hours, this one
	// included; MaxPerDay is its limit, 0 for none.
	SentToday int    `json:"sent_today"`
	MaxPerDay int    `json:"max_per_day"`
	DryRun    bool   `json:"dry_run"`
	Note      string `json:"note,omitempty"`
}

func (r sendResult) RenderText(w io.Writer) {
	all := append(append(append([]string{}, r.To...), r.Cc...), r.Bcc...)
	switch {
	case r.DryRun:
		fmt.Fprintf(w, "Dry run, nothing was sent. Would have sent this to %s:\n", plural(len(all), "recipient"))
	default:
		fmt.Fprintf(w, "Sent to %s.\n", plural(len(all), "recipient"))
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "From:\t%s\n", r.From)
	fmt.Fprintf(tw, "To:\t%s\n", listOrDash(r.To))
	if len(r.Cc) > 0 {
		fmt.Fprintf(tw, "Cc:\t%s\n", strings.Join(r.Cc, ", "))
	}
	if len(r.Bcc) > 0 {
		fmt.Fprintf(tw, "Bcc:\t%s\n", strings.Join(r.Bcc, ", "))
	}
	fmt.Fprintf(tw, "Subject:\t%s\n", r.Subject)
	for i, f := range r.Attachments {
		label := ""
		if i == 0 {
			label = "Attachments:"
		}
		fmt.Fprintf(tw, "%s\t[%d] %s (%s, %s)\n", label, f.Index, f.Name, f.Type, humanSize(f.Size))
	}
	if r.MaxPerDay > 0 {
		fmt.Fprintf(tw, "Sent in 24 h:\t%d of %d\n", r.SentToday, r.MaxPerDay)
	}
	tw.Flush()
	if r.Note != "" {
		fmt.Fprintln(w, r.Note)
	}
}

// sendGate checks a message against the profile's [send] table (DESIGN.md
// §7.1, §7.2). It does not count the daily limit; allowance does.
func sendGate(p *config.Effective, o *mail.Outgoing, direct bool) error {
	no := func(format string, args ...any) *output.Error {
		return output.Errorf(output.ExitPermission, output.CodePermissionDenied, format, args...)
	}
	if p.Send == nil {
		return no("profile %q has no [send] table, so it cannot send", p.Name).
			WithHint("ask the user to add one with `pmx profile edit %s`: it names the recipients this profile may write to", p.Name)
	}
	if direct && p.Send.RequireDraft {
		return no("profile %q must send from a draft (require_draft)", p.Name).
			WithHint("write it with `pmx draft create`, then `pmx send <draft-ref>`")
	}
	all := append(append(append([]mail.Address{}, o.To...), o.Cc...), o.Bcc...)
	if len(all) == 0 {
		return usagef("the message has no recipient")
	}
	var refused []string
	for _, a := range all {
		if !p.Send.RecipientAllowed(a.Addr) {
			refused = append(refused, mail.OneLine(a.Addr))
		}
	}
	if len(refused) > 0 {
		allowed := "nobody (recipients_allow is empty)"
		if len(p.Send.RecipientsAllow) > 0 {
			allowed = strings.Join(p.Send.RecipientsAllow, ", ")
		}
		return no("profile %q may not send to %s", p.Name, strings.Join(refused, ", ")).
			WithHint("it may send to: %s. Nothing was sent", allowed)
	}
	if len(o.Files) > 0 && !p.Send.Attachments {
		return no("profile %q may not send attachments, and this message has %d", p.Name, len(o.Files)).
			WithHint("the user can send it from Proton's own apps, or set attachments = true in the profile's [send] table")
	}
	return nil
}

// allowance counts the profile's sends of the last 24 hours and refuses one
// more when the daily limit is reached. The count comes from the audit log.
func (a *app) allowance(p *config.Effective) (used int, err error) {
	since := a.env.Now().Add(-24 * time.Hour)
	used, cerr := a.audit.Count(func(e audit.Entry) bool {
		if e.Event != audit.EventSend || e.Result != audit.ResultStarted || e.Profile != p.Name {
			return false
		}
		t, err := time.Parse(time.RFC3339, e.Time)
		return err != nil || t.After(since)
	})
	if cerr != nil {
		return 0, internal(fmt.Errorf("the audit log, which counts sends, cannot be read: %w", cerr))
	}
	if p.Send.MaxPerDay > 0 && used >= p.Send.MaxPerDay {
		return used, output.Errorf(output.ExitPermission, output.CodeRateLimited,
			"profile %q has sent %d messages in the last 24 hours; its limit is %d", p.Name, used, p.Send.MaxPerDay).
			WithHint("nothing was sent; try again later, or ask the user")
	}
	return used, nil
}

// deliver gates, counts and sends one message. A send is written to the
// audit log before it goes out: if that cannot be done, nothing is sent.
func (a *app) deliver(s *session, account string, o *mail.Outgoing, res *sendResult, direct bool) error {
	p := s.res.Profile
	res.From, res.To, res.Cc, res.Bcc = o.From.Addr, addrStrings(o.To), addrStrings(o.Cc), addrStrings(o.Bcc)
	res.Subject, res.InReplyTo, res.Attachments = mail.OneLine(o.Subject), o.InReplyTo, []draftFile{}
	for i, f := range o.Files {
		res.Attachments = append(res.Attachments, draftFile{Index: i, Name: mail.SafeFilename(f.Name, "attachment"), Type: f.Type, Size: int64(len(f.Data))})
	}
	entry := audit.Entry{
		Event: audit.EventSend, Profile: p.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource, Command: a.command,
		Detail: "to " + strings.Join(append(append(append([]string{}, res.To...), res.Cc...), res.Bcc...), ","), Files: a.inputs,
	}
	if res.Draft != "" {
		entry.Refs = []string{res.Draft}
	}
	finish := func(result string, err error) error {
		entry.Result = result
		if res.DryRun {
			entry.Result = "dry_run:" + result
		}
		a.auditWarn(entry)
		return err
	}

	if err := sendGate(p, o, direct); err != nil {
		return finish("refused", err)
	}
	used, err := a.allowance(p)
	res.SentToday, res.MaxPerDay = used, p.Send.MaxPerDay
	if err != nil {
		return finish("refused", err)
	}
	// The envelope carries the hidden recipients; the message does not.
	var rcpts []string
	for _, addr := range append(append(append([]mail.Address{}, o.To...), o.Cc...), o.Bcc...) {
		rcpts = append(rcpts, addr.Addr)
	}
	wire := *o
	wire.Bcc, wire.Date = nil, a.env.Now()
	raw, err := wire.Bytes()
	if err != nil {
		return finish("failed", usagef("%v", err))
	}
	res.Size = len(raw)
	if res.DryRun {
		return finish("ok", nil)
	}
	acct, password, err := a.login(s.cfg, account)
	if err != nil {
		return finish("failed", err)
	}
	started := entry
	started.Result = audit.ResultStarted
	if err := a.audit.Append(started); err != nil {
		return finish("failed", internal(fmt.Errorf("the send could not be written to the audit log, so nothing was sent: %w", err)))
	}
	res.SentToday = used + 1
	if err := bridge.Send(bridge.Options{Addr: s.cfg.Bridge.SMTP, PinSHA256: s.cfg.Bridge.CertSHA256}, acct.BridgeUser, password, o.From.Addr, rcpts, raw); err != nil {
		return finish("failed", bridgeError(err))
	}
	res.Sent = true
	return finish("ok", nil)
}

func (a *app) cmdSend() *cobra.Command {
	var in draftInput
	cmd := &cobra.Command{
		Use:   "send [<draft-ref>]",
		Short: "Send a draft, or with --to and --subject write and send in one step",
		Long: "Send a draft: pmx send <draft-ref>.\n" +
			"Or write and send in one step: pmx send --to … --subject … --body …, which needs the send.direct capability.\n" +
			"Both need a [send] table in the profile, and only reach the recipients it allows.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			composing := false
			for _, name := range []string{"to", "cc", "bcc", "from", "subject", "body", "body-file", "attach"} {
				composing = composing || cmd.Flags().Changed(name)
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			dry := a.flagDryRun || s.res.Profile.DryRun
			if len(args) == 1 {
				if composing {
					return usagef("a draft is sent as it is; change it first with `pmx draft update`")
				}
				return a.sendDraft(s, args[0], dry)
			}
			if !composing {
				return usagef("say what to send: a draft ref, or --to, --subject and a body")
			}
			return a.sendDirect(s, cmd, &in, dry)
		},
	}
	in.flags(cmd)
	return cmd
}

func (a *app) sendDraft(s *session, text string, dry bool) error {
	ref, err := a.parseRef(s, text, config.CapSend)
	if err != nil {
		return err
	}
	m, err := a.draftSession(s, ref.Account)
	if err != nil {
		return err
	}
	defer m.close()
	draft, err := m.findDraft(ref)
	if err != nil {
		return err
	}
	var raw bytes.Buffer
	if found, err := m.sess.Part(draft.UID, nil, &raw, maxDraftBytes); err != nil {
		return bridgeError(err)
	} else if !found {
		return staleRef(ref.String())
	}
	o, err := mail.ParseOutgoing(raw.Bytes())
	if err != nil {
		return internal(fmt.Errorf("the stored draft could not be read: %w", err))
	}
	if o.From, err = sender(s.cfg, ref.Account, "", o.From.Addr); err != nil {
		return err
	}
	res := sendResult{Action: "send", Draft: m.draftRef(draft), DryRun: dry}
	if err := a.deliver(s, ref.Account, o, &res, false); err != nil {
		return err
	}
	if res.Sent {
		// Bridge files what it sent under Sent. The draft has done its job.
		if err := m.trashDraft(draft.UID); err != nil {
			res.Note = "The message was sent, but its draft could not be moved to Trash: " + toError(bridgeError(err)).Message
		} else {
			res.DraftRemoved = true
		}
	}
	return a.emit(res)
}

func (a *app) sendDirect(s *session, cmd *cobra.Command, in *draftInput, dry bool) error {
	accounts, err := a.accounts(s, config.CapSendDirect, false)
	if err != nil {
		return err
	}
	from, err := sender(s.cfg, accounts[0], in.from)
	if err != nil {
		return err
	}
	o := &mail.Outgoing{From: from, Subject: in.subject}
	if o.To, err = parseList("--to", in.to); err != nil {
		return err
	}
	if o.Cc, err = parseList("--cc", in.cc); err != nil {
		return err
	}
	if o.Bcc, err = parseList("--bcc", in.bcc); err != nil {
		return err
	}
	if len(o.To) == 0 || strings.TrimSpace(in.subject) == "" {
		return usagef("sending in one step needs --to and --subject")
	}
	text, ok, err := a.bodyText(s.res.Profile, cmd, in)
	if err != nil {
		return err
	}
	if !ok {
		return usagef("a message needs a body: --body <text>, --body - or --body-file <file>")
	}
	o.SetText(text)
	if o.Files, err = a.attachments(s.res.Profile, in.attach); err != nil {
		return err
	}
	res := sendResult{Action: "send direct", DryRun: dry}
	if err := a.deliver(s, accounts[0], o, &res, true); err != nil {
		return err
	}
	return a.emit(res)
}
