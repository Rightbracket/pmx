package refs

import (
	"errors"
	"testing"
)

const fullID = "v45eEQQdyhUmhtnjJmblOVbYu5gOJ8xHKrxjNf93CTb4MhKTOiKARgOJ5cYwruEBK2xL7vsEaie704ynFEtTzA=="

func TestHeaderRoundTrip(t *testing.T) {
	r := Header("me", fullID)
	if got := r.String(); got != "me.h_v45eEQQdyhUmhtnj" {
		t.Fatalf("ref = %s", got)
	}
	back, err := Parse(r.String())
	if err != nil || back != r {
		t.Fatalf("Parse = %+v, %v", back, err)
	}
	if !back.Matches(fullID) {
		t.Error("ref does not match its own ID")
	}
	// Bridge's search ignores case; the ref must not.
	if back.Matches("v45eeqqdyhumhtnj-other") {
		t.Error("ref matched an ID that differs in case")
	}
}

func TestHeaderHint(t *testing.T) {
	r := Header("me", fullID).WithUID(40000)
	if got := r.String(); got != "me.h_v45eEQQdyhUmhtnj.uv4" {
		t.Fatalf("ref = %s", got)
	}
	back, err := Parse(r.String())
	if err != nil || back != r || back.UID != 40000 || !back.Matches(fullID) {
		t.Fatalf("Parse = %+v, %v", back, err)
	}
	if got := r.WithUID(0).String(); got != "me.h_v45eEQQdyhUmhtnj" {
		t.Errorf("without the hint: %s", got)
	}
	// The hint also follows a full-length, padded ID.
	full, err := Parse("me.h_" + fullID + ".1")
	if err != nil || full.UID != 1 || full.ID != fullID {
		t.Errorf("full ID with hint: %+v, %v", full, err)
	}
}

func TestHeaderShortAndFullIDs(t *testing.T) {
	// An ID shorter than the prefix is carried whole, but is too short to parse back.
	if got := Header("me", "abc").String(); got != "me.h_abc" {
		t.Errorf("short ID ref = %s", got)
	}
	// A full-length ID is accepted, padding included.
	r, err := Parse("me.h_" + fullID)
	if err != nil || !r.Matches(fullID) {
		t.Errorf("full ID: %+v, %v", r, err)
	}
}

func TestAllMailRoundTrip(t *testing.T) {
	r := AllMail("work-2", 100057509, 6349)
	back, err := Parse(r.String())
	if err != nil || back != r {
		t.Fatalf("%s parsed to %+v, %v", r, back, err)
	}
	if back.Matches(fullID) {
		t.Error("an All Mail ref matched a header ID")
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"", "me", "me.", "h_v45eEQQdyhUmhtnj", "me.x_v45eEQQdyhUmhtnj", "ME.h_v45eEQQdyhUmhtnj",
		"me.h_short", "me.h_v45eEQQdyhUm htnj", "me.h_v45eEQQdyhUmhtn*", `me.h_v45eEQQdyhUmhtnj" OR ALL`,
		"me.m_1kq", "me.m_1kq_", "me.m_1kq_0", "me.m_zzzzzzzzzz_1", "me.m_1kq_4f!z", "a.b.h_v45eEQQdyhUmhtnj",
		"me.h_v45eEQQdyhUmhtnj.", "me.h_v45eEQQdyhUmhtnj.0", "me.h_v45eEQQdyhUmhtnj.-1", "me.h_v45eEQQdyhUmhtnj.zzzzzzzz",
		"me.h_v45eEQQdyhUmhtnj.1.2", "me.h_v45eEQQdyhUmhtnj.4 f", "me.h_short.1",
	} {
		if _, err := Parse(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("Parse(%q) = %v, want ErrInvalid", s, err)
		}
	}
}
