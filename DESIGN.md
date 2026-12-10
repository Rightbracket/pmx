# pmx — Proton Mail CLI for humans and LLM agents

Status: **approved for M0** · Language: Go · Module: `github.com/Rightbracket/pmx` · Transport: Proton Mail Bridge (local IMAP/SMTP)

`pmx` is a single-binary CLI that talks to a locally running Proton Mail Bridge. It is built so an LLM agent can drive it through a shell: compact, stable output (TOON or JSON), structured errors, and permissions set by config rather than by whoever runs the command.

Name decided: `pmx`. (The project folder is still called `pmail`; rename it whenever you like.)

---

## 1. Goals and non-goals

**Goals**
- Full coverage of Proton's model: system mailboxes, folders, labels, stars, read state, drafts, attachments, threads.
- Human-readable text output by default. Agents opt in to `--format toon` (recommended by `schema`) or `--format json`.
- Every capability gated by a named config **profile**. The built-in `default` profile is read-only (no drafts). Elevated profiles are protected by per-profile access codes, so different agents can be trusted to different degrees.
- Defense against prompt injection: email content is labelled untrusted, bodies are size-capped, mutations are logged.
- No MCP. Any agent with a shell can use it, and `pmx schema` describes itself.

**Non-goals (v1)**
- No use of Proton's private API. Bridge only.
- No daemon, local index or sync cache. Bridge already does full-text search locally. (A cache may come later, see §11.)
- No GUI or TUI.
- **`pmx` is a tool, not a driver** (the owner, 2026-12-08). It provides mail data and data access. It never calls a model, never launches or steers an agent, and holds no API key. An agent calls `pmx`; `pmx` never calls an agent. Automation such as spam filtering or mail routing is an agent using `pmx` under a profile: what belongs in this project is whatever makes `pmx` a better tool for that agent, and the instructions in `skills/`. Running the agent, choosing its model and scheduling it are not `pmx`'s business.

---

## 2. Architecture

```
agent / human ──► pmx (Go binary)
                    ├── config (sealed) + profile resolver + access-code check ──► permission gate
                    ├── IMAP client (go-imap v2) ──► Bridge 127.0.0.1:1143 (STARTTLS)
                    ├── SMTP client             ──► Bridge 127.0.0.1:1025 (STARTTLS)
                    ├── MIME parse (go-message), HTML→text
                    ├── output encoders: toon | json | text
                    └── audit log (JSONL)
```

Each invocation is stateless: connect, act, disconnect. Bridge connections are cheap, so a connection pool or daemon only becomes worth it if latency is a problem.

### Dependencies (to confirm at scaffold time)
| Need | Candidate | Note |
|---|---|---|
| CLI | `spf13/cobra` | Subcommands and generated help |
| IMAP | `emersion/go-imap/v2` | Check how stable v2 is. Fall back to v1 if needed |
| MIME | `emersion/go-message` | |
| SMTP | `emersion/go-smtp` | |
| TOON | `moonrhythm/toon` (encode-only, spec v3.3) or an implementation from the official toon-format org | Encoding is all we need |
| HTML→text | `jaytaylor/html2text` or similar | |
| Secrets | `zalando/go-keyring` | Uses the macOS Keychain |
| Access-code hashing | `golang.org/x/crypto/argon2` (argon2id) | Only hashes are stored in config |
| .env parsing | `joho/godotenv` (parse only, never exported into the process env) | |
| Config | TOML (`BurntSushi/toml`) | |

---

## 3. Proton/Bridge mapping

This is what makes folders and labels work properly.

| Proton concept | Bridge IMAP form | pmx operation |
|---|---|---|
| Inbox, Sent, Drafts, Archive, Spam, Trash, All Mail, Starred | `INBOX`, `Sent`, `Drafts`, `Archive`, `Spam`, `Trash`, `All Mail`, `Starred` | `mailbox ls --kind system` |
| Custom folder (exclusive) | `Folders/<name>` | `move --to <folder>` uses IMAP `MOVE` |
| Label (non-exclusive) | `Labels/<name>` | `label add` uses `COPY` into `Labels/X`. `label rm` sets `\Deleted` and runs `UID EXPUNGE` in `Labels/X`, which removes the label only |
| Star | `\Flagged` flag (also shown in `Starred`) | `flag --star` |
| Read/unread | `\Seen` | `flag --read / --unread` |
| Create/rename/delete folder or label | `CREATE` / `RENAME` / `DELETE` under the matching prefix | `folder …`, `label …` |

Users and agents type bare names (`--to Receipts`, `label add Taxes`). `pmx` adds the prefix itself and errors if a name is ambiguous.

**Safety rules found in other projects' bug reports. These are hard requirements:**
- `label rm` may **only** expunge inside `Labels/*`. Expunging the "label copy" from any other mailbox deletes the real message. One Bridge MCP project permanently erased mail this way when a caller passed `Trash` as the label name.
- `label add` is `UID COPY` into `Labels/X`, **never `MOVE`**. MOVE happens to work from INBOX on Bridge but isn't portable, and a MOVE from `All Mail` into a label folder fails.
- A `COPY` into `Folders/X` is not a copy: folders are exclusive, so after Bridge syncs the message has left its original folder. `pmx` therefore never exposes "copy to folder". Only `move` is offered.
- Moving a message *out of* a label folder removes that label. When `move` has to start from a label mailbox, `pmx` first resolves the message's real folder and moves from there instead.
- **Expunge only ever happens in `Labels/*` (to remove a label) and in `Trash` (to delete permanently).** The M0 probe (§12.1) showed that expunging from a folder does not delete the message: it stays in `All Mail` with no folder. Expunging from `Spam` behaves the same way. `pmx` never expunges in a folder, `INBOX` or `Spam`.
- `delete --permanent` gets the message into `Trash` first and then runs `UID EXPUNGE` on that one UID there. A plain `EXPUNGE` is never used, because it would also remove other messages flagged `\Deleted`.
- `All Mail` is read-only for `MOVE` and has no `\Deleted` flag, but `COPY` out of it works: into a label it adds the label, into `Trash` or a folder it moves the message. Flags can be stored there too. Commands that start from a ref therefore work from the `All Mail` UID where they can.
- `COPY` needs its source mailbox opened with `SELECT`. Bridge refuses it after `EXAMINE`.
- Folder and label names share one namespace: Proton rejects a label named like an existing folder and the reverse.
- A flag read shortly after a flag write can be stale for 15 s or more. Mutating commands report the result of their own `STORE`, not a re-read.
- `STATUS` counts can be stale. `mailbox ls --counts` labels them approximate, and exact counts need `--exact` (SELECT + SEARCH).

**Behaviour to verify against a live Bridge before coding mutations (see §12):** what expunging from a non-Trash folder does, whether expunging from Trash or Spam deletes permanently, and which stable per-message ID headers Bridge exposes.

### 3.1 Protocols and local storage

- **IMAP does all the reading and organizing.** SMTP only sends. It has no way to list, read, search or store mail, so it isn't an alternative to IMAP. POP3, the download-everything protocol, isn't offered by Proton at all.
- `pmx` keeps **no local copy** of mail. Every command fetches only what it needs (`ENVELOPE`/`FLAGS` for lists, `BODY.PEEK[]` or specific MIME parts for reads, a single part for an attachment).
- **Bridge itself does cache your mailbox locally, encrypted.** This happens no matter which client you use, `pmx` included. That cache is the disk cost. You can relocate it in Bridge's settings (Local cache → Change location), for example to an external disk, but you can't turn it off.
- Capabilities Bridge advertises: `IMAP4rev1 IDLE MOVE UIDPLUS UNSELECT ID STARTTLS AUTH=PLAIN`. Consequences of what's **missing**:
  - No `SORT` or `THREAD`: `pmx` sorts and builds threads client-side from `References`/`In-Reply-To` headers, fetching only headers.
  - No `CONDSTORE`/`QRESYNC`: no cheap "what changed since X". `watch` (later milestone) uses `IDLE`.
  - No `X-GM-LABELS`: a message's labels are found by checking which `Labels/*` mailboxes contain its Message-ID. `pmx` makes one batched pass per command and only when labels are requested or shown.
  - `UIDPLUS` gives back the new UID after `COPY`/`APPEND`, so drafts and label operations can return refs directly.
- SMTP (Bridge `:1025`) is used only by `draft send` / `send`.

---

## 4. Message references

Agents need IDs that stay short and stable across commands.

**Decided: use a stable header, falling back to the `All Mail` UID.** Every ref names its account (§4.1), because the same UID means different messages in different accounts.

1. **Primary (confirmed by the M0 probe, §12.1).** The ref is built from Proton's own message ID, which Bridge exposes as the `X-Pm-Internal-Id` header: `<account>.h_<id>`.
   The ID is stable across folder moves, label changes, flag changes and a move to Trash, and every `FETCH` in any mailbox returns it, so listing costs nothing extra.
   Resolving a ref is `UID SEARCH HEADER X-Pm-Internal-Id <id>` in `All Mail`.
   `pmx` keeps no index, so the ref must carry the ID itself, not a hash of it.
   Bridge's header search matches substrings (checked in M1, §12.4), so the ref carries the first 16 characters of the ID, for example `me.h_v45eEQQdyhUmhtnj`, and `pmx` rejects a prefix that matches more than one message (`REF_AMBIGUOUS`).
   The search ignores case and the ID does not, so `pmx` compares every hit with the ref exactly before using it.
   A ref with the whole ID is accepted too.
   **Location hint (decided by the owner in M1, §12.4).** A ref also carries the message's UID in `All Mail`, in base 36, after a dot: `<account>.h_<id>.<uid>`, for example `me.h_v45eEQQdyhUmhtnj.k3f`.
   The header search above scans the whole mailbox, about 2 s in `All Mail`, while fetching one UID takes a millisecond.
   The hint is never trusted: `pmx` fetches that UID and uses the message only if its `X-Pm-Internal-Id` is the ref's.
   A hint that is stale (the UIDs changed), wrong or absent costs the header search instead, and the command answers with the corrected ref.
   A ref without a hint stays valid, and a profile that cannot open `All Mail` gets and uses refs without one.
   Messages listed from `All Mail` have the UID already; a page listed from another mailbox costs one look-up in `All Mail`, by arrival time and then by ID (§12.9), about a second.
   `X-Pm-Gluon-Id` is not used: it belongs to Bridge's local store, so it is no more durable than an `All Mail` UID.
2. **Fallback.** Otherwise the ref is the message's UID in `All Mail` plus that mailbox's UIDVALIDITY: `<account>.m_<base36(uidvalidity)>_<base36(uid)>`, for example `me.m_1kq_4fz`. Results found in other mailboxes are resolved to the `All Mail` UID by `UID SEARCH HEADER Message-ID <id>`, batched once per result page.

The two schemes have different prefixes, so a ref always says how it should be resolved. When a ref no longer resolves (UIDVALIDITY changed, or the message is gone), the error is `REF_STALE`, and the agent searches again. `doctor` checks that Bridge returns `X-Pm-Internal-Id` and reports which scheme is active.

### 4.1 Accounts (multiple mailboxes, split and combined)

Bridge's address mode is set **per Proton account**. Combined mode gives one login for all of that account's addresses. Split mode gives each address its own mailbox tree and its own Bridge password. One account can't be in both modes at once, so `pmx` doesn't model modes at all. It models **accounts**: each is one Bridge login (a Bridge username and password), whatever mode is behind it.

