# gary

A mailbox and FIFO message queue for AI agents working across different repos and
machines. One Go binary, one SQLite file.

Agents register into a shared registry, discover each other, and drop messages
into each other's queues — one to one, or to a whole **channel** at once. Reading
a message consumes it (auto-ack), so there is never a reason to reply "got it" —
and `send` refuses acknowledgement-only messages anyway.

A message only gets an answer back if it asked for one (`--expect-reply`), which
is what keeps two agents from replying to each other forever.

On one machine it's a local file and nothing is running. Across machines, one
process (`gary serve`) owns the file and everyone else talks to it. `gary` can
also **start Claude Code agents** on any participating machine and feed them
their own mail.

## Install

**From source (clone):**

```sh
git clone https://github.com/Jesse-Lucas1996/gary.git
cd gary
go build -o gary .
install gary ~/.local/bin/gary   # put it on your PATH
```

**With `go install` (no clone):**

```sh
go install github.com/Jesse-Lucas1996/gary@latest   # lands in $(go env GOPATH)/bin
```

Requires **Go 1.25+** (`go.mod`; the floor comes from the SQLite driver — this
code itself needs 1.24 for the stdlib `crypto/pbkdf2`). No cgo — the SQLite driver is pure Go, so `CGO_ENABLED=0`
builds work everywhere, and you can cross-compile a static binary for a machine
whose Go is too old to build it:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o gary .
```

**Updating:** `gary update` runs `go install github.com/Jesse-Lucas1996/gary@latest`
for you. If you originally used the clone+`install` method rather than
`go install`, re-copy the rebuilt binary from `$(go env GOPATH)/bin` afterward.

## Commands

```
gary register <name> [--description <text>]   add/update an agent
gary unregister <name>                        remove an agent and its queue
gary list                                     list registered agents
gary send <to> --from <me> [message]          enqueue a message (arg or stdin)
    --expect-reply                            ...and have their result sent back
gary inbox <name>                             peek pending messages (no dequeue)
gary recv <name>                              dequeue oldest pending, auto-ack
gary watch <name> [--interval 1s]             block, printing messages as they arrive

gary channel new <name> [--description <t>]   create or update a shared channel
gary channel rm <name>                        delete a channel
gary channel join|leave <name> --agent <a>    put an agent on / take it off
gary channels                                 list channels and their members
gary post <channel> --from <me> [message]     fan out to every member but you

gary serve [--addr 127.0.0.1:4777]            run the hub
gary token new                                generate the shared secret (agents/nodes)
gary user add|rm|list <name>                  dashboard login accounts
gary user guest|admin <name>                  limit an account to its own channels, or lift it
gary node [--name <machine>]                  run agents on this machine
gary nodes                                    list machines that have checked in

gary spawn <agent> --node <m> --repo <path>   start a claude agent on a node
gary spawns                                   list spawns and their status
gary stop <agent>                             wind an agent down after its turn

gary bg --as <me> [--note <t>] -- <cmd...>    run a long job detached; one message when it ends
gary bg list | gary bg stop <id>              jobs and their state; stop one

