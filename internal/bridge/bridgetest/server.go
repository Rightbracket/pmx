// Package bridgetest runs an in-memory IMAP server that stands in for Proton
// Mail Bridge in tests: plain TCP with STARTTLS and a self-signed certificate.
package bridgetest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// Credentials of the fake account.
const (
	User     = "owner@example.invalid"
	Password = "bridge-test-password"
)

// Message is a message to preload.
type Message struct {
	Mailbox    string
	Seen       bool
	InternalID string // sets X-Pm-Internal-Id when non-empty
	Subject    string
	Flagged    bool
	// Date is when the message arrived. Zero means a fixed default.
	Date time.Time
	// Raw, when set, is the whole message (headers and body) and replaces
	// the generated one. X-Pm-Internal-Id is still added from InternalID.
	Raw string
}

// Server is a running fake Bridge.
type Server struct {
	Addr       string
	CertSHA256 string
	// SMTPAddr is the fake Bridge's SMTP side, with the same certificate.
	SMTPAddr string
	world    *world
}

type literal struct{ *bytes.Reader }

func (l literal) Size() int64 { return l.Reader.Size() }

type discard struct{}

func (discard) Printf(string, ...interface{}) {}
func (discard) Println(...interface{})        {}

// Start runs a fake Bridge with the given mailboxes and messages until the
// test ends. "INBOX" always exists.
func Start(t testing.TB, mailboxes []string, messages []Message) *Server {
	t.Helper()
	cert, sum := selfSigned(t)

	user := imapmemserver.NewUser(User, Password)
	w := &world{user: user, keys: map[string]map[imap.UID]string{}}
	for _, m := range append([]string{"INBOX"}, mailboxes...) {
		if err := user.Create(m, nil); err != nil && m != "INBOX" {
			t.Fatalf("create %s: %v", m, err)
		}
		w.box(m)
	}
	for _, m := range messages {
		var b bytes.Buffer
		if m.InternalID != "" {
			b.WriteString("X-Pm-Internal-Id: " + m.InternalID + "\r\n")
		}
		if m.Raw != "" {
			b.WriteString(strings.ReplaceAll(strings.ReplaceAll(m.Raw, "\r\n", "\n"), "\n", "\r\n"))
		} else {
			b.WriteString("From: a@example.invalid\r\nTo: b@example.invalid\r\nSubject: " + m.Subject + "\r\n\r\nbody\r\n")
		}
		opts := &imap.AppendOptions{Time: time.Unix(1_800_000_000, 0)}
		if !m.Date.IsZero() {
			opts.Time = m.Date
		}
		if m.Seen {
			opts.Flags = append(opts.Flags, imap.FlagSeen)
		}
		if m.Flagged {
			opts.Flags = append(opts.Flags, imap.FlagFlagged)
		}
		data, err := user.Append(m.Mailbox, literal{bytes.NewReader(b.Bytes())}, opts)
		if err != nil {
			t.Fatalf("append to %s: %v", m.Mailbox, err)
		}
		w.box(m.Mailbox)[data.UID] = m.InternalID
	}

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{UserSession: imapmemserver.NewUserSession(user), w: w}, nil, nil
		},
		Caps:      imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}, imap.CapMove: {}},
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Logger:    discard{},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return &Server{Addr: ln.Addr().String(), CertSHA256: sum, SMTPAddr: startSMTP(t, w, cert), world: w}
}

// StartPlain runs a listener that greets like an IMAP server but offers no
// STARTTLS, to check that pmx refuses an unencrypted Bridge.
func StartPlain(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] plain server\r\n")
				buf := make([]byte, 512)
				for {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					tag, _, _ := bytes.Cut(buf[:n], []byte(" "))
					conn.Write(append(tag, []byte(" BAD not supported\r\n")...))
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func selfSigned(t testing.TB) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

// StartSMTPGreeting runs a listener that sends an SMTP greeting, which is all
// `pmx doctor` asks of the SMTP port.
func StartSMTPGreeting(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "220 127.0.0.1 ESMTP Service Ready\r\n")
			conn.Close()
		}
	}()
	return ln.Addr().String()
}
