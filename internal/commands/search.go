package commands

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/config"
	"github.com/Rightbracket/pmx/internal/mail"
)

const (
	defaultLimit = 20
	maxLimit     = 200
	// maxAll bounds `search --all`. A search that matches more says so with
	// next_cursor, like any other page.
	maxAll = 5000
	// maxSnippet bounds `search --snippet`.
	maxSnippet = 1000
	// A snippet is cut from the start of a body part. These many raw bytes
	// are fetched: enough for maxSnippet characters in any encoding, and for
	// HTML enough to get past the styles that come before the text.
	plainStart = 8 << 10
	htmlStart  = 64 << 10
	htmlMore   = 1 << 20
)

type searchRow struct {
	Ref     string  `json:"ref"`
	Date    string  `json:"date"`
	From    string  `json:"from"`
	Subject string  `json:"subject"`
	Flags   string  `json:"flags"`
	Size    int64   `json:"size"`
	Labels  *string `json:"labels,omitempty"`
	// Attachments holds the attachment names, |-separated; present with
	// --has-attachment or --attachment-name.
	Attachments *string `json:"attachments,omitempty"`
	// Snippet is the start of the body on one line; present with --snippet.
	Snippet *string `json:"snippet,omitempty"`
	// MyThread says whether the user wrote in this message's thread;
	// present with --my-thread.
	MyThread *bool `json:"my_thread,omitempty"`

	key  string
	when time.Time
	uid  uint32
}

