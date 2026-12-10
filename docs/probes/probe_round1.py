#!/usr/bin/env python3
"""pmx Bridge probe: answers DESIGN.md section 12 items 1-4 against a live Bridge.

Mutations are confined to Folders/pmx-test, Folders/pmx-test/sub and
Labels/pmx-test, Labels/pmx-test2, unless --trash / --spam / --drafts are
given, in which case ONLY the probe's own messages are touched there, and only
with UID-targeted commands (UID MOVE / UID STORE / UID EXPUNGE <uid>).

The password is read with getpass and is never written anywhere. The transcript
has the username and password replaced, and leaves out the certificate
fingerprint and the content of real mail.

Before a transcript is committed it still needs these replaced by hand: the
owner's folder and label names, name and addresses, the message counts of
the owner's own mailboxes, search hit counts, every UIDVALIDITY, and the
X-Pm-Internal-Id and X-Pm-Gluon-Id values (see CLAUDE.md, "Keeping private
data out of the repo").
"""
import argparse
import getpass
import os
import re
import secrets
import socket
import ssl
import sys
import time

F = "Folders/pmx-test"
FS = "Folders/pmx-test/sub"
L1 = "Labels/pmx-test"
L2 = "Labels/pmx-test2"


class Imap:
    def __init__(self, host, port, logf):
        self.logf = logf
        self.secrets = []  # (value, replacement)
        self.n = 0
        self.sock = socket.create_connection((host, port), timeout=30)
        self.sock.settimeout(600)
        self.f = self.sock.makefile("rb")
        self.selected = None
        greeting = self.f.readline()
        self.log("S: " + greeting.decode(errors="replace").rstrip())

    def scrub(self, text):
        for value, repl in self.secrets:
            if value:
                text = text.replace(value, repl)
        return text

    def log(self, text):
        text = self.scrub(text)
        self.logf.write(text + "\n")
        self.logf.flush()

    def note(self, text):
        self.log("# " + text)
        print(self.scrub(text), flush=True)

    def _read(self, tag):
        out = b""
        while True:
            line = self.f.readline()
            if not line:
                raise EOFError("connection closed")
            out += line
            m = re.search(rb"\{(\d+)\}\r\n$", line)
            while m:
                out += self.f.read(int(m.group(1)))
                line = self.f.readline()
                out += line
                m = re.search(rb"\{(\d+)\}\r\n$", line)
            if line.startswith(tag.encode() + b" "):
                return out, line.decode(errors="replace").rstrip()
            if line.startswith(b"+"):
                return out, "+"

    def cmd(self, line, literal=None, shown=None, summarize=None):
        """Send a command. Returns (ok, raw_response_text, tagged_line, seconds)."""
        self.n += 1
        tag = "A%04d" % self.n
        self.log("C: %s %s" % (tag, shown if shown is not None else line))
        t0 = time.monotonic()
        self.sock.sendall(("%s %s\r\n" % (tag, line)).encode())
        raw, last = self._read(tag)
        if last == "+" and literal is not None:
            self.log("S: " + raw.decode(errors="replace").rstrip())
            self.log("C: <literal, %d bytes>" % len(literal))
            for l in literal.decode(errors="replace").splitlines():
                self.log("C| " + l)
            self.sock.sendall(literal + b"\r\n")
            raw, last = self._read(tag)
        dt = time.monotonic() - t0
        text = raw.decode(errors="replace")
        if summarize:
            self.log("S: " + summarize(text))
            self.log("S: " + last)
        else:
            for l in text.rstrip().splitlines():
                self.log("S: " + l)
        self.log("#    (%.3fs)" % dt)
        ok = last.split(" ", 2)[1].upper() == "OK" if " " in last else False
        return ok, text, last, dt

    def starttls(self):
        ok, _, last, _ = self.cmd("STARTTLS")
        if not ok:
            raise RuntimeError("STARTTLS failed: " + last)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE  # probe only; pmx itself pins the cert
        self.sock = ctx.wrap_socket(self.sock, server_hostname="127.0.0.1")
        self.f = self.sock.makefile("rb")
        # The certificate fingerprint identifies this Bridge install, so it
        # is not written to the transcript.
        self.note("TLS %s %s; leaf cert sha256=<redacted>" % (
            self.sock.version(), self.sock.cipher()[0]))

    def select(self, mbox, readonly=True):
        verb = "EXAMINE" if readonly else "SELECT"
        ok, text, last, _ = self.cmd('%s "%s"' % (verb, mbox))
        self.selected = mbox if ok else None
        return ok, text


