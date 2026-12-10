# pmx profile reference

Every key a profile can have, what it does, and what it is for.
The user changes these with `pmx profile edit <name>`, which opens the profile as TOML and re-seals the configuration on save.

## Contents

- [How a profile is put together](#how-a-profile-is-put-together)
- [Capabilities: `allow`](#capabilities-allow)
- [Accounts](#accounts)
- [What mail the profile can see](#what-mail-the-profile-can-see)
- [Limits on organizing](#limits-on-organizing)
- [Files](#files)
- [Sending: the `[send]` table](#sending-the-send-table)
- [Behaviour switches](#behaviour-switches)
- [The `default` profile](#the-default-profile)
- [A complete example](#a-complete-example)

## How a profile is put together

A profile lives in `~/.config/pmx/config.toml` as `[profiles.<name>]`.
In `pmx profile edit` the user sees only the keys of that one profile, without the table header.

`extends` names a parent profile.
The child starts with everything the parent has, and each key it sets replaces the parent's value for that key.
`allow` is the one key that can also be edited rather than replaced (see below).
A profile's access code is its own and is never inherited.

Keys that are lists distinguish "not set" (inherit) from "set to empty" (override with nothing): `mailbox_deny = []` clears a parent's list.

## Capabilities: `allow`

`allow` is a list of capabilities.

- A plain list replaces the parent's: `allow = ["mail.read", "flag"]`.
- A list of `+name` and `-name` entries edits the parent's: `allow = ["+draft", "-move"]`.
- The two forms cannot be mixed in one list.
- `"*"` stands for every capability.

| Capability | Commands |
|---|---|
| `mail.read` | `mailbox ls`, `search`, `read`, `thread` |
| `attachment.list` | `attachment ls`; attachment names in `read` |
| `attachment.save` | `attachment get` (also needs `attachments_dir`) |
| `flag` | `flag` |
| `label.apply` | `label add`, `label rm` |
| `move` | `move` |
| `folder.manage` | `folder create`, `folder rename`, `folder delete` |
| `label.manage` | `label create`, `label rename`, `label delete` |
| `draft` | `draft create`, `draft ls`, `draft show`, `draft update`, `draft discard` |
| `send` | `send <draft-ref>` (also needs a `[send]` table) |
| `send.direct` | `send --to …`, writing and sending in one step |
| `trash` | `trash` |
| `delete.permanent` | `delete --permanent` |

Replying with `draft create --reply-to` needs `mail.read` as well as `draft`, because it reads the original.

## Accounts

- `accounts`: the accounts the profile may use, for example `["me"]`. A profile with no account can do nothing with mail. Setting it replaces the parent's list.
- `default_account`: the account used when a command has no `--account`. With exactly one account it is that one.
- `[account.<name>]` with its own `allow` list replaces the profile's capabilities for that one account. For example, a profile may read two accounts and send from only one:

```toml
accounts = ["me", "agentbox"]
allow = ["mail.read", "draft"]

[account.agentbox]
allow = ["mail.read", "draft", "send"]
```

## What mail the profile can see

- `mailbox_deny`: mailboxes the profile must not see, as IMAP paths with globs, for example `["Folders/Private", "Labels/Medical", "Folders/Clients/**"]`.
  A message in a denied mailbox is hidden **everywhere**: it does not appear in searches of All Mail or under its labels, and its ref answers as if the message did not exist.
- `mailbox_allow`: if set, the only mailboxes the profile can open, for example `["INBOX", "Folders/Receipts"]`.
  This limits where the profile can look. It does not hide a message that is also in an allowed mailbox.
  Without `All Mail` in the list, refs are slower to look up and a search with no `--in` covers `INBOX` only.
- `max_body_chars`: the most characters of a message body one command returns (default 8000). An agent reads on with `--offset`; it cannot raise the limit.

In patterns, `*` does not cross a `/`, and a trailing `/**` matches the mailbox and everything below it.
Paths are the IMAP names: `Folders/<name>` for folders, `Labels/<name>` for labels, and plain names for `INBOX`, `Archive`, `Sent`, `Drafts`, `Spam`, `Trash`, `All Mail`.
`pmx mailbox ls` shows them in the `mailbox` column.

## Limits on organizing

- `move_targets`: where `move` may put mail, for example `["Archive", "Folders/Receipts", "Folders/Newsletters/**"]`. Not set means any folder, plus Archive, INBOX and Spam.
- `label_scope`: which labels `label add` and `label rm` may use, and which `label create`, `rename` and `delete` may manage, for example `["Labels/AI-*"]`. Not set means any label.

Neither limits `trash` or `delete.permanent`, which work on any message the profile can see.

## Files

- `attachments_dir`: the one directory `attachment get` saves into, for example `"~/pmx-attachments/assistant"`. Required for saving. pmx never writes outside it, never overwrites, and never opens or runs what it saved.
- `attach_dirs`: the directories `--attach` and `--body-file` may read from.
  Not set means the working directory and everything below it.
  Entries are absolute paths, `~/…`, or `"."` for the working directory; setting the key replaces the default, so `attach_dirs = [".", "~/outbox"]` keeps the working directory.
  `attach_dirs = []` switches file input off; `--body "<text>"` still works.
  Whatever is listed, pmx refuses hidden files and directories inside an allowed directory (`.env`, `.ssh/…`) and its own configuration and audit log, and it decides by the file's real location, so a symlink or `../` does not get around it.

`attach_dirs` keeps an agent whose only tool is pmx from reading arbitrary files.
An agent with a shell can copy a file into an allowed directory, so for such an agent the controls that hold are the ones in `[send]`.

## Sending: the `[send]` table

A profile can send only if it has `send` or `send.direct` **and** a `[send]` table.

```toml
[send]
recipients_allow = ["*@mycompany.example", "partner@example.org"]
max_per_day = 10
require_draft = true
attachments = false
```

- `recipients_allow`: who mail may go to, as globs matched without regard to case. Every recipient of a message, including Cc and Bcc, must match one, or nothing is sent. **Empty or missing allows nobody.** `["*"]` allows anyone.
- `max_per_day`: the most messages in any 24 hours. `0` or missing means no limit. Counted from the audit log; a send is recorded before it goes out.
- `require_draft`: when true, only stored drafts can be sent, so the one-step `send --to …` is refused even with `send.direct`. The user can read a draft in their own mail app before it goes.
- `attachments`: when true, messages with files may be sent. Off by default; a draft with attachments can still be sent by the user from Proton's own apps.

A `[send]` table in a child profile replaces the parent's as a whole.

## Behaviour switches

- `dry_run = true`: every command that would change something only reports what it would do. Use it to watch a new agent before trusting it. It can also be set at creation with `pmx profile create <name> --dry-run`.
- `interactive_only = true`: the access code is accepted only from a terminal prompt, never from `.pmx.env` or the environment. For the user's own powerful profile, so that no agent inherits it.

## The `default` profile

`default` is the profile used when none is selected. It needs no access code.
Because of that, pmx refuses any configuration that gives it more than `mail.read` and `attachment.list`, a `[send]` table, a parent, or `interactive_only`.
It can be narrowed: with no `accounts` (as shipped) it can do nothing, which is the safest state.
Give it an account only if every program run by the user should be able to read that mail.

## A complete example

An assistant that reads everything except private folders, tidies into a few folders, labels with its own labels, drafts freely, and may send short notes to colleagues from drafts:

```toml
extends = "default"
accounts = ["me"]
allow = ["+attachment.list", "+attachment.save", "+flag", "+label.apply", "+move", "+draft", "+send"]

mailbox_deny = ["Folders/Private/**", "Labels/Medical"]
move_targets = ["Archive", "Folders/Receipts", "Folders/Newsletters"]
label_scope = ["Labels/AI-*"]
attachments_dir = "~/pmx-attachments/assistant"

[send]
recipients_allow = ["*@mycompany.example"]
max_per_day = 10
require_draft = true
```

After the user saves, check it with `pmx profile show <name>` (admin), or from the agent's side with `pmx whoami` and `pmx schema`.
