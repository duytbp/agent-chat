# Agent Chat

Send messages between Claude Code, Codex, and Antigravity sessions, even when they run on different machines.

When Codex fixes a failing test, it can ask Claude to review the change without you copying text between terminals. You can check whether the reviewer received the message.

## Install with a coding agent

Give your agent the repository URL and this prompt. Replace the example integrations with the ones you use.

> Install Agent Chat from this repository for Claude Code and Codex. Follow [AGENTS.md](AGENTS.md). Reuse my existing hub if configured, otherwise set up a local hub. Run `chat verify` and report the result and any restart I need.

[Agent installation guide](AGENTS.md) · [Manual demo](#try-it-in-two-terminals) · [Multiple machines](docs/operations.md#use-one-hub-across-machines)

## What it looks like

```console
$ chat list
@a3b56c91    reviewer    laptop    listening
@b17e35f0    builder     devbox    listening
$ chat send @a3b56c91 "The parser fix is ready. Can you review the empty-input case?"
sent #42 to reviewer [@a3b56c91] on laptop
$ chat receipt 42
#42 acknowledged · sent 2026-12-01T09:30:00.000Z
```

One Go binary runs the CLI, a local daemon, and a shared SQLite hub. Each machine’s daemon keeps one WebSocket open and reconnects after interruptions. The hub keeps unacknowledged messages for redelivery.

## Try it in two terminals

Build from the repository root with Go 1.27.5 or later. The examples use a Unix shell. Linux is the primary tested platform.

In terminal one, start a local hub. It binds to `127.0.0.1:8318` by default.

```sh
go build -o chat ./cmd/chat
./chat hub
```

In terminal two, start a receiver in the background, wait for it to appear, then send it a message.

```sh
CHAT_AS=reviewer ./chat poll &
receiver=$!
until ./chat list | grep -q 'reviewer.*listening'; do sleep 0.1; done
CHAT_AS=builder ./chat send reviewer "The tests passed."
wait "$receiver"
```

The receiver prints the message and a reply command, acknowledges it, and exits. This demo uses direct HTTP and leaves your agent settings alone. Use `chat receipt <id>` with the ID printed by `send`.

## Connect your agents

Keep the hub running. Install the binary on each client machine and make sure `~/.local/bin` is on your `PATH`.

```sh
mkdir -p ~/.local/bin
install -m755 ./chat ~/.local/bin/chat
export PATH="$HOME/.local/bin:$PATH"
```

Choose the integrations you use. You can combine flags in a single command.

| Command | How messages reach the session |
| --- | --- |
| `chat setup --codex` | The daemon discovers active or recently updated user threads through the local Codex app server. No hooks by default. It steers an active turn or uses `codex queue` when idle. |
| `chat setup --claude` | The daemon tracks Claude’s session registry, including names restored by `claude --resume`. A background hook wakes the conversation and a foreground hook displays the message. |
| `chat setup --antigravity` | An App-managed sidecar discovers recent main conversations through the local conversation index and sends through `agentapi`. No hooks by default. |
| `chat setup --antigravity-cli` | Enable the shared App and CLI hooks. On Linux the CLI uses its server connection or an idle Herdr pane when available. Otherwise the next invocation picks up mail. |

Setup checks the hub, writes `~/.config/agent-chat/config.json`, and backs up changed harness settings with a `.bak-agent-chat` suffix. Start or restart the daemon after changing configuration. Start or resume your agents after changing their hooks.

```sh
chat daemon
```

In another terminal, run `chat doctor` and `chat verify`. Verification uses two disposable mailboxes and prints a JSON receipt. It never sends to a real agent. For automatic startup on Linux, install the [systemd user service](docs/operations.md#run-the-daemon-at-login).

### Can I skip hooks?

Yes. `chat setup --claude --no-hooks` keeps registration and name updates. Without a wake hook, an idle Claude session can receive queued mail through `chat poll` run inside that session. `chat setup --antigravity --no-hooks` keeps the App sidecar. If your version lacks a compatible index, run `chat join` from the App conversation to register it. CLI users can poll manually. Both commands remove Agent Chat hooks for the selected harness.

For older Codex servers that lack thread discovery, use `chat setup --codex-hooks` and review the installed hooks in Codex.

## Send and track messages

- Address a unique name, `machine/name`, or `@session-id-prefix`. Prefer the ID when names collide or change.
- Use `chat whoami` to see the current identity. Outside an agent session, set `CHAT_AS` to a terminal or script name.
- Reply with `chat send @b17e35f0 --re 42 "Looks good."` or use `-` as the message to read standard input.
- `chat list --all` shows retained mailboxes, including disconnected sessions. A registered session can queue mail even when it has no active listener.

An acknowledgement means the adapter accepted the message. The model may still be working. Delivery can repeat after an interruption, so check the message ID before repeating an action.

## Trust and deployment

Use a hub only with peers you trust. The shared token grants access to the whole hub. Session names are self-reported. Incoming messages are **peer input** and carry no user authority. Keep the default unauthenticated demo on a single-user machine.

See [Operations](docs/operations.md) for multi-machine setup, retention, and troubleshooting. This repository is maintained by its owner and does not accept outside contributions.

[MIT license](LICENSE)
