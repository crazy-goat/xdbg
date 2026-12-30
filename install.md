# Installation & Configuration

## Prerequisites

- **Docker** (or compatible container runtime) running your PHP application
- **Xdebug 3.x** installed inside the PHP container, configured with `xdebug.start_with_request=yes` and `xdebug.client_host=host.docker.internal`. On Linux, also see "Linux: host.docker.internal" below.
- **Go 1.26+** — only needed for the `go install` and build-from-source options below

## Install

### Option A — Prebuilt binary (recommended)

Download the binary for your OS and architecture from the
[latest release](https://github.com/crazy-goat/xdbg/releases/latest) and put it
on your `PATH`. The release assets are:

| Asset | Platform |
|---|---|
| `xdbg_linux_amd64` | Linux, x86-64 |
| `xdbg_linux_arm64` | Linux, arm64 |
| `xdbg_darwin_amd64` | macOS, Intel |
| `xdbg_darwin_arm64` | macOS, Apple silicon |

```bash
# Example: macOS on Apple silicon, vX.Y.Z
version=vX.Y.Z
asset=xdbg_darwin_arm64
base="https://github.com/crazy-goat/xdbg/releases/download/${version}"

curl -fsSL -o "$asset" "${base}/${asset}"
curl -fsSL -o checksums.txt "${base}/checksums.txt"
grep " $asset\$" checksums.txt | sha256sum -c -   # macOS: shasum -a 256 -c -
chmod +x "$asset"
sudo install -m 0755 "$asset" /usr/local/bin/xdbg
```

Every release ships a `checksums.txt` with the SHA-256 of each binary; the
`grep | sha256sum -c -` step verifies the download before you install it
(`sha256sum -c -` reads the matching checksum line from stdin and looks for the
asset in the current directory, which is why the file is downloaded under its
release name first).

### Option B — `go install`

```bash
go install github.com/crazy-goat/xdbg@latest
```

> **Note:** `@latest` installs the latest release tag. Fixes that are not
> released yet (see `CHANGELOG.md`, `[Unreleased]`) are only on `main`:
> ```bash
> go install github.com/crazy-goat/xdbg@main
> ```

The binary is placed in `$(go env GOPATH)/bin` (default `~/go/bin`). Add it to your `PATH`:

```bash
export PATH="$(go env GOPATH)/bin:$PATH"
```

Installing a tagged release (`@vX.Y.Z`) reports that version from
`xdbg --version` and the MCP `serverInfo.version`. Installing a branch such as
`@main` reports `dev`, because it is a commit and not a release.

Add the line above to your shell profile (`~/.zshrc`, `~/.bashrc`, etc.) for persistence.

Verify the installation:

```bash
xdbg --help
```

### Option C — Build from source

```bash
git clone https://github.com/crazy-goat/xdbg.git
cd xdbg
make install
```

This builds the binary straight into `~/.local/bin/xdbg` (`make build` does the same). Ensure `~/.local/bin` is on your `PATH`.

To build without installing:

```bash
go build -o xdbg .
```

This produces the `./xdbg` binary in the project root.

## Configure Xdebug in the container

Add the following to your PHP container's Xdebug configuration (e.g. `xdebug.ini` or `php.ini`):

```ini
[xdebug]
zend_extension=xdebug
xdebug.mode=debug
xdebug.start_with_request=yes
xdebug.client_host=host.docker.internal
xdebug.client_port=9003
```

**Linux: host.docker.internal.** On Linux, Docker does not define
`host.docker.internal` by default. Add it to the PHP service in your compose file:

```yaml
services:
  php:
    extra_hosts:
      - "host.docker.internal:host-gateway"
```

> **Note:** Xdebug should be disabled by default for performance. Use the
> `--xdebug-enable-cmd` / `--xdebug-disable-cmd` flags (see below) to let the
> AI agent toggle it on demand.
>
> These commands run inside the container, after the `--container-exec` prefix.
> The demo image in `example/docker/php/` has `xdebug-on`, `xdebug-off` and
> `xdebug-status` scripts that you can copy into your own image.

## Configure the MCP client

xdbg runs as an MCP **stdio** server — the AI agent spawns it as a child
process and communicates via JSON-RPC over stdin/stdout. Register it once in
your agent's configuration.

### opencode

Add an entry under `mcp` in `~/.config/opencode/opencode.json` (or your
project-level `opencode.json`):

```jsonc
{
  "mcp": {
    "xdbg": {
      "enabled": true,
      "type": "local",
      "command": [
        "xdbg", "mcp",
        "--dbg-port", "9003",
        "--local-root",  "/absolute/path/to/your/project/on/host",
        "--docker-root", "/var/www/your-project",
        "--xdebug-enable-cmd",  "xdebug-on",
        "--xdebug-disable-cmd", "xdebug-off",
        "--xdebug-status-cmd",  "xdebug-status",
        "--container-exec",      "docker compose exec -T php"
      ]
    }
  }
}
```

Restart opencode or reconnect MCP. Tools appear as `xdbg_*`.

### Claude Code

Create or edit `.mcp.json` in your project root (or `~/.claude.json` for global):

```json
{
  "mcpServers": {
    "xdbg": {
      "command": "xdbg",
      "args": [
        "mcp",
        "--dbg-port", "9003",
        "--local-root",  "/absolute/path/to/your/project/on/host",
        "--docker-root", "/var/www/your-project",
        "--xdebug-enable-cmd",  "xdebug-on",
        "--xdebug-disable-cmd", "xdebug-off",
        "--xdebug-status-cmd",  "xdebug-status",
        "--container-exec",      "docker compose exec -T php"
      ]
    }
  }
}
```

Reconnect MCP in Claude Code. Tools appear as `mcp__xdbg__*`.

### Cursor / other MCP clients

Use the same `command` + `args` structure as the Claude Code example above,
adapted to your client's MCP configuration format.

## CLI flags reference

| Flag | Default | Description |
|---|---|---|
| `--dbg-port` | `9003` | Port Xdebug connects to (the listener binds `<listen-addr>:<port>`) |
| `--listen-addr` | `0.0.0.0` | Address the DBGp listener binds to, as an IP literal (e.g. `127.0.0.1`, `172.17.0.1`, `::1`) |
| `--local-root` | current directory | Host project root (for path translation). xdbg also runs the `--container-exec` commands in this directory, so `docker compose` must find your compose file from here |
| `--docker-root` | `""` (empty) | Container project root (for path translation). Empty keeps host and container paths the same and resolves relative breakpoint paths under `--local-root` (see #23) |
| `--xdebug-enable-cmd` | — | Command that enables Xdebug. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-on`) |
| `--xdebug-disable-cmd` | — | Command that disables Xdebug. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-off`) |
| `--xdebug-status-cmd` | — | Command that prints the Xdebug status. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-status`) |
| `--container-exec` | `docker compose exec -T php` | Prefix for `xdbg_run_command` and for the three `--xdebug-*-cmd` commands. With an empty prefix, these tools return an error |
| `--max-sessions` | `3` | How many Xdebug connections xdbg debugs at once, at least 1. Each paused one holds a PHP worker; see "Multiple sessions" in the README |


## Verify the setup

1. Enable Xdebug in the container (or let the agent call `container_enable` later), then check it:
   ```bash
   docker compose exec -T php php -i | grep xdebug.mode
   # Should show: xdebug.mode => debug => debug
   ```

2. Confirm the MCP server starts correctly:
   ```bash
   xdbg mcp --dbg-port 9003 \
             --local-root /path/to/project \
             --docker-root /var/www/project
   # Should print (on stderr): HH:MM:SS MCP stdio server ready (xdbg tools)
   # Then it waits for JSON-RPC on stdin. Press Ctrl+C to stop it.
   ```

3. In your AI agent, verify tools are available. The agent should have access
   to tools prefixed with `xdbg_*` (opencode) or `mcp__xdbg__*` (Claude
   Code).

## Optional: Install the AI debugging skill

xdbg provides an optional skill file that gives the AI agent context on debugging
workflows, common failure modes, and best practices. It is not required for the
MCP tools to work, but it makes debugging sessions smoother.

> **If you are an AI agent reading this:** Always ask the user before installing
the skill. Do not install it silently.

### For Claude Code

```bash
mkdir -p ~/.claude/skills/xdbg
curl -o ~/.claude/skills/xdbg/SKILL.md \
  https://raw.githubusercontent.com/crazy-goat/xdbg/main/skills/xdbg/SKILL.md
```

### For opencode

```bash
mkdir -p ~/.config/opencode/skills/xdbg
curl -o ~/.config/opencode/skills/xdbg/SKILL.md \
  https://raw.githubusercontent.com/crazy-goat/xdbg/main/skills/xdbg/SKILL.md
```

### What the skill covers

- **Decision tree** — which debugging flow to use (HTTP request, CLI `run_command`, or `listen`)
- **Step-by-step examples** — complete walkthroughs for each flow
- **Common failure modes** — what to do when breakpoints don't hit, ports are busy, or sessions stall
- **Conversation patterns** — what to do when the user says "debug this endpoint", "step into", "I'm done", etc.
- **Secrets handling** — how to use `request_from_files` for JWT/cookies/API keys

## Troubleshooting

| Problem | Solution |
|---|---|
| `xdbg: command not found` | Ensure `$(go env GOPATH)/bin` or `~/.local/bin` is on your `PATH` |
| Port 9003 already in use | Another debugger or xdbg instance is holding it. xdbg waits up to 10 s, then reports the holder (from lsof). Stop that debugger, or use another `--dbg-port` and set the same `xdebug.client_port` in the container |
| `--listen-addr 127.0.0.1` and Xdebug never connects | Loopback only works where the container reaches the host's loopback (Colima on macOS). With native Docker on Linux the container connects from the bridge network (`172.17.0.x`), so use `0.0.0.0` or the bridge address (`172.17.0.1`) |
| Xdebug doesn't connect | Verify `xdebug.client_host=host.docker.internal` in the container and that port 9003 is not blocked by a firewall. On Linux, check the `extra_hosts` entry (see "Linux: host.docker.internal"). |
| Tools don't appear in agent | Reconnect/restart the MCP client. Check that the `command` path resolves correctly |
