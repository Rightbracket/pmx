package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/audit"
	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/output"
	"github.com/Rightbracket/pmx/internal/refs"
)

// maxRefs bounds one bulk command, so a runaway pipe cannot rewrite a
// mailbox. --max-refs raises it on purpose, up to maxRefsCeiling.
const (
	maxRefs        = 500
	maxRefsCeiling = 5000
)

// bulkFlags adds the flags every command that changes many messages has.
func (a *app) bulkFlags(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().IntVar(&a.flagMaxRefs, "max-refs", maxRefs, fmt.Sprintf("the most refs this command may take, up to %d; a guard against a runaway pipe", maxRefsCeiling))
	return cmd
}

// mutationRow is the outcome for one ref of a bulk command.
type mutationRow struct {
	Ref string `json:"ref"`
	// OK is false when nothing was done for this ref; Error and Message say why.
	OK bool `json:"ok"`
	// Changed is false when the message was already as asked.
	Changed bool `json:"changed"`
	// Flags is only present for `pmx flag`: the flags after the change.
	Flags   *string `json:"flags,omitempty"`
	Error   string  `json:"error"`
	Message string  `json:"message"`
}

type mutationResult struct {
	Action string `json:"action"`
	// Mailbox is the folder or label the command worked with, as an IMAP path.
	Mailbox string `json:"mailbox,omitempty"`
	// DryRun is true when nothing was changed: the rows say what would be.
	DryRun    bool          `json:"dry_run"`
	Changed   int           `json:"changed"`
	Unchanged int           `json:"unchanged"`
	Failed    int           `json:"failed"`
	Results   []mutationRow `json:"results"`
}

func (r mutationResult) RenderText(w io.Writer) {
	what := r.Action
	if r.Mailbox != "" {
		what += " " + r.Mailbox
	}
	fmt.Fprintf(w, "%s: %d changed, %d unchanged, %d failed\n", what, r.Changed, r.Unchanged, r.Failed)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, row := range r.Results {
		state := "unchanged"
		switch {
		case !row.OK:
			state = "FAILED\t" + row.Error + ": " + row.Message
		case row.Changed && r.DryRun:
			state = "would change"
		case row.Changed:
			state = "changed"
		}
		if row.OK && row.Flags != nil {
			state += "\t" + dash(strings.ReplaceAll(*row.Flags, "|", ", "))
		}
		fmt.Fprintf(tw, "  %s\t%s\n", row.Ref, state)
	}
	tw.Flush()
	if r.DryRun {
		fmt.Fprintln(w, "Dry run: nothing was changed.")
	}
}

// item is one ref of a bulk command on its way through.
type item struct {
	loc *located
	row *mutationRow
	err *output.Error
}

func toError(err error) *output.Error {
	var oe *output.Error
	if errors.As(err, &oe) {
		return oe
	}
	return bridgeError(err)
}

func (it *item) fail(err error) {
	it.err = toError(err)
	it.row.OK, it.row.Changed = false, false
	it.row.Error, it.row.Message = it.err.Code, it.err.Message
}

func failAll(items []*item, err error) {
	for _, it := range items {
		it.fail(err)
	}
}

