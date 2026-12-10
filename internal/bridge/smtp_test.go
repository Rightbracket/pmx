package bridge_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Rightbracket/pmx/internal/bridge"
	"github.com/Rightbracket/pmx/internal/bridge/bridgetest"
)

func TestSendFailsClosed(t *testing.T) {
	srv := bridgetest.Start(t, []string{"Sent", "All Mail"}, nil)
	other := bridgetest.Start(t, nil, nil)
	msg := []byte("From: " + bridgetest.User + "\r\nTo: a@example.org\r\nSubject: s\r\n\r\nbody\r\n")
	opts := bridge.Options{Addr: srv.SMTPAddr, PinSHA256: srv.CertSHA256, Timeout: 5 * time.Second}
	send := func(o bridge.Options, password, from string, to ...string) error {
		return bridge.Send(o, bridgetest.User, password, from, to, msg)
	}

	// No pin, the wrong certificate, a server without STARTTLS, nothing
	// listening: the password is never sent.
	unpinned := opts
	unpinned.PinSHA256 = ""
	wantKind(t, send(unpinned, bridgetest.Password, bridgetest.User, "a@example.org"), bridge.NotPinned)
	wrong := opts
	wrong.PinSHA256 = other.CertSHA256
	wantKind(t, send(wrong, bridgetest.Password, bridgetest.User, "a@example.org"), bridge.PinMismatch)
	plain := opts
	plain.Addr = bridgetest.StartSMTPGreeting(t)
	if err := send(plain, bridgetest.Password, bridgetest.User, "a@example.org"); err == nil {
		t.Error("a message went to a server without STARTTLS")
	}
	// A wrong password, a sender that is not the account's, no recipient.
	wantKind(t, send(opts, "wrong", bridgetest.User, "a@example.org"), bridge.Auth)
	err := send(opts, bridgetest.Password, "stranger@example.org", "a@example.org")
	wantKind(t, err, bridge.Protocol)
	if !strings.Contains(err.Error(), "550") {
		t.Errorf("refusal: %v", err)
	}
	wantKind(t, send(opts, bridgetest.Password, bridgetest.User), bridge.Protocol)
	if got := srv.SentMail(); len(got) != 0 {
		t.Fatalf("%d message(s) were accepted", len(got))
	}

	// And the one that should work.
	if err := send(opts, bridgetest.Password, bridgetest.Alias, "a@example.org", "b@example.org"); err != nil {
		t.Fatal(err)
	}
	got := srv.SentMail()
	if len(got) != 1 || got[0].From != bridgetest.Alias || strings.Join(got[0].To, ",") != "a@example.org,b@example.org" || !strings.Contains(string(got[0].Data), "Subject: s") {
		t.Errorf("sent: %+v", got)
	}
}