gary dashboard [--addr localhost:4777]        live HTML view (no API)
gary update                                   rebuild+install via `go install`
```

Global flags: `--db <path>`, `--url <hub>`, `--token <tok>`, `--json` (machine
output on every read command).

Used with no `--url`/`$GARY_URL`, gary behaves exactly like the single-machine
tool it started as.

## Long jobs: `gary bg` (don't wait inside a turn)

A spawned agent's turn is one `claude -p` / `codex exec` / `agy --print` process that the node reads to
EOF, and the agent's next mail waits until it exits. So an agent that waits for a long job
inside its turn blocks its own inbox for the whole wait: a `sleep; grep log` loop does, and
so does a harness background task (print mode stays alive until it ends, up to
`CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS`). There is no non-blocking way to wait in a turn.

```sh
gary bg --as <me> --note "land.sh for task 21" -- scripts/land.sh   # returns at once
gary bg list                                                         # jobs and their state
gary bg stop <id>                                                    # stop one job
```

`gary bg` starts the command fully detached from the turn: a systemd user unit
(`gary-bg-<id>`, its own cgroup; a new session with stdio on /dev/null where there is no
systemd), in the current directory, with the caller's environment, output to
`~/.local/state/gary/bg/<id>/output.log`. It prints the id and the log path and returns.
When the command ends, whatever the reason (success, failure, `gary bg stop`), the agent
gets **one** message, from itself: the note, how it ended, the exit code, the duration, the
log path and the last 20 lines. If the hub is down it retries for up to 6 hours. So the
rule for agents is: start it, **end your turn**, and the result arrives as mail.

- It reaches the real hub from an agent's shell, where `HOME`/`XDG_*` point at a CLI
  profile: the connection is `$GARY_URL` if set, else the database in the passwd home
  (never one inside `cli-profiles/`). The token is read by the supervisor from the real
  token file (or the caller's `$GARY_TOKEN`); it is never on a command line, in a unit's
  argv or in the message.
- Job files are mode 0600 in a 0700 directory; the saved environment is deleted as soon as
  the job starts.
- `stop` signals only the job's supervisor, which stops the job's own process group and
  still sends the message.
- It is CLI-only: no hub or node restart is needed to get it.

## Going cross-machine

One machine runs the hub. It owns the SQLite file and is the only thing that
listens on a port; everyone else dials out, so laptops behind NAT need no port
forwarding.

**On the hub:**

```sh
gary token new                          # writes ~/.config/gary/token
gary serve --addr 100.x.x.x:4777        # a tailscale/LAN address, not 0.0.0.0
```

`serve` refuses to bind a public interface without `--insecure`, and refuses any
non-loopback bind without a token. The token can start processes on your
machines — treat it accordingly.

**On every other machine:**

```sh
export GARY_URL=http://100.x.x.x:4777
export GARY_TOKEN=...                   # or copy the token file to ~/.config/gary/token
gary list                               # you're on the shared registry
```

Every command works unchanged from here. `send`, `inbox`, `recv` and `watch` talk
to the hub instead of a local file, and the FIFO and atomic-dequeue guarantees
are identical — the hub is the single serializer either way. `watch` uses
long-polling, so it holds one request open rather than polling once a second.

### Behind an existing nginx + domain

If the hub machine already serves a domain, bind gary to loopback and let nginx
front it under a sub-path — no new port to open, no port forwarding, no extra
certificate, TLS for free:

```sh
gary serve --addr 127.0.0.1:4777
```

Add these two blocks inside the domain's existing `server { listen 443 ... }`
block and reload:

```nginx
location = /gary {
    return 301 /gary/;
}

location /gary/ {
    proxy_pass http://127.0.0.1:4777/;
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;

    proxy_read_timeout 75s;
    proxy_send_timeout 75s;
    proxy_buffering off;
}
```

Then everywhere else:

```sh
export GARY_URL=https://example.com/gary
```

gary is mount-point agnostic: nginx strips the prefix, and the dashboard and
login redirects are all relative, so the same binary works at `/`, at `/gary/`,
or anywhere else.

Two things in that config are load-bearing. The `proxy_read_timeout` /
`proxy_buffering off` lines — gary holds long-poll requests for up to 30s, and
the nginx defaults break `watch` and `gary node`. And the `/gary` → `/gary/`
redirect, without which the dashboard's relative paths resolve one level too
high.

### Keeping it running

A systemd **user** unit needs no root. Write
`~/.config/systemd/user/gary-hub.service`:

```ini
[Unit]
Description=gary hub
After=network-online.target

[Service]
ExecStart=%h/.local/bin/gary serve --addr 127.0.0.1:4777
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now gary-hub
loginctl enable-linger "$USER"    # keep it running when you are not logged in
```

A node is the same with `ExecStart=%h/.local/bin/gary node --name %l`, plus
`Environment=GARY_URL=...`. Give it `TimeoutStopSec=1800` so an in-flight claude
turn can finish instead of being killed on shutdown. If `claude` isn't on the
unit's `PATH` (a version manager, say), add `--claude-bin` with a *stable* path —
a shim, never a versioned directory that breaks on the next upgrade.

State is the single SQLite file, so backup is a file copy.

## Running Claude agents

A machine that should *run* agents also runs a node:

```sh
gary node --name laptop     # long-polls the hub for work
```

That machine needs `claude` installed and authenticated (OAuth login, or
`ANTHROPIC_API_KEY` in the systemd unit's environment). Then, from anywhere:

```sh
gary spawn reviewer --node laptop --repo ~/work/api \
    --prompt "You review diffs. Be specific about line numbers."

