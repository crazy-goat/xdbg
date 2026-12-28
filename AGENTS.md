# AGENTS.md

Project commands and specifics for xdbg. The development process (issue,
worktree, review, PR, merge) is in [docs/workflow.md](docs/workflow.md), the release
process in [docs/release-workflow.md](docs/release-workflow.md).

Everything is written in English (code, comments, docs, commits, issues).

xdbg is a self-contained, Docker-aware Xdebug (DBGp) debugger that runs as an MCP
stdio server. It is a single Go module, `github.com/crazy-goat/xdbg`, with one
`main` package at the repository root.

## Layout

| Path | Content |
|---|---|
| `main.go` | CLI entry point (cobra): flags and the `mcp` command |
| `mcp.go` | MCP JSON-RPC server over stdio and the tool definitions |
| `session.go` | DBGp session: listener, commands, breakpoints, path translation, container commands |
| `engine.go` | One DBGp connection (`engineConn`): packets, transactions, reader goroutine, state, captured output |
| `dbgp.go` | DBGp XML response structs and decoding helpers |
| `httpreq.go` | HTTP request sender used by the `request` tools |
| `*_test.go` | Unit tests (package `main`, run with `go test`) |
| `example/` | Demo PHP project with Docker Compose (nginx + PHP with Xdebug) |
| `skills/xdbg/` | Agent skill that explains how to use the tools |
| `docs/` | Architecture diagrams and the example preview; process docs |
| `install.md` | Installation guide (also read by agents) |

Read `README.md` before changing tool names, flags or behaviour. They are the public interface.

## Commands

Go version: from `go.mod` (CI uses `go-version-file: go.mod`).

```bash
go build ./...                 # compile everything
bin/lint.sh                    # go vet, golangci-lint (.golangci.yml, v2, includes the gofmt check), shellcheck; check only
bin/lint.sh --fix              # golangci-lint fmt first, then the same checks
go test -race -count=1 ./...   # unit tests (*_test.go)

make build                     # builds to ~/.local/bin/xdbg
make install                   # same, see install.md
```

Run the server by hand (it speaks MCP on stdin/stdout, logs go to stderr):

```bash
go run . mcp --dbg-port 9003 --local-root "$PWD/example" --docker-root /var/www/html
```

Normally an MCP client starts it, see `README.md`.

Example stack (needs Docker):

```bash
cd example && docker compose up -d --build    # http://localhost:8888
docker compose exec -T php composer install   # once: installs vendor/ (Slim); run it while Xdebug is off
docker compose exec -T php xdebug-on          # turn Xdebug on (also: xdebug-off, xdebug-status)
```

The demo app returns HTTP 500 until `composer install` has run. Xdebug in the demo
always connects to port 9003 (`example/docker/php/xdebug.ini`), so start xdbg with
`--dbg-port 9003`, as in `example/opencode.json`.

The host port is `XDBG_EXAMPLE_PORT` (default `8888`). `bin/worktree.sh` writes a free
port to `.env.worktree`; load it with `set -a && . ./.env.worktree && set +a`.
`bin/worktree-teardown.sh` stops the stack of the worktree (it refuses to run without
a `COMPOSE_PROJECT_NAME`).

The built binary (`/xdbg`) and `dist/` are generated and must never be committed.

## CI

`.github/workflows/tests.yaml` runs on pull requests and pushes to `main`. The `changes`
job detects documentation-only changes; the `docs` job checks them fast. The `lint` job
(`bin/lint.sh`), `go test -race` and `go build` run only for code changes. The required
check is `ci-ok`. Pushing a `vX.Y.Z` tag runs `.github/workflows/release.yaml`.

## Conventions

- Commit scopes: `mcp`, `session`, `dbgp`, `http`, `example`, `skills`, `docs`, `ci`.
  Example: `fix(session): close the listener on detach (#12)`.
- The tool names, flags and defaults in `README.md` are a public interface. Change them
  deliberately, keep them backward compatible where possible, and document the change
  in `CHANGELOG.md` and `README.md`.
- Logs go to stderr only. Stdout belongs to the MCP protocol; never print to it.
- `errcheck` stays on. Cleanup calls (`Close`, `SetDeadline`, `ReadByte`, `io.Copy`) are excluded in
  `.golangci.yml`; deliberate best-effort sites carry `//nolint:errcheck // <reason>`. Handle
  errors that change behaviour.
- New code gets tests where it can be tested without a running PHP container (DBGp
  parsing, path translation, JSON-RPC handling).
- Milestone numbers are not versions. Use the milestone title (`vX.Y.Z`).