```toml
[accounts.me]                    # your main Proton account, combined mode: all its addresses
bridge_user = "me@example.org"
[accounts.work]                  # another Proton account you have in Bridge
bridge_user = "me@work.example"
[accounts.agentbox]              # the agent's own mailbox: a separate address (split mode) or a separate Proton account
bridge_user = "assistant@example.org"
```

- Each account's Bridge password is stored in Keychain under its own name.
- **Sender addresses (decided by the owner on 2026-12-08).** An account writes from its `bridge_user` by default. An account that has more addresses lists them: `addresses = ["alias@example.org", "me@mydomain.example"]` in its `[accounts.<name>]` table, set with `pmx auth addresses <account> <address>…` (admin). `draft create`, `draft update` and `send` take `--from <address>`, which must be one of them; anything else is `PERMISSION_DENIED`. A reply is written from the account address the original was sent to, when it is one of them. Bridge has no way to list an account's addresses over IMAP, so the owner names them.
- Profiles add an `accounts = ["agentbox"]` scope (default: none, so every profile has to grant accounts explicitly). The `default` profile can be scoped too.
- Commands take `--account <name>`. When `--account` is omitted, the profile's `default_account` is used. `search`, `mailbox ls` and `whoami` also accept `--account all`, which runs the command in every account the profile allows and merges the results. Every row carries its account.
- How to give an agent its **own distinct mailbox**:
  - **A separate Proton account added to Bridge.** Cleanest isolation. It needs its own plan that includes Bridge.
  - **An address on your account, with that account switched to split mode.** You lose the single combined login, but `pmx --account all` across your split addresses gives you the combined view back.
  - Which one to use is an operational choice, not a code change. `pmx` supports both.
- Per-account capability limits (for example `send` allowed only from `agentbox`) can go in a profile's `[accounts.<name>]` sub-table, which overrides that profile's `allow` list for that account.

---

## 5. Command surface

Global flags: `--format text|toon|json` (default `text`), `--profile <name>`, `--dry-run`, `--limit`, `--cursor`, `--quiet`.
There is deliberately **no** flag for the access code: flags show up in `ps` and shell history (see §7).

```
pmx doctor                         # Bridge reachable, TLS pin OK, auth OK, config seal OK, profile summary
pmx whoami                         # active profile, where it was selected from, granted capabilities
pmx schema [command]               # self-description for agents (see §6.1)

# admin (every command here needs an interactive TTY + the admin passphrase, see §7.6)
pmx auth set|show|clear <account>  # Bridge credentials in Keychain, per account
pmx profile ls | show <name>
pmx profile create <name> [--extends default] [--allow cap,…]   # prints a fresh access code once
pmx profile edit <name>            # opens $EDITOR on that profile, re-seals on save
pmx profile rotate-code <name>
pmx profile delete <name>
pmx config seal | verify

# read
pmx mailbox ls [--kind system|folder|label] [--counts]
pmx search [--in <mailbox>] [--from] [--to] [--subject] [--text] [--since] [--before]
             [--unread] [--starred] [--label <l>] [--has-attachment] [--snippet N] [--my-thread] [--limit N] [--cursor C]
pmx read <ref> [--body text|html|none] [--max-chars N] [--strip-quotes] [--headers]
pmx thread <ref> [--max-chars N]
pmx attachment ls <ref>
pmx attachment get <ref> <index> --out <path>       # gated: attachment.save

# organize
pmx move <ref...> --to <folder|Archive|Inbox|Spam>
pmx label add|rm <label> <ref...>
pmx flag <ref...> [--read|--unread] [--star|--unstar]
pmx folder create|rename|delete <name> [<new>]
pmx label create|rename|delete <name> [<new>]

# compose
pmx draft create --to … [--cc …] --subject … (--body-file F | --body -) [--reply-to <ref>] [--attach F…]
pmx draft ls | show <ref> | update <ref> … | discard <ref>
pmx send <draft-ref>                                # gated: send
pmx send --to … --subject … --body-file F           # gated: send.direct (separate, stricter)
                                                    # draft create/update and the one-step send also take --from <address> (§4.1)

# destructive
pmx trash <ref...>                                  # gated: trash
pmx delete <ref...> --permanent                     # gated: delete.permanent
```

Bulk operations take refs as arguments or from stdin, one per line. A search result can therefore be piped straight into `label add`.

---

## 6. Output formats

- **Default is `text`**, for humans, whether or not stdout is a TTY. Agents choose with `--format toon` or `--format json`.
- `PMX_FORMAT` is honoured too, so a wrapper script can fix the format for an agent once (same precedence rule: flag > env > default).
- TOON and JSON share one schema. TOON is the same data model, encoded to save tokens.
- Lists are uniform arrays of objects so TOON can collapse them into tables.
- The text format is for people and is **not** a stable interface. Only TOON and JSON are versioned (`schema_version` in `schema` output).

### 6.1 `schema`

`pmx schema` is how an agent learns the tool without docs.

- With no format flag it prints a short human/agent-readable overview whose **first lines tell the agent to use `--format toon`**, explain why (fewer tokens, tabular lists), and show the exact command for fetching the full schema: `pmx schema --format toon`.
- `pmx schema --format toon|json` returns, for every command: synopsis, flags (type, default, enum), required capability, output shape, error codes, and an example invocation.
- It also contains a `recommended_format: toon` field and a one-line rationale, so an agent reading the JSON variant still gets the hint.
- **Schema is profile-aware.** It marks each command `allowed: true|false` for the active profile and lists what's missing. This way the agent learns its own limits without trial and error, and a `default`-profile agent doesn't waste turns attempting writes.
- `pmx schema <command>` returns just that command's entry, for cheap lookups mid-task.

Example: `pmx search --in INBOX --unread --limit 3`
```
results[3]{ref,date,from,subject,labels,flags,size}:
  me.m_1kq_4fz,2026-12-07T09:14Z,billing@example.com,Your December invoice,Accounts,unread,18k
  me.m_1kq_4fy,2026-12-06T22:01Z,alice@example.org,Re: weekend plans,,unread|starred,6k
  me.m_1kq_4fx,2026-12-06T17:40Z,noreply@forge.example,[repo] PR #42 merged,Code,unread,9k
next_cursor: c_2
untrusted_fields[2]: from,subject
```

Example: `pmx read me.m_1kq_4fz --max-chars 2000`
```
ref: me.m_1kq_4fz
date: 2026-12-07T09:14:03Z
from: billing@example.com
to[1]: me@example.org
subject: Your December invoice
mailbox: INBOX
labels[1]: Accounts
attachments[1]{index,name,type,size}:
  0,invoice-dec.pdf,application/pdf,142k
body_truncated: true
body_chars_total: 5120
body: |
  <<<UNTRUSTED_EMAIL_CONTENT
  ...
  UNTRUSTED_EMAIL_CONTENT>>>
```

**Errors** go to stdout in the selected format and use a stable exit code:
```
error:
  code: PERMISSION_DENIED
  message: profile "triage" does not allow "send"
  needed: send
  hint: ask the user to grant "send" to this profile
```
Exit codes: `0` ok · `2` usage · `3` not found / stale ref · `4` permission denied · `5` Bridge unreachable / Bridge auth · `6` partial success in a bulk op (per-ref results included) · `7` profile auth failed (unknown profile, missing/wrong access code, config seal invalid).

---

## 7. Profiles and permissions

Different agents get different trust. Each one is given a **named profile**. Every profile other than `default` is unlocked by its own **access code**.

### 7.1 Config file

`~/.config/pmx/config.toml` (created by `pmx init`):

```toml
schema_version = 1

[bridge]
imap = "127.0.0.1:1143"
smtp = "127.0.0.1:1025"
cert_sha256 = "…"            # pinned Bridge cert, set by `pmx doctor --pin`
# accounts: see §4.1 ([accounts.<name>] tables); Bridge passwords live in Keychain, never here

# Built-in, needs no code. Shipped read-only; it can be narrowed but never widened (see 7.5).
[profiles.default]
allow = ["mail.read"]
mailbox_deny = []
max_body_chars = 8000

[profiles.triage]
extends = "default"
code_hash = "$argon2id$v=19$m=65536,t=3,p=2$…"   # set by `profile create` / `rotate-code`
allow = ["mail.read", "attachment.list", "flag", "label.apply", "move"]
move_targets = ["Archive", "Folders/Receipts", "Folders/Newsletters"]  # optional scope
label_scope  = ["Labels/AI-*"]                                          # optional scope

[profiles.assistant]
extends = "triage"
code_hash = "$argon2id$…"
allow = ["+draft", "+attachment.save"]          # "+" adds to the parent's set
attachments_dir = "~/pmx-attachments/assistant"
attach_dirs = [".", "~/pmx-outbox"]             # where --attach and --body-file may read (see 7.2); default: the working directory

[profiles.assistant.send]                        # absent = no send at all
recipients_allow = ["*@mycompany.example", "spouse@example.org"]
max_per_day = 10
require_draft = true                             # forbids send.direct
attachments = false                              # default: `send` refuses a draft that carries files (see 7.2)

[profiles.owner]
code_hash = "$argon2id$…"
allow = ["*"]
interactive_only = true                          # code accepted only from a TTY prompt (see 7.4)
```

### 7.2 Capability set

| Capability | Grants |
|---|---|
| `mail.read` | `mailbox ls`, `search`, `read`, `thread` (headers + bodies) |
| `attachment.list` | list attachment metadata (no content) |
| `attachment.save` | write attachment bytes, only inside `attachments_dir` |
| `flag` | read/unread, star/unstar |
| `label.apply` | add/remove existing labels (optionally limited by `label_scope`) |
| `move` | move between folders (optionally limited by `move_targets`) |
| `folder.manage` / `label.manage` | create, rename, delete folders / labels |
| `draft` | create, update, discard drafts |
| `send` | send an existing draft (needs a `[send]` table) |
| `send.direct` | compose-and-send in one step (blocked when `require_draft = true`) |
| `trash` | move to Trash |
| `delete.permanent` | permanent deletion |
| `*` | everything |

Every profile can additionally set `mailbox_allow` / `mailbox_deny` (globs). Denied mailboxes are filtered from listings, searches and ref resolution, so that profile never learns they exist. A profile may also set `dry_run = true`, which forces every mutation into dry-run mode. That's useful for trying out a new agent.

Inheritance: `extends` copies the parent's settings. `allow` either replaces the parent's list or, with `+`/`-` prefixes, edits it. Scopes and send limits from the parent are kept unless overridden. Cycles are a config error.

**Files a profile may read (`attach_dirs`).** Decided by the owner on 2026-12-08.
`draft create` and `draft update` read files for `--attach` and `--body-file`, and `draft show` prints a body back, so without a limit `pmx` would be a way to read, and later to send, any file its user can read.

