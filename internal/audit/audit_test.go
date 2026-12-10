package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "pmx", "audit.jsonl")
	l := &Log{Path: path, Now: func() time.Time { return time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC) }}
	for _, e := range []Entry{
		{Event: EventProfileUnlockFailed, Profile: "triage", ProfileSource: "flag", CodeSource: "env", Command: "whoami", Result: "code_wrong"},
		{Event: EventAdmin, Command: "profile create x", Result: "ok"},
	} {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", info.Mode().Perm(), err)
	}
	f, _ := os.Open(path)
	defer f.Close()
	var got []Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line is not JSON: %s", sc.Text())
		}
		got = append(got, e)
	}
	if len(got) != 2 || got[0].Time != "2026-12-07T09:00:00Z" || got[0].Result != "code_wrong" || got[0].Parent == "" || got[1].Event != EventAdmin {
		t.Fatalf("got %+v", got)
	}
}
