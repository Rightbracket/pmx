// Package refs encodes and decodes message references (DESIGN.md §4).
//
// A ref names its account and says how to find the message again:
//
//	me.h_v45eEQQdyhUmhtnj       the first 16 characters of X-Pm-Internal-Id
//	me.h_v45eEQQdyhUmhtnj.k3f   the same, with a hint: its UID in All Mail, base 36
//	me.m_1kq_4fz                UIDVALIDITY and UID in All Mail, both base 36
//
// pmx keeps no index, so the ref carries the lookup key itself. The hint only
// makes the lookup fast: the message found at that UID is checked against the
// ID, and a hint that is stale or missing costs a header search instead.
package refs

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Schemes.
const (
	SchemeHeader  = "h" // X-Pm-Internal-Id prefix
	SchemeAllMail = "m" // All Mail UIDVALIDITY + UID
)

// PrefixLen is how much of X-Pm-Internal-Id a ref carries. The ID is
// base64url, so 16 characters are 96 bits: enough to be unique, and Bridge's
// header search matches substrings, so a prefix can be looked up.
const PrefixLen = 16

// Ref is a decoded message reference.
type Ref struct {
	Account string
	Scheme  string
	// ID is the X-Pm-Internal-Id prefix of a header ref.
	ID string
	// UIDValidity locates an All Mail ref, together with UID.
	UIDValidity uint32
	// UID is the message's UID in All Mail: the location of an All Mail ref,
	// and an unverified hint (0 for none) in a header ref.
	UID uint32
}

// ErrInvalid is returned for text that is not a ref.
var ErrInvalid = errors.New("not a message ref")

var (
	accountRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	// base64url characters; "=" padding can only appear in a full-length ID.
	idRE = regexp.MustCompile(`^[A-Za-z0-9_-]+={0,2}$`)
)

// Header builds a ref from a message's X-Pm-Internal-Id.
func Header(account, internalID string) Ref {
	id := internalID
	if len(id) > PrefixLen {
		id = id[:PrefixLen]
	}
	return Ref{Account: account, Scheme: SchemeHeader, ID: id}
}

// WithUID returns a header ref carrying the message's All Mail UID as a hint;
// 0 removes the hint.
func (r Ref) WithUID(uid uint32) Ref {
	r.UID = uid
	return r
}

// AllMail builds a ref from a message's place in All Mail.
func AllMail(account string, uidValidity, uid uint32) Ref {
	return Ref{Account: account, Scheme: SchemeAllMail, UIDValidity: uidValidity, UID: uid}
}

func (r Ref) String() string {
	if r.Scheme == SchemeAllMail {
		return fmt.Sprintf("%s.m_%s_%s", r.Account,
			strconv.FormatUint(uint64(r.UIDValidity), 36), strconv.FormatUint(uint64(r.UID), 36))
	}
	if r.UID != 0 {
		return r.Account + ".h_" + r.ID + "." + strconv.FormatUint(uint64(r.UID), 36)
	}
	return r.Account + ".h_" + r.ID
}

// Matches reports whether a full X-Pm-Internal-Id belongs to a header ref.
// Bridge's search ignores case, so the caller must check its hits with this.
func (r Ref) Matches(internalID string) bool {
	return r.Scheme == SchemeHeader && r.ID != "" && strings.HasPrefix(internalID, r.ID)
}

// Parse decodes a ref.
func Parse(s string) (Ref, error) {
	bad := func(why string) (Ref, error) {
		return Ref{}, fmt.Errorf("%w: %q (%s)", ErrInvalid, s, why)
	}
	account, rest, ok := strings.Cut(s, ".")
	if !ok || !accountRE.MatchString(account) {
		return bad("want <account>.h_<id>, <account>.h_<id>.<uid> or <account>.m_<validity>_<uid>")
	}
	switch {
	case strings.HasPrefix(rest, "h_"):
		id, hint, hinted := strings.Cut(rest[2:], ".")
		// A shorter prefix would be accepted by Bridge's search but could
		// match many messages, so only whole refs are taken.
		if len(id) < PrefixLen || !idRE.MatchString(id) {
			return bad("the part after h_ is not a message ID")
		}
		r := Ref{Account: account, Scheme: SchemeHeader, ID: id}
		if hinted {
			uid, err := strconv.ParseUint(hint, 36, 32)
			if err != nil || uid == 0 {
				return bad("the part after the last dot is not a base-36 UID")
			}
			r.UID = uint32(uid)
		}
		return r, nil
	case strings.HasPrefix(rest, "m_"):
		v, u, ok := strings.Cut(rest[2:], "_")
		if !ok {
			return bad("want m_<validity>_<uid>")
		}
		validity, err1 := strconv.ParseUint(v, 36, 32)
		uid, err2 := strconv.ParseUint(u, 36, 32)
		if err1 != nil || err2 != nil || uid == 0 {
			return bad("the validity or UID is not a base-36 number")
		}
		return Ref{Account: account, Scheme: SchemeAllMail, UIDValidity: uint32(validity), UID: uint32(uid)}, nil
	}
	return bad("unknown scheme; want h_ or m_")
}
