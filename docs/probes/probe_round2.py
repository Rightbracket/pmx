#!/usr/bin/env python3
"""pmx Bridge probe, round 2. Fills the gaps from round 1:

- label semantics (round 1's label name clashed with the folder name)
- whether X-Pm-* headers are searchable (round 1 skipped: All Mail lagged)
- All Mail propagation lag, Starred, COPY from All Mail
- removal of round 1's leftover probe messages (via Trash, UID-targeted)

Same safety envelope as round 1 with --trash.
"""
import getpass
import os
import secrets
import sys
import time

import probe_round1 as P
from probe_round1 import Imap, Probe, q, search_uids

F, FS = P.F, P.FS
L1, L2 = "Labels/pmx-test-l1", "Labels/pmx-test-l2"
P.L1, P.L2 = L1, L2
OLD_RUN = "638190"


def wait_for(p, box, key, present=True, limit=90):
    t0 = time.monotonic()
    while True:
        uids = p.find(box, key) or []
        if bool(uids) == present:
            p.c.note("LAG %s %s in %s after %.1fs" % (key, "visible" if present else "gone", box, time.monotonic() - t0))
            return uids
        if time.monotonic() - t0 > limit:
            p.c.note("LAG %s still %s in %s after %ds" % (key, "absent" if present else "present", box, limit))
            return uids
        time.sleep(3)


def trash_and_expunge(p, key):
    """Get a probe message into Trash by whatever route works, then expunge that UID."""
    c = p.c
    if not p.find("Trash", key):
        for src in (F, FS):
            uids = p.find(src, key)
            if uids:
                c.select(src, readonly=False)
                c.cmd("UID MOVE %d \"Trash\"" % uids[0])
                break
        else:
            uids = p.find("All Mail", key)
            if not uids:
                c.note("%s: nowhere to be found, nothing to purge" % key)
                return
            c.select("All Mail", readonly=False)
            ok, _, _, _ = c.cmd("UID COPY %d \"Trash\"" % uids[0])
            c.note("%s: UID COPY from All Mail to Trash -> %s" % (key, "OK" if ok else "refused"))
            if not ok:
                return
        wait_for(p, "Trash", key, present=True, limit=30)
    p.expunge_one("Trash", key)