// refList gathers the refs of a bulk command: its arguments, and for the
// argument "-" the lines of standard input. A line counts when its first
// word is a ref, so the output of `pmx search` can be piped in as it is;
// headings and other lines are skipped.
func (a *app) refList(args []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(text string) {
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	for _, arg := range args {
		if arg != "-" {
			add(arg)
			continue
		}
		if a.env.Stdin == nil {
			return nil, usagef("\"-\" reads refs from standard input, and there is none")
		}
		sc := bufio.NewScanner(a.env.Stdin)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			fields := strings.FieldsFunc(sc.Text(), func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
			if len(fields) == 0 {
				continue
			}
			word := strings.Trim(fields[0], `"`)
			if _, err := refs.Parse(word); err == nil {
				add(word)
			} else if strings.Contains(word, ".h_") || strings.Contains(word, ".m_") {
				return nil, usagef("%v", err).WithHint("refs come from `pmx search`; pass them unchanged")
			}
		}
		if err := sc.Err(); err != nil {
			return nil, internal(fmt.Errorf("reading refs from standard input: %w", err))
		}
	}
	switch {
	case len(out) == 0:
		return nil, usagef("no refs given").WithHint("pass refs as arguments, or \"-\" to read them from standard input, one per line")
	}
	return out, nil
}

// plan is what one bulk command does.
type plan struct {
	action string
	cap    string
	// detail goes into the audit log next to the command.
	detail string
	// prepare checks the command's folder or label against the mailboxes and
	// the profile, before any ref is looked up, and returns its IMAP path.
	prepare func(m *mailbox) (string, error)
	// max is the most refs one command takes; 0 means maxRefs.
	max int
	// apply changes the messages, or with dry only fills in what it would do.
	// It reports failures on the items.
	apply func(m *mailbox, target string, items []*item, dry bool)
}

// organize runs a bulk command: every ref is checked before anything is
// changed, then each one gets its own result (DESIGN.md §5, §6).
func (a *app) organize(p plan, args []string) error {
	texts, err := a.refList(args)
	if err != nil {
		return err
	}
	switch limit := a.flagMaxRefs; {
	case p.max > 0 && len(texts) > p.max:
		return usagef("%d refs given; `pmx %s` takes at most %d at a time", len(texts), a.command, p.max)
	case p.max > 0:
	case limit < 1 || limit > maxRefsCeiling:
		return usagef("--max-refs must be between 1 and %d", maxRefsCeiling)
	case len(texts) > limit:
		return usagef("%d refs given; this command takes at most %d", len(texts), limit).
			WithHint("if that many is intended, pass --max-refs %d (the ceiling is %d)", len(texts), maxRefsCeiling)
	}
	s, err := a.resolve()
	if err != nil {
		return err
	}
	parsed := make([]refs.Ref, len(texts))
	for i, text := range texts {
		if parsed[i], err = a.parseRef(s, text, p.cap); err != nil {
			return err
		}
		if parsed[i].Account != parsed[0].Account {
			return usagef("the refs belong to accounts %q and %q; run the command once per account", parsed[0].Account, parsed[i].Account)
		}
	}
	m, err := a.openMailbox(s, parsed[0].Account)
	if err != nil {
		return err
	}
	defer m.close()
	target := ""
	if p.prepare != nil {
		if target, err = p.prepare(m); err != nil {
			return err
		}
	}
	dry := a.flagDryRun || s.res.Profile.DryRun

	res := mutationResult{Action: p.action, Mailbox: target, DryRun: dry, Results: make([]mutationRow, len(texts))}
	locs, errs := m.resolveAll(parsed)
	all := make([]*item, len(texts))
	var found []*item
	for i := range texts {
		it := &item{row: &res.Results[i]}
		it.row.Ref = texts[i]
		all[i] = it
		if errs[i] != nil {
			it.fail(errs[i])
			continue
		}
		it.loc, it.row.Ref, it.row.OK = locs[i], locs[i].ref, true
		found = append(found, it)
	}
	if len(found) > 0 {
		p.apply(m, target, found, dry)
	}

	var auditRefs []string
	for _, it := range all {
		auditRefs = append(auditRefs, it.row.Ref)
		switch {
		case !it.row.OK:
			res.Failed++
		case it.row.Changed:
			res.Changed++
		default:
			res.Unchanged++
		}
	}
	outcome := "ok"
	switch {
	case res.Failed == len(all):
		outcome = "failed"
	case res.Failed > 0:
		outcome = "partial"
	}
	if dry {
		outcome = "dry_run:" + outcome
	}
	detail := p.detail
	if target != "" {
		detail = strings.TrimSpace(detail + " " + target)
	}
	a.auditWarn(audit.Entry{
		Event: audit.EventMutation, Profile: s.res.Profile.Name, ProfileSource: s.res.ProfileSource, CodeSource: s.res.CodeSource,
		Command: a.command, Refs: auditRefs, Result: outcome, Detail: detail,
	})

	if len(all) == 1 && res.Failed == 1 {
		return all[0].err // one ref, one failure: the plain error says it best
	}
	if err := a.emit(res); err != nil {
		return err
	}
	if res.Failed > 0 {
		return exitOnly{output.ExitPartial}
	}
	return nil
}

// bySource groups items by the mailbox each message was found in, keeping
// the order of first appearance.
func bySource(items []*item) (order []string, groups map[string][]*item) {
	groups = map[string][]*item{}
	for _, it := range items {
		if _, ok := groups[it.loc.mailbox]; !ok {
			order = append(order, it.loc.mailbox)
		}
		groups[it.loc.mailbox] = append(groups[it.loc.mailbox], it)
	}
	return order, groups
}

func uidsOf(items []*item) []uint32 {
	out := make([]uint32, len(items))
	for i, it := range items {
		out[i] = it.loc.msg.UID
	}
	return out
}

// present finds which of the items' messages are in a mailbox, and under
// which UIDs: one search for all of them.
func (m *mailbox) present(path string, items []*item) (map[string][]uint32, error) {
	var wanted []bridge.HeaderMatch
	keys := map[string]bool{}
	for _, it := range items {
		if match, ok := identity(it.loc.msg); ok {
			wanted = append(wanted, match)
			keys[it.loc.msg.Key()] = true
		}
	}
	out := map[string][]uint32{}
	if len(wanted) == 0 {
		return out, nil
	}
	if _, err := m.sess.Examine(path); err != nil {
		return nil, bridgeError(err)
	}
	uids, err := m.sess.Search(bridge.Criteria{AnyHeader: wanted})
	if err != nil {
		return nil, bridgeError(err)
	}
	found, err := m.sess.Keys(uids)
	if err != nil {
		return nil, bridgeError(err)
	}
	for uid, key := range found {
		if keys[key] {
			out[key] = append(out[key], uid)
		}
	}
	return out, nil
}

// --- flag ---------------------------------------------------------------------

func (a *app) cmdFlag() *cobra.Command {
	var read, unread, star, unstar bool
	cmd := &cobra.Command{
		Use:   "flag <ref...>",
		Short: "Mark messages read or unread, starred or not",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if read && unread {
				return usagef("--read and --unread exclude each other")
			}
			if star && unstar {
				return usagef("--star and --unstar exclude each other")
			}
			var change bridge.FlagChange
			var words []string
			if read || unread {
				change.Read = &read
				words = append(words, map[bool]string{true: "read", false: "unread"}[read])
			}
			if star || unstar {
				change.Star = &star
				words = append(words, map[bool]string{true: "star", false: "unstar"}[star])
			}
			if len(words) == 0 {
				return usagef("say what to change: --read, --unread, --star or --unstar")
			}
			return a.organize(plan{
				action: "flag " + strings.Join(words, " "), cap: config.CapFlag, detail: strings.Join(words, " "),
				apply: func(m *mailbox, _ string, items []*item, dry bool) { m.applyFlags(items, change, dry) },
			}, args)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&read, "read", false, "mark as read")
	f.BoolVar(&unread, "unread", false, "mark as unread")
	f.BoolVar(&star, "star", false, "add the star")
	f.BoolVar(&unstar, "unstar", false, "remove the star")
	return a.bulkFlags(cmd)
}

func (m *mailbox) applyFlags(items []*item, change bridge.FlagChange, dry bool) {
	after := func(it *item, f bridge.Flags) {
		msg := *it.loc.msg
		it.row.Changed = msg.Unread != f.Unread || msg.Starred != f.Starred
		msg.Unread, msg.Starred = f.Unread, f.Starred
		words := flagWords(&msg)
		it.row.Flags = &words
	}
	asked := func(it *item) bridge.Flags {
		f := bridge.Flags{Unread: it.loc.msg.Unread, Starred: it.loc.msg.Starred}
		if change.Read != nil {
			f.Unread = !*change.Read
		}
		if change.Star != nil {
			f.Starred = *change.Star
		}
		return f
	}
	order, groups := bySource(items)
	for _, src := range order {
		group := groups[src]
		if dry {
			for _, it := range group {
				after(it, asked(it))
			}
			continue
		}
		if _, err := m.sess.Select(src); err != nil {
			failAll(group, err)
			continue
		}
		got, err := m.sess.SetFlags(uidsOf(group), change)
		if err != nil {
			failAll(group, err)
			continue
		}
		// A server may leave a message out of its answer when nothing
		// changed for it. Those are checked, so a message that has gone is
		// not reported as done.
		var silent []uint32
		for _, it := range group {
			if _, ok := got[it.loc.msg.UID]; !ok {
				silent = append(silent, it.loc.msg.UID)
			}
		}
		still := map[uint32]bool{}
		if len(silent) > 0 {
			msgs, err := m.sess.Messages(silent)
			if err != nil {
				failAll(group, err)
				continue
			}
			for _, msg := range msgs {
				still[msg.UID] = true
			}
		}
		for _, it := range group {
			f, ok := got[it.loc.msg.UID]
			switch {
			case ok:
				// The answer to pmx's own STORE is what counts: a read made
				// right after it can be stale (DESIGN.md §3).
				after(it, f)
			case still[it.loc.msg.UID]:
				after(it, asked(it))
			default:
				it.fail(staleRef(it.row.Ref))
			}
		}
	}
}

// --- move ---------------------------------------------------------------------

// moveSystemTargets are the system mailboxes `pmx move` may file into. Trash
// has its own command and capability; the others are not places to file mail.
var moveSystemTargets = []string{bridge.Inbox, bridge.Archive, bridge.Spam}

func (a *app) cmdMove() *cobra.Command {
	var to string
	cmd := &cobra.Command{
		Use:   "move <ref...> --to <folder>",
		Short: "Move messages to a folder, Archive, INBOX or Spam",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if to == "" {
				return usagef("--to <folder> is required")
			}
			return a.organize(plan{
				action: "move to", cap: config.CapMove, detail: "to",
				prepare: func(m *mailbox) (string, error) { return m.moveTarget(to) },
				apply:   func(m *mailbox, target string, items []*item, dry bool) { m.moveTo(target, items, dry, false) },
			}, args)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "where to: a folder name, Archive, INBOX or Spam")
	return a.bulkFlags(cmd)
}

func (m *mailbox) moveTarget(name string) (string, error) {
	if strings.EqualFold(name, bridge.Trash) {
		return "", usagef("`pmx move` does not move to Trash").WithHint("moving to Trash is `pmx trash`, which has its own capability")
	}
	b, err := m.pick(name, bridge.KindFolder, bridge.KindSystem)
	if err != nil {
		return "", err
	}
	if b.Kind == bridge.KindSystem {
		ok := false
		for _, s := range moveSystemTargets {
			ok = ok || b.Path == s
		}
		if !ok {
			return "", usagef("%s is not a place to move mail to; use a folder, Archive, INBOX or Spam", b.Path)
		}
	}
	if !m.p.MoveAllowed(b.Path) {
		return "", output.Errorf(output.ExitPermission, output.CodePermissionDenied,
			"profile %q may not move messages to %s", m.p.Name, b.Path).
			WithHint("its move_targets are: %s", strings.Join(m.p.MoveTargets, ", "))
	}
	return b.Path, nil
}

// moveTo files messages into a folder, or into Trash.
//
// From All Mail, where refs normally lead, that is a COPY: a Proton message
// has one folder, so Bridge takes it out of the old one, and MOVE is refused
// in All Mail (DESIGN.md §3). Found in a folder, it is a plain UID MOVE. It
// is never done from a label mailbox, because that would also remove the
// label.
func (m *mailbox) moveTo(target string, items []*item, dry, drafts bool) {
	order, groups := bySource(items)
	for _, src := range order {
		var group []*item
		for _, it := range groups[src] {
			switch {
			case it.loc.msg.Draft && !drafts:
				it.fail(usagef("%s is a draft; drafts are not moved", it.row.Ref))
			case src == target:
				// already there
			case bridge.Classify(src).Kind == bridge.KindLabel:
				it.fail(output.Errorf(output.ExitPermission, output.CodePermissionDenied,
					"%s was found only under a label, and this profile cannot open All Mail, so pmx cannot tell which folder to move it from", it.row.Ref))
			default:
				it.row.Changed = true
				group = append(group, it)
			}
		}
		if dry || len(group) == 0 {
			continue
		}
		if _, err := m.sess.Select(src); err != nil {
			failAll(group, err)
			continue
		}
		var err error
		if src == bridge.AllMail {
			err = m.sess.Copy(uidsOf(group), target)
		} else {
			err = m.sess.Move(uidsOf(group), target)
		}
		if err != nil {
			failAll(group, err)
		}
	}
}

// --- label add / rm -------------------------------------------------------------

func (m *mailbox) labelTarget(name string) (string, error) {
	b, err := m.pick(name, bridge.KindLabel)
	if err != nil {
		return "", err
	}
	if !m.p.LabelAllowed(b.Path) {
		return "", output.Errorf(output.ExitPermission, output.CodePermissionDenied,
			"profile %q may not use the label %s", m.p.Name, b.Name).
			WithHint("its label_scope is: %s", strings.Join(m.p.LabelScope, ", "))
	}
	return b.Path, nil
}

func (a *app) cmdLabelAdd() *cobra.Command {
	return a.bulkFlags(&cobra.Command{
		Use:   "add <label> <ref...>",
		Short: "Put a label on messages",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.organize(plan{
				action: "label add", cap: config.CapLabelApply, detail: "add",
				prepare: func(m *mailbox) (string, error) { return m.labelTarget(args[0]) },
				apply:   (*mailbox).applyLabelAdd,
			}, args[1:])
		},
	})
}

