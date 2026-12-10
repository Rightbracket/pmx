#!/usr/bin/env python3
"""pmx Bridge probe, round 3: label semantics only.

Round 2's label COPYs were refused ("the mailbox is read-only") because the
script had re-EXAMINEd the source folder just before the COPY. This round
looks the UID up first, then SELECTs read-write, then copies.
Same safety envelope: test mailboxes, plus Trash for probe messages by UID.
"""
import getpass
import os
import secrets
import sys
import time

import probe_round1 as P
import probe_round2 as P2
from probe_round1 import Imap, Probe, q, search_uids

F, FS, L1, L2 = P.F, P.FS, P2.L1, P2.L2


def copy(p, src, key, dst):
    uid = p.uid_in(src, key)
    p.c.select(src, readonly=False)
    return p.c.cmd("UID COPY %d %s" % (uid, q(dst)))


def main():
    out = sys.argv[1]
    user = input("Bridge username (the address Bridge shows for IMAP): ").strip()
    pw = getpass.getpass("Bridge password (hidden, not stored): ")
    run = secrets.token_hex(3)
    fd = os.open(out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as logf:
        c = Imap("127.0.0.1", 1143, logf)
        c.secrets = [(pw, "<redacted>"), (user, "<bridge-user>")]
        c.note("pmx Bridge probe round 3, run %s, %s" % (run, time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())))
        c.starttls()
        ok, _, last, _ = c.cmd("LOGIN %s %s" % (q(user), q(pw)), shown="LOGIN <bridge-user> <redacted>")
        del pw
        if not ok:
            print("LOGIN failed: " + c.scrub(last))
            return 1

        class A:
            trash = True
        p = Probe(c, run, A, user)
        p.pm_fields = ["X-Pm-Gluon-Id", "X-Pm-Internal-Id", "Message-Id"]
        try:
            c.cmd('STATUS "All Mail" (MESSAGES UIDNEXT UIDVALIDITY)')
            c.note("=== R3 setup ===")
            for b in (F, FS, L1, L2):
                c.cmd("CREATE %s" % q(b))
            for key in ("P1", "P2", "P3"):
                body = p.message(key).encode()
                c.cmd("APPEND %s (\\Seen) {%d}" % (q(F), len(body)), literal=body)
            for key in ("P1", "P2", "P3"):
                P2.wait_for(p, "All Mail", key, present=True)

            c.note("=== R3 A: label add = UID COPY from a SELECTed folder into two labels ===")
            copy(p, F, "P1", L1)
            copy(p, F, "P1", L2)
            time.sleep(5)
            p.snap("P1 labelled l1+l2 (5s)", "P1")

            c.note("=== R3 B: star in folder; visible in Starred, All Mail, label mailbox? ===")
            uid = p.uid_in(F, "P1")
            c.select(F, readonly=False)
            c.cmd("UID STORE %d +FLAGS (\\Flagged)" % uid)
            time.sleep(10)
            p.snap("P1 starred (10s)", "P1", extra=("Starred",))
            c.select(F, readonly=False)
            c.cmd("UID STORE %d -FLAGS (\\Flagged)" % uid)

            c.note("=== R3 C (item 1, Labels/*): \\Deleted + UID EXPUNGE in %s ===" % L1)
            p.expunge_one(L1, "P1")
            p.snap("P1 right after expunge from l1", "P1")
            time.sleep(15)
            p.snap("P1 15s after expunge from l1", "P1")

            c.note("=== R3 D: UID MOVE out of label mailbox %s into %s ===" % (L2, FS))
            uid = p.uid_in(L2, "P1")
            c.select(L2, readonly=False)
            c.cmd("UID MOVE %d %s" % (uid, q(FS)))
            time.sleep(3)
            p.snap("P1 after MOVE l2 -> sub (3s)", "P1")
            time.sleep(25)
            p.snap("P1 after MOVE l2 -> sub (28s)", "P1")

            c.note("=== R3 E (item 1, Folders/*): expunge a LABELLED message from its folder ===")
            copy(p, F, "P2", L1)
            time.sleep(5)
            p.snap("P2 labelled l1", "P2")
            p.expunge_one(F, "P2")
            time.sleep(20)
            p.snap("P2 20s after folder expunge", "P2")

            c.note("=== R3 F: label a message in a label mailbox with a second label (COPY label -> label) ===")
            copy(p, F, "P3", L1)
            time.sleep(3)
            copy(p, L1, "P3", L2)
            time.sleep(5)
            p.snap("P3 after COPY l1 -> l2", "P3")

            c.note("=== R3 G: DELETE a label mailbox that still holds messages ===")
            c.cmd("UNSELECT")
            c.cmd("DELETE %s" % q(L1))
            time.sleep(8)
            p.snap("P3 after DELETE of l1", "P3")
            p.snap("P2 after DELETE of l1", "P2")
        except Exception as e:
            c.note("ERROR: %r" % (e,))
        finally:
            try:
                c.note("=== R3 cleanup ===")
                for k in sorted(p.msgid):
                    P2.trash_and_expunge(p, k)
                c.cmd("UNSELECT")
                for b in (L1, L2, FS, F):
                    c.cmd("DELETE %s" % q(b))
                c.cmd('LIST "" "*pmx-test*"')
                for k in sorted(p.msgid):
                    P2.wait_for(p, "All Mail", k, present=False, limit=120)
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
        c.note("=== probe round 3 finished ===")
    print("\nPROBE DONE. Transcript: " + out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
