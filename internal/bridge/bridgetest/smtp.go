package bridgetest

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// Alias is a second address of the fake account. Bridge accepts mail from
// the account's own addresses and from no other.
const Alias = "alias@example.invalid"

// Sent is one message the fake Bridge accepted for delivery.
type Sent struct {
	From string
	To   []string // every envelope recipient, hidden copies included
	Data []byte
}

type smtpSession struct {
	w      *world
	authed bool
	msg    Sent
}

func (s *smtpSession) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *smtpSession) Auth(mech string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(identity, username, password string) error {
		if username != User || password != Password {
			return &smtp.SMTPError{Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "incorrect login credentials"}
		}
		s.authed = true
		return nil
	}), nil
}

func (s *smtpSession) Mail(from string, opts *smtp.MailOptions) error {
	if !s.authed {
		return smtp.ErrAuthRequired
	}
	if !strings.EqualFold(from, User) && !strings.EqualFold(from, Alias) {
		return &smtp.SMTPError{Code: 550, Message: "invalid return path: the address is not one of the account's"}
	}
	s.msg = Sent{From: from}
	return nil
}

func (s *smtpSession) Rcpt(to string, opts *smtp.RcptOptions) error {
	s.msg.To = append(s.msg.To, to)
	return nil
}

func (s *smtpSession) Data(r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(s.msg.To) == 0 {
		return errors.New("no recipients")
	}
	s.msg.Data = data
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.sent = append(s.w.sent, s.msg)
	s.w.log = append(s.w.log, "SEND "+strings.Join(s.msg.To, ","))
	// Bridge files what it sent under Sent, and so in All Mail.
	s.w.file("Sent", data)
	return nil
}

func (s *smtpSession) Reset()        { s.msg = Sent{} }
func (s *smtpSession) Logout() error { return nil }

// startSMTP runs the fake Bridge's SMTP side with the same certificate as
// its IMAP side, as Bridge does.
func startSMTP(t testing.TB, w *world, cert tls.Certificate) string {
	t.Helper()
	srv := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) { return &smtpSession{w: w}, nil }))
	srv.Domain = "127.0.0.1"
	srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.ReadTimeout, srv.WriteTimeout = 10*time.Second, 10*time.Second
	srv.MaxMessageBytes = 64 << 20
	srv.ErrorLog = discard{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// file stores a new message the way Bridge does: with a Proton ID, in the
// mailbox and in All Mail. The caller holds the lock.
func (w *world) file(mailbox string, body []byte) (key string) {
	w.appended++
	key = keyFor(w.appended)
	raw := append([]byte("X-Pm-Internal-Id: "+key+"\r\n"), body...)
	for _, box := range []string{mailbox, "All Mail"} {
		if data, err := w.user.Append(box, literal{bytes.NewReader(raw)}, &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}}); err == nil {
			w.box(box)[data.UID] = key
		}
	}
	return key
}

// SentMail lists the messages accepted for delivery so far.
func (s *Server) SentMail() []Sent {
	s.world.mu.Lock()
	defer s.world.mu.Unlock()
	return append([]Sent{}, s.world.sent...)
}