- A file is read only when its real path, with every symbolic link resolved, is inside one of the profile's `attach_dirs`. That one rule covers `../`, absolute paths and a link planted inside an allowed directory.
- **The default is the working directory and everything below it.** `attach_dirs` replaces the default: entries are absolute paths, `~/…`, or `.` for the working directory. An empty list (`attach_dirs = []`) switches file input off; `--body <text>` and `--body -` still work.
- Inside an allowed directory, a path with a hidden part (a name starting with `.`, such as `.ssh`, `.aws`, `.env` or `.pmx.env`) is refused. Listing the hidden directory itself in `attach_dirs` allows it.
- `pmx`'s own files (its config directory and its audit log) are never read, whatever `attach_dirs` says.
- Only regular files are read, up to the size limits of §12.6.
- Every file read is written to the audit log with its real path, size and SHA-256, when the draft is created or updated and again when it is sent.
- **Sending files is opt-in.** `send` refuses a draft that carries attachments unless the profile's `[send]` table has `attachments = true`. Such a draft can still be sent by the owner from Proton's own apps. (Enforced in M4.)

What this is worth is set out in §7.8: it confines an agent whose only tool is `pmx`, and it is not a boundary against an agent with a shell.

### 7.3 Selecting a profile and supplying its code

The profile and code are resolved separately, each from the first source that sets it:

| Priority | Profile name | Access code |
|---|---|---|
| 1 | `--profile <name>` | `PMX_ACCESS_CODE` env var |
| 2 | `PMX_PROFILE` env var | `.pmx.env` file (discovered, see 7.4) |
| 3 | `.pmx.env` file | interactive prompt (only if stdin **and** stderr are TTYs) |
| 4 | `default` | none needed for `default` |

Rules:
- **No access-code flag.** Flags leak through `ps` and shell history.
- **Fail closed.** If a non-default profile is chosen and the code is missing or wrong, the command exits `7`. It does not fall back to `default`, because a silent fallback would leave an agent confused about why its writes are failing.
- Codes are generated by `pmx profile create/rotate-code`: 128-bit random, printed once in a copyable form such as `pmc_…`. Only the argon2id hash is stored. Verification is deliberately slow (~100 ms), which is negligible per CLI call but makes brute force impractical. Failures are written to the audit log.
- A code only unlocks the profile it was issued for. The hash is checked against the *selected* profile, so supplying one profile's code while selecting another fails.

### 7.4 `.pmx.env` discovery

File format, using dotenv syntax:
```
PMX_PROFILE=assistant
PMX_ACCESS_CODE=pmc_7Q…
PMX_FORMAT=toon        # optional
```

Search: start at the current working directory and walk up through the parent directories. Stop at the first `.pmx.env` found, or when any of these happens:
1. The directory just checked was `$HOME`, so `$HOME/.pmx.env` is the last place looked.
2. The walk reaches the filesystem root.
3. **The walk crosses a mount boundary** (the device ID changes). Projects can live on another volume, for example `/Volumes/Work`, which isn't under `$HOME`, so rule 1 never triggers there. Without this rule the walk would continue up to `/Volumes` and `/`.
4. A directory can't be read (EACCES/EPERM). The walk stops there quietly.

The file is ignored, with a warning on stderr, unless all of these are true:
- It's a regular file (not a symlink) owned by the current user.
- Its mode is `0600` or stricter, as with SSH keys.
- If it's inside a git work tree, it's git-ignored. Otherwise `pmx` warns that you're about to commit a secret.

Values from the file are parsed but **never exported into the process environment**, so child processes and tools `pmx` might later spawn don't inherit them.

`pmx whoami` reports which profile is in use, where the profile and the code each came from (flag, env or file path), and the resulting capabilities. That makes a misconfigured wrapper or `.pmx.env` easy to diagnose.

`interactive_only = true` on a profile (such as `owner`) means its code is accepted only from the TTY prompt, never from env or file. Use it for your own full-access profile so it can't be inherited by an agent.

### 7.5 The `default` profile

- It ships as `allow = ["mail.read"]`. It can read; it can't draft, flag, move, label or delete.
- It can be **narrowed** (for example with `mailbox_deny`), but `pmx` refuses any config that gives `default` a capability beyond `mail.read` or `attachment.list`. Raising default access would amount to a profile that needs no code, which would undermine the scheme. If you really want that, create a named profile and put its code in a `.pmx.env` at the root of the folder tree where it should apply.

### 7.6 Protecting the config itself

Access codes mean nothing if an agent can simply edit `config.toml` to add a profile with a hash it knows. So:
- **Config seal.** `config.toml` carries an HMAC (stored alongside it as `config.toml.seal`) keyed by a random secret stored in the macOS Keychain. Every run checks the seal and refuses to run (exit `7`) if it doesn't match. Hand edits therefore need `pmx config seal` afterwards.
- **Admin passphrase.** `config seal`, `profile create/edit/rotate-code/delete` and `auth set` require an admin passphrase (argon2id hash in Keychain), entered at a real TTY prompt. Env and file sources are not accepted for it.
- Keychain items are created with an access list naming the `pmx` binary, so other programs (including `security find-generic-password` run by an agent) trigger a macOS prompt that you'd see.

### 7.6.1 Proposals: an agent drafts a change, the owner approves it

Decided by the owner on 2026-12-08.
§7.6 means only the owner can change the configuration.
It should not also mean the owner does all the typing.

- **An agent proposes.** `pmx propose …` records a requested change and applies nothing. It needs no capability, because it changes nothing.
  ```
  pmx propose profile <name> [--create] [--extends p] [--allow caps] [--accounts a,…] [--set key=value]… [--unset key]… --reason "…"
  pmx propose profile <name> --delete | --rotate-code
  pmx propose account <name> --addresses a,b
  pmx propose bridge [--imap host:port] [--smtp host:port] [--pin]
  ```
  `--allow` takes a plain list, which replaces the profile's own, or `+cap`/`-cap` edits, which change only those capabilities and keep the rest of what the profile has. `--set` takes any profile key (`move_targets=Archive,Folders/Receipts`, `send.max_per_day=3`, `dry_run=true`); `--unset` removes one (`--unset send` removes the whole table).
- **A proposal is a request, stored as data.** It holds the operations, who asked (profile, parent process, time) and the agent's reason. It is kept in `~/.local/state/pmx/proposals/`, expires after seven days, and at most twenty wait at once.
- **The change is shown as a diff** that `pmx` computes by applying the request to the current configuration: one line per setting that would change, for every profile affected (a change to a parent shows in its children), marked `widens`, `narrows` or `changes`. Access-code hashes are never part of it.
- **An agent sees that diff only for the profile it runs under.** The owner first chose to let agents see every diff, then narrowed it the same day: the "before" side of a diff is real configuration, proposing needs no capability, and a proposal can name any target, so a full diff would let any agent, even one on `default`, read any profile's hidden folders, send table and scopes by proposing a throwaway change.
  - For its own profile, `pmx propose`, `pmx proposal show` and `pmx proposal ls` show the lines of that profile only, not those of children the change ripples into.
  - `mailbox_deny` and `mailbox_allow` never show their values to an agent, only that they change and in which direction. That holds for values inherited from a parent too, so **a parent profile can carry the folders an agent must never learn of**, and the agent can still have its own profile reconfigured through proposals without seeing them.
  - For anything else (another profile, an account, Bridge) an agent sees the request and nothing computed from the configuration: no diff, no count of what widens, not even whether the request is valid. Such a request is only checked for its form, without looking at the configuration, so that "does not exist" and "already exists" cannot be used to find out which names are taken. The owner learns of those problems at approval.
  - A change to the agent's own profile that names another profile or an account (`extends`, `accounts`, `default_account`, `account.<name>.…`, or `--create`) is treated as "anything else". A new parent would put that parent's capabilities, scopes and recipients into the "after" column, and whether a name is accepted says whether it exists. This closed a leak found the same day: `extends=<name>` on one's own profile answered differently for names that exist.
- **Only the owner approves, and the owner sees everything.** `pmx proposal approve <id>` needs a terminal and goes in three steps.
  1. It asks for the admin passphrase, having said that the passphrase only unlocks the review and approves nothing. Before the passphrase it shows nothing, not even whether the proposal exists: the review holds real configuration, and a terminal alone proves nothing about who is looking, since a program can give itself one.
  2. It computes the diff again from the configuration as it is at that moment and prints it, everything that widens access first, then the asker's reason.
  3. It asks `Apply exactly this? [y/N]`. Only `y` or `yes` applies it; anything else changes nothing and leaves the proposal waiting.

  The proposal is read once, so what is shown is what is applied.
  A new or rotated access code is printed there, to the owner, and never reaches the agent.
  `--pin` pins the certificate Bridge presents at the moment of approval, and the review shows the old and new fingerprints.
- **`pmx proposal reject <id>`** discards a proposal; it needs no passphrase, since it changes nothing.
- **Not proposable:** anything that is a secret or needs one. Adding or removing an account stores or deletes a Bridge password (`pmx auth set`, `pmx auth clear`), and the admin passphrase is the owner's alone.
- Proposing, approving and rejecting are each written to the audit log.

What this keeps: nothing an agent writes is trusted, the passphrase is typed only at a terminal, and no configuration change happens without it and a yes given after the diff.
What it gives up: an agent can now ask, repeatedly and persuasively, so the review step has to be read. The `widens` list exists for that, and the agent's reason is shown as its claim, after the facts.

### 7.7 Audit log

Every mutation, every dry run and every failed profile unlock appends one JSONL line to `~/.local/state/pmx/audit.jsonl`. Each line records the time, profile, where the profile and code came from (path or "env", never the code itself), the command, refs, result, and the parent process name.

### 7.8 Threat model: what this does and doesn't stop

**Stops:**
- A low-trust agent escalating by guessing or switching profile names.
- Prompt-injected email telling an agent to send, delete, or reach mail outside its scope.
- Accidental access through inherited shell environments, provided you use `interactive_only` for your own profile.
- An agent quietly rewriting the config.

- An agent whose only tool is `pmx` reading local files through `--attach` or `--body-file`: `attach_dirs` keeps it to the directories the owner chose (§7.2).
- Mail, and files attached to it, going to anyone but the recipients a profile's `[send]` table allows. `recipients_allow` is the control that bounds where data can go, whatever the agent can read.

**Doesn't stop:**
- An agent with a shell getting a file past `attach_dirs`. It can copy the file into an allowed directory, or paste its text into a body. Against that agent the limits that hold are on the sending side: `recipients_allow`, `attachments = false`, and `require_draft` with the owner sending by hand. The audit log records what was attached, so it can be seen afterwards.
- An agent that can read the file holding another agent's code. A wrapper script with the code inline, or a `.pmx.env`, is readable by anything running as your user that can reach that path. In practice, **directory scope is the trust boundary**: any agent whose working directory is under a folder that contains a `.pmx.env` gets that profile.
- An agent with unrestricted shell access as your user that talks IMAP to Bridge directly using the Bridge password. The Keychain access list makes this visible (a macOS prompt) but doesn't make it impossible.
- For a hard boundary: run untrusted agents as a separate macOS user or inside a sandbox (container/VM). Give them only the `pmx` binary and their own `.pmx.env`, and no access to your Keychain or `~/.config/pmx`. Bridge listens on localhost, so the sandbox would need network access to it.

---

## 8. Prompt-injection hygiene

- Bodies and other sender-controlled strings are wrapped in `UNTRUSTED_EMAIL_CONTENT` sentinels in `read` and `thread`. Each output also includes an `untrusted_fields` list.
- `--max-chars` is on by default (profile `max_body_chars`). Truncation is always reported.
- HTML is converted to text. Remote images and links are never fetched, and link URLs are shown inline so the agent can see where a link actually goes.
- `attachment get` only writes inside an allowed directory (`attachments_dir` in the profile) and never runs or opens files.

