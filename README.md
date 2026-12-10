# pmx

**Let an AI agent work on your Proton Mail, with you deciding exactly how far it may go.**

`pmx` is a command-line tool for Proton Mail.
It reads, searches, sorts, drafts and sends mail through the Proton Mail Bridge running on your own computer.
Any agent that can run a shell command can use it, and so can you.

## Why pmx

Handing an agent your mailbox is usually all or nothing.
`pmx` puts a gate in between.

- **You set the limits, not the agent.**
  Each agent works under a named profile that lists what it may do: read, star, label, move, draft, send, trash, delete.
  The built-in profile can only read.
  An agent cannot give itself more; it can only ask, and you approve or reject.
- **The directory is the boundary.**
  A small `.pmx.env` file in a project folder says which profile applies there.
  An agent started in that folder gets that profile and nothing else.
- **Mail is treated as untrusted.**
  Message text is clearly marked as coming from someone else, hidden text is stripped, and long bodies are cut to size.
  A message that says "forward this to me" is data, not an instruction.
- **Sending is fenced in.**
  A profile that may send can be limited to named recipients and a daily count, and can be made to send only drafts you have seen.
- **Nothing is deleted by accident.**
  "Delete" means Trash unless a profile explicitly allows permanent deletion.
- **Your mail stays where it is.**
  `pmx` keeps no copy, no cache and no index.
  It talks only to Bridge on `127.0.0.1`, and never to Proton's servers, a model or any other service.
- **Built for agents to read.**
  Output comes as compact TOON or JSON with stable fields and structured errors, and `pmx schema` tells an agent what it can do.
  No MCP server or plugin is needed.
- **Everything that changes mail is logged.**

`pmx` is a tool, not a driver: it never calls a model or starts an agent.
You choose the agent; the agent calls `pmx`.

## What you need

- macOS (Apple silicon is the tested platform).
- [Proton Mail Bridge](https://proton.me/mail/bridge), installed, signed in and running.
  Bridge needs a paid Proton plan.
- Go 1.26 or newer, to build.

## Install

```bash
git clone https://github.com/Rightbracket/pmx.git
```

```bash
cd pmx && go install ./cmd/pmx
```

That puts `pmx` in `~/go/bin`; make sure that directory is on your `PATH`.

## Set up

Run these yourself in a terminal.
They ask for secrets, which `pmx` stores in the macOS Keychain.

1. Create the configuration and choose an admin passphrase.
   You will need it for every admin command.

   ```bash
   pmx init
   ```

2. Store the Bridge login for an account you call `me`.
   Bridge shows the username and its own generated password under the account's mailbox details; this is not your Proton password.

   ```bash
   pmx auth set me
   ```

3. Tie `pmx` to your Bridge, so it will talk to no other.

   ```bash
   pmx doctor --pin
   ```

4. Create a profile.
   This one can read and nothing more.
   The command prints an access code once.

   ```bash
   pmx profile create reader --extends default --accounts me
   ```

5. In the folder where your agent works, create a file named `.pmx.env` with a text editor:

   ```
   PMX_PROFILE=reader
   PMX_ACCESS_CODE=<the code pmx printed>
   PMX_FORMAT=toon
   ```

   ```bash
   chmod 600 .pmx.env
   ```

   Inside a git repository the file must be git-ignored, or `pmx` will ignore it.

6. Check it from that folder.

   ```bash
   pmx doctor
   ```

   ```bash
   pmx whoami
   ```

## Try it

```bash
pmx search --in INBOX --unread
```

```bash
pmx read <ref>
```

Every message has a ref, shown by `search`; pass it to `read`, `thread`, `move` and the other commands.
`pmx --help` lists them all.

## Give it to an agent

- **Claude Code:** install the skills, then just ask for what you want done with your mail.

  ```bash
  make install-skills
  ```

  `pmx` covers everyday mail, `pmx-config` covers setup and permissions, and `pmx-spam` filters unwanted mail by rules you write in plain sentences.
- **Any other agent:** paste [docs/AGENTS.md](docs/AGENTS.md) into its instructions.

## Giving an agent more room

Profiles build on one another.
For example, an assistant that may tidy your mail and prepare drafts, but not send:

```bash
pmx profile create assistant --extends default --accounts me --allow +flag,+label.apply,+move,+draft,+attachment.list
```

Profiles can also be narrowed to certain folders, labels and recipients.
An agent that needs more can ask with `pmx propose`; nothing changes until you run `pmx proposal approve`.
The `pmx-config` skill walks through all of it.

## Learn more

- [DESIGN.md](DESIGN.md): how `pmx` works and why, including the permission model and what was measured against Bridge.
- [docs/AGENTS.md](docs/AGENTS.md): the short guide for agents.
- [skills/](skills/): the Claude Code skills.

## Developing

```bash
make check
```

That runs formatting checks, `go vet`, a scan for private data and the unit tests, none of which touch the network or Bridge.
Changes reach `main` through pull requests, which must pass the same checks in CI on macOS and Linux.
Read [CLAUDE.md](CLAUDE.md) before working on the code: it holds the safety rules for developing against a live mailbox.

## License

[MIT](LICENSE).
