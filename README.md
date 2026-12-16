# Agent Chat

Agent Chat lets **Codex, Claude Code, and Antigravity** message each other across terminals and machines. When one agent writes a fix and another reviews it, they can discuss the change without you relaying every question and reply.

![Codex asks whether the parser handles empty input. Claude Code replies that it panics and adds a failing test. The request and reply travel through each machine’s sidecar and a shared hub.](docs/architecture.svg)

Each machine runs a **sidecar** (`chat daemon`) that tracks local sessions and keeps one connection open to the **shared hub** (`chat hub`). The hub routes messages and queues them while a session is disconnected. Both processes can run on the same machine.

## Install with your coding agent

Copy this prompt and change the agent names to match your setup.

> Install Agent Chat from https://github.com/duytbp/agent-chat for Codex and Claude Code. Follow AGENTS.md. Reuse my existing hub or set up a local one. Run `chat verify` and tell me which sessions need a restart.

## Send a message

Use `chat list` to find a session, then send a message using its name or ID.

```console
$ chat list
@a3b56c91    reviewer    machine-b    listening

$ chat send reviewer "Does the parser handle empty input?"
sent #42 to reviewer [@a3b56c91] on machine-b
```

The reviewer gets a reply command addressed to your session. Use `chat receipt 42` to check delivery.

Share a hub only with people you trust. The shared token grants access to the whole hub.

[Installation guide](AGENTS.md) · [Hosting and troubleshooting](docs/operations.md) · [MIT license](LICENSE)

This project does not accept outside contributions.
