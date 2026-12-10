# pmx: project instructions

`pmx` is a Go CLI that gives humans and LLM agents gated access to Proton Mail through a locally running Proton Mail Bridge (IMAP `127.0.0.1:1143`, SMTP `127.0.0.1:1025`, both STARTTLS, self-signed cert).

**`DESIGN.md` is the source of truth.** Read it before changing behaviour. If the code and the design disagree, stop and ask. Don't quietly change either one.

## Basics
- Module: `github.com/Rightbracket/pmx`. Binary: `pmx`. Entry point: `cmd/pmx/main.go`. Packages live under `internal/` (layout in DESIGN.md §10).
- Platform: macOS (arm64) first. Keychain via `zalando/go-keyring`, behind an interface so tests use an in-memory fake.
- `pmx` must never keep a local copy of mail: no cache, no index (DESIGN.md §3.1).
- Default output is human text. TOON and JSON share one schema and are the only stable interfaces.

## Safety rules for working on this repo (live mailbox!)
The owner's real Proton account is behind Bridge. While developing:
1. **Never send mail** to anyone except an address the owner names in chat for that test.
2. **Never run a mutating command against the live account outside `Folders/pmx-test` and `Labels/pmx-test*`.** Create those first, put test messages in them (for example with `APPEND`), and remove them at the end.
3. **Never expunge outside `Labels/*` or the test folder.** Expunging a "label copy" from a real folder deletes the message (DESIGN.md §3).
4. Read-only probing of the live account (LIST, STATUS, SELECT/EXAMINE, FETCH headers) is fine. Prefer `EXAMINE` so `\Seen` doesn't change.
5. Never print, log or commit secrets: Bridge passwords, access codes, the admin passphrase, `.pmx.env` contents. `.pmx.env` and any `*.env` must be in `.gitignore`.
6. Ask before running anything that changes Bridge settings, the Keychain items of other apps, or the owner's `~/.config/pmx`.

## Keeping private data out of the repo
This repo is written to be public.
Nothing about the owner, their machine or their mail may go into a tracked file, a commit message, an issue or a pull request.
Git history keeps everything, so a mistake here can only be undone by rewriting history.
1. **Never commit anything taken from the mailbox:** real addresses, names, senders, subjects or message text; real folder or label names; exact mailbox sizes or counts.
2. **Never describe the owner's mail or habits:** who writes to them, what kinds of mail they get, what they bought or signed up for, or their own filtering rules. Their rules live in the git-ignored `mail-rules.md`.
3. **Never commit machine details:** the user name, home or volume paths, host names.
4. **Never commit identifiers of this account or Bridge install:** certificate fingerprints, `UIDVALIDITY` values, `X-Pm-Internal-Id` and `X-Pm-Gluon-Id` values, real refs, real proposal ids.
5. **Examples and fixtures are invented**, not adapted from something seen in the mailbox. Addresses use `example.org`, `*.example` or `*.invalid`; never a real domain. Invented folder and label names must not copy real ones.
6. **Measurements are rounded:** "about 35,000 messages", or a ratio. A result needs its scale, not the exact size of the owner's mailbox.
7. **Transcripts are redacted before they are committed**, and DESIGN.md says what was redacted. `docs/probes/probe_round1.py` lists what has to be replaced.
8. **Working files that hold real mail** (listings, captures, decision files) go in a scratch directory outside the repo and are deleted when the task is done.
9. **Read the staged diff for all of the above before every commit.** If something private has already been committed, stop and tell the owner; do not try to bury it with another commit.

## Testing
- Unit tests: `go test ./...`. No network and no Bridge; IMAP behaviour comes from a fake server.
- Integration tests: `PMX_IT=1 go test ./internal/... -run IT`. These talk to the real Bridge and only touch the test folder and labels above.
- The permission resolver (profile, access code, `.pmx.env` discovery, config seal) needs a table-driven test matrix covering each precedence rule and each fail-closed case in DESIGN.md §7.3–7.6.

## Workflow
- Work milestone by milestone (DESIGN.md §11). Finish and commit each one before starting the next.
- Commit small, coherent changes with clear messages. Run `make check` (gofmt, `go vet`, the privacy scan and the tests) before each commit.
- `main` is protected: every change goes through a pull request, and nobody can push to `main` directly.
  Work on a branch, open a pull request, and merge it (squash) once the five CI checks pass: tests on macOS and Linux, lint, privacy scan, vulnerability scan.
- CI runs only the unit tests. The integration tests need the owner's Bridge and are run locally.
- `scripts/privacy-scan.sh` is a backstop for the privacy rules above, not a replacement for reading the diff. If it flags an invented value, change the value or tighten the pattern; do not weaken the scan to let real data through.
- Answers to the open questions (DESIGN.md §12) go back into DESIGN.md with the evidence, such as the raw IMAP transcript.