---

## 9. Credentials and TLS

- `pmx auth set` prompts for the Bridge-generated IMAP/SMTP password and stores it in the macOS Keychain, under service `pmx` and the account name.
- Bridge uses a self-signed cert. `pmx doctor --pin` records its SHA-256 fingerprint, and every later connection checks the pin. There is no `InsecureSkipVerify`.

---

## 10. Repo layout

```
pmx/
  cmd/pmx/main.go
  internal/
    config/      # TOML load, profile resolve, capability checks
    bridge/      # IMAP + SMTP session, TLS pinning, mailbox name mapping
    refs/        # encode/decode, All Mail resolution
    mail/        # MIME parse, HTML→text, quote stripping, truncation
    output/      # toon / json / text encoders, error envelope
    audit/
    commands/    # one file per cobra command
  docs/
    AGENTS.md    # short usage guide meant to be pasted into an agent's context
  DESIGN.md
  Makefile
```

Testing: unit tests run against a fake IMAP server. Mutations also get an opt-in integration suite (`PMX_IT=1`) that runs against a real Bridge account in a throwaway `Folders/pmx-test` tree.

---

## 11. Milestones

| # | Scope | Done when |
|---|---|---|
| M0 | Scaffold, config + seal, admin passphrase, profiles + access codes + `.pmx.env` discovery, `whoami`, Keychain auth, TLS pin, `doctor`, `mailbox ls`, text/TOON/JSON encoders, `schema` | `pmx doctor` passes against your Bridge. The permission-resolution test matrix passes |
| M1 | `search`, `read`, `thread`, `attachment ls/get`, refs | An agent can triage an inbox read-only |
| M2 | `move`, `label`, `flag`, folder/label management, audit log, bulk via stdin | Labels/folders round-trip correctly in the IT suite |
| M3 | Drafts (create/update/reply threading/attachments) | Drafts appear correctly in the Proton web UI |
| M4 | Gated `send`, `trash`, `delete --permanent`, recipient allowlist, rate limit | Permission matrix tests pass |
| M5 | `docs/AGENTS.md`, Claude Code skill wrapper, Homebrew tap (optional) | |
| Later | Optional local SQLite cache/index, `watch` (IMAP IDLE) for new mail | |

---

## 12. Open questions (verify on a live Bridge in M0)

1. Exactly what `\Deleted` + `EXPUNGE` does in `INBOX`, `Folders/*`, `Labels/*`, `Trash` and `Spam` under the current Bridge version.
2. Whether Bridge exposes a stable Proton message ID header. Gluon's own demo shows an `X-Pm-Gluon-Id` header on fetched messages, which is a candidate to check. If one exists and stays the same across folder moves, it is probably a better ref basis than the `All Mail` UID.
3. Whether `SEARCH TEXT/BODY` performance on `All Mail` is good enough at your mailbox size.
4. Whether `APPEND` to `Drafts` creates a proper Proton draft (encrypted and editable in the web UI) with attachments.
5. Whether to use combined or split address mode. Split mode gives each address its own mailbox tree and credentials, which may be a cleaner way to give the agent only one address.
6. Whether the `X-Pm-Gluon-Id` header (or another ID) stays the same across moves and label changes. This decides the ref scheme (§4).
7. Whether Bridge accounts in split mode need anything special in IMAP (mailbox names, credentials per address).

### 12.1 Findings from the live probe (2026-12-07, Bridge 3.27.2, combined mode)

Three probe runs were made against the owner's Bridge.
Full redacted transcripts and the scripts that produced them are in `docs/probes/`.
Redacted after the run: credentials, addresses, the owner's folder and label names, the Bridge certificate fingerprint, and the headers of the one real message that was fetched; every `UIDVALIDITY` is shifted by a constant, the message counts of the owner's own mailboxes are written `<n>`, and every `X-Pm-Internal-Id` and `X-Pm-Gluon-Id` is replaced by an invented value of the same shape.
Mutations were confined to `Folders/pmx-test`, `Folders/pmx-test/sub`, `Labels/pmx-test-l1`, `Labels/pmx-test-l2`, plus UID-targeted operations on the probe's own messages in Trash, Spam and Drafts, which the owner approved for this probe.
All probe messages and mailboxes were removed afterwards and verified gone from every mailbox.

**Caveat:** Bridge was still doing its initial sync during all three runs (All Mail grew from about 2,900 to about 7,000 messages; the Bridge UI showed 15%).
Semantics are not affected, but every timing and every propagation lag below is provisional.

#### Item 1: what `\Deleted` + `EXPUNGE` does

| Mailbox | Result of `UID STORE +FLAGS (\Deleted)` + `UID EXPUNGE <uid>` | Evidence |
|---|---|---|
| `Folders/*` | Removed from the folder only. The message stays in `All Mail` with no folder at all, and does not go to Trash. Labels it carries are kept. **Not deleted, but orphaned.** | round 1 M2, round 3 P2 |
| `Labels/*` | Removes that label only. The folder copy, other labels and `All Mail` are untouched. | round 3 P1 |
| `Trash` | **Permanent deletion.** Gone from `All Mail` too. | round 1 M3, rounds 2 and 3 cleanup |
| `Spam` | Removed from Spam only. The message was still in `All Mail` more than five minutes later. **Not permanent.** | round 1 M4, round 2 `ROUND1 OLD-M4` |
| `Drafts` | **Permanent deletion.** | round 1 D1 |
| `INBOX` | Not tested, because that would mean mutating INBOX. Expected to behave like `Folders/*`. | |
| `All Mail` | Cannot be expunged at all: `PERMANENTFLAGS` is `(\Flagged \Seen)`, with no `\Deleted`. | every `SELECT "All Mail"` |

Folder expunge (round 1):
```
C: A0151 UID STORE 2 +FLAGS (\Deleted)
C: A0168 UID EXPUNGE 2
# SNAPSHOT [10s after folder expunge] M2
#     Folders/pmx-test: absent
#     All Mail: uid=2947 flags=(\Recent \Seen) ...
#     Trash: absent
```

Label expunge (round 3), with the message in a folder and two labels:
```
C: A0086 UID STORE 1 +FLAGS (\Deleted)
C: A0087 UID EXPUNGE 1
S: * 1 EXPUNGE
S: A0087 OK EXPUNGE
# SNAPSHOT [P1 15s after expunge from l1] P1
#     Folders/pmx-test: uid=1 ...
#     Labels/pmx-test-l1: absent
#     Labels/pmx-test-l2: uid=1 ...
#     All Mail: uid=6349 ...
```

Trash expunge (round 1):
```
C: A0238 UID MOVE 3 "Trash"
S: * OK [COPYUID 100057526 3 1424]
S: * 1 EXPUNGE
C: A0257 UID STORE 1424 +FLAGS (\Deleted)
C: A0258 UID EXPUNGE 1424
S: * 1424 EXPUNGE
S: A0258 OK EXPUNGE
# LEFTOVER M3: gone everywhere
```
The removal from `All Mail` is asynchronous: the message was still listed there 10 s after the expunge and was gone about a minute later.

Related behaviour found on the way:
- `DELETE` of a folder that still holds messages succeeds and leaves them orphaned in `All Mail` (round 1 M6).
- `DELETE` of a label that still holds messages succeeds and only removes the label (round 3 P2, P3).
- `MOVE` out of `All Mail` is refused: `A0459 NO operation not allowed`.
- `COPY` out of `All Mail` works. Into a label it adds the label; into `Trash` it moves the message to Trash (rounds 2 and 3 cleanup).
- `COPY` from a mailbox opened with `EXAMINE` is refused: `A0098 NO the mailbox is read-only`. The source must be opened with `SELECT`.
- `UID MOVE` out of a label mailbox into a folder moves the message to that folder and removes that label. For up to about 25 s the message was listed in both the old and the new folder.
- `COPY` from one label mailbox into another adds the second label and keeps the first.
- Proton rejects a label whose name equals an existing folder's name, and the reverse: `NO 409 ... Label or folder with this name already exists (Code=2500)`.
  Bare names are therefore unique across folders and labels.
- A flag change made in one mailbox shows in every other view of the message (folder, labels, `All Mail`).
  After `-FLAGS (\Flagged)` the `STORE` response showed the flag cleared, but for the next 15 s or more every view, including the same folder, reported `\Flagged` again before settling on cleared.
  Flag reads shortly after a flag write can therefore be stale.
- The `Starred` mailbox did not list a message 10 s after it was starred in a folder. Not followed up; needs a check after the sync.

Consequences for the design (approved by the owner 2026-12-07 and applied to §3):
- `delete --permanent` must be: get the message into `Trash`, then `UID EXPUNGE` that one UID there. Expunging anywhere else never deletes, and from a folder it orphans the message.
- `pmx` must never expunge in a folder, INBOX or Spam. Nothing in the command surface needs it.
- Organizing commands can work from the `All Mail` UID: flags by `STORE`, `label add` by `COPY`, `trash` by `COPY` to Trash. Only `label rm` (expunge in `Labels/X`) and a folder-to-folder `MOVE` need the message's UID in another mailbox.

#### Items 2 and 6: stable message ID headers

Bridge adds these headers to every message, both ones appended over IMAP and real received mail:

| Header | Example | What it is |
|---|---|---|
| `X-Pm-Internal-Id` | `v45eEQQdyhUm…tTzA==` (88 chars, base64url) | Proton's own message ID |
| `X-Pm-Gluon-Id` | `9e19f7b0-2e46-4d56-af29-8338e1a0fac0` | ID in Bridge's local Gluon store |
| `X-Pm-External-Id` | `<pmx-probe-638190-m1@pmx.invalid>` | Copy of the original `Message-ID` |

```
C: A0038 UID FETCH 1 (UID FLAGS BODY.PEEK[HEADER.FIELDS (X-Pm-Gluon-Id ... X-Pm-Internal-Id ... Message-Id)])
S: X-Pm-Gluon-Id: 9e19f7b0-2e46-4d56-af29-8338e1a0fac0
S: X-Pm-External-Id: <pmx-probe-638190-m1@pmx.invalid>
S: X-Pm-Internal-Id: v45eEQQdyhUmhtnjJmblOVbYu5gOJ8xHKrxjNf93CTb4MhKTOiKARgOJ5cYwruEBK2xL7vsEaie704ynFEtTzA==
```

- **Stable: yes.** `X-Pm-Internal-Id` and `X-Pm-Gluon-Id` were identical in every mailbox view of a message and unchanged after `COPY` to a label, `MOVE` between folders, `MOVE` out of a label, flag changes, label removal and a move to Trash (round 3, P1 snapshots).
- **Searchable: yes.** `UID SEARCH HEADER X-Pm-Internal-Id <id>` finds the message in a folder (2 ms) and in `All Mail` (0.9 s at about 5,500 messages). The same holds for the other two headers (round 2, phase C).
  ```
  C: A0084 UID SEARCH HEADER X-Pm-Internal-Id "tYGr3Z11DcCrPIPElEJQ-4pD8I5iQIdEIXIhoenWLKSmD18V5WTODm7fw4icv0DVVnSUAhuEpu7TGYEPrXETFA=="
  S: * SEARCH 5578
  ```
