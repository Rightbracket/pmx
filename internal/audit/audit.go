// Package audit appends security-relevant events to a JSONL file
// (DESIGN.md §7.7). It never records a secret, only where one came from.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Events.
const (
	EventProfileUnlockFailed = "profile_unlock_failed"
	EventAdminAuthFailed     = "admin_auth_failed"
	EventAdmin               = "admin"
	EventAttachmentSave      = "attachment_save"
	// EventMutation is a command that changes mail or mailboxes, dry runs
	// included.
	EventMutation = "mutation"
	// EventSend is one message handed to Bridge for sending. The entry with
	// result "started" is written before the message goes out, and is what
	// a profile's daily limit counts.
	EventSend = "send"

	ResultStarted = "started"
	// EventProposal is a configuration change that was asked for, approved
	// or rejected (DESIGN.md §7.6.1).
	EventProposal = "proposal"
)

// Entry is one audit line.
type Entry struct {
	Time          string   `json:"time"`
	Event         string   `json:"event"`
	Profile       string   `json:"profile,omitempty"`
	ProfileSource string   `json:"profile_source,omitempty"`
	CodeSource    string   `json:"code_source,omitempty"`
	Command       string   `json:"command,omitempty"`
	Refs          []string `json:"refs,omitempty"`
	Result        string   `json:"result"`
	// Detail says what the command touched, for example the file an
	// attachment was saved to.
	Detail string `json:"detail,omitempty"`
	// Files are the local files a command read into a message.
	Files  []File `json:"files,omitempty"`
	Parent string `json:"parent,omitempty"`
}

// File is a local file that went into a message.
type File struct {
	Path   string `json:"path"` // the real path, links resolved
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Log appends entries to Path.
type Log struct {
	Path string
	Now  func() time.Time
}

// Append writes one entry. The file and its directory are private to the user.
func (l *Log) Append(e Entry) error {
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	e.Time = now().UTC().Format(time.RFC3339)
	if e.Parent == "" {
		e.Parent = parentName()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// Parent returns the name of the process that started pmx.
func Parent() string { return parentName() }

// parentName returns the name of the process that started pmx, which shows
// which agent or shell ran a command.
func parentName() string {
	ppid := os.Getppid()
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(ppid)).Output()
	if err != nil {
		return "pid:" + strconv.Itoa(ppid)
	}
	return filepath.Base(strings.TrimSpace(string(out)))
}

// Count returns how many entries match. A log that does not exist yet has
// none. A line that cannot be read counts as a match, so a damaged log never
// loosens a limit.
func (l *Log) Count(match func(Entry) bool) (int, error) {
	data, err := os.ReadFile(l.Path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil || match(e) {
			n++
		}
	}
	return n, nil
}