type searchResult struct {
	// Mailbox is the IMAP path that was searched.
	Mailbox string `json:"mailbox"`
	// Excluded lists mailboxes whose messages were left out of a default
	// search.
	Excluded []string    `json:"excluded,omitempty"`
	Results  []searchRow `json:"results"`
	// Total is the number of matches, when pmx could count them without
	// fetching every one.
	Total      *int   `json:"total,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
	// More is set instead of next_cursor when a search over several accounts
	// was cut at the limit.
	More      bool     `json:"more,omitempty"`
	Untrusted []string `json:"untrusted_fields"`
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	out, _, _ := mail.Window(s, 0, n-1)
	return out + "…"
}

func (r searchResult) RenderText(w io.Writer) {
	if len(r.Results) == 0 {
		fmt.Fprintf(w, "No messages match in %s.\n", r.Mailbox)
		return
	}
	labels, files, threads := false, false, false
	for _, row := range r.Results {
		labels = labels || row.Labels != nil
		files = files || row.Attachments != nil
		threads = threads || row.MyThread != nil
	}
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', 0)
	head := "REF\tDATE\tFROM\tFLAGS\tSIZE\t"
	if labels {
		head += "LABELS\t"
	}
	if files {
		head += "ATTACHMENTS\t"
	}
	if threads {
		head += "THREAD\t"
	}
	fmt.Fprintln(tw, head+"SUBJECT")
	for _, row := range r.Results {
		date := strings.Replace(strings.TrimSuffix(row.Date, "Z"), "T", " ", 1)
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t", row.Ref, date, clip(row.From, 32), dash(strings.ReplaceAll(row.Flags, "|", ",")), humanSize(row.Size))
		if labels {
			l := ""
			if row.Labels != nil {
				l = strings.ReplaceAll(*row.Labels, "|", ", ")
			}
			line += clip(dash(l), 28) + "\t"
		}
		if files {
			f := ""
			if row.Attachments != nil {
				f = strings.ReplaceAll(*row.Attachments, "|", ", ")
			}
			line += clip(dash(f), 40) + "\t"
		}
		if threads {
			if row.MyThread != nil && *row.MyThread {
				line += "mine\t"
			} else {
				line += "-\t"
			}
		}
		fmt.Fprintln(tw, line+clip(row.Subject, 70))
	}
	tw.Flush()
	// A snippet goes on a line of its own under its row. It is added after
	// the table is laid out, so that it does not break the columns.
	for i, line := range strings.Split(strings.TrimRight(table.String(), "\n"), "\n") {
		fmt.Fprintln(w, line)
		if i > 0 && r.Results[i-1].Snippet != nil {
			fmt.Fprintf(w, "    %s\n", clip(dash(*r.Results[i-1].Snippet), 160))
		}
	}
	fmt.Fprintln(w)
	switch {
	case r.Total != nil:
		noun := "matches"
		if *r.Total == 1 {
			noun = "match"
		}
		fmt.Fprintf(w, "%d of %d %s in %s", len(r.Results), *r.Total, noun, r.Mailbox)
	default:
		fmt.Fprintf(w, "%s from %s", plural(len(r.Results), "message"), r.Mailbox)
	}
	if len(r.Excluded) > 0 {
		fmt.Fprintf(w, " (not counting %s)", strings.Join(r.Excluded, " and "))
	}
	fmt.Fprintln(w, ". Dates are UTC.")
	switch {
	case r.NextCursor != "":
		fmt.Fprintf(w, "More: add --cursor %s\n", r.NextCursor)
	case r.More:
		fmt.Fprintln(w, "There are more matches: narrow the search, or search one account to page through them.")
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

var relativeRE = regexp.MustCompile(`^(\d{1,4})([dw])$`)

// parseDay reads a --since/--before value: a date, or an age such as 7d or 2w.
func parseDay(flag, value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if m := relativeRE.FindStringSubmatch(value); m != nil {
		n, _ := strconv.Atoi(m[1])
		if m[2] == "w" {
			n *= 7
		}
		today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
		return today.AddDate(0, 0, -n), nil
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, usagef("%s takes a date (2026-12-07) or an age (7d, 2w), not %q", flag, value)
	}
	return t, nil
}

// cursor marks a position in the date-sorted result list. It carries the
// position itself, so paging needs no state between runs.
type cursor struct {
	unix int64
	uid  uint32
}

func (c cursor) String() string {
	return "c_" + strconv.FormatInt(c.unix, 36) + "_" + strconv.FormatUint(uint64(c.uid), 36)
}

func parseCursor(s string) (*cursor, error) {
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, "_")
	if len(parts) == 3 && parts[0] == "c" {
		unix, err1 := strconv.ParseInt(parts[1], 36, 64)
		uid, err2 := strconv.ParseUint(parts[2], 36, 32)
		if err1 == nil && err2 == nil {
			return &cursor{unix: unix, uid: uint32(uid)}, nil
		}
	}
	return nil, usagef("%q is not a cursor; use the next_cursor of the previous page", s)
}

type searchOpts struct {
	in, label      string
	crit           bridge.Criteria
	all            bool
	hasAttachment  bool
	attachmentName string
	withLabels     bool
	snippet        int
	myThread       bool
	limit          int
	cursor         *cursor
}

func (a *app) cmdSearch() *cobra.Command {
	var (
		o                         searchOpts
		since, before, cursorText string
		to, subject, text         string
		from                      []string
		unread, starred           bool
	)
	cmd := &cobra.Command{
		Use:   "search",
		Short: "Find messages, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case o.all && (cmd.Flags().Changed("limit") || cursorText != ""):
				return usagef("--all returns every match; leave --limit and --cursor out")
			case o.all:
				o.limit = maxAll
			case o.limit < 1 || o.limit > maxLimit:
				return usagef("--limit must be between 1 and %d; --all returns every match", maxLimit)
			}
			if cmd.Flags().Changed("snippet") && (o.snippet < 1 || o.snippet > maxSnippet) {
				return usagef("--snippet takes a number of characters between 1 and %d", maxSnippet)
			}
			if len(from) > bridge.MaxOrTerms {
				return usagef("%d senders given; one search takes at most %d", len(from), bridge.MaxOrTerms)
			}
			for _, f := range from {
				if strings.TrimSpace(f) == "" {
					return usagef("--from needs a value")
				}
			}
			now := a.env.Now()
			var err error
			o.crit = bridge.Criteria{From: from, To: to, Subject: subject, Text: text, Unread: unread, Starred: starred}
			if o.crit.Since, err = parseDay("--since", since, now); err != nil {
				return err
			}
			if o.crit.Before, err = parseDay("--before", before, now); err != nil {
				return err
			}
			if o.cursor, err = parseCursor(cursorText); err != nil {
				return err
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			accounts, err := a.accounts(s, config.CapMailRead, true)
			if err != nil {
				return err
			}
			if len(accounts) > 1 && o.cursor != nil {
				return usagef("--cursor pages through one account; pass --account <name> with it")
			}
			var merged *searchResult
			for _, account := range accounts {
				res, err := a.searchAccount(s, account, o)
				if err != nil {
					return err
				}
				if merged == nil {
					merged = res
					continue
				}
				merged.Results = append(merged.Results, res.Results...)
				merged.More = merged.More || merged.NextCursor != "" || res.NextCursor != ""
				merged.NextCursor = ""
				if merged.Total != nil && res.Total != nil {
					*merged.Total += *res.Total
				} else {
					merged.Total = nil
				}
			}
			if len(accounts) > 1 {
				sortRows(merged.Results)
				if len(merged.Results) > o.limit {
					merged.Results, merged.More = merged.Results[:o.limit], true
				}
			}
			return a.emit(*merged)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.in, "in", "", "mailbox to search: a system mailbox, folder or label name (default: All Mail without Spam and Trash)")
	f.StringArrayVar(&from, "from", nil, "sender contains this; repeat the flag to match any of several senders")
	f.BoolVar(&o.all, "all", false, fmt.Sprintf("return every match instead of one page, up to %d", maxAll))
	f.StringVar(&to, "to", "", "recipient contains this")
	f.StringVar(&subject, "subject", "", "subject contains this")
	f.StringVar(&text, "text", "", "headers or body contain this")
	f.StringVar(&since, "since", "", "arrived on or after this day: 2026-12-07, or an age such as 7d or 2w")
	f.StringVar(&before, "before", "", "arrived before this day: 2026-12-07, or an age such as 7d or 2w")
	f.BoolVar(&unread, "unread", false, "only unread messages")
	f.BoolVar(&starred, "starred", false, "only starred messages")
	f.StringVar(&o.label, "label", "", "only messages with this label")
	f.BoolVar(&o.hasAttachment, "has-attachment", false, "only messages with an attachment (inline images count); adds an attachments column")
	f.StringVar(&o.attachmentName, "attachment-name", "", "only messages with an attachment whose name contains this, for example .pdf")
	f.BoolVar(&o.withLabels, "labels", false, "add each message's labels (slower: looks in every label)")
	f.BoolVar(&o.myThread, "my-thread", false, "add whether you wrote in each message's thread: you replied to it, or it answers something you sent")
	f.IntVar(&o.snippet, "snippet", 0, fmt.Sprintf("add the first N characters of each body, on one line; N is at most %d", maxSnippet))
	f.IntVar(&o.limit, "limit", defaultLimit, fmt.Sprintf("messages per page, at most %d", maxLimit))
	f.StringVar(&cursorText, "cursor", "", "continue after the previous page: its next_cursor")
	return cmd
}

// attachmentNamed reports whether a message has an attachment whose name
// contains part, without regard to case.
func attachmentNamed(msg *bridge.Message, part string) bool {
	for _, p := range mail.Attachments(msg.Parts) {
		if strings.Contains(strings.ToLower(p.Filename), strings.ToLower(part)) {
			return true
		}
	}
	return false
}

func sortRows(rows []searchRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if !rows[i].when.Equal(rows[j].when) {
			return rows[i].when.After(rows[j].when)
		}
		return rows[i].uid > rows[j].uid
	})
}

func (a *app) searchAccount(s *session, account string, o searchOpts) (*searchResult, error) {
	m, err := a.openMailbox(s, account)
	if err != nil {
		return nil, err
	}
	defer m.close()

	// Where to search, and which messages to leave out or require.
	var (
		target   string
		excluded []string // shown to the caller
		exclude  = m.denied()
		require  string
	)
	switch {
	case o.in != "":
		b, err := m.pick(o.in)
		if err != nil {
			return nil, err
		}
		target = b.Path
	case o.label != "":
		b, err := m.pick(o.label, bridge.KindLabel)
		if err != nil {
			return nil, err
		}
		target = b.Path
	case m.has(bridge.AllMail):
		// All Mail holds Spam and Trash too. A default search leaves them
		// out: an agent should not act on junk it did not ask for.
		target = bridge.AllMail
		for _, junk := range []string{bridge.Spam, bridge.Trash} {
			if m.has(junk) {
				excluded = append(excluded, junk)
				exclude = append(exclude, junk)
			}
		}
	case m.has(bridge.Inbox):
		target = bridge.Inbox
	default:
		return nil, usagef("this profile cannot open All Mail or INBOX; pass --in <mailbox>")
	}
	if o.in != "" && o.label != "" {
		b, err := m.pick(o.label, bridge.KindLabel)
		if err != nil {
			return nil, err
		}
		if b.Path != target {
			require = b.Path
		}
	}

	open, err := m.sess.Examine(target)
	if err != nil {
		return nil, bridgeError(err)
	}
	uids, err := m.sess.Search(o.crit)
	if err != nil {
		return nil, bridgeError(err)
	}
	stamps, err := m.sess.Stamps(uids)
	if err != nil {
		return nil, bridgeError(err)
	}
	sort.Slice(stamps, func(i, j int) bool {
		if !stamps[i].Date.Equal(stamps[j].Date) {
			return stamps[i].Date.After(stamps[j].Date)
		}
		return stamps[i].UID > stamps[j].UID
	})
	matched := len(stamps)
	if c := o.cursor; c != nil {
		start := sort.Search(len(stamps), func(i int) bool {
			u := stamps[i].Date.Unix()
			return u < c.unix || (u == c.unix && stamps[i].UID < c.uid)
		})
		stamps = stamps[start:]
	}

	// The same search, run in another mailbox, gives exactly the matches
	// that are also there.
	keysIn := func(path string) (map[string]bool, error) {
		if _, err := m.sess.Examine(path); err != nil {
			return nil, bridgeError(err)
		}
		hits, err := m.sess.Search(o.crit)
		if err != nil {
			return nil, bridgeError(err)
		}
		keys, err := m.sess.Keys(hits)
		if err != nil {
			return nil, bridgeError(err)
		}
		set := make(map[string]bool, len(keys))
		for _, k := range keys {
			set[k] = true
		}
		return set, nil
	}
	drop := map[string]bool{}
	var keep map[string]bool
	if len(stamps) > 0 {
		for _, path := range exclude {
			if path == target {
				continue
			}
			set, err := keysIn(path)
			if err != nil {
				return nil, err
			}
			for k := range set {
				drop[k] = true
			}
		}
		if require != "" {
			if keep, err = keysIn(require); err != nil {
				return nil, err
			}
		}
	}
	// A message with no identity cannot be shown to be outside a denied
	// mailbox, so a restricted profile does not see it.
	strict := len(m.denied()) > 0

	// Fill one page, fetching metadata only for as many messages as it takes.
	var (
		page []*bridge.Message
		more bool
	)
	if _, err := m.sess.Examine(target); err != nil {
		return nil, bridgeError(err)
	}
	chunk := min(max(2*o.limit, 50), 1000)
	for i := 0; i < len(stamps) && !more; {
		end := min(i+chunk, len(stamps))
		batch := make([]uint32, 0, end-i)
		for _, st := range stamps[i:end] {
			batch = append(batch, st.UID)
		}
		msgs, err := m.sess.Messages(batch)
		if err != nil {
			return nil, bridgeError(err)
		}
		byUID := make(map[uint32]*bridge.Message, len(msgs))
		for _, msg := range msgs {
			byUID[msg.UID] = msg
		}
		for _, st := range stamps[i:end] {
			msg := byUID[st.UID]
			switch {
			case msg == nil: // gone since the search
			case drop[msg.Key()], strict && msg.Key() == "":
			case keep != nil && !keep[msg.Key()]:
			case o.hasAttachment && len(mail.Attachments(msg.Parts)) == 0:
			case o.attachmentName != "" && !attachmentNamed(msg, o.attachmentName):
			case len(page) == o.limit:
				more = true
			default:
				page = append(page, msg)
			}
			if more {
				break
			}
		}
		i = end
		chunk = min(2*chunk, 1000)
	}

	// Snippets come from the mailbox that was searched, while it is still
	// open: looking up refs below may open another.
	var starts map[uint32]string
	if o.snippet > 0 {
		if starts, err = m.snippets(page, o.snippet); err != nil {
			return nil, err
		}
	}

	var mine map[uint32]bool
	if o.myThread {
		if mine, err = m.myThreads(page); err != nil {
			return nil, err
		}
	}

	res := &searchResult{Mailbox: target, Excluded: excluded, Results: []searchRow{}, Untrusted: []string{"from", "subject"}}
	if o.hasAttachment || o.attachmentName != "" {
		res.Untrusted = append(res.Untrusted, "attachments")
	}
	if o.snippet > 0 {
		res.Untrusted = append(res.Untrusted, "snippet")
	}
	if len(drop) == 0 && keep == nil && !o.hasAttachment && o.attachmentName == "" && !strict {
		res.Total = &matched
	}
	refsByUID, err := m.refsFor(open, page)
	if err != nil {
		return nil, err
	}
	for _, msg := range page {
		from, _ := firstAddr(msg.From)
		res.Results = append(res.Results, searchRow{
			Ref: refsByUID[msg.UID], Date: stamp(msg), From: from, Subject: mail.OneLine(msg.Subject),
			Flags: flagWords(msg), Size: msg.Size, key: msg.Key(), when: msg.Date, uid: msg.UID,
		})
		if o.hasAttachment || o.attachmentName != "" {
			var names []string
			for _, p := range mail.Attachments(msg.Parts) {
				names = append(names, strings.ReplaceAll(dash(mail.OneLine(p.Filename)), "|", "_"))
			}
			joined := strings.Join(names, "|")
			res.Results[len(res.Results)-1].Attachments = &joined
		}
		if o.snippet > 0 {
			text := starts[msg.UID]
			res.Results[len(res.Results)-1].Snippet = &text
		}
		if o.myThread {
			yes := mine[msg.UID]
			res.Results[len(res.Results)-1].MyThread = &yes
		}
	}
	if more && len(page) > 0 {
		last := page[len(page)-1]
		res.NextCursor = cursor{unix: last.Date.Unix(), uid: last.UID}.String()
	}
	if o.withLabels {
		if err := m.addLabels(res.Results, page); err != nil {
			return nil, err
		}
		res.Untrusted = append(res.Untrusted, "labels")
	}
	return res, nil
}

// addLabels fills in the labels of one page of results: one search per label
// mailbox, for all the page's messages at once (DESIGN.md §3.1).
func (m *mailbox) addLabels(rows []searchRow, page []*bridge.Message) error {
	var wanted []bridge.HeaderMatch
	for _, msg := range page {
		if match, ok := identity(msg); ok {
			wanted = append(wanted, match)
		}
	}
	found := map[string][]string{}
	if len(wanted) > 0 {
		for _, b := range m.visible() {
			if b.Kind != bridge.KindLabel {
				continue
			}
			if _, err := m.sess.Examine(b.Path); err != nil {
				return bridgeError(err)
			}
			uids, err := m.sess.Search(bridge.Criteria{AnyHeader: wanted})
			if err != nil {
				return bridgeError(err)
			}
			keys, err := m.sess.Keys(uids)
			if err != nil {
				return bridgeError(err)
			}
			seen := map[string]bool{}
			for _, k := range keys {
				if !seen[k] {
					seen[k] = true
					found[k] = append(found[k], mail.OneLine(b.Name))
				}
			}
		}
	}
	for i := range rows {
		joined := strings.Join(found[rows[i].key], "|")
		rows[i].Labels = &joined
	}
	return nil
}

// snippets returns the first chars characters of the text of each message in
// the open mailbox, on one line, keyed by UID. It reads the start of the
// plain-text part, or of the HTML part when there is no plain text or it is
// empty, and asks Bridge for all messages with the same layout at once: one
// message at a time is what makes reading bodies slow (DESIGN.md §12.9).
func (m *mailbox) snippets(page []*bridge.Message, chars int) (map[uint32]string, error) {
	out := make(map[uint32]string, len(page))
	type group struct {
		path []int
		msgs []*bridge.Message
	}
	// fetch reads one kind of part for a set of messages and returns the
	// messages whose text came out empty.
	fetch := func(msgs []*bridge.Message, pick func(*bridge.Message) *mail.Part, size int64, toText func(string) string) ([]*bridge.Message, error) {
		groups := map[string]*group{}
		var order []string
		parts := map[uint32]*mail.Part{}
		for _, msg := range msgs {
			p := pick(msg)
			if p == nil {
				continue
			}
			parts[msg.UID] = p
			key := fmt.Sprint(p.Path)
			if groups[key] == nil {
				groups[key] = &group{path: p.Path}
				order = append(order, key)
			}
			groups[key].msgs = append(groups[key].msgs, msg)
		}
		var empty []*bridge.Message
		for _, key := range order {
			g := groups[key]
			// Batches are sized so that one answer stays within a few MB.
			step := int(max(1, min(100, (8<<20)/size)))
			for i := 0; i < len(g.msgs); i += step {
				batch := g.msgs[i:min(i+step, len(g.msgs))]
				uids := make([]uint32, len(batch))
				for j, msg := range batch {
					uids[j] = msg.UID
				}
				raw, err := m.sess.Starts(uids, g.path, size)
				if err != nil {
					return nil, bridgeError(err)
				}
				for _, msg := range batch {
					p := parts[msg.UID]
					text := mail.DecodeText(raw[msg.UID], p.Encoding, p.Charset)
					if int64(len(raw[msg.UID])) >= size {
						// The cut may have fallen inside a character.
						text = strings.TrimRight(text, "\uFFFD")
					}
					if text = mail.Snippet(toText(text), chars); text == "" {
						empty = append(empty, msg)
						continue
					}
					out[msg.UID] = text
				}
			}
		}
		return empty, nil
	}
	plainOf := func(msg *bridge.Message) *mail.Part { p, _ := mail.Bodies(msg.Parts); return p }
	htmlOf := func(msg *bridge.Message) *mail.Part { _, h := mail.Bodies(msg.Parts); return h }

	var withPlain, withoutPlain []*bridge.Message
	for _, msg := range page {
		if plainOf(msg) != nil {
			withPlain = append(withPlain, msg)
		} else {
			withoutPlain = append(withoutPlain, msg)
		}
	}
	noText, err := fetch(withPlain, plainOf, plainStart, mail.Clean)
	if err != nil {
		return nil, err
	}
	// HTML for the messages without plain text, and for those whose plain
	// text is empty: some senders ship an empty text/plain next to the HTML.
	noText, err = fetch(append(withoutPlain, noText...), htmlOf, htmlStart, mail.HTMLToPreview)
	if err != nil {
		return nil, err
	}
	// Some HTML has more styles before its text than the first fetch covers
	// (order mail from large shops, for one). Those few are read further.
	var long []*bridge.Message
	for _, msg := range noText {
		if htmlOf(msg).Size > htmlStart {
			long = append(long, msg)
		}
	}
	if _, err := fetch(long, htmlOf, htmlMore, mail.HTMLToPreview); err != nil {
		return nil, err
	}
	return out, nil
}

// myThreads reports, for each message of a page, whether the user wrote in
// its thread. That is a fact about the mailbox, not about what the message
// claims: a subject that starts with "Re:" counts for nothing. The user wrote
// in the thread when the message is marked answered, when a message in Sent
// refers to it, or when it refers to a message that is in Sent or that a
// message in Sent refers to.
func (m *mailbox) myThreads(page []*bridge.Message) (map[uint32]bool, error) {
	if !m.has(bridge.Sent) {
		return nil, usagef("--my-thread looks in the Sent mailbox, which this profile cannot open")
	}
	out := make(map[uint32]bool, len(page))
	var wanted []bridge.HeaderMatch
	asked := map[bridge.HeaderMatch]bool{}
	ask := func(key, id string) {
		if h := (bridge.HeaderMatch{Key: key, Value: id}); id != "" && !asked[h] {
			asked[h] = true
			wanted = append(wanted, h)
		}
	}
	for _, msg := range page {
		// A message it refers to may be the user's own, or one the user
		// answered: then both are in the same thread.
		for _, id := range append(append([]string{}, msg.References...), msg.InReplyTo...) {
			ask(bridge.MessageIDHeader, id)
			ask("In-Reply-To", id)
			ask("References", id)
		}
		ask("In-Reply-To", msg.MessageID)
		ask("References", msg.MessageID)
	}
	sent, answers := map[string]bool{}, map[string]bool{}
	if len(wanted) > 0 {
		if _, err := m.sess.Examine(bridge.Sent); err != nil {
			return nil, bridgeError(err)
		}
		uids, err := m.sess.Search(bridge.Criteria{AnyHeader: wanted})
		if err != nil {
			return nil, bridgeError(err)
		}
		for i := 0; i < len(uids); i += 500 {
			msgs, err := m.sess.Messages(uids[i:min(i+500, len(uids))])
			if err != nil {
				return nil, bridgeError(err)
			}
			// The search matches parts of an ID and ignores case, so the
			// IDs themselves are compared below.
			for _, own := range msgs {
				sent[own.MessageID] = true
				for _, id := range append(append([]string{}, own.References...), own.InReplyTo...) {
					answers[id] = true
				}
			}
		}
	}
	delete(sent, "")
	for _, msg := range page {
		yes := msg.Answered || (msg.MessageID != "" && answers[msg.MessageID])
		for _, id := range append(append([]string{}, msg.References...), msg.InReplyTo...) {
			yes = yes || sent[id] || answers[id]
		}
		out[msg.UID] = yes
	}
	return out, nil
}