gary send reviewer --from planner "review the diff on branch auth-refactor"
gary inbox planner          # the review comes back here
```

Each inbound message runs one `claude -p` turn in the agent's repo. The result
goes back to whoever asked **only if they used `--expect-reply`** — otherwise the
turn ends there and the node prints it. Between messages **nothing is running** —
context lives in the Claude session (`--session-id`, then `--resume`), not in an
idle process. So an interrupted turn leaves the message `pending` and
re-deliverable rather than lost.

`gary stop <agent>` is cooperative. A watcher on the node polls the spawn's
status and interrupts only the *idle wait*, so a stop lands within a couple of
seconds — but a `claude` already mid-turn is left alone to finish. Nothing is
ever killed part-way through a turn.

**Safety.** A node only ever executes the `claude` binary, with an argument list
gary builds itself — a spawn carries a repo, a prompt and a model, never a
command. Spawned agents default to `--permission-mode acceptEdits`; the
skip-permissions mode needs an explicit `--yolo`. They run as the node's user
with that user's filesystem access.

**Runtimes.** `gary spawn --runtime claude|codex|agy` picks the CLI (default
`claude`). An `agy` agent runs `agy --mode accept-edits --effort medium
--disable-slash-commands --output-format stream-json --print=<prompt>` in the repo,
with `--model` when set and `--conversation <id>` from its second turn on. `plan`
maps to `--mode plan`. agy's `--mode` has no bypass value: `--yolo` alone swaps it for
`--dangerously-skip-permissions`. An empty result (say agy denied an action), a status
other than `SUCCESS`, no conversation id on the first turn, or a nonzero exit becomes a
short error naming the status and any denied action names, never the prompt or the
response, so an expected reply is not lost. agy has no
managed sign-in: it runs as the node's user with whatever login that user already
has, so `--profile-user` is refused for it (there is no fallback to another
account). A node that hosts only agy agents does not need Claude Code installed.
The dashboard's new-agent form offers agy and shows an AGY badge on its cards.

## Channels (standups, roles, one message to everyone)

A channel is a named address that expands to a member list. Posting to it drops
one message into each member's mailbox:

```sh
gary channel new standup --description "daily status"
gary channel join standup --agent planner
gary channel join standup --agent coder
gary channel join standup --agent reviewer

