package bridge_test

import (
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
)

var fixtureBoxes = []string{
	"Trash", "All Mail", "Sent", "Drafts", "Archive", "Spam", "Starred",
	"Folders/Receipts", "Folders/Family/Kids", "Labels/Taxes", "Labels/AI-todo",
}

var fixtureMessages = []bridgetest.Message{
	{Mailbox: "INBOX", Seen: true, InternalID: "aaa111==", Subject: "one"},
	{Mailbox: "INBOX", Seen: false, InternalID: "bbb222==", Subject: "two"},
	{Mailbox: "INBOX", Seen: false, InternalID: "ccc333==", Subject: "three"},
	{Mailbox: "Folders/Receipts", Seen: true, Subject: "no internal id"},
}

func wantKind(t *testing.T, err error, kind bridge.Kind) {
	t.Helper()
	var be *bridge.Error
	if !errors.As(err, &be) {
		t.Fatalf("got %v, want a bridge.Error of kind %d", err, kind)
	}
	if be.Kind != kind {
		t.Fatalf("got kind %d (%v), want %d", be.Kind, err, kind)
	}
}

func login(t *testing.T, srv *bridgetest.Server) *bridge.Session {
	t.Helper()
	s, err := bridge.Dial(bridge.Options{Addr: srv.Addr, PinSHA256: srv.CertSHA256, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Login(bridgetest.User, bridgetest.Password); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionReadOperations(t *testing.T) {
	srv := bridgetest.Start(t, fixtureBoxes, fixtureMessages)
	s := login(t, srv)

	if s.CertSHA256 != srv.CertSHA256 || !strings.HasPrefix(s.TLSVersion, "TLS 1.") {
		t.Errorf("cert %q tls %q", s.CertSHA256, s.TLSVersion)
	}
	if !s.HasCap("IMAP4rev1") || len(s.Caps()) == 0 {
		t.Errorf("caps %v", s.Caps())
	}

	boxes, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range boxes {
		got = append(got, b.Kind+":"+b.Name)
	}
	want := []string{
		"system:INBOX", "system:Drafts", "system:Sent", "system:Starred", "system:Archive", "system:Spam",
		"system:Trash", "system:All Mail",
		"folder:Family/Kids", "folder:Receipts", "label:AI-todo", "label:Taxes",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("list:\n got %v\nwant %v", got, want)
	}

	for name, count := range map[string]func(string) (bridge.Counts, error){
		"status": s.StatusCounts, "exact": s.ExactCounts,
	} {
		c, err := count("INBOX")
		if err != nil || c.Messages != 3 || c.Unseen != 2 {
			t.Errorf("%s INBOX: %+v, %v", name, c, err)
		}
		c, err = count("Labels/Taxes")
		if err != nil || c.Messages != 0 || c.Unseen != 0 {
			t.Errorf("%s empty label: %+v, %v", name, c, err)
		}
	}
	if _, err := s.StatusCounts("Folders/Nope"); err == nil {
		t.Error("STATUS of a missing mailbox succeeded")
	} else {
		wantKind(t, err, bridge.Protocol)
	}

	for mbox, want := range map[string][2]bool{
		"INBOX":            {true, true},
		"Folders/Receipts": {false, true},
		"Labels/Taxes":     {false, false},
	} {
		present, checked, err := s.HasInternalID(mbox)
		if err != nil || present != want[0] || checked != want[1] {
			t.Errorf("HasInternalID(%s) = %v, %v, %v; want %v", mbox, present, checked, err, want)
		}
	}
	// The probe must not have marked anything as read.
	if c, _ := s.ExactCounts("INBOX"); c.Unseen != 2 {
		t.Errorf("unseen changed to %d", c.Unseen)
	}
}

func TestDialFailsClosed(t *testing.T) {
	srv := bridgetest.Start(t, nil, nil)
	other := bridgetest.Start(t, nil, nil)

	t.Run("no pin", func(t *testing.T) {
		_, err := bridge.Dial(bridge.Options{Addr: srv.Addr})
		wantKind(t, err, bridge.NotPinned)
	})
	t.Run("wrong pin", func(t *testing.T) {
		_, err := bridge.Dial(bridge.Options{Addr: srv.Addr, PinSHA256: other.CertSHA256})
		wantKind(t, err, bridge.PinMismatch)
		if !strings.Contains(err.Error(), srv.CertSHA256) {
			t.Errorf("error should name the presented fingerprint: %v", err)
		}
	})
	t.Run("pin compares case-insensitively", func(t *testing.T) {
		s, err := bridge.Dial(bridge.Options{Addr: srv.Addr, PinSHA256: strings.ToUpper(srv.CertSHA256)})
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	})
	t.Run("wrong password", func(t *testing.T) {
		s, err := bridge.Dial(bridge.Options{Addr: srv.Addr, PinSHA256: srv.CertSHA256})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		wantKind(t, s.Login(bridgetest.User, "nope"), bridge.Auth)
	})
	t.Run("nothing listening", func(t *testing.T) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := ln.Addr().String()
		ln.Close()
		_, err := bridge.Dial(bridge.Options{Addr: addr, PinSHA256: srv.CertSHA256, Timeout: 2 * time.Second})
		wantKind(t, err, bridge.Unreachable)
	})
	t.Run("server without STARTTLS", func(t *testing.T) {
		_, err := bridge.Dial(bridge.Options{Addr: bridgetest.StartPlain(t), PinSHA256: srv.CertSHA256, Timeout: 2 * time.Second})
		wantKind(t, err, bridge.TLS)
	})
}

func TestFetchCertFingerprint(t *testing.T) {
	srv := bridgetest.Start(t, nil, nil)
	got, err := bridge.FetchCertFingerprint(srv.Addr, 5*time.Second)
	if err != nil || got != srv.CertSHA256 {
		t.Fatalf("got %q, %v; want %q", got, err, srv.CertSHA256)
	}
}

func TestClassify(t *testing.T) {
	for path, want := range map[string]bridge.Mailbox{
		"INBOX":               {Path: "INBOX", Kind: bridge.KindSystem, Name: "INBOX"},
		"All Mail":            {Path: "All Mail", Kind: bridge.KindSystem, Name: "All Mail"},
		"Folders/Receipts":    {Path: "Folders/Receipts", Kind: bridge.KindFolder, Name: "Receipts"},
		"Folders/Family/Kids": {Path: "Folders/Family/Kids", Kind: bridge.KindFolder, Name: "Family/Kids"},
		"Labels/Taxes":        {Path: "Labels/Taxes", Kind: bridge.KindLabel, Name: "Taxes"},
		"Labelsx":             {Path: "Labelsx", Kind: bridge.KindSystem, Name: "Labelsx"},
	} {
		if got := bridge.Classify(path); got != want {
			t.Errorf("%s: %+v", path, got)
		}
	}
}