def q(s):
    return '"' + s.replace("\\", "\\\\").replace('"', '\\"') + '"'


def search_uids(text):
    uids = []
    for l in text.splitlines():
        if l.upper().startswith("* SEARCH"):
            uids += [int(x) for x in l.split()[2:]]
    return uids


def count_summary(text):
    return "* SEARCH <%d UIDs elided>" % len(search_uids(text))


def parse_headers(text):
    """Return {name: value} for the header block inside a FETCH response."""
    hdrs = {}
    cur = None
    for l in text.splitlines():
        m = re.match(r"^([A-Za-z0-9-]+):\s*(.*)$", l)
        if m and not l.startswith("* "):
            cur = m.group(1)
            hdrs[cur] = m.group(2)
        elif cur and l[:1] in (" ", "\t"):
            hdrs[cur] += " " + l.strip()
        else:
            cur = None
    return hdrs


class Probe:
    def __init__(self, c, run, args, user):
        self.c = c
        self.run = run
        self.args = args
        self.user = user
        self.msgid = {}
        self.pm_fields = []
        self.cleaned = False

    def message(self, key):
        mid = "<pmx-probe-%s-%s@pmx.invalid>" % (self.run, key.lower())
        self.msgid[key] = mid
        return (
            "From: pmx probe <probe@pmx.invalid>\r\n"
            "To: pmx probe <probe@pmx.invalid>\r\n"
            "Subject: pmx-probe %s %s\r\n"
            "Date: %s\r\n"
            "Message-ID: %s\r\n"
            "MIME-Version: 1.0\r\n"
            "Content-Type: text/plain; charset=utf-8\r\n"
            "\r\n"
            "pmxprobebody%s%s test message, safe to delete.\r\n"
        ) % (self.run, key, time.strftime("%a, %d %b %Y %H:%M:%S +0000", time.gmtime()),
             mid, self.run, key.lower())

    def find(self, mbox, key):
        ok, _ = self.c.select(mbox, readonly=True)
        if not ok:
            return None
        _, text, _, _ = self.c.cmd("UID SEARCH HEADER Message-ID %s" % q(self.msgid[key]))
        return search_uids(text)

    def fetch_ids(self, uid):
        if self.pm_fields:
            item = "BODY.PEEK[HEADER.FIELDS (%s)]" % " ".join(self.pm_fields)
        else:
            item = "BODY.PEEK[HEADER]"
        _, text, _, _ = self.c.cmd("UID FETCH %d (UID FLAGS %s)" % (uid, item))
        m = re.search(r"FLAGS \(([^)]*)\)", text)
        hdrs = parse_headers(text)
        return (m.group(1) if m else "?"), {k: v for k, v in hdrs.items() if k.lower().startswith("x-pm")}

    def snap(self, label, key, extra=()):
        boxes = [F, FS, L1, L2, "All Mail", "Trash", "Spam"] + list(extra)
        parts = []
        for b in boxes:
            uids = self.find(b, key)
            if uids is None:
                parts.append("%s: <no such mailbox>" % b)
            elif not uids:
                parts.append("%s: absent" % b)
            else:
                for u in uids:
                    flags, ids = self.fetch_ids(u)
                    parts.append("%s: uid=%d flags=(%s) %s" % (
                        b, u, flags, " ".join("%s=%s" % kv for kv in sorted(ids.items()))))
        self.c.note("SNAPSHOT [%s] %s" % (label, key))
        for p in parts:
            self.c.note("    " + p)

    def uid_in(self, mbox, key):
        uids = self.find(mbox, key)
        return uids[0] if uids else None

    def expunge_one(self, mbox, key):
        uid = self.uid_in(mbox, key)
        if uid is None:
            self.c.note("%s not in %s; nothing to expunge" % (key, mbox))
            return
        self.c.select(mbox, readonly=False)
        self.c.cmd("UID STORE %d +FLAGS (\\Deleted)" % uid)
        self.c.cmd("UID EXPUNGE %d" % uid)

    # ---- phases -----------------------------------------------------------

    def readonly_phase(self):
        c = self.c
        c.note("=== Phase 0: capabilities, mailbox list ===")
        c.cmd("CAPABILITY")
        c.cmd('ID ("name" "pmx-probe" "version" "0")')
        c.cmd('LIST "" "*"')
        c.cmd('STATUS "All Mail" (MESSAGES UIDNEXT UIDVALIDITY UNSEEN)')
        c.cmd('STATUS "INBOX" (MESSAGES UIDNEXT UIDVALIDITY UNSEEN)')

        c.note("=== Phase 1 (item 2): headers Bridge adds to a real received message ===")
        ok, text = c.select("INBOX")
        m = re.search(r"\* (\d+) EXISTS", text)
        if ok and m and int(m.group(1)) > 0:
            def summ(t):
                h = parse_headers(t)
                # Only the names of the headers Bridge adds: the other header
                # names and every value describe the owner's mail.
                pm = sorted(k for k in h if k.lower().startswith("x-pm"))
                return "<elided real message: headers and body; X-Pm-* header names: %s>" % (
                    ", ".join(pm))
            c.cmd("FETCH %s (UID BODY.PEEK[HEADER])" % m.group(1), summarize=summ)

        c.note("=== Phase 2 (item 3): SEARCH timing in All Mail (UID lists elided) ===")
        c.select("All Mail")
        nope = "pmxprobe-zzz-nomatch-%s" % self.run
        for crit in [
            'HEADER Message-ID "<%s@pmx.invalid>"' % nope,
            'SUBJECT "%s"' % nope,
            'FROM "%s"' % nope,
            'BODY "%s"' % nope,
            'TEXT "%s"' % nope,
            'SUBJECT "invoice"',
            'BODY "invoice"',
            'TEXT "invoice"',
            'SINCE 1-Nov-2026 TEXT "invoice"',
            "UNSEEN",
            "SINCE 1-Dec-2026",
        ]:
            _, text, _, dt = c.cmd("UID SEARCH " + crit, summarize=count_summary)
            c.note("search %-55s -> %5d hits in %.3fs" % (crit, len(search_uids(text)), dt))

    def setup(self):
        c = self.c
        c.note("=== Phase 3: create test mailboxes and APPEND test messages ===")
        for b in (F, FS, L1, L2):
            c.cmd("CREATE %s" % q(b))
        c.cmd('LIST "" "*pmx-test*"')
        for key in ("M1", "M2", "M3", "M4", "M5", "M6"):
            body = self.message(key).encode()
            c.cmd("APPEND %s (\\Seen) {%d}" % (q(F), len(body)), literal=body)
        time.sleep(2)
        c.select(F)
        _, text, _, _ = c.cmd("UID FETCH 1:* (UID FLAGS BODY.PEEK[HEADER])")
        names = []
        for k in parse_headers(text):
            if k.lower().startswith("x-pm") and k not in names:
                names.append(k)
        self.pm_fields = names + ["Message-Id"] if names else []
        c.note("X-Pm-* headers on appended messages: %s" % (names or "none"))

    def ids_phase(self):
        c = self.c
        c.note("=== Phase 4 (items 2/6): are the X-Pm-* IDs stable and searchable? ===")
        self.snap("after APPEND", "M1")
        uid = self.uid_in("All Mail", "M1")
        if uid:
            _, ids = self.fetch_ids(uid)
            for name, value in ids.items():
                for box in ("All Mail", F):
                    c.select(box)
                    _, text, _, dt = c.cmd("UID SEARCH HEADER %s %s" % (name, q(value)))
                    c.note("search HEADER %s in %s -> %s (%.3fs)" % (name, box, search_uids(text), dt))

        c.note("--- label add: UID COPY M1 -> %s" % L1)
        uid = self.uid_in(F, "M1")
        c.select(F, readonly=False)
        c.cmd("UID COPY %d %s" % (uid, q(L1)))
        time.sleep(2)
        self.snap("after COPY to label", "M1")

        c.note("--- folder move: UID MOVE M1 -> %s" % FS)
        uid = self.uid_in(F, "M1")
        c.select(F, readonly=False)
        c.cmd("UID MOVE %d %s" % (uid, q(FS)))
        time.sleep(2)
        self.snap("after MOVE to subfolder", "M1")

        c.note("--- star: +FLAGS \\Flagged on M1 in %s" % FS)
        uid = self.uid_in(FS, "M1")
        c.select(FS, readonly=False)
        c.cmd("UID STORE %d +FLAGS (\\Flagged)" % uid)
        time.sleep(2)
        self.snap("after star", "M1", extra=("Starred",))
        c.select(FS, readonly=False)
        c.cmd("UID STORE %d -FLAGS (\\Flagged)" % uid)

        c.note("--- second label: UID COPY M1 -> %s" % L2)
        c.cmd("UID COPY %d %s" % (uid, q(L2)))
        time.sleep(2)

        c.note("=== Phase 5 (item 1, Labels/*): \\Deleted + UID EXPUNGE in %s ===" % L1)
        self.expunge_one(L1, "M1")
        time.sleep(2)
        self.snap("after expunge from label 1", "M1")

        c.note("--- MOVE out of a label mailbox: %s -> %s (does it drop the label? where does the message end up?)" % (L2, F))
        uid = self.uid_in(L2, "M1")
        c.select(L2, readonly=False)
        c.cmd("UID MOVE %d %s" % (uid, q(F)))
        time.sleep(2)
        self.snap("after MOVE from label 2 to folder", "M1")

    def folder_expunge_phase(self):
        c = self.c
        c.note("=== Phase 6 (item 1, Folders/*): \\Deleted + UID EXPUNGE in %s ===" % F)
        uid = self.uid_in(F, "M2")
        c.select(F, readonly=False)
        c.cmd("UID STORE %d +FLAGS (\\Deleted)" % uid)
        self.snap("\\Deleted set, not yet expunged", "M2")
        c.select(F, readonly=False)
        c.cmd("UID EXPUNGE %d" % uid)
        self.snap("immediately after folder expunge", "M2")
        time.sleep(10)
        self.snap("10s after folder expunge", "M2")

        c.note("--- same, for a message that also carries a label (M5)")
        uid = self.uid_in(F, "M5")
        c.select(F, readonly=False)
        c.cmd("UID COPY %d %s" % (uid, q(L1)))
        time.sleep(2)
        self.snap("M5 labelled", "M5")
        self.expunge_one(F, "M5")
        time.sleep(5)
        self.snap("after folder expunge of labelled message", "M5")

    def bin_phase(self, box, key):
        c = self.c
        c.note("=== Phase 7 (item 1, %s): MOVE %s there, then \\Deleted + UID EXPUNGE of that one UID ===" % (box, key))
        uid = self.uid_in(F, key)
        c.select(F, readonly=False)
        c.cmd("UID MOVE %d %s" % (uid, q(box)))
        time.sleep(2)
        self.snap("after MOVE to %s" % box, key)
        self.expunge_one(box, key)
        self.snap("immediately after expunge in %s" % box, key)
        time.sleep(10)
        self.snap("10s after expunge in %s" % box, key)

    def drafts_phase(self):
        c = self.c
        c.note("=== Phase 8 (item 4): APPEND a draft with an attachment to Drafts ===")
        key = "D1"
        mid = "<pmx-probe-%s-d1@pmx.invalid>" % self.run
        self.msgid[key] = mid
        b = "pmxprobe%s" % self.run
        msg = (
            "From: %s\r\n"
            "To: pmx probe <probe@pmx.invalid>\r\n"
            "Subject: pmx-probe %s DRAFT\r\n"
            "Date: %s\r\n"
            "Message-ID: %s\r\n"
            "MIME-Version: 1.0\r\n"
            "Content-Type: multipart/mixed; boundary=\"%s\"\r\n"
            "\r\n"
            "--%s\r\n"
            "Content-Type: text/plain; charset=utf-8\r\n"
            "\r\n"
            "pmx probe draft body. Safe to delete.\r\n"
            "--%s\r\n"
            "Content-Type: text/plain; name=\"pmx-probe.txt\"\r\n"
            "Content-Disposition: attachment; filename=\"pmx-probe.txt\"\r\n"
            "Content-Transfer-Encoding: base64\r\n"
            "\r\n"
            "cG14IHByb2JlIGF0dGFjaG1lbnQK\r\n"
            "--%s--\r\n"
        ) % (self.user, self.run, time.strftime("%a, %d %b %Y %H:%M:%S +0000", time.gmtime()),
             mid, b, b, b, b)
        body = msg.encode()
        c.cmd("APPEND \"Drafts\" (\\Draft \\Seen) {%d}" % len(body), literal=body)
        time.sleep(3)
        uids = self.find("Drafts", key)
        c.note("draft UIDs in Drafts: %s" % uids)
        for u in uids or []:
            c.cmd("UID FETCH %d (UID FLAGS BODYSTRUCTURE BODY.PEEK[HEADER])" % u)
        print("\n>>> Open Proton Mail in the web UI, look in Drafts for 'pmx-probe %s DRAFT'." % self.run)
        print(">>> Check: is it there, editable, and does it show the attachment pmx-probe.txt?")
        answer = input(">>> Type what you saw (e.g. 'ok editable attachment present') and press Enter: ")
        c.note("owner's web UI observation: %s" % answer)
        uids = self.find("Drafts", key)
        c.note("draft UIDs in Drafts after web check: %s" % uids)
        for u in uids or []:
            c.select("Drafts", readonly=False)
            c.cmd("UID STORE %d +FLAGS (\\Deleted)" % u)
            c.cmd("UID EXPUNGE %d" % u)
        time.sleep(5)
        for box in ("Drafts", "All Mail", "Trash"):
            c.note("draft in %s after discard: %s" % (box, self.find(box, key)))

    def cleanup(self):
        if self.cleaned:
            return
        self.cleaned = True
        c = self.c
        c.note("=== Phase 9: cleanup ===")
        c.cmd("UNSELECT")
        c.note("--- DELETE label mailboxes (M5's label copy may still be in %s)" % L1)
        for b in (L1, L2):
            c.cmd("DELETE %s" % q(b))
        time.sleep(2)
        if "M5" in self.msgid:
            self.snap("after deleting label mailboxes", "M5")
        c.note("--- DELETE folders while messages are still inside (what happens to them?)")
        c.cmd("UNSELECT")
        for b in (FS, F):
            c.cmd("DELETE %s" % q(b))
        time.sleep(5)
        c.cmd('LIST "" "*pmx-test*"')
        c.note("--- leftovers: where does each probe message live now?")
        left = {}
        for key in sorted(self.msgid):
            for box in ("All Mail", "Trash", "Spam", "INBOX", "Archive", "Drafts"):
                uids = self.find(box, key)
                if uids:
                    left.setdefault(key, []).append((box, uids))
            c.note("LEFTOVER %s: %s" % (key, left.get(key, "gone everywhere")))
        if left and self.args.trash:
            c.note("--- purge leftovers through Trash (UID-targeted, probe messages only)")
            for key in sorted(left):
                boxes = dict(left[key])
                if "Trash" not in boxes:
                    src = "All Mail" if "All Mail" in boxes else left[key][0][0]
                    c.select(src, readonly=False)
                    for u in boxes[src]:
                        c.cmd("UID MOVE %d \"Trash\"" % u)
                    time.sleep(2)
                self.expunge_one("Trash", key)
            time.sleep(8)
            for key in sorted(left):
                rem = [(b, self.find(b, key)) for b in ("All Mail", "Trash", "Spam")]
                c.note("AFTER PURGE %s: %s" % (key, [(b, u) for b, u in rem if u] or "gone everywhere"))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--trash", action="store_true")
    ap.add_argument("--spam", action="store_true")
    ap.add_argument("--drafts", action="store_true")
    args = ap.parse_args()

    user = input("Bridge username (the address Bridge shows for IMAP): ").strip()
    pw = getpass.getpass("Bridge password (hidden, not stored): ")
    run = secrets.token_hex(3)
    fd = os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as logf:
        c = Imap("127.0.0.1", 1143, logf)
        c.secrets = [(pw, "<redacted>"), (user, "<bridge-user>")]
        c.note("pmx Bridge probe, run %s, %s" % (run, time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())))
        c.cmd("CAPABILITY")
        c.starttls()
        ok, _, last, _ = c.cmd("LOGIN %s %s" % (q(user), q(pw)), shown="LOGIN <bridge-user> <redacted>")
        del pw
        if not ok:
            print("LOGIN failed: " + c.scrub(last))
            return 1
        p = Probe(c, run, args, user)
        try:
            p.readonly_phase()
            p.setup()
            p.ids_phase()
            p.folder_expunge_phase()
            if args.trash:
                p.bin_phase("Trash", "M3")
            if args.spam:
                p.bin_phase("Spam", "M4")
            if args.drafts:
                p.drafts_phase()
        except Exception as e:  # still clean up
            c.note("ERROR: %r" % (e,))
        finally:
            try:
                p.cleanup()
            except Exception as e:
                c.note("CLEANUP ERROR: %r" % (e,))
            try:
                c.cmd("LOGOUT")
            except Exception:
                pass
        c.note("=== probe finished ===")
    print("\nPROBE DONE. Transcript: " + args.out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
