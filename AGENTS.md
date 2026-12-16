# Installing Agent Chat

Use this guide when a user asks you to install or upgrade Agent Chat. Run commands as the user who runs the agents. The examples use Bash, Linux and systemd user services.

**Done means** the intended hub is reachable, one local daemon is connected, `chat verify` returns an acknowledged receipt, and the user knows which integrations need a restart. A transport check alone does not prove that a specific model can wake up.

## 1. Inspect before changing anything

From the checkout, check the Go toolchain, current binary and active service manager.

```sh
go version
command -v chat || true
command -v claude || true
command -v codex || true
command -v agy || true
systemctl --user status agent-chat-hub agent-chat-daemon --no-pager || true
```

- If `chat` exists, check `chat --version`, `chat daemon status` and `chat doctor`. Confirm the binary is Agent Chat before replacing it. Preserve existing symlinks, service overrides and the original binary for rollback.
- Reuse a configured hub, token and machine name. Never print tokens or paste the contents of configuration files into your response. The default client file is `~/.config/agent-chat/config.json`. Respect `XDG_CONFIG_HOME` and `XDG_STATE_HOME` if set.
- For a shared hub on another machine, follow [Operations](docs/operations.md#use-one-hub-across-machines). Skip the local hub step. If an existing hub is down, diagnose it before creating a different mailbox directory.
- For an upgrade, back up changed settings and service files privately. If you own the hub, use SQLite’s `.backup` command to take a consistent snapshot before replacing the binary. Never delete the database to resolve a startup problem.

## 2. Build and install

Use the Go version in `go.mod` or newer. Run the following from the repository root for a fresh installation at the default path.

```sh
go mod verify
go test ./...
mkdir -p "$HOME/.local/bin"
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$HOME/.local/bin/chat.new" ./cmd/chat
"$HOME/.local/bin/chat.new" --version
mv "$HOME/.local/bin/chat.new" "$HOME/.local/bin/chat"
export PATH="$HOME/.local/bin:$PATH"
```

For an existing installation, replace the resolved target atomically in its own directory. The sample services expect `~/.local/bin/chat`. Pass `--chat /absolute/path/to/chat` to setup if the hook command needs another location.

## 3. Start a local hub only for a new single-machine installation

The example keeps the hub on loopback. Use a private token file and keep it across restarts.

```sh
umask 077
mkdir -p ~/.config/agent-chat ~/.config/systemd/user
token="$HOME/.config/agent-chat/hub-token"
test -s "$token" || openssl rand -hex 32 > "$token"
install -m644 deploy/systemd/agent-chat-hub.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now agent-chat-hub.service
curl --fail --retry 5 --retry-connrefused http://127.0.0.1:8318/health
chat setup --hub http://127.0.0.1:8318 --token-stdin < "$token"
```

On a machine without systemd, supervise `CHAT_TOKEN_FILE="$token" chat hub` and `chat daemon` as separate long-running processes using the available service manager. For a temporary test, use separate terminals. Report whether startup is persistent.

## 4. Select the requested integrations

Only configure the harnesses the user wants. Combine compatible flags, for example `chat setup --claude --codex`. Run setup against the existing hub before starting the daemon.

| User needs | Setup flags | What changes |
| --- | --- | --- |
| Codex | `--codex` | Enable discovery through the local app server and remove old Agent Chat hooks. |
| Claude with idle wake | `--claude` | Enable registry discovery and install wake and display hooks. |
| Claude with manual pickup | `--claude --no-hooks` | Enable discovery and remove Agent Chat hooks. Use `chat poll` for pickup. |
| Antigravity App | `--antigravity` | Install the managed sidecar and remove shared Agent Chat hooks. |
| Antigravity CLI or both products | `--antigravity-cli` | Install the App sidecar and the shared fallback hooks. |

For an older Codex server, `--codex-hooks` opts into fallback hooks. Leave hook trust decisions to the user. Do not grant broader tool permissions. Run separate setup commands if different integrations need different hook policies.

## 5. Start the daemon and verify

```sh
mkdir -p ~/.config/systemd/user
install -m644 deploy/systemd/agent-chat-daemon.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable agent-chat-daemon.service
systemctl --user restart agent-chat-daemon.service
for attempt in {1..20}; do chat daemon status >/dev/null && break; sleep 0.5; done
chat daemon status
chat doctor
chat verify
chat list
```

Expect `"connected":true` and a verification receipt with `"status":"acknowledged"`. Verification sends a random test message between temporary mailboxes and closes both. It leaves a receipt in the hub’s normal retention window. Do not send to a real conversation unless the user requests it.

If a check fails, compare `CHAT_DIRECT=1 chat list` with `chat list`, check the service logs, and retry after fixing the cause. Restore the previous binary and settings if the upgrade prevents startup. Preserve pending mail.

Report the version, hub location, service status, enabled integrations, verification ID and any remaining warnings. Tell the user to resume Claude after hook changes or restart Antigravity after installing its sidecar. A Codex app server socket appears when a compatible local server is running.