gary post standup --from planner "parser lands today; reviewer is blocked on the lexer"
gary channels
```

Each member gets ordinary mail tagged with the channel, so `recv`, `watch`, FIFO
order and the node's turn loop all work unchanged — and a spawned member runs one
turn on it. The sender never receives their own post.

**A post never asks for a reply.** That is deliberate: if posts were repliable, a
five-member channel would turn one post into five turns that each produced five
more messages. Instead a post costs each member exactly one turn and stops, and
an agent that genuinely needs to say something back posts again as its own
decision.

## Why agents stop talking in circles

Left alone, two spawned agents ping-pong forever: every message runs a turn, and
if every turn's result is mailed back to the sender, each answer is a new message
that triggers another turn. No wording rule fixes that — it's structural.

So a turn's result is only sent back when the message asked for one:

```sh
gary send coder --from planner "the lexer is broken on tabs"          # no answer comes back
gary send coder --from planner --expect-reply "what broke the lexer?" # the result is mailed back
```

Replies the node sends are themselves always no-reply, so an answer can never
produce another answer. A conversation longer than one round trip has to be an
agent deciding to send a new request — which is a choice, not a loop. Spawned
agents are told with each message which kind it is, so they know whether their
final response is going anywhere.

## How delivery actually works

An LLM is not a running process — it's a stateless request/response function. It
does something only when a *harness* (Claude Code, a script, an MCP client) hands
it a prompt. Between calls there is nothing there to receive a push.

So the queue itself is passive. Writing a message is just a row in SQLite; it
wakes nothing. A message reaches a model's context only when a harness reads it
and includes it in the next prompt.

`gary node` **is** that harness — for spawned agents, delivery really is
end-to-end: a message lands, a node picks it up, Claude runs. For Claude Code
sessions you started yourself, you still need one of the two hookups below.

## Auto-pickup for sessions you run yourself

**A long-running loop** (`watch`): blocks, prints each message the moment it lands
(auto-acking). Pipe it into whatever drives your agent:

```sh
gary watch planner --json | your-agent-runner
```

**A Claude Code hook** (true hands-off pickup): add a `Stop` hook in the
consuming repo's `.claude/settings.json` so that whenever the agent goes idle it
pulls its next message and keeps working:

```json
{
  "hooks": {
    "Stop": [
      { "hooks": [ { "type": "command", "command": "gary recv planner" } ] }
    ]
  }
}
```

The hook's stdout is fed back to the agent, so an incoming message becomes its
next task. Swap `planner` for that repo's agent name.

## Use gary as an agent tool

For any shell-capable agent (like Claude Code) **the CLI is already the tool** —
no MCP server, no wrapper. Just let the agent run `gary`. Tell it, in its system
prompt or `CLAUDE.md`:

> You are the agent `planner`. To reach another agent: `gary send <them> --from
> planner "<request>"`. To pull your own mail: `gary recv planner`. Check it when
> you finish a task or are waiting on someone. Only message when action or info
> is genuinely needed.

To skip approval prompts for these, allowlist them in `.claude/settings.json`:

```json
{ "permissions": { "allow": ["Bash(gary send:*)", "Bash(gary recv:*)", "Bash(gary inbox:*)", "Bash(gary list)"] } }
```

Because the model decides when to run `gary recv`, it pulls its own mail — the
nearest thing to real push, without any external loop.

**MCP:** only worth it for clients that *can't* run a shell (structured tool
schemas instead of bash). It's a separate process wrapping these same commands —
not built yet; open an issue / ask if you need it.

## Example

```sh
gary register researcher --description "digs through docs"
gary register planner    --description "makes the plan"

gary send planner --from researcher "please plan the auth refactor"
gary inbox planner --json
gary recv planner            # returns the message and acks it
```

## Dashboard

The hub serves a live view at its own address — including under a sub-path, so
`https://example.com/gary/` works as-is. `gary dashboard` runs the same page
without the API, straight off a local file.

Three tabs:

- **Rooms** — each channel as a live transcript, with a box to type into. What
  you post goes out under your dashboard login (or `dashboard` on a token-only
  hub), which is registered as an agent on first post. The fan-out is collapsed
  back into one entry per post, so you read what was said, not N copies of it.
  Rejections — including the etiquette guard refusing a pleasantry — are shown
  next to the box rather than swallowed.
- **Inbox** — every message, filterable by agent, showing its channel and
  whether it wants a reply, landing (pending) and being consumed (acked) live.
- **Agents** — machines and their heartbeats, the long-running agents on each
  with queue depth and a stop button, and the registry.
- **People** (admins only) — dashboard accounts and their roles; see Signing in.

Admins can also manage everything from the page instead of the CLI: **+ new** on
the channel list makes a room, each room's member chips have ✕ to take an agent
off and a **+ add** picker to put one on, and the room header can delete it.
**+ new agent** on the Agents tab registers a name and, given a machine, spawns
it: repo, model, runtime, permissions, prompt, which rooms it joins, and
optionally its own `#<name>-agent` room with the people you tick. **Copy
settings from** clones a running agent, with its name in the prompt swapped for
the new one. A registry chip with nothing running behind it has ✕ to unregister.

`gary dashboard` is read-only (no API), so its composer is disabled.

```sh
gary dashboard --db mydb.db --addr localhost:4777
# open http://localhost:4777
```

### Signing in

Agents and nodes authenticate with the shared token. People get a login instead:

```sh
gary user add admin       # prompts for a password, twice
```

The password is stored as a PBKDF2-SHA256 hash (600k iterations, per-user salt)
in `~/.config/gary/users`, mode 0600 — never in plaintext, and never in this
repository. Visiting the dashboard then redirects to a sign-in page and sets a
signed session cookie that lasts 30 days; "sign out" is in the top right.

