package bridge

import (
	"sort"
	"strings"
)

// Mailbox kinds (DESIGN.md §3).
const (
	KindSystem = "system"
	KindFolder = "folder"
	KindLabel  = "label"
)

const (
	folderPrefix = "Folders/"
	labelPrefix  = "Labels/"
)

// Mailbox is one Bridge mailbox in Proton's terms.
type Mailbox struct {
	Path string // full IMAP name, for example "Folders/Receipts"
	Kind string
	Name string // bare name, for example "Receipts"
}

// Classify maps an IMAP mailbox name to its Proton meaning. Everything that
// is not under "Folders/" or "Labels/" is a system mailbox.
func Classify(path string) Mailbox {
	switch {
	case strings.HasPrefix(path, folderPrefix):
		return Mailbox{Path: path, Kind: KindFolder, Name: strings.TrimPrefix(path, folderPrefix)}
	case strings.HasPrefix(path, labelPrefix):
		return Mailbox{Path: path, Kind: KindLabel, Name: strings.TrimPrefix(path, labelPrefix)}
	}
	return Mailbox{Path: path, Kind: KindSystem, Name: path}
}

var systemOrder = []string{"INBOX", "Drafts", "Sent", "Starred", "Archive", "Spam", "Trash", "All Mail"}

func rank(m Mailbox) (int, int) {
	switch m.Kind {
	case KindSystem:
		for i, n := range systemOrder {
			if strings.EqualFold(n, m.Path) {
				return 0, i
			}
		}
		return 0, len(systemOrder)
	case KindFolder:
		return 1, 0
	}
	return 2, 0
}

// sortMailboxes orders system mailboxes first (in Proton's usual order), then
// folders, then labels, each alphabetically.
func sortMailboxes(list []Mailbox) {
	sort.SliceStable(list, func(i, j int) bool {
		ki, si := rank(list[i])
		kj, sj := rank(list[j])
		if ki != kj {
			return ki < kj
		}
		if si != sj {
			return si < sj
		}
		return strings.ToLower(list[i].Path) < strings.ToLower(list[j].Path)
	})
}
