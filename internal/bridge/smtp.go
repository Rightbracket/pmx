package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// Send hands one message to Bridge's SMTP port: STARTTLS with the same
// pinned certificate as IMAP, then the Bridge login. It refuses to connect
// when no certificate is pinned, and never falls back to an unencrypted or
// unauthenticated session.
func Send(o Options, user, password, from string, recipients []string, raw []byte) error {
	if o.PinSHA256 == "" {
		return &Error{Kind: NotPinned, Msg: "no Bridge certificate is pinned"}
	}
	if len(recipients) == 0 {
		return &Error{Kind: Protocol, Msg: "a message needs at least one recipient"}
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	conn, err := net.DialTimeout("tcp", o.Addr, o.Timeout)
	if err != nil {
		return &Error{Kind: Unreachable, Msg: "cannot connect to Bridge SMTP at " + o.Addr, Err: err}
	}
	conn.SetDeadline(time.Now().Add(4 * o.Timeout))

	presented, mismatch, encrypted := "", false, false
	c, err := smtp.NewClientStartTLS(conn, pinnedTLS(o.PinSHA256, func(fingerprint, _ string, ok bool) {
		presented, mismatch, encrypted = fingerprint, !ok, ok
	}))
	fail := func(err error) error {
		if mismatch {
			return &Error{Kind: PinMismatch, Msg: fmt.Sprintf(
				"Bridge SMTP at %s presented certificate %s, which is not the pinned one", o.Addr, presented)}
		}
		return &Error{Kind: TLS, Msg: "STARTTLS with Bridge SMTP failed", Err: err}
	}
	if err != nil {
		conn.Close()
		return fail(err)
	}
	defer c.Close()
	// The TLS handshake runs with the first command, so greet before
	// anything secret is sent, and check that the pin was really tested.
	if err := c.Hello("localhost"); err != nil {
		return fail(err)
	}
	if _, ok := c.TLSConnectionState(); !ok || !encrypted {
		return &Error{Kind: TLS, Msg: "connection to Bridge SMTP is not encrypted"}
	}
	if err := c.Auth(sasl.NewPlainClient("", user, password)); err != nil {
		var se *smtp.SMTPError
		if errors.As(err, &se) {
			return &Error{Kind: Auth, Msg: "Bridge SMTP refused the login for " + user, Err: errors.New(se.Message)}
		}
		return &Error{Kind: Unreachable, Msg: "connection to Bridge SMTP failed during login", Err: err}
	}
	if err := c.SendMail(from, recipients, bytes.NewReader(raw)); err != nil {
		var se *smtp.SMTPError
		if errors.As(err, &se) {
			return &Error{Kind: Protocol, Msg: "Bridge did not accept the message", Err: fmt.Errorf("%d %s", se.Code, se.Message)}
		}
		return &Error{Kind: Unreachable, Msg: "connection to Bridge SMTP failed while sending", Err: err}
	}
	c.Quit()
	return nil
}
