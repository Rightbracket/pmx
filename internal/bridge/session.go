// Package bridge talks IMAP to a local Proton Mail Bridge: STARTTLS with a
// pinned certificate, login, and the mail operations pmx is built from.
package bridge

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
)

// Kind classifies a Bridge failure.
type Kind int

const (
	Unreachable Kind = iota // nothing is listening, or the connection died
	TLS                     // STARTTLS or the handshake failed
	PinMismatch             // the certificate is not the pinned one
	NotPinned               // no certificate has been pinned yet
	Auth                    // Bridge refused the login
	Protocol                // an IMAP command failed
)

// Error is a Bridge failure with its kind.
type Error struct {
	Kind Kind
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *Error) Unwrap() error { return e.Err }

// DefaultTimeout bounds connecting and each whole session.
const DefaultTimeout = 30 * time.Second

// Options describe how to reach Bridge.
type Options struct {
	Addr string
	// PinSHA256 is the hex SHA-256 of the certificate Bridge must present.
	PinSHA256 string
	Timeout   time.Duration
}

// Session is an authenticated or pre-auth IMAP connection to Bridge.
type Session struct {
	c *imapclient.Client
	// CertSHA256 is the fingerprint of the certificate Bridge presented.
	CertSHA256 string
	TLSVersion string
	// open is the mailbox currently open; writable says whether it was
	// opened with Select (for changes) or Examine (read-only).
	open     *MailboxState
	writable bool
}

// Dial connects with STARTTLS and checks the pinned certificate.
// It refuses to connect when no certificate is pinned.
func Dial(o Options) (*Session, error) {
	if o.PinSHA256 == "" {
		return nil, &Error{Kind: NotPinned, Msg: "no Bridge certificate is pinned"}
	}
	return dial(o)
}

// FetchCertFingerprint connects without a pin and returns the fingerprint of
// the certificate Bridge presents. It is only for `pmx doctor --pin`; nothing
// secret is sent on this connection.
func FetchCertFingerprint(addr string, timeout time.Duration) (string, error) {
	s, err := dial(Options{Addr: addr, Timeout: timeout})
	if err != nil {
		return "", err
	}
	defer s.Close()
	return s.CertSHA256, nil
}

func dial(o Options) (*Session, error) {
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	conn, err := net.DialTimeout("tcp", o.Addr, o.Timeout)
	if err != nil {
		return nil, &Error{Kind: Unreachable, Msg: "cannot connect to Bridge at " + o.Addr, Err: err}
	}
	// pmx is stateless: one deadline covers the whole invocation.
	conn.SetDeadline(time.Now().Add(4 * o.Timeout))

	s := &Session{}
	mismatch := false
	tlsCfg := pinnedTLS(o.PinSHA256, func(fingerprint, version string, ok bool) {
		s.CertSHA256, s.TLSVersion, mismatch = fingerprint, version, !ok
	})
	c, err := imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: tlsCfg, WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}})
	if err != nil {
		conn.Close()
		if mismatch {
			return nil, &Error{Kind: PinMismatch, Msg: fmt.Sprintf(
				"Bridge at %s presented certificate %s, which is not the pinned one", o.Addr, s.CertSHA256)}
		}
		return nil, &Error{Kind: TLS, Msg: "STARTTLS with Bridge failed", Err: err}
	}
	if s.CertSHA256 == "" {
		c.Close()
		return nil, &Error{Kind: TLS, Msg: "connection to Bridge is not encrypted"}
	}
	s.c = c
	return s, nil
}

// pinnedTLS builds the TLS configuration for a connection to Bridge, IMAP or
// SMTP. Bridge's certificate is self-signed, so chain verification can't
// apply. Instead of trusting any certificate, VerifyConnection accepts
// exactly the pinned one (DESIGN.md §9); InsecureSkipVerify only switches
// off the chain check that the pin replaces. seen is told the fingerprint
// that was presented and whether it was accepted. An empty pin accepts any
// certificate, which only `pmx doctor --pin` uses.
func pinnedTLS(pin string, seen func(fingerprint, version string, ok bool)) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("Bridge presented no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			got := hex.EncodeToString(sum[:])
			ok := pin == "" || subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(pin))) == 1
			seen(got, tls.VersionName(cs.Version), ok)
			if !ok {
				return errors.New("certificate does not match the pinned fingerprint")
			}
			return nil
		},
	}
}

// Login authenticates with the Bridge username and password.
func (s *Session) Login(user, password string) error {
	if err := s.c.Login(user, password).Wait(); err != nil {
		var ie *imap.Error
		if errors.As(err, &ie) {
			return &Error{Kind: Auth, Msg: "Bridge refused the login for " + user, Err: errors.New(ie.Text)}
		}
		return &Error{Kind: Unreachable, Msg: "connection to Bridge failed during login", Err: err}
	}
	return nil
}

