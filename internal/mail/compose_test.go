package mail

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestParseAddresses(t *testing.T) {
	got, err := ParseAddresses("a@example.org, Ann Lee <ann@example.org>", "", "A@EXAMPLE.org", `"Lee, Bo" <bo@example.org>`)
	if err != nil {
		t.Fatal(err)
	}
	want := []Address{{"", "a@example.org"}, {"Ann Lee", "ann@example.org"}, {"Lee, Bo", "bo@example.org"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("address %d = %v, want %v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"nobody", "a@localhost", "a@example.org\nBcc: x@evil.example", "a@example.org; b@example.org", "<>", "@example.org"} {
		if _, err := ParseAddresses(bad); err == nil {
			t.Errorf("ParseAddresses(%q) was accepted", bad)
		}
	}
}

func TestOutgoingRoundTrip(t *testing.T) {
	o := &Outgoing{
		From: Address{"Me", "me@example.org"}, To: []Address{{"Ann Lée", "ann@example.org"}}, Cc: []Address{{"", "c@example.org"}},
		Bcc: []Address{{"", "hidden@example.org"}}, Subject: "Café plans\nBcc: injected@evil.example",
		InReplyTo: "orig@example.org", References: []string{"first@example.org", "orig@example.org"},
		Date:  time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC),
		Files: []File{{Name: "../../notes.txt", Data: []byte("attached text\n")}, {Name: "bin.dat", Type: "application/x-thing", Data: []byte{0, 1, 2, 255}}},
	}
	o.SetText("Hello Ann,\n\nSee you at the café.\n\n\n")
	raw, err := o.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"In-Reply-To: <orig@example.org>", "References: <first@example.org> <orig@example.org>", "multipart/mixed", "Mime-Version: 1.0", `filename=notes.txt`, "Message-Id: <"} {
		if !strings.Contains(text, want) {
			t.Errorf("message lacks %q:\n%s", want, text)
		}
	}
	// A subject cannot add headers, and no line ending is bare.
	if strings.Contains(text, "\nBcc: injected") || strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\n") {
		t.Errorf("header injection or bare line feeds:\n%q", text)
	}

	back, err := ParseOutgoing(raw)
	if err != nil {
		t.Fatal(err)
	}
	if back.From != o.From || len(back.To) != 1 || back.To[0] != o.To[0] || back.Cc[0].Addr != "c@example.org" || back.Bcc[0].Addr != "hidden@example.org" ||
		back.Subject != "Café plans Bcc: injected@evil.example" || back.InReplyTo != "orig@example.org" || strings.Join(back.References, " ") != "first@example.org orig@example.org" {
		t.Errorf("headers came back as %+v", back)
	}
	if body, ok := back.KeptText(); !ok || body != "Hello Ann,\r\n\r\nSee you at the café.\r\n" {
		t.Errorf("body = %q, %v", body, ok)
	}
	if len(back.Files) != 2 || back.Files[0].Name != "notes.txt" || string(back.Files[0].Data) != "attached text\n" || back.Files[0].Type != "text/plain" ||
		!bytes.Equal(back.Files[1].Data, []byte{0, 1, 2, 255}) || back.Files[1].Type != "application/x-thing" {
		t.Errorf("files came back as %+v", back.Files)
	}

	// Written again unchanged, it is the same message with a new ID.
	again, err := back.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	third, err := ParseOutgoing(again)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := third.KeptText(); body != "Hello Ann,\r\n\r\nSee you at the café.\r\n" || len(third.Files) != 2 || third.Subject != back.Subject {
		t.Errorf("second round trip: %+v", third)
	}
	id := func(raw []byte) string {
		_, rest, _ := strings.Cut(string(raw), "Message-Id: <")
		id, _, _ := strings.Cut(rest, ">")
		return id
	}
	if id(raw) == id(again) || !strings.HasSuffix(id(raw), "@example.org") {
		t.Errorf("message IDs %q and %q", id(raw), id(again))
	}
}

func TestOutgoingKeepsAForeignBody(t *testing.T) {
	// A draft a mail program wrote: HTML with a plain alternative, and a file.
	raw := strings.ReplaceAll(`From: Me <me@example.org>
To: ann@example.org
Subject: From the web
X-Pm-Internal-Id: abc
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="MIX"

--MIX
Content-Type: multipart/alternative; boundary="ALT"

--ALT
Content-Type: text/plain; charset=utf-8

plain version
--ALT
Content-Type: text/html; charset=utf-8
Content-Transfer-Encoding: quoted-printable

<p>html =C3=A9 version</p>
--ALT--
--MIX
Content-Type: application/pdf; name="a.pdf"
Content-Disposition: attachment; filename="a.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--MIX--
`, "\n", "\r\n")
	o, err := ParseOutgoing([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := o.KeptText(); ok || len(o.Files) != 1 || string(o.Files[0].Data) != "%PDF-1.4\n" {
		t.Fatalf("parsed as %+v", o)
	}
	o.Subject = "Changed subject"
	out, err := o.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, want := range []string{"Subject: Changed subject", "multipart/alternative", "plain version", "<p>html =C3=A9 version</p>", "JVBERi0xLjQK"} {
		if !strings.Contains(text, want) {
			t.Errorf("rewritten draft lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "X-Pm-Internal-Id") {
		t.Errorf("Bridge's own header was copied into the new message")
	}
	// New text replaces the whole body and keeps the file.
	o.SetText("short")
	out, _ = o.Bytes()
	if text = string(out); strings.Contains(text, "html") || !strings.Contains(text, "short") || !strings.Contains(text, "JVBERi0xLjQK") {
		t.Errorf("after SetText:\n%s", text)
	}
}

func TestOutgoingLimits(t *testing.T) {
	o := &Outgoing{From: Address{Addr: "me@example.org"}}
	o.SetText(strings.Repeat("x", MaxBodyBytes+1))
	if _, err := o.Bytes(); err == nil {
		t.Error("an oversized body was accepted")
	}
	o.SetText("ok")
	o.Files = []File{{Name: "big", Data: make([]byte, MaxAttachmentBytes+1)}}
	if _, err := o.Bytes(); err == nil {
		t.Error("oversized attachments were accepted")
	}
	if _, err := (&Outgoing{}).Bytes(); err == nil {
		t.Error("a message without a sender was accepted")
	}
	// A message with only text is not multipart.
	o.Files = nil
	raw, err := o.Bytes()
	if err != nil || strings.Contains(string(raw), "multipart") || !strings.Contains(string(raw), "text/plain") {
		t.Errorf("plain message: %v\n%s", err, raw)
	}
}