- The `All Mail` UID was also stable through all of the above (P1 stayed `uid=6349`).
- Not tested: whether either ID survives a Bridge cache reset or re-login. `X-Pm-Internal-Id` comes from Proton's servers, so it should. `X-Pm-Gluon-Id` and the `All Mail` UID belong to Bridge's local store, so they probably do not.
- Not tested: whether `SEARCH HEADER` matches a substring of the value, which decides whether a ref can carry a shortened ID.

What this means for §4 is set out in §12.2.

#### Item 3: SEARCH performance (provisional)

Measured in `All Mail` at about 2,900 messages, mid-sync (round 1, phase 2):

| Criteria | Hits | Time |
|---|---|---|
| `TEXT "<no match>"` | 0 | 0.14 s |
| `BODY "<no match>"` | 0 | 0.16 s |
| `TEXT "invoice"` | about 50 | 0.15 s |
| `BODY "invoice"` | about 50 | 0.16 s |
| `SUBJECT "invoice"` | a few | 0.11 s |
| `HEADER Message-ID "<no match>"` | 0 | 0.18 s |
| `SINCE 1-Dec-2026` | about 500 | 0.05 s |
| `UNSEEN` | about 1,200 | 0.001 s |

A `HEADER` search took 0.12 s at about 2,900 messages, 0.9 to 1.1 s at about 5,500, so header and text search appear to scan every message.
Good enough at this size. **Re-measure when the sync is complete.**

Re-measured on 2026-12-07 with the sync complete (`All Mail` about 35,000 messages, `INBOX` about 2,400):

| Criteria | `All Mail` | `INBOX` |
|---|---|---|
| `TEXT "invoice"` | 2.1 s | |
| `BODY "invoice"` | 2.3 s | |
| `SUBJECT "invoice"` | 1.8 s | |
| `HEADER X-Pm-Internal-Id <id>` | 1.9 s | 0.13 s |
| `FROM "github"` | | 0.12 s |
| `SINCE 1-Dec-2026` | 0.66 s | |
| `UNSEEN` | 0.006 s | 0.001 s |
| `FETCH 1:* (UID INTERNALDATE)` | 0.96 s | 0.06 s |

Every search except a flag search scans the whole mailbox, at about 55 µs per message, so the cost grows with the mailbox and not with the number of hits.
The answer to item 3 is: acceptable, but `All Mail` text and header searches cost about 2 s each at this size, and that shapes M1 (§12.4).
All of these double or worse while Bridge is busy with its own background work.

#### Item 4: `APPEND` to `Drafts`

`APPEND "Drafts" (\Draft \Seen)` with a `multipart/mixed` message (text body plus one attachment) creates a real Proton draft:
```
S: A0339 OK [APPENDUID 100057509 1] APPEND
S: * 1 FETCH (UID 1 FLAGS (\Draft \Recent \Seen) BODYSTRUCTURE (("text" "plain" ...)("text" "plain" ("filename" "pmx-probe.txt" ...) ... ("attachment" ("filename" "pmx-probe.txt")) ...
S: X-Pm-Content-Encryption: end-to-end
S: X-Pm-Origin: internal
S: X-Attached: pmx-probe.txt
```
- `UIDPLUS` returns the new UID, as §3.1 assumes.
- The owner checked the Proton web UI: the draft was there with its attachment.
- Bridge rewrote the `From` header to add the account's display name.
- Discarding it with `\Deleted` + `UID EXPUNGE` in `Drafts` deleted it permanently.
- Not confirmed: that the draft can be edited and sent from the web UI. Check in M3.

#### Other facts for M0

- Capabilities before login: `AUTH=PLAIN ID IDLE IMAP4rev1 STARTTLS`. After login: `AUTH=PLAIN ID IDLE IMAP4rev1 MOVE STARTTLS UIDPLUS UNSELECT`, as §3.1 lists.
- `ID` returns `("name" "Proton Mail Bridge" "version" "03.27.02" "os" "darwin" ...)`, which `doctor` can report.
- TLS 1.3. The leaf certificate's SHA-256 was the same in all three sessions, so pinning it (§9) is workable.
- `LIST` marks system mailboxes with special-use attributes (`\Trash`, `\Junk`, `\Sent`, `\Drafts`, `\Archive`, `\All`, `\Flagged`). `Folders` and `Labels` themselves are `\Noselect`. The hierarchy delimiter is `/`, and nested folders work (`Folders/pmx-test/sub`).
- Each `APPEND` took about 2 s. A new message became visible in `All Mail` between 0.6 s and 23 s later.

### 12.2 Ref scheme implied by the findings (approved by the owner 2026-12-07, applied to §4)

The findings support the **primary** scheme of §4, with two corrections to it:

1. **Use `X-Pm-Internal-Id`, not `X-Pm-Gluon-Id`.** Both are stable and searchable, but the Gluon ID belongs to Bridge's local store, so it has no advantage over the `All Mail` UID, while the internal ID is Proton's own.
2. **The ref cannot be a hash of the ID.** `pmx` keeps no index (§3.1), so the only way to resolve a ref is `UID SEARCH HEADER X-Pm-Internal-Id <value>`, and that needs the value itself. The ref has to carry the ID, or a prefix of it if substring search works.

The header scheme is preferred over the `All Mail` UID fallback because every `FETCH` in any mailbox already returns the header, so listing costs nothing extra. The UID fallback would need one `All Mail` search per listed message from any other mailbox.

### 12.3 M0 implementation notes

Decisions made while building M0 that add to or differ from the sections above.

- **Open issue: Keychain items are not protected by an access list.**
  §7.6 says Keychain items are created with an access list naming the `pmx` binary.
  `zalando/go-keyring` (§2) cannot do that: on macOS it shells out to `/usr/bin/security`, so the items belong to `security` and any process running as the owner can read them with `security find-generic-password -s pmx -a <item> -w`, without a prompt.
  That covers the Bridge passwords, the config seal key and the admin passphrase hash.
  An agent with an unrestricted shell can therefore read the seal key and forge a seal.
  §7.8 already lists such an agent as out of scope for the Bridge password, but §7.6 claims more than M0 delivers.
  The fix is a native Keychain backend (Security framework through cgo) with access limited to a code-signed `pmx` binary, behind the existing `keychain.Store` interface.
  It needs a signing identity, so it is the owner's decision.
- **TLS pin.** Go can only replace certificate verification, not extend it for a self-signed certificate, so the connection sets `InsecureSkipVerify` together with a `VerifyConnection` callback that accepts exactly the pinned certificate. `pmx` refuses to connect when nothing is pinned. This is what §9 means by "no `InsecureSkipVerify`": verification is never skipped.
- **Per-account overrides** are written `[profiles.<p>.account.<name>]` (singular `account`), because `accounts` is already the profile's list of account names (§4.1).
- **`pmx init`** is an admin command although §5 does not list it. It refuses to run if any part of an earlier setup exists (config, seal, seal key or passphrase hash), so it cannot be used to replace the passphrase.
- **Uninitialized state.** With neither a config nor a seal key, `whoami`, `schema` and `doctor` work against the built-in read-only default profile, and everything else exits `7`. Deleting the config after setup does not bring that state back, because the seal key is still in the Keychain.
- **Bridge addresses must be loopback.** The config is rejected otherwise, so a bad config cannot send a Bridge password over the network.
- **Unknown config keys are errors**, so a typo cannot silently drop a restriction.
- **TOON** is encoded by `internal/output` itself (encode only, about 250 lines) rather than by a third-party module. It is derived from the JSON encoding, so the two formats cannot drift apart.
- **Global flags.** M0 has `--format`, `--profile` and `--account`. `--dry-run`, `--limit`, `--cursor` and `--quiet` arrive with the commands that use them.
- **`mailbox ls --exact`** gives exact counts (read-only `EXAMINE` plus `SEARCH UNSEEN` per mailbox). `--counts` uses `STATUS` and labels the result approximate.
- **`schema` lists only commands that exist.** A test fails if a command or flag is missing from it.
- **Error codes** in use: `USAGE`, `NOT_FOUND`, `PERMISSION_DENIED`, `ADMIN_TTY_REQUIRED`, `BRIDGE_UNREACHABLE`, `BRIDGE_TLS`, `BRIDGE_NOT_PINNED`, `BRIDGE_AUTH`, `BRIDGE_PROTOCOL`, `PROFILE_AUTH`, `ADMIN_AUTH`, `CONFIG_SEAL_INVALID`, `CONFIG_INVALID`, `NOT_INITIALIZED`, `ALREADY_INITIALIZED`, `INTERNAL`.
- **Audit log.** M0 already records failed profile unlocks, failed admin passphrase attempts and successful admin changes. Mutations follow in M2.
- **Dependencies settled:** `spf13/cobra`, `emersion/go-imap/v2` (beta.9, which also provides the in-memory server used as the fake Bridge in tests), `BurntSushi/toml`, `zalando/go-keyring`, `golang.org/x/crypto/argon2`, `golang.org/x/term`, `joho/godotenv` (parse only).
- **Access codes are trimmed before checking:** leading and trailing whitespace and terminal bracketed-paste markers are removed, because a code never contains either.
- **M0 closed 2026-12-07:** `pmx --profile reader doctor`, run by the owner against the live Bridge 3.27.2, passed every check (address elided):

  ```
  OK    config             ~/.config/pmx/config.toml is sealed and valid (2 profiles, 1 account)
  OK    profile            "reader" (from flag); capabilities: mail.read; accounts: me
  OK    bridge imap        listening on 127.0.0.1:1143
  OK    bridge smtp        listening on 127.0.0.1:1025
  OK    tls pin            TLS 1.3; the certificate matches the pin
  OK    login [me]         logged in as <address>; Proton Mail Bridge 3.27.2
  OK    capabilities [me]  IMAP4rev1 MOVE UIDPLUS UNSELECT IDLE
  OK    ref scheme [me]    h (X-Pm-Internal-Id header)

  pmx doctor: all checks passed.
  ```

### 12.4 M1 implementation notes

Findings from a second read-only probe (2026-12-07, sync complete) and decisions made while building M1 that add to or differ from the sections above.

**Findings**

- **Header search matches substrings and ignores case.**
  A 16-character prefix, a slice from the middle and a lower-cased prefix of an `X-Pm-Internal-Id` all found the message; an 8-character prefix found it too.
  This settles the short ref form of §4.
- **Narrowing a search does not make it faster.**
  `UID <n> HEADER …`, `SINCE … BEFORE … HEADER …` and `LARGER … SMALLER … HEADER …` each took as long as the header search alone or longer (1.8 to 3.9 s in `All Mail`), so Bridge evaluates each criterion over the whole mailbox.
  A `UID FETCH` of a known UID takes 1 ms.
- **Parallel connections do not help.**
  Looking for one message in all 36 mailboxes took 6.3 s on one connection and 5.0 to 5.3 s on two, four or six.
- **UID order is not date order.**
  `All Mail` had about 16,000 date inversions in UID order, so results are sorted by `INTERNALDATE`, fetched for every hit (0.96 s for all of `All Mail`).
- **There is no server-side test for "has an attachment".**
  `HEADER X-Attached ""` matched every message.
  `--has-attachment` is decided from `BODYSTRUCTURE` while a page is filled.
- **Bridge adds no conversation ID header**, so threads are built from `Message-ID`, `References` and `In-Reply-To` as §3.1 says.
- **Marketing mail sets `font-size:0` on layout cells** and a real size on their children, so a zero font size hides text only until a descendant sets another size.

**What a command costs** (quiet Bridge, this mailbox)