// Caps returns the capabilities Bridge advertises, sorted.
func (s *Session) Caps() []string {
	var out []string
	for c := range s.c.Caps() {
		out = append(out, string(c))
	}
	sort.Strings(out)
	return out
}

// HasCap reports whether Bridge advertises a capability.
func (s *Session) HasCap(name string) bool { return s.c.Caps().Has(imap.Cap(name)) }

// ServerID asks Bridge for its name and version. ok is false when the server
// does not support ID.
func (s *Session) ServerID() (name, version string, ok bool) {
	if !s.HasCap("ID") {
		return "", "", false
	}
	data, err := s.c.ID(&imap.IDData{Name: "pmx"}).Wait()
	if err != nil || data == nil {
		return "", "", false
	}
	return data.Name, normalizeVersion(data.Version), true
}

// normalizeVersion turns Bridge's zero-padded "03.27.02" into "3.27.2".
func normalizeVersion(v string) string {
	parts := strings.Split(v, ".")
	for i, p := range parts {
		if t := strings.TrimLeft(p, "0"); t != "" {
			parts[i] = t
		} else if p != "" {
			parts[i] = "0"
		}
	}
	return strings.Join(parts, ".")
}

// List returns every mailbox, classified, in a stable order.
func (s *Session) List() ([]Mailbox, error) {
	data, err := s.c.List("", "*", nil).Collect()
	if err != nil {
		return nil, protoErr("LIST", err)
	}
	var out []Mailbox
	for _, d := range data {
		noselect := false
		for _, a := range d.Attrs {
			if a == imap.MailboxAttrNoSelect {
				noselect = true
			}
		}
		if noselect {
			continue // the "Folders" and "Labels" roots
		}
		out = append(out, Classify(d.Mailbox))
	}
	sortMailboxes(out)
	return out, nil
}

// Counts are message counts for one mailbox.
type Counts struct {
	Messages uint32
	Unseen   uint32
}

// StatusCounts uses STATUS. Bridge's STATUS can be stale, so these numbers
// are approximate (DESIGN.md §3).
func (s *Session) StatusCounts(mailbox string) (Counts, error) {
	data, err := s.c.Status(mailbox, &imap.StatusOptions{NumMessages: true, NumUnseen: true}).Wait()
	if err != nil {
		return Counts{}, protoErr("STATUS "+mailbox, err)
	}
	var c Counts
	if data.NumMessages != nil {
		c.Messages = *data.NumMessages
	}
	if data.NumUnseen != nil {
		c.Unseen = *data.NumUnseen
	}
	return c, nil
}

// ExactCounts opens the mailbox read-only and counts.
func (s *Session) ExactCounts(mailbox string) (Counts, error) {
	s.open, s.writable = nil, false
	sel, err := s.c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return Counts{}, protoErr("EXAMINE "+mailbox, err)
	}
	found, err := s.c.UIDSearch(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, nil).Wait()
	if err != nil {
		return Counts{}, protoErr("SEARCH UNSEEN in "+mailbox, err)
	}
	return Counts{Messages: sel.NumMessages, Unseen: uint32(len(found.AllUIDs()))}, nil
}

// InternalIDHeader is the header that carries Proton's own message ID. Refs
// are built from it (DESIGN.md §4).
const InternalIDHeader = "X-Pm-Internal-Id"

// HasInternalID reports whether Bridge adds the X-Pm-Internal-Id header, by
// looking at the newest message of a mailbox. It opens the mailbox read-only
// and peeks, so nothing changes. checked is false when the mailbox is empty.
func (s *Session) HasInternalID(mailbox string) (present, checked bool, err error) {
	s.open, s.writable = nil, false
	sel, err := s.c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return false, false, protoErr("EXAMINE "+mailbox, err)
	}
	if sel.NumMessages == 0 {
		return false, false, nil
	}
	section := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{InternalIDHeader},
		Peek:         true,
	}
	msgs, err := s.c.Fetch(imap.SeqSetNum(sel.NumMessages), &imap.FetchOptions{
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return false, false, protoErr("FETCH in "+mailbox, err)
	}
	for _, m := range msgs {
		for _, b := range m.BodySection {
			if bytes.Contains(bytes.ToLower(b.Bytes), []byte(strings.ToLower(InternalIDHeader)+":")) {
				return true, true, nil
			}
		}
	}
	return false, true, nil
}

// Close logs out and closes the connection.
func (s *Session) Close() {
	if s.c == nil {
		return
	}
	s.c.Logout().Wait()
	s.c.Close()
}

func protoErr(what string, err error) error {
	var ie *imap.Error
	if errors.As(err, &ie) {
		return &Error{Kind: Protocol, Msg: what + " failed", Err: errors.New(ie.Text)}
	}
	return &Error{Kind: Unreachable, Msg: "connection to Bridge failed during " + what, Err: err}
}
