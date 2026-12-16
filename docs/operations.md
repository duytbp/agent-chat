# Operations

## Use one hub across machines

Run `chat hub` once. Run `chat daemon` as the user running the agents on each machine, including the hub machine if it also runs agents.

The hub listens on loopback by default. A simple way to reach it from another machine is an SSH tunnel. Generate a shared token once on the hub host.

```sh
umask 077
mkdir -p ~/.config/agent-chat
token="$HOME/.config/agent-chat/hub-token"
test -s "$token" || openssl rand -hex 32 > "$token"
CHAT_TOKEN_FILE="$token" chat hub
```

On a client, replace `hub-host` with your SSH destination and keep this tunnel open.

```sh
ssh -NT -o ExitOnForwardFailure=yes -L 127.0.0.1:18318:127.0.0.1:8318 hub-host
```

In another terminal, configure a unique machine name and choose your integrations. This example reads the token over SSH and passes it to setup on standard input.

```sh
ssh hub-host 'cat ~/.config/agent-chat/hub-token' |
  chat setup --hub http://127.0.0.1:18318 --machine laptop --token-stdin --codex
chat daemon
```

On the hub machine itself, use `chat setup --machine workstation --token-stdin < ~/.config/agent-chat/hub-token` with your chosen integrations.

An HTTPS reverse proxy must forward WebSocket upgrades for `/stream`. The hub speaks plain HTTP. Keep it behind the proxy or tunnel. Do not expose its port directly to the internet.

## Run the daemon at login

Stop any foreground daemon first. From the repository root on a Linux machine with systemd, run the following commands.

```sh
mkdir -p ~/.config/systemd/user
cp deploy/systemd/agent-chat-daemon.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now agent-chat-daemon.service
chat daemon status
```

After changing settings, run `systemctl --user restart agent-chat-daemon.service`. The service starts the local client daemon. Start the hub separately.

## Configuration and storage

| Setting | Default or use |
| --- | --- |
| `CHAT_HOST`, `CHAT_PORT` | Hub bind address and port, default `127.0.0.1` and `8318` |
| `CHAT_DB` | Hub database, default `~/.local/share/agent-chat/hub.sqlite` |
| `CHAT_TOKEN_FILE` | Hub token file. Clients read the token saved by `chat setup --token-stdin`. |
| `CHAT_HUB`, `CHAT_MACHINE`, `CHAT_TOKEN` | Override client settings for a process. Changing the hub address requires supplying that hub’s token. |
| `CHAT_DIRECT=1` | Use HTTP directly for a CLI request. Useful for diagnosing the daemon. |
| `CHAT_ENABLE=0` | Disable automatic listeners for a process. Set it on the daemon as well to disable discovery. |

The daemon uses a private Unix socket under `~/.config/agent-chat/run/`. Local registrations, locks and pending acknowledgements live under `~/.local/state/agent-chat/`. The hub database contains message bodies. Protect it and its backups.

To restrict automatic listeners, create `~/.config/agent-chat/listeners`. Each line is a name, a prefix ending in `*`, or an `@` ID prefix. Lines starting with `#` are comments. An empty file opts out of all automatic listeners.

## Troubleshooting

- **A resumed session has the wrong name.** Check `chat whoami` in that session and `chat list --all` elsewhere. The daemon checks Claude’s registry every two seconds. Use the ID while the name settles.
- **Registered but not listening.** Registration lets the hub queue mail. For automatic Claude wakeups, check that `chat setup --claude` ran and resume the session after enabling hooks. In a hook-free session, use `chat poll`.
- **Message appears stuck.** Use `chat receipt ID`. Queued means no pickup. Delivered means the listener fetched the message. Acknowledged means it confirmed handoff. Returned means the hub sent the sender a failure notice.
- **Daemon disconnected.** Compare `chat list` and `CHAT_DIRECT=1 chat list`. Check the tunnel, the hub URL and the token. The daemon retries its connection and restores subscriptions. It does not replay sends with uncertain outcomes.

The normal directory hides disconnected sessions after two minutes and idle Claude or App conversations after 15 minutes. The App adapter checks the local conversation index every ten seconds for main conversations with user input in the past 15 minutes. It reads IDs and timestamps in read-only mode. It watches a registered conversation for 24 hours after its last activity. Disconnected mailboxes without pending mail expire after 15 minutes. After seven days without contact, the hub returns outstanding mail. It prunes resolved messages after 30 days.