func (a *app) cmdLabelRm() *cobra.Command {
	return a.bulkFlags(&cobra.Command{
		Use:   "rm <label> <ref...>",
		Short: "Take a label off messages; the messages stay where they are",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.organize(plan{
				action: "label rm", cap: config.CapLabelApply, detail: "rm",
				prepare: func(m *mailbox) (string, error) { return m.labelTarget(args[0]) },
				apply:   (*mailbox).applyLabelRm,
			}, args[1:])
		},
	})
}

// applyLabelAdd labels messages with UID COPY into the label mailbox, never
// MOVE (DESIGN.md §3).
func (m *mailbox) applyLabelAdd(label string, items []*item, dry bool) {
	has, err := m.present(label, items)
	if err != nil {
		failAll(items, err)
		return
	}
	var todo []*item
	for _, it := range items {
		switch key := it.loc.msg.Key(); {
		case key == "":
			it.fail(usagef("%s has no ID that pmx could find it by under the label afterwards", it.row.Ref))
		case len(has[key]) > 0:
			// already labelled
		default:
			it.row.Changed = true
			todo = append(todo, it)
		}
	}
	if dry {
		return
	}
	order, groups := bySource(todo)
	for _, src := range order {
		// Bridge refuses COPY from a mailbox opened read-only.
		if _, err := m.sess.Select(src); err != nil {
			failAll(groups[src], err)
			continue
		}
		if err := m.sess.Copy(uidsOf(groups[src]), label); err != nil {
			failAll(groups[src], err)
		}
	}
}

