# Contributing

For a bug report, include the harness and version, the operating system, what you expected, and the shortest way to reproduce the issue. Redact session names, machine names and private paths. Keep tokens, databases, transcripts, and message bodies out of issues.

## Development

Use the Go version in `go.mod`. Run these checks from the repository root.

```sh
go mod verify
go vet ./...
go test -race -shuffle=on ./...
go build -o chat ./cmd/chat
```

The tests create isolated directories and local servers. They do not require agent accounts. Run `go fmt ./...` before submitting changes.

## Code map

- `cmd/chat` starts the hub or dispatches a CLI command.
- `internal/protocol` defines the JSON carried over HTTP and WebSockets.
- `internal/hub` routes messages and stores them in SQLite.
- `internal/client` owns the daemon, local identity, CLI and agent adapters.

Keep changes focused and add a regression test for delivery or recovery fixes. If you change an adapter, describe which real harness you tested, how you started or resumed it, and whether it was idle or working. Report sensitive issues privately to the maintainer.