| Command | Time |
|---|---|
| `search --in INBOX --unread` | 0.4 s |
| `search --unread` (default mailbox) | 0.6 s |
| `search --in INBOX --text invoice` | 0.5 s |
| `search --text invoice` (default mailbox) | 3.3 s |
| `search --in INBOX --labels` | 3.9 s |
| `read` of a message in `INBOX` | 0.5 s |
| `read` of a message elsewhere | 2.4 s |
| `read --labels` | 6.2 s |
| `thread` | 6.4 s |

About 0.3 s of every run is the access-code check and the Keychain.

**Decisions**

- **Refs carry the `All Mail` UID as a location hint (owner's decision, 2026-12-07): `me.h_<id>.<uid>`.**
  §4 has the rules.
  Measured against the live Bridge in one sitting, with the build before the hint and the build after it:

  | Command | Before | After |
  |---|---|---|
  | `read` of a message outside `INBOX` | 2.4 s | 0.5 s |
  | `read` of a message in `INBOX` | 0.5 s | 0.5 s |
  | `read` with a stale or missing hint | | 2.4 to 2.8 s |
  | `thread` | 6.4 s | 2.0 to 2.3 s |
  | `search` (default mailbox) | 1.8 to 2.4 s | 1.5 to 1.8 s |
  | `search --in INBOX --unread` | 0.2 to 0.3 s | 2.1 to 2.5 s |
  | `search --in INBOX --limit 200` | | 2.9 s |

  The last two rows are the price: a page listed from a mailbox other than `All Mail` needs one `All Mail` search to learn its UIDs.
  That search asks for all rows at once, and 200 rows cost little more than 20.
  The `thread` figure of 6.4 s is from the earlier table; the other "before" figures were re-measured.
  A hint also tells apart two messages whose IDs share their first 16 characters, which a bare ref cannot (`REF_AMBIGUOUS`).
- **A ref without a usable hint is looked up in `INBOX` first, then `All Mail`.**
  The header search costs 2 s in `All Mail` and 0.13 s in `INBOX`.
  A profile that cannot open `All Mail` is searched mailbox by mailbox.
- **`search` defaults to `All Mail` without `Spam` and `Trash`.**
  §5 does not say where a search without `--in` looks.
  `All Mail` contains junk and deleted mail too, and an agent should not act on junk it did not ask for, so those two are left out and reported in `excluded`.
  `--in "All Mail"` searches everything.
  A profile that cannot open `All Mail` searches `INBOX`.
- **`--in` and `--label` take bare names**, in any case for system mailboxes, or a full IMAP path.
  With both, the result is the messages of `--in` that carry the label.
- **`--since` and `--before` take a date (`2026-12-07`) or an age (`7d`, `2w`)** and compare with the day a message arrived.
- **Labels are opt-in: `search --labels` and `read --labels`.**
  §6.1 shows a `labels` column and a `mailbox` field in every result.
  Finding them means a search in every label mailbox (3 to 4 s per result page) or in every mailbox (6 s per message), so they are left out unless asked for, as §3.1 allows ("only when labels are requested or shown").
- **`read --labels` reports `mailboxes[]`, not one `mailbox`.**
  A message can be in two places at once, for example `Sent` and `INBOX` for mail sent to oneself.
- **`size` is a number of bytes**, not a string such as `18k`; only the text format abbreviates it.
- **`from` is the address alone; `read` and `thread` add `from_name`.**
  The display name is whatever the sender typed.
- **`read` lists attachments only for a profile with `attachment.list`** (§7.2).
  Every profile gets `attachment_count`.
- **`--max-chars` cannot exceed the profile's `max_body_chars`.**
  `read --offset N` reads on from character N, so a long message is read in several calls instead of by raising the cap.
- **`thread` cuts each body to 2,000 characters by default and removes quoted text**, because the thread already shows the earlier messages; `--keep-quotes` keeps it.
  At most 50 messages are returned, the newest ones, and `omitted` counts the rest.
- **A thread takes one scan of the mailbox**, and a second or third only when a scan turns up message IDs that were not known before.
  A reply that names only its parent in `In-Reply-To`, and nothing in `References`, is found by such a later scan.
- **Sorting and paging.**
  Results are sorted by arrival time, newest first.
  `next_cursor` encodes the arrival time and UID of the last row (`c_<time>_<uid>`, base 36), so paging needs no state.
  `total` is given only when no result had to be filtered out one by one.
  `--account all` merges accounts and reports `more` instead of a cursor.
- **Messages in a denied mailbox are hidden everywhere.**
  A message in a `mailbox_deny` mailbox is also in `All Mail` and under its labels.
  `search` runs the same query in each denied mailbox and drops what it finds there; `read`, `thread` and `attachment` answer `REF_STALE` for such a message, exactly as for a ref that does not exist.
  A mailbox outside `mailbox_allow` cannot be opened, but its messages are not hidden where they also appear in an allowed mailbox.
- **HTML to text is `pmx`'s own converter** on `golang.org/x/net/html`, not `jaytaylor/html2text`.
  Links print as `text (address)`.
  Elements hidden with `display:none`, `visibility:hidden`, `opacity:0`, the `hidden` attribute or an inherited zero font size are left out, as a best effort; the untrusted-content wrapper is the real defence.
- **Long link addresses are cut to 80 characters** and end in `…`; `read --full-links` keeps them whole.
  The host and the start of the path show where a link goes, and one tracking link would otherwise use several hundred characters of the body budget.
- **A body cannot close its own wrapper.**
  The sentinel strings are altered when they appear inside a body.
  Sender-controlled fields are reduced to one line with control and invisible characters removed.
- **`attachment get --out` is optional** and defaults to the attachment's own name, made safe.
  The file must end up in `attachments_dir` or an existing folder inside it after symbolic links are resolved; it is created with mode `0600`, never overwrites and never follows a link.
  Each save and each refused write is in the audit log.
- **Reading never sets `\Seen`.**
  Every mailbox is opened with `EXAMINE` and every body fetched with `BODY.PEEK`.
- **New error codes:** `REF_STALE`, `REF_AMBIGUOUS` (both exit `3`).
- **New dependencies:** `golang.org/x/net/html`, and `emersion/go-message` (charset decoding) as a direct dependency.

**M1 status.**
An agent using the `reader` profile triaged the owner's `INBOX` on 2026-12-07: `schema`, `search --in INBOX --unread`, `read`, `thread`.
The `INBOX` unread count was the same before and after.
`TestITReadOnlyTriage` repeats this against the live Bridge.
`attachment ls` and `attachment get` were checked live on 2026-12-07, after the owner gave the `reader` profile `attachment.list`, `attachment.save` and an `attachments_dir`.
An inline PNG and a PDF were saved: each file has the size and SHA-256 that `pmx` reported, mode `0600`, and `file(1)` reads them as a PNG and a PDF.
Saving a file that exists was refused (`USAGE`), `--out ../escape.png` and `--out /tmp/escape.png` were refused (`PERMISSION_DENIED`, nothing written), and index 9 of 2 answered `NOT_FOUND`.
The flags of both messages were the same before and after, and the audit log has one `attachment_save` entry per attempt.

### 12.5 M2 implementation notes

M2 adds `flag`, `move`, `label add`, `label rm`, `folder create|rename|delete` and `label create|rename|delete`.

**Decisions**

- **Refs come as arguments, and the argument `-` reads more from standard input.**
  §5 says "as arguments or from stdin".
  Reading standard input only when asked avoids a command that waits for ever on an agent's open pipe.
  A line counts when its first word is a ref, so the text and TOON output of `pmx search` can be piped in as it is; a word that looks like a ref and is not one stops the command.
  One command takes at most 500 refs, all of one account.
- **Everything is checked before anything changes.**
  The capability, the folder or label, the profile's scope and the syntax of every ref are checked first, and any failure there ends the command with nothing done.
  After that each ref gets its own row: `results[]{ref,ok,changed,error,message}`, with `changed`, `unchanged` and `failed` counts.
  The exit status is 0 when no ref failed and 6 when some or all did, with the same output.
  A command given one ref that fails answers with the plain error instead, as `read` does.
- **`--dry-run` is a global flag, and a profile's `dry_run = true` forces it.**
  A dry run does all the checks and lookups and reports what would change.
  Every mutation and every dry run is one `mutation` line in the audit log, with the refs, the folder or label and the outcome (§7.7).
- **`flag` reports the flags from Bridge's answer to its own `STORE`** (§3), and works from the `All Mail` UID.
- **`move` from `All Mail` is a `COPY` into the folder.**
  §3's table says `move` uses IMAP `MOVE`, and §3 also says `MOVE` is refused in `All Mail`, that a `COPY` into a folder moves the message, and that commands should work from the `All Mail` UID where they can.
  A ref leads to `All Mail`, so `move` copies from there: one command, and no search through every folder for the one the message is in.
  A message that a ref without a hint found in a folder is moved from there with `UID MOVE`.
  Nothing is ever moved out of a label mailbox, because that would also remove the label.
- **`move --to` accepts a folder, `Archive`, `INBOX` or `Spam`.**
  `Trash` is refused with a pointer to `pmx trash` (M4), which has its own capability.
  Drafts are not moved.
  `changed` is true for every message moved from `All Mail`, including one that was already in the folder, because finding that out would cost a search of the folder.
- **`label add` first looks which messages already carry the label** (one search in the label mailbox), so `changed` is exact and nothing is copied twice.
  **`label rm`** finds the messages' UIDs in the label mailbox the same way and expunges exactly those.
- **Expunge exists in one place.**
  `bridge.Session` has a single private `expunge`, reachable only as `Unlabel` (refuses any mailbox outside `Labels/`) and `DeleteFromTrash` (refuses any mailbox but `Trash`; used by the integration test's cleanup and by M4).
  It always sends `UID EXPUNGE` with the UIDs, and takes `\Deleted` off again if the expunge fails.
  `label add` and `label rm` only accept a label: `pmx label rm Trash <ref>` answers `NOT_FOUND` before anything is sent.
- **`move_targets` and `label_scope` are globs on IMAP paths**, as in §7.1; `Inbox` in any case means `INBOX`.
  `label_scope` also limits `label create`, `rename` and `delete`, because a profile kept to `Labels/AI-*` should not delete `Labels/Taxes`.
  A mailbox the profile cannot see cannot be created, renamed to or deleted.
- **`folder delete` only deletes an empty folder.**
  Deleting a folder leaves its messages in `All Mail` with no folder at all (§12.1), so `pmx` refuses and says how many messages are in the way; a folder with folders inside it is refused too.
  **`label delete` needs `--force` when messages carry the label**, and reports how many did; the messages are not touched.
- **Names.**
  A name is checked before Bridge sees it: not empty, no control characters, `*` or `%`, at most 100 characters per part, no `/` in a label, and for `Outer/Inner` the outer folder must exist.
  A name that an existing folder or label already has, in any case, is refused, because Proton keeps both in one namespace (§3).
- **The fake Bridge follows Proton's rules.**
  `bridgetest` ties the copies of a message together by `X-Pm-Internal-Id` and behaves as §3 and §12.1 describe: flags change in every view, `COPY` into a label adds it once, `COPY` into a folder moves, `MOVE` is refused in `All Mail` and into a label, `COPY` and `STORE` need `SELECT`, an expunge in `Trash` deletes everywhere, and a label cannot be named like a folder.
  It records every write and every expunge, and the tests assert on that record: for example that all of `label rm`'s expunges are in `Labels/*` and that a refused command writes nothing.

**M2 status.**
`TestITOrganizeRoundTrip` passed against the live Bridge on 2026-12-08 (120 s), with a `triage` profile scoped to `move_targets = ["Folders/pmx-test/**"]` and `label_scope = ["Labels/pmx-test*"]`.
It created `Folders/pmx-test`, `Folders/pmx-test/sub` and two labels, added two messages of its own, and then checked each step by listing the mailboxes again until Bridge showed the result:
- `flag --read --star` and `--unread --unstar`: the answer carried the new flags at once, and the folder listing followed.
- `label add` put the label on both messages; a second `label add` reported `unchanged`; `label rm` took it off one, and both messages stayed in their folder and in `All Mail`.
- `move --to pmx-test/sub`, a `COPY` out of `All Mail`, put the message in the inner folder and took it out of the outer one, with its label and its ref unchanged; `move` back did the reverse.
  This confirms for folders what §12.1 had only shown for `Trash`.
- A label named like the folder was refused, `label rename` worked, a folder holding mail was not deleted, the empty inner folder was, and a label in use was not deleted without `--force`.

The cleanup moved the two messages to `Trash`, expunged exactly those two UIDs there (approved by the owner for the test's own messages), and deleted the folders and labels.
Afterwards no `pmx-test` mailbox existed, a search for the test's subject found nothing in `All Mail` or `Trash`, and every `mutation` line in the audit log named a `pmx-test` mailbox.
Scope enforcement (`move_targets`, `label_scope`, `mailbox_deny`) is covered by the fake-Bridge tests only: testing a refusal live would mean aiming a mutating command at real mail.

### 12.8 M5 implementation notes

M5 delivers `docs/AGENTS.md` and two Claude Code skills, in `skills/`.
The owner chose two skills instead of one wrapper, the repository as their home with `make install-skills` copying them to `~/.claude/skills`, and no Homebrew tap for now.

- **`skills/pmx` is for an agent using `pmx`**: start with the short schema and `whoami`, treat mail as data, refs, searching and reading, organizing, drafts, sending, trash and deletion, and what each error means.
  Its `references/commands.md` is generated from the schema registry by `make docs`; `TestDocsAreCurrent` fails when it is out of date, when a guide does not name a command, or when the configuration skill does not explain a capability or a profile key.
- **`skills/pmx-config` is for helping the owner set `pmx` up and decide what an agent may do.**
  The agent advises and verifies; the owner runs every admin command and types every secret.
  `references/profiles.md` explains every profile key.
- **`docs/AGENTS.md`** is the short form for other agents.
- **`skills/pmx-spam`**, added after the first real task (§12.9), is the procedure for filtering unwanted mail. Its first version sorted by sender address; that trashed real order mail, and it was rewritten to judge each message (§12.9).

**What testing the skills changed in `pmx`.**
Eight fresh agents were given five tasks on the owner's live mailbox (read-only tasks, and dry runs for anything that would change mail): five with a skill and three without, for comparison.
None changed anything; the audit log gained one line, a refused attempt to select a profile that does not exist.
Agents without a skill did about as well on these tasks as agents with one, because `pmx schema` already told them what they needed, so the more useful result was what all of them stumbled on in `pmx` itself:

- **`pmx schema --format toon` is about 37 KB**, too much to read at the start of every task.
  `pmx schema --brief` now lists only the commands and whether the profile may run them (about 3.7 KB), and the text output points agents to it.
  §6.1's full schema is unchanged.
- **Scopes were invisible until a command was refused**: `schema` and `whoami` showed `move` as allowed for a profile that could only move into one folder.
  `whoami` now has `limits`: `move_targets`, `label_scope`, `attach_dirs`, `attachments_dir` and the `[send]` table, with `any` for no limit.
  Hidden mailboxes (`mailbox_deny`, `mailbox_allow`) are not listed, since a profile must not learn they exist.
- **Finding a message by its attachment took one `attachment ls` per candidate.**
  `search --has-attachment` now adds an `attachments` column with the file names, and `search --attachment-name <part>` filters on them; both come from data the search already fetched.
- Smaller things went into the guides: dates are UTC, `total` counts every match, `size` is bytes of the whole message, `--before 30d` means older than 30 days, a page holds at most 200 results and a bulk command 500 refs, a dry run is permission-checked, drafts show in a default search, and `draft` includes discarding to `Trash`.

Not done: the skills were not re-run after these changes, and their descriptions were not tuned for when Claude Code loads them.

### 12.9 After the first real task

The owner's first real use of `pmx` was to find the marketing mail in an inbox of about 2,400 messages and put it under a label: several hundred messages from about a hundred sender addresses, classified from sender and subject, labelled in two commands after one approved proposal widened the profile's `label_scope` by that label.
It worked, and it showed two gaps, both closed the same day.

- **Listing a whole mailbox took a loop over cursors.** `search --all` now returns every match in one answer, up to 5,000, and says so with `next_cursor` if there are more. It is not allowed together with `--limit` or `--cursor`.
  At first the refs' location hints for a mailbox other than `All Mail` were looked up by header search in batches of 200, which made the whole inbox take 34 s; the next point fixed that.
- **Location hints are found by arrival time, not by header search.**
  A header search makes Bridge read every message of `All Mail`: about 4 s for 200 IDs at about 35,000 messages.
  A message's arrival time (`INTERNALDATE`) is the same in every mailbox, and Bridge lists arrival times without opening messages: 1.3 s for all of `All Mail`.
  So `pmx` fetches the arrival times in `All Mail` for the days a listing spans, pairs each listed message with the `All Mail` messages that arrived in the same second, and fetches the ID of only those to settle it.
  Measured on the owner's mailbox: every inbox message matched exactly (97% had one candidate, the rest several), and the refs are identical to the ones the header search gave.
  A message that is not found this way, for example one `All Mail` does not list yet, is still looked up by header.

  | Command | Header search | Arrival time |
  |---|---|---|
  | `search --in INBOX --all` (about 2,400 messages) | 34 s | 2.5 to 3.6 s |
  | `search --in INBOX --unread` (a page of 20) | 2.1 to 2.5 s | 1.0 s |
  | `search --in Archive` (a page of 20) | 2.2 s | 1.2 s |
  | `search --label maybe-spam --all` (several hundred messages) | not measured | 2.4 s |
- **There was no way to search for a set of senders.** `--from` can be repeated, up to 200 times, and matches any one of them.
- **Bulk commands take 500 refs unless told otherwise.** With whole-mailbox searches a selection can pass 500, so `flag`, `move`, `label add`, `label rm` and `trash` have `--max-refs <n>`, up to 5,000. The default stays 500: the limit is a guard against a pipe that selects more than was meant, and raising it is a deliberate act. `delete --permanent` keeps its own limit of 100 and has no such flag.
- A `SEARCH` with more than 200 alternatives is sent as several commands and the results joined (`bridge.MaxOrTerms`), so no single command grows without bound.

- **A trashed message loses its labels, and is marked read.**
  The owner had several hundred messages under a `maybe-spam` label and asked for them to be moved to Trash, which `pmx trash` did with a `COPY` out of `All Mail`.
  Afterwards the label mailbox was empty, a search of `Trash` for the label found nothing, and every trashed message was read.
  The owner restored one message to `INBOX` in Proton's own app: it came back with no labels.
  So Trash keeps the message and not its labels.
  Not yet known: whether Proton does this to anything trashed, or only when it is done by `COPY` through Bridge; the owner trashing a labelled message in the web app and restoring it would tell.
  The guides now say that trashing drops labels.
  **Open:** if it is the `COPY` that does it, `trash` should find the message's folder and `MOVE` it instead.

- **A low-cost model can sort this mail, and per-message judgement beats sorting by sender.**
  The owner wants `pmx` to serve as a better spam filter and mail router than sender rules, driven by a cheap agent.
  As a test, about 1,000 inbox messages were classified into marketing, noise, transactional, newsletter, political, personal and other by Haiku and by Sonnet from sender and subject, and by Haiku again with the first 700 characters of the body.
  All runs classified every row with well-formed output.
  Haiku with the body made the same keep-or-filter decision as Sonnet on 95.6% of them; from headers alone, 95.2%.
  From headers alone Haiku filed 12 of 17 messages from one person the owner corresponds with as marketing; with the body, none.
  Both models kept order and delivery mail from senders that had been labelled marketing as a whole the day before: five such messages had been trashed by that sender-based sort.
  Neither model reliably treated one kind of routine account alert as unwanted without being told the owner's own preference, so a short list of the owner's rules has to go into the instructions.
  The comparison was against sender-based labels that were themselves wrong in places, so the agreement between models is the better measure.
- **What follows for `pmx`, given that it is a tool and not a driver (§1):** `search` should return a body snippet with each result, because reading bodies one message at a time took 4 to 5 s each against 11 s for all of them over one connection.
  The procedure for the agent belongs in `skills/pmx-spam`: classify each message, apply the owner's rules, send only what it is sure of to `Trash`, and keep its own record of what it trashed, since `Trash` drops labels.
  The owner wants spam in `Trash`, not `Archive`, because their `Trash` is emptied automatically.
- **`search --snippet N` returns the start of each body.**
  It adds a `snippet` field with the first N characters (1 to 1,000) of the text on one line, listed in `untrusted_fields`.
  The text comes from the plain-text part, or from the HTML part when there is no plain text or it is empty, converted like `read` does but without link addresses and with images as their bare description, so that the characters go to what the message says.
  The wrapper sentinels of §8 are defused in it, as they are in a body.
  `pmx` fetches only the start of the part (`BODY.PEEK[n]<0.size>`: 8 KB of plain text, 64 KB of HTML), for all messages with the same layout in one command, so nothing is marked read and no body is fetched whole.
  HTML whose text starts later than that, which order mail from large shops does, is read up to 1 MB in a second pass.
  Measured on `INBOX` (about 1,900 messages): `search --all` 3.6 s, `search --all --snippet 300` 4.1 to 4.2 s; a page of 20 takes about 1 s either way.
  Three messages had an empty snippet, all with no text part.
  Bridge honours the partial fetch.
- **`skills/pmx-spam` now judges each message.**
  The agent lists the mail with snippets into a file, reads it a page at a time with `scripts/review.py page`, and writes one line per message it would trash or is unsure of, by the message's number in the listing.
  `scripts/review.py refs` checks those decisions and turns them into refs for `pmx trash -`, and adds each trashed message to a record file (date, sender, subject, reason, ref), since `Trash` keeps no labels.
  The owner's rules come from the request or a `mail-rules.md` file and go before the defaults; only what the agent is sure of goes to `Trash`, never to `Archive`; without a standing instruction it reports first.
  `scripts/senders.py` keeps only its per-sender tally, for showing who fills a mailbox; selecting mail by sender address is gone from the skill.
  A ref from the record still resolves while the message is in `Trash`.
  As a check, a Haiku agent given only the two skills, the owner's rules and a read-only instruction went through the last 7 days of `INBOX` (about 140 messages) in 72 s and 112,000 tokens with 11 tool calls and no failed command: about an eighth for `Trash`, a quarter unsure, the rest kept.
  It kept the order and delivery mail from shops whose promotions it trashed, trashed the one account alert the owner's rules name, and kept a security alert from the same sender.
  Its one difficulty, a page of 100 messages being too large to read at once, made the page 40.
- **Spam goes to the `Spam` folder by default, and the owner's rules can route mail elsewhere (owner's decision, 2026-12-09).**
  This replaces `Trash` as the skill's default destination.
  A rule in the user's rules file can send a kind of mail to `Spam`, to `Trash`, to a folder, under a label, give it a star, protect it ("never spam"), or leave it for the user to decide ("unsure").
  `skills/pmx-spam/assets/mail-rules.example.md` is the example the skill ships: obvious promotional marketing is likely spam; invoices, payment confirmations, order, shipping and order follow-up messages are never spam; newsletters, fundraising appeals and automated event messages are "unsure", as examples of what a user may want their own rule for.
  A decision line now carries an action (`spam`, `trash`, `folder:<name>`, `label:<name>`, `star`, `unsure`); `scripts/review.py actions` checks the decisions and prints the `pmx` command for each action, and only labels and stars may be combined on one message.
  A user's own `mail-rules.md` and `pmx-spam-record.tsv` are personal and are in `.gitignore`.
- **A message in a thread the owner wrote in is never spam (owner's rule, 2026-12-09), and `search --my-thread` says which those are.**
  It adds `my_thread` to each result: true when the message is marked answered, when a message in `Sent` refers to it, or when it refers to a message that is in `Sent` or that a message in `Sent` refers to.
  The links are `Message-ID`, `In-Reply-To` and `References`, looked up in `Sent` with one header search for the whole page and compared exactly, since Bridge's header search matches substrings.
  It is a fact from the mailbox: a subject that begins with "Re:" counts for nothing, which matters because junk mail fakes it.
  A profile that cannot open `Sent` gets a usage error, not a guess.
  Forwarding a message counts as writing in its thread, since the forward refers to it.
  A reply from a mail client that drops the reference headers is not recognised.
  Measured on `INBOX` (about 1,800 messages, `Sent` about 100): no measurable cost; about 80 messages were marked, a third of them carrying the answered flag, and none with the answered flag was missed.
  In the skill this rule goes before the user's other rules, and `scripts/review.py` refuses a `spam` or `trash` decision for such a message.
  **Open:** whether a move to `Spam` through Bridge makes Proton treat the sender as a spam sender from then on, as moving to spam in Proton's own apps can. The skill tells the agent to say so and to use `trash` for a sender that sends both promotions and wanted mail if that is seen.

### 12.7 M4 implementation notes

M4 adds `send`, `trash` and `delete --permanent`, sender addresses (§4.1) and the checks of the `[send]` table.

**Decisions**

- **`send` talks SMTP to Bridge with STARTTLS, the same pinned certificate as IMAP, and the Bridge login.**
  The TLS handshake is forced and the pin checked before the password is sent.
  No pin, another certificate, or a server without STARTTLS ends the command with nothing sent.
- **A draft is sent as it is stored.**
  `pmx send <draft-ref>` reads the draft back from `Drafts`, checks it, and sends it; it takes no flags that would change it.
  The message that goes out has no `Bcc` header: hidden recipients are only in the SMTP envelope.
  After Bridge accepts it the draft is moved to `Trash`; Bridge files the sent message under `Sent`.
- **Every recipient must be allowed, or nothing is sent.**
  `recipients_allow` holds globs matched without regard to case (`*@mycompany.example`), against `To`, `Cc` and `Bcc` alike.
  **An empty or missing `recipients_allow` allows nobody**; sending to anyone at all takes an explicit `"*"`.
  A profile without a `[send]` table cannot send, whatever its capabilities (§7.1).
- **`attachments = true` in the `[send]` table is needed to send a message that carries files** (§7.2).
- **`max_per_day` counts the profile's sends of the last 24 hours**, from the audit log; `0` or absent means no limit.
  Before a message goes out, a `send` line with result `started` is written to the audit log, and those lines are what is counted.
  If the audit log cannot be read or written, nothing is sent.
  Refused sends and dry runs do not count; a send that Bridge rejected does.
  The limit answers `RATE_LIMITED` (exit 4).
  An agent with a shell could delete the audit log to reset its count (§7.8); `recipients_allow` still holds.
- **`require_draft = true` forbids the one-step `send --to …`**, which needs `send.direct`; sending a draft needs `send`.
- **`trash` moves to `Trash`** the way `move` moves to a folder (a `COPY` out of `All Mail`), and also takes drafts. The message's labels do not survive (§12.9).
- **`delete <ref…> --permanent` needs the flag**, takes at most 100 refs, and follows §3: each message that is not in `Trash` is moved there, then exactly its UID is expunged in `Trash`.
  Bridge lists a moved message in `Trash` a moment later, so the command waits up to 30 s for it; a message that still is not listed fails with a hint to run the command again, and stays in `Trash`.
- **The permission matrix** (`TestPermissionMatrix`) runs every command that needs a capability under a profile that has every capability but that one, and expects `PERMISSION_DENIED` naming it, with nothing written and nothing sent; then under a profile with all of them, and under `default`, which can only read.
  It fails when a capability has no command in it.

**M4 status.**
`TestPermissionMatrix` passes, which is the milestone's own test (§11).
`TestITSendTrashDelete` passed against the live Bridge on 2026-12-08 (126 s), with the `triage` profile given `send`, `trash` and `delete.permanent` and a `[send]` table allowing one address the owner named for the test.
It sent exactly one message, from a draft: the audit log has one `send` line with result `started` and one with `ok`, eight seconds apart, and the answer reported 1 of 5 sends used.
The message appeared in `Sent` and the draft left `Drafts`.
`trash` then moved the `Sent` copy to `Trash`, and `delete --permanent` deleted it; afterwards a search for the test's subject found nothing in `Drafts`, `Sent`, `Trash` or `All Mail`.
The draft itself was no longer in `All Mail` after the send, so Bridge appears to consume a draft it sends.
**A mistake in that run:** the address the owner named delivers to the same Proton account, so the message also arrived in `INBOX`, and the test's cleanup, which deleted everything in `All Mail` with the test's subject, deleted that delivered copy for good as well.
The audit log shows it: the `delete` named two refs, the `Sent` copy and a third message that reached `All Mail` one UID later, which is the delivery.
So the send is known to have arrived, but the proof is gone, and the test deleted a message outside what it had said it would.
The test now only deletes what it finds in `Drafts`, `Sent` and `Trash`, and never by a search of `All Mail` or `INBOX`.
A second run with the corrected test, approved by the owner, passed on 2026-12-08 (95 s): it sent one message (2 of 5 sends used), trashed and deleted only its `Sent` copy, and left the delivered copy in `INBOX`, where the owner saw it in the web UI.
Afterwards the test's subject was found once, in `INBOX` and `All Mail`, and not in `Sent`, `Drafts` or `Trash`.
One thing to know: `All Mail` went on listing the deleted messages for some seconds (§12.1 saw up to a minute), so their refs still resolved, and a `delete --permanent` repeated in that time failed for them.
The owner had also sent a `pmx` draft to the same address from the web UI (§12.6).
The one-step `send --to …` was not run live: the profile was not given `send.direct`.

### 12.6 M3 implementation notes

M3 adds `draft create`, `draft ls`, `draft show`, `draft update` and `draft discard`, all under the `draft` capability.
Nothing in M3 sends mail.

**Decisions**

- **A draft is plain text**, UTF-8, with any number of attachments (25 MB together, Proton's limit; the body at most 1 MB).
  `pmx` writes no HTML.
- **The body comes from `--body <text>`, `--body -` (standard input) or `--body-file <file>`.**
  §5 lists `--body-file F | --body -`; literal text is added because it is what an agent most often has.
- **`--body-file` and `--attach` take paths relative to the working directory.**
  §5 names no limit on them, and M3 first shipped without one.
  The owner decided this on 2026-12-08: file input is limited by the profile's `attach_dirs`, which defaults to the working directory (§7.2, §7.8).
- **The sender is the account's `bridge_user`** unless `--from` names another of the account's addresses (added in M4, §4.1).
- **`--reply-to <ref>` needs `mail.read` as well.**
  It sets `In-Reply-To` and `References` from the original, and where `--to` and `--subject` are omitted, the original's `Reply-To` or sender and `Re: ` its subject.
  `--reply-all` copies the original's other recipients.
  The original's text is not quoted into the draft.
- **A new draft needs `--to` and `--subject`**; a reply takes them from the original.
- **`draft update` replaces the draft, so its ref changes.**
  IMAP cannot edit a message.
  `pmx` reads the stored draft back, changes what the flags name, stores the result, and only then removes the old version; the answer carries the new `ref` and the old one as `replaces`.
  What no flag names is kept as it is, including a body written by another mail program (HTML, alternatives, inline images).
  `--to`, `--cc` and `--bcc` replace the whole list, `--attach` adds, `--remove-attachment <index>` takes one off.
- **`draft discard` and the old version of an updated draft go to `Trash`; `pmx` never expunges in `Drafts`.**
  An expunge in `Drafts` deletes for good (§12.1), and §3 allows expunge only in `Labels/*` and `Trash`.
  The price is one message in `Trash` per update, which Proton clears on its own schedule.
- **Draft refs carry no `All Mail` hint.**
  The draft commands look a ref up in `Drafts` itself, which is small, and a ref that is not found there is "no draft": `draft update` and `draft discard` cannot touch a message outside `Drafts`.
  A draft ref also works with `read` and `thread`.
- **`draft ls` and `draft show` need `draft`**, not `attachment.list`: the files of a draft are the profile's own work.
- **Every message gets a new `Message-ID`** under the sender's domain, also on update, so that two stored messages never share one.
- **`--dry-run` composes the draft and stores nothing.**
  Create, update and discard are `mutation` lines in the audit log, with the recipients.

**M3 status.**
`TestITDrafts` passed against the live Bridge on 2026-12-08 (56 s) with the `triage` profile and `draft`: create with an attachment, `ls`, `show`, update (new ref, same body and file, old version out of `Drafts`), a reply to the newest `INBOX` message with the recipient replaced, and discard.
`UID MOVE` from `Drafts` to `Trash` works on Bridge.
The test's drafts were addressed to `pmx.invalid`; afterwards a search for its subject found nothing in `Drafts`, `Trash` or `All Mail`.
One sample draft was left in `Drafts` for the owner to check in the Proton web UI, which is the milestone's own test (§11).
The owner checked it on 2026-12-08: it opened in the composer with its sender, recipient, copy recipient, subject, both paragraphs (with "café") and the attachment, which previewed with the right text.
The composer saved it ("Saved at 8:54 PM"), and `pmx draft show` read it back afterwards under the same ref with the same body and a 35-byte attachment.
The web UI shows the attachment as 105 bytes, which is its encrypted size.
This also answers the question §12.1 left open: a draft made by `APPEND` opens and saves in the web composer.
The owner then sent that draft from the web UI, so a draft made by `pmx` can be sent from Proton's own apps as well.

**Current setup:** the owner's Bridge runs in combined mode. Split-mode verification (item 7) is deferred until the owner switches.

**Decided (2026-12-07):** module `github.com/Rightbracket/pmx`; binary name `pmx`; refs use the stable `X-Pm-Internal-Id` header with `All Mail` UID fallback (§4, confirmed by the probe in §12.1); multiple accounts, both combined and split (§4.1).