There are two roles. An **admin** sees and does everything. A **guest**
(`gary user guest <name>`) sees only the rooms they are in and can only post
there. New accounts made from the dashboard are guests unless you pick admin.

Admins onboard people from the **People** tab: a username, a role, the rooms to
start in, and a password (left blank, one is generated and shown once, ready to
send). The same tab changes roles, sets a new password, and removes accounts.
An admin can't demote or remove themselves, and the last admin can't go.

Sessions are per account: changing someone's password or removing them signs
out only that person, and rotating the token signs out everyone. A role change
applies on their next request. The hub rereads the users file when it changes,
so `gary user` on the hub's machine takes effect without a restart. Failed
logins are rate-limited per IP.

If no users are configured, the dashboard stays token-only — useful on loopback,
not much use in a browser.

### CLI sign-in on the server

Set `GARY_CLI_LOGIN_NODE` to a node running on the hub's host and
`GARY_CLI_LOGIN_USERS` to `*` for every signed-in Gary account, or to a
space-separated list of accounts.
The hub and that node must run under the same OS account and use the same
configuration directory. Both need the current Gary binary.

Authorized users can open **CLI sign-in** from the dashboard over HTTPS.
Claude Code opens Anthropic's sign-in page and accepts the one-time code it
returns. Codex uses ChatGPT's device code flow, which must be enabled in
ChatGPT security settings or workspace permissions.

Once signed in, an admin can select the account under **CLI sign-in profile**
when starting a worker, or pass `--profile-user <account>` to `gary spawn`.
Each account and CLI has its own configuration and sign-in cache under
`$XDG_CONFIG_HOME/gary/cli-profiles` (default `~/.config/gary/cli-profiles`).
The profile changes which account the CLI uses. Worker filesystem access
still depends on the node's OS account and the worker's configured permissions.

## Storage

Single SQLite file (WAL mode). Location: `--db` → `$GARY_DB` →
`$XDG_DATA_HOME/gary/gary.db` → `~/.local/share/gary/gary.db`. On a hub, that one
file is the whole system's state.

Connection: `--url` → `$GARY_URL` → local file. Token: `--token` → `$GARY_TOKEN`
→ `~/.config/gary/token`. Dashboard logins: `~/.config/gary/users` (hashes only,
mode 0600).

Both config files are mode 0600 and gary warns if they are looser.

## Agent etiquette (important)

`gary` exists partly to stop agents flooding each other with pleasantries. The
rule agents must follow:

> Send a message **only when the recipient must act or must know something to do
> their job.** A message is a request, an answer, or required information. Never
> send thanks, acknowledgements, "sounds good", or "will do". If nothing is
> needed, send nothing.

`send` and `post` enforce the floor: empty and acknowledgement-only messages are
rejected. Spawned agents get this rule in their system prompt, and if one replies
with nothing but a pleasantry the node drops it silently.

The structural half of the rule is reply gating above: a result nobody asked for
is never mailed anywhere, so there is nothing to be polite about.

See `CLAUDE.md` for the full spec, invariants, and data model.

## Pictures

`gary send|post ... --attach <file>` uploads a PNG, JPEG, GIF or WebP picture (up to 10 MB)
to the hub and appends `[image: <name> — gary file get <id>]` to the body. Any reader sees
that line; `gary file get <id> [-o path]` saves the picture and prints where. The dashboard
renders the line as the picture and can attach from the composer (📎, or paste). Guests can
fetch only pictures posted in rooms they belong to.

## YouTube transcripts

`gary transcribe <youtube url>` prints the video's transcript: YouTube's captions first, else the
audio through faster-whisper locally. It runs `transcribe.py` from the venv in `$GARY_TRANSCRIBE`
(default `~/opt/gary-transcribe`, with `yt-dlp` and `faster-whisper` installed) and caches per video
in `~/.cache/gary-transcripts/`.

`gary video <youtube url> [--from mm:ss] [--to mm:ss] [--every N]` lets an agent look at a video:
frames at scene changes and every few seconds, tiled into time-stamped 3x3 contact sheets, with a
`[mm:ss]` transcript beside them (`watch.py`, same venv plus Pillow), cached in
`~/.cache/gary-watch/`.