// applyLabelRm takes the label off by expunging the messages' copies in the
// label mailbox. Session.Unlabel refuses to do that anywhere else.
func (m *mailbox) applyLabelRm(label string, items []*item, dry bool) {
	has, err := m.present(label, items)
	if err != nil {
		failAll(items, err)
		return
	}
	var todo []*item
	var uids []uint32
	for _, it := range items {
		if found := has[it.loc.msg.Key()]; len(found) > 0 {
			it.row.Changed = true
			todo = append(todo, it)
			uids = append(uids, found...)
		}
	}
	if dry || len(todo) == 0 {
		return
	}
	if _, err := m.sess.Select(label); err != nil {
		failAll(todo, err)
		return
	}
	if err := m.sess.Unlabel(uids); err != nil {
		failAll(todo, err)
	}
}

// --- trash and delete -------------------------------------------------------------

func (m *mailbox) trashTarget() (string, error) {
	if !m.has(bridge.Trash) {
		return "", output.Errorf(output.ExitPermission, output.CodePermissionDenied, "profile %q cannot open Trash", m.p.Name)
	}
	return bridge.Trash, nil
}

func (a *app) cmdTrash() *cobra.Command {
	return a.bulkFlags(&cobra.Command{
		Use:   "trash <ref...>",
		Short: "Move messages to Trash; they can be moved back",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.organize(plan{
				action: "trash", cap: config.CapTrash, detail: "to",
				prepare: func(m *mailbox) (string, error) { return m.trashTarget() },
				apply:   func(m *mailbox, target string, items []*item, dry bool) { m.moveTo(target, items, dry, true) },
			}, args)
		},
	})
}