def main():
    out = sys.argv[1]
    user = input("Bridge username (the address Bridge shows for IMAP): ").strip()
    pw = getpass.getpass("Bridge password (hidden, not stored): ")
    run = secrets.token_hex(3)
    fd = os.open(out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as logf:
        c = Imap("127.0.0.1", 1143, logf)
        c.secrets = [(pw, "<redacted>"), (user, "<bridge-user>")]
        c.note("pmx Bridge probe round 2, run %s, %s" % (run, time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())))
        c.starttls()
        ok, _, last, _ = c.cmd("LOGIN %s %s" % (q(user), q(pw)), shown="LOGIN <bridge-user> <redacted>")
        del pw
        if not ok:
            print("LOGIN failed: " + c.scrub(last))
            return 1

        class A:
            trash = True
        p = Probe(c, run, A, user)
        old = {}
        for k in ("M1", "M2", "M3", "M4", "M5", "M6", "D1"):
            old["OLD-" + k] = "<pmx-probe-%s-%s@pmx.invalid>" % (OLD_RUN, k.lower())
        try:
            c.note("=== R2 Phase A: is Bridge still syncing? where are round 1's leftovers? ===")
            c.cmd('STATUS "All Mail" (MESSAGES UIDNEXT UIDVALIDITY)')
            p.msgid.update(old)
            for k in sorted(old):
                where = [(b, p.find(b, k)) for b in ("All Mail", "Trash", "Spam", "Drafts")]
                c.note("ROUND1 %s: %s" % (k, [(b, u) for b, u in where if u] or "gone everywhere"))

            c.note("=== R2 Phase B: setup ===")
            for b in (F, FS, L1, L2):
                c.cmd("CREATE %s" % q(b))
            c.cmd('LIST "" "*pmx-test*"')
            for key in ("N1", "N2", "N3"):
                body = p.message(key).encode()
                c.cmd("APPEND %s (\\Seen) {%d}" % (q(F), len(body)), literal=body)
            p.pm_fields = ["X-Pm-Gluon-Id", "X-Pm-Internal-Id", "X-Pm-External-Id", "Message-Id"]
            for key in ("N1", "N2", "N3"):
                wait_for(p, "All Mail", key, present=True)

            c.note("=== R2 Phase C (item 2): which ID headers can SEARCH find? ===")
            uid = p.uid_in(F, "N1")
            _, ids = p.fetch_ids(uid)
            for name in ("X-Pm-Internal-Id", "X-Pm-Gluon-Id", "X-Pm-External-Id"):
                for box in (F, "All Mail"):
                    c.select(box)
                    _, text, _, dt = c.cmd("UID SEARCH HEADER %s %s" % (name, q(ids.get(name, "missing"))))
                    c.note("search HEADER %s in %s -> %s (%.3fs)" % (name, box, search_uids(text), dt))
            c.select("All Mail")
            _, text, _, dt = c.cmd("UID SEARCH HEADER X-Pm-Internal-Id %s" % q("nomatch-" + run))
            c.note("search HEADER X-Pm-Internal-Id <nomatch> in All Mail -> %s (%.3fs)" % (search_uids(text), dt))

            c.note("=== R2 Phase D: label add (COPY from folder; COPY from All Mail) ===")
            c.select(F, readonly=False)
            c.cmd("UID COPY %d %s" % (p.uid_in(F, "N1"), q(L1)))
            c.select(F, readonly=False)
            c.cmd("UID COPY %d %s" % (p.uid_in(F, "N1"), q(L2)))
            am = p.uid_in("All Mail", "N2")
            if am:
                c.select("All Mail", readonly=False)
                c.cmd("UID COPY %d %s" % (am, q(L1)))
            time.sleep(5)
            p.snap("N1 labelled l1+l2", "N1")
            p.snap("N2 labelled l1 via All Mail", "N2")

            c.note("=== R2 Phase E: star in folder, look at Starred / All Mail / label ===")
            uid = p.uid_in(F, "N1")
            c.select(F, readonly=False)
            c.cmd("UID STORE %d +FLAGS (\\Flagged)" % uid)
            time.sleep(8)
            p.snap("N1 starred (8s)", "N1", extra=("Starred",))
            c.select(F, readonly=False)
            c.cmd("UID STORE %d -FLAGS (\\Flagged)" % uid)

            c.note("=== R2 Phase F (item 1, Labels/*): \\Deleted + UID EXPUNGE in %s ===" % L1)
            p.expunge_one(L1, "N1")
            time.sleep(8)
            p.snap("N1 after expunge from l1 (8s)", "N1")

            c.note("=== R2 Phase G: MOVE out of label mailbox %s -> %s ===" % (L2, FS))
            uid = p.uid_in(L2, "N1")
            c.select(L2, readonly=False)
            c.cmd("UID MOVE %d %s" % (uid, q(FS)))
            time.sleep(3)
            p.snap("N1 after MOVE l2 -> sub (3s)", "N1")
            time.sleep(20)
            p.snap("N1 after MOVE l2 -> sub (23s)", "N1")

            c.note("=== R2 Phase H (item 1, Folders/*, again with time to settle): expunge N3 in folder ===")
            p.expunge_one(F, "N3")
            time.sleep(30)
            p.snap("N3 30s after folder expunge", "N3")
        except Exception as e:
            c.note("ERROR: %r" % (e,))
        finally:
            try:
                c.note("=== R2 Phase I: cleanup: every probe message through Trash, then DELETE mailboxes ===")
                for k in sorted(p.msgid):
                    trash_and_expunge(p, k)
                c.cmd("UNSELECT")
                for b in (L1, L2, FS, F):
                    c.cmd("DELETE %s" % q(b))
                c.cmd('LIST "" "*pmx-test*"')
                for k in sorted(p.msgid):
                    wait_for(p, "All Mail", k, present=False, limit=120)
                for k in sorted(p.msgid):
                    where = [(b, p.find(b, k)) for b in ("All Mail", "Trash", "Spam", "Drafts", "INBOX")]
                    c.note("FINAL %s: %s" % (k, [(b, u) for b, u in where if u] or "gone everywhere"))
                c.cmd('STATUS "All Mail" (MESSAGES UIDNEXT UIDVALIDITY)')
            except Exception as e:
                c.note("CLEANUP ERROR: %r" % (e,))
            try:
                c.cmd("LOGOUT")
            except Exception:
                pass
        c.note("=== probe round 2 finished ===")
    print("\nPROBE DONE. Transcript: " + out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