// maxDelete bounds one permanent deletion. There is no way back from it.
const maxDelete = 100

// trashWait is how long `delete --permanent` waits for Bridge to list in
// Trash a message it has just moved there (DESIGN.md §12.1).
var trashWait = 30 * time.Second

func (a *app) cmdDelete() *cobra.Command {
	var permanent bool
	cmd := &cobra.Command{
		Use:   "delete <ref...> --permanent",
		Short: "Delete messages for good; this cannot be undone",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !permanent {
				return usagef("`pmx delete` deletes for good and needs --permanent to say so").
					WithHint("`pmx trash` moves messages to Trash instead, where they can be recovered")
			}
			return a.organize(plan{
				action: "delete permanently", cap: config.CapDeletePermanent, detail: "permanent", max: maxDelete,
				prepare: func(m *mailbox) (string, error) { return m.trashTarget() },
				apply:   (*mailbox).applyDelete,
			}, args)
		},
	}
	cmd.Flags().BoolVar(&permanent, "permanent", false, "required: confirms that the messages are to be deleted for good")
	return cmd
}

// applyDelete deletes messages for good the only way that does it: get each
// one into Trash, then expunge exactly its UID there (DESIGN.md §3).
// Session.DeleteFromTrash refuses to expunge anywhere else.
func (m *mailbox) applyDelete(trash string, items []*item, dry bool) {
	var live []*item
	for _, it := range items {
		if it.loc.msg.Key() == "" {
			it.fail(usagef("%s has no ID that pmx could find it by in Trash", it.row.Ref))
			continue
		}
		it.row.Changed = true
		live = append(live, it)
	}
	if dry || len(live) == 0 {
		return
	}
	there, err := m.present(trash, live)
	if err != nil {
		failAll(live, err)
		return
	}
	var move []*item
	for _, it := range live {
		if len(there[it.loc.msg.Key()]) == 0 {
			move = append(move, it)
		}
	}
	m.moveTo(trash, move, false, true)
	// Bridge lists a message in Trash a moment after it was moved there.
	deadline := time.Now().Add(trashWait)
	for {
		m.sess.Forget()
		if there, err = m.present(trash, live); err != nil {
			failAll(live, err)
			return
		}
		missing := 0
		for _, it := range live {
			if it.row.OK && len(there[it.loc.msg.Key()]) == 0 {
				missing++
			}
		}
		if missing == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	var doomed []*item
	var uids []uint32
	for _, it := range live {
		switch found := there[it.loc.msg.Key()]; {
		case !it.row.OK:
		case len(found) == 0:
			it.fail(output.Errorf(output.ExitBridge, output.CodeBridgeProtocol,
				"%s was moved to Trash, but Bridge does not list it there yet, so it is not deleted", it.row.Ref).
				WithHint("run the command again in a moment"))
		default:
			doomed = append(doomed, it)
			uids = append(uids, found...)
		}
	}
	if len(doomed) == 0 {
		return
	}
	if _, err := m.sess.Select(trash); err != nil {
		failAll(doomed, err)
		return
	}
	if err := m.sess.DeleteFromTrash(uids); err != nil {
		failAll(doomed, err)
	}
}
