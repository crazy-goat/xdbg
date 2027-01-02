# xdbg — let AI debug your PHP, live in Docker

You run PHP in Docker. A bug shows up in an API endpoint — a POST with a JSON
body and an `Authorization: Bearer …` header. You open PhpStorm, click
"listen for debug connections", fire a request from Postman, hit the
breakpoint, step, inspect, eval, fix. Now imagine doing all of that **without
leaving the chat** — you describe the bug to Claude Code, opencode, Cursor, or
any MCP-aware agent, and the agent debugs it for you: sets the breakpoint,
fires the real request, reads the stack, inspects variables, steps, evals,
proposes a fix. That's xdbg.

**xdbg is an MCP server that connects to Xdebug running in a Docker container
and exposes it as tools** — so any AI agent that speaks MCP (Claude Code,
opencode, Cursor) can fire HTTP requests (`curl`-style) and run CLI commands
inside the container, then drive the resulting debug session: breakpoints,
stack, variables, eval, stepping. All from the chat.

![demo](docs/example.webp)

## Why not PhpStorm's MCP tools?

PhpStorm ships its own Xdebug MCP tools, but they only fire **GET** requests
and don't let you set **headers** (cookies, auth tokens, `Content-Type`). For
real API work — POST/PUT/PATCH with JSON bodies and JWT/auth headers — you end
up juggling port forwards and a second terminal. xdbg closes that gap: the
same MCP-driven flow, but with full control over method, headers, and body,
plus CLI/Symfony command debugging and host↔container path translation.

## What it solves

| Pain | Before | With xdbg |
|---|---|---|
| **AI can't debug POST/PUT/PATCH** | PhpStorm MCP = GET only | `xdbg_request` takes `method`, `headers`, `body` |
| **Auth / cookies / JWT** | Nowhere to put the header | Pass `headers: {"Authorization": "Bearer …"}` (or read from a file to keep secrets out of the chat) |
| **CLI / Symfony commands** | No MCP path at all | `xdbg_run_command "bin/console app:foo"`, then `xdbg_run` stops at the breakpoint |
| **Host ↔ container paths** | Breakpoints need container paths; stacks show container paths | Set breakpoints with host paths; stacks come back as host paths |
| **Port conflicts** | Two debuggers fight over 9003 | A brief listen detects a holder on the same or an overlapping address and lsof names it; xdbg waits up to 10 s for its turn, then tells you who's blocking |
| **Port 9003 always busy** | Debugger holds the port all session | Binds only during a tool call (`xdbg_request`, `xdbg_run_command`, `xdbg_listen`, `xdbg_run`, `xdbg_step_*`); releases when the call returns — PhpStorm, browser Xdebug, and other tools work freely between calls |

## How it works (30-second version)

1. The container's Xdebug is a DBGp *engine*. With
   `xdebug.start_with_request=yes` it dials **out** to
   `host.docker.internal:9003` on every request and waits for commands.
2. `xdbg` listens on `<listen-addr>:9003` (default `0.0.0.0`) and drives the engine — set breakpoints,
   step, eval, read the stack.
3. The MCP server is one long-lived process, so the session survives across
   tool calls. Your agent sets a breakpoint, fires the request, inspects
   variables, steps — all in one conversation.
4. The DBGp port is **ephemeral** — bound only during a tool call that waits
   for Xdebug. xdbg releases it when that call returns, so the port is free
   again while you inspect a paused script. Between calls, port 9003 is free for
   PhpStorm, browser Xdebug, or any other debugger. With `--max-sessions 1`,
   the port closes when the setup of the first connection ends (with no
   breakpoints, when the script ends or the call reaches its timeout).

xdbg debugs up to `--max-sessions` connections at once (default 3), see
[Multiple sessions](#multiple-sessions). Connections over the limit are
accepted, logged and closed, and their script runs on without a debugger;
[`xdbg_status`](#xdbg_status) counts them. Connections that arrive while the
port is closed are refused by the OS: xdbg cannot see or count them.

DBGp packets have a maximum payload length of 64 MiB and must end with NUL.
The length prefix is at most 20 bytes. If a packet has an invalid length or
terminator, xdbg closes the engine connection and returns an error.

DBGp `<error>` responses return MCP tool results with `isError: true` and text `<command> error <code>: <message>`.
The engine connection stays open after an engine error.
Feature negotiation, `stop`, `detach`, and breakpoint cleanup with `breakpoint_clear` remain best-effort operations.

![overview](docs/xdbg-overview.svg)

(Hand-drawn SVG — edit `docs/xdbg-overview.svg` directly if you need
to tweak layout.)

For the full request round-trip with step-by-step sequence, see the
[architecture diagram](docs/xdbg-architecture.svg) ([source](docs/architecture.puml)).

## Install

> **The fastest way:** paste this into your chat with Claude Code or opencode:
>
> ```
> Install and configure this MCP server for me: https://raw.githubusercontent.com/crazy-goat/xdbg/main/install.md
> ```
>
> The agent will read the guide and walk you through every step.
>
> xdbg also ships a **dedicated AI skill** (`skills/xdbg/SKILL.md`)
> that gives the agent context on debugging workflows, failure recovery, and best
> practices — making adoption smoother. The agent will ask you before installing it.
>
> Full guide: [install.md](install.md)

### Prebuilt binary (recommended)

Download the binary for your OS and architecture from the
[latest release](https://github.com/crazy-goat/xdbg/releases/latest) and put it
on your `PATH`. For asset names, checksum verification and full steps, see
[install.md](install.md#option-a--prebuilt-binary-recommended).

### `go install` (one line, no clone)

```bash
go install github.com/crazy-goat/xdbg@latest
```

> **Note:** `@latest` installs the latest release tag. Fixes that are not
> released yet (see `CHANGELOG.md`, `[Unreleased]`) are only on `main`:
> ```bash
> go install github.com/crazy-goat/xdbg@main
> ```

This puts `xdbg` in `$(go env GOPATH)/bin` (default `~/go/bin`).
Add it to your `PATH` (one-time):

```bash
export PATH="$(go env GOPATH)/bin:$PATH"   # add to ~/.zshrc / ~/.bashrc
```

Verify: `xdbg --help`.

### From a local clone

```bash
git clone https://github.com/crazy-goat/xdbg.git
cd xdbg
make install          # builds into ~/.local/bin/xdbg (same as make build)
```

To build `./xdbg` in the clone without installing, run `go build -o xdbg .`.

### Prerequisites

- Go 1.26+ (only needed for `go install` / `make`)
- Docker (or any container runtime) running your PHP app
- Xdebug installed **inside** the container (the engine), enabled on demand

## Configure

xdbg is an MCP **stdio** server: the agent spawns it as a child process and
talks JSON-RPC over stdin/stdout. You register it once in your agent's MCP
config.

### opencode

Add an entry under `mcp` in `~/.config/opencode/opencode.json` (or your
project's `opencode.json`):

```jsonc
{
  "mcp": {
    "xdbg": {
      "enabled": true,
      "type": "local",
      "command": [
        "xdbg", "mcp",
        "--dbg-port", "9003",
        "--local-root",  "/Users/you/work/your-app",
        "--docker-root", "/var/www/your-app",
        "--xdebug-enable-cmd",  "xdebug-on",
        "--xdebug-disable-cmd", "xdebug-off",
        "--xdebug-status-cmd",  "xdebug-status",
        "--container-exec",      "docker compose exec -T php"
      ]
    }
  }
}
```

Restart opencode (or reconnect MCP). Tools appear as `xdbg_*`.

### Claude Code (`.mcp.json`)

Drop a `.mcp.json` in your project root (or `~/.claude.json` for global):

```json
{
  "mcpServers": {
    "xdbg": {
      "command": "xdbg",
      "args": [
        "mcp",
        "--dbg-port", "9003",
        "--local-root",  "/Users/you/work/your-app",
        "--docker-root", "/var/www/your-app",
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

### Flags reference

| Flag | Default | Purpose |
|---|---|---|
| `--dbg-port` | `9003` | Port Xdebug dials into (the listener binds `<listen-addr>:<port>`) |
| `--listen-addr` | `0.0.0.0` | Address the DBGp listener binds to, as an IP literal (e.g. `127.0.0.1`, `172.17.0.1`, `::1`) |
| `--local-root` | current directory | Host project root (for path translation); a relative value resolves against the current directory. xdbg also runs the `--container-exec` commands in this directory, so `docker compose` must find your compose file from here |
| `--docker-root` | `""` (empty) | Container project root (for path translation). Empty keeps host and container paths the same and resolves relative breakpoint paths under `--local-root` (see #23) |
| `--xdebug-enable-cmd` | — | Command that enables Xdebug. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-on`) |
| `--xdebug-disable-cmd` | — | Command that disables Xdebug. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-off`) |
| `--xdebug-status-cmd` | — | Command that prints the Xdebug status. It runs inside the container, after the `--container-exec` prefix (example: `xdebug-status`) |
| `--container-exec` | `docker compose exec -T php` | Prefix for `xdbg_run_command` and for the three `--xdebug-*-cmd` commands. With an empty prefix, these tools return an error |
| `--capture-stdout` | `true` | Return the [script output](#script-output) in tool results. `--capture-stdout=false` turns it off |
| `--max-sessions` | `3` | How many Xdebug connections xdbg debugs at once, at least 1. See [Multiple sessions](#multiple-sessions) |

`--listen-addr 127.0.0.1` keeps the debug port off the network. It works with Colima on macOS, where
the container reaches the host's loopback (Docker Desktop was not tested). It does **not** work with
native Docker on Linux: the container connects from the bridge network (`172.17.0.x`), so a
loopback-only listener never receives it — use `0.0.0.0` there, or the bridge address
(`172.17.0.1`). The container has to dial the address you bind: a debugger on another address is not
a conflict, so a mismatch shows up as no engine connecting rather than as a busy port.

### Path translation

The default empty `--docker-root` means that host and container paths are the same.
Relative breakpoint paths resolve under `--local-root`, which defaults to the current directory.
For example, with local root `/home/dev/app`, `src/Foo.php` becomes `/home/dev/app/src/Foo.php`.
Absolute breakpoint paths stay unchanged.
Engine paths also stay unchanged after xdbg removes `file://` and decodes URI percent escapes.

Breakpoint paths support spaces and non-ASCII characters.
Pass the original path, for example `my dir/a b.php`; do not percent-encode it.
xdbg encodes file URIs for DBGp and decodes engine file URIs for host locations and stacks.
Plain paths retain literal percent sequences, so a filename such as `literal%20.php` stays unchanged.

Xdebug changes each backslash in a filename to `/` in its reply URIs (observed with PHP 8.3.15 and Xdebug 3.3.2).
So `status`, `run` and `stack` show a file with the name `a\b.php` as `a/b.php`, and xdbg cannot restore the name.

With a non-empty `--docker-root`, xdbg translates only the root itself and paths inside it.
For example, local root `/home/dev/app` does not match `/home/dev/application/x.php`.
xdbg uses POSIX path rules to clean roots and input paths before root comparisons and suffix extraction.
The root `/` remains valid.
Paths that do not need translation retain their original spelling.

When roots are nested, the more specific root takes precedence for absolute breakpoint paths.
A match on the local root translates to the Docker root; a match on the Docker root stays unchanged.
For example, local `/var/www/app` and Docker `/var/www` translate `/var/www/app/src/A.php` to `/var/www/src/A.php`.
For the reverse nesting, paths already under the Docker root stay unchanged.
Use a project-relative breakpoint path if an absolute path can refer to either root.
Engine paths always translate from the Docker root to the local root.

### Let the agent toggle Xdebug for you

Xdebug should be off by default for performance. When you configure
`--xdebug-enable-cmd`, `--xdebug-disable-cmd` and `--xdebug-status-cmd`, the
agent gets three MCP tools — `xdbg_container_enable`, `xdbg_container_disable`
and `xdbg_container_status` — and can turn Xdebug on only for the debug
session, then off again when it's done. No shell access, no manual steps —
the agent handles the full lifecycle itself.

xdbg runs each of these commands after the `--container-exec` prefix, in the
`--local-root` directory. With the default prefix, `--xdebug-enable-cmd xdebug-on`
runs `docker compose exec -T php xdebug-on`. Pass only the part that runs inside
the container. The demo image in `example/docker/php/` has `xdebug-on`,
`xdebug-off` and `xdebug-status` scripts that you can copy into your own image.

## Multiple sessions

Each PHP process is its own Xdebug connection. xdbg holds up to `--max-sessions`
of them (default 3) and numbers them 1, 2, 3, … . This covers a script that calls
another endpoint of the same app, a queued job, and parallel requests.

**A process can join only while a tool call waits:** `xdbg_request`,
`xdbg_request_from_files`, `xdbg_listen`, `xdbg_run_command`, `xdbg_run`,
`xdbg_step_*` and `xdbg_run_to_line`. A process that starts at another time gets
no debugger. When another program holds the port at the start of a run or step,
the call still works, but no process can join; only the log says so.

- The first session pauses at the script start when breakpoints are set, as
  before. A process that joins while another session is running or paused gets
  the breakpoints and runs at once. It stops only at a breakpoint. A session
  whose script has finished (`stopping`) does not count: when all others have
  finished, the newcomer pauses at the script start and becomes active. Without
  breakpoints, every script runs to its end.
- One session is **active**. All session tools act on it. The first session is
  active. A session that stops at a breakpoint becomes active when the active one
  is not paused. When the active session ends, the one with the lowest number
  becomes active. `xdbg_session_select` selects another one.
- `xdbg_sessions_list` shows the live sessions. Every session tool takes an
  optional `session` with a number from that list: `status`, `run`, `step_*`,
  `run_to_line`, `pause`, `stack`, `context`, `eval`, `property_get`,
  `property_set`, `detach`, `stop`, `breakpoint_list`, `breakpoint_remove` and
  `watch_list`. Missing or 0 means the active session. `session` defaults to `0`.
  `session` is 0 or a session number (at least 0). `session` does not change
  which session is active. A string with a number, such as `"2"`, also works.
  Another value that is not a positive integer is an error. The other tools
  return an error when `session` is set. An unknown number returns `no session 5 (live: 1, 2)`, or
  `no session 5 (no live sessions)`. When `status` still has the
  [late result](#late-results) of that session, the error says so.
- With more than one session, the results of `run`, `step_*`, `run_to_line`,
  `pause`, `stack` and `breakpoint_list` have a `session=N` line.
- `xdbg_run`, `xdbg_step_*` and `xdbg_run_to_line` return early when another
  session stops at a breakpoint, because the script can wait for that session.
  The reply names both sessions and the next call:

  ```
  session 1 still running; session 2 paused at /home/me/app/public/price.php:3
  session 2 is now the active session: call stack, context or run/step to drive it; sessions_list shows all sessions
  session 1 can wait for session 2: run session 2 until its script finishes, then call stop with session=2
  ```

- **A finished script keeps its request open until `xdbg_stop` or
  `xdbg_detach`** (checked with Xdebug 3.3.2). So the caller of a sub-request
  waits until you stop the session of the sub-request. The reply of `run` says
  so. Xdebug can close a session by itself, for example after an uncaught
  exception. Then the next command for it returns `session N ended: …`, and it
  needs no `stop`. When the first session has stopped in the meantime, `xdbg_status` shows
  the result once, as `last_run: …`. Its script output comes with its next
  result. `stop` and `detach` show an unread `last_run` in their reply, and the
  next `run` or step of that session drops it.
- `xdbg_request`, `xdbg_listen` and `xdbg_run_command` follow their first
  connection. They also return when a session stops at a breakpoint after that
  connection. Only one of these calls waits for its first connection at a time;
  another one waits up to 10 s for its turn. When `--max-sessions` sessions are
  live, they return an error.
- With more than one session, `xdbg_status` adds `sessions=N` and one line per
  session (`*` marks the active one):

  ```
  sessions=2
    1 state=running location=- fileuri=/home/me/app/public/index.php appid=123
  * 2 state=break location=/home/me/app/src/Api/B.php:12 fileuri=/home/me/app/public/index.php appid=124
  ```

- Breakpoints apply to all sessions. With more than one session, xdbg shows and
  accepts only the handle (`q1`) as the breakpoint id, because two engines can use
  the same engine id. When you set a breakpoint while the script of a session
  runs, that session gets it at its next stop, if the script stops again (see
  [Breakpoints set during a run](#breakpoints-set-during-a-run)). When you remove
  one then, that session can still stop at it one time. xdbg removes it from that
  session at its next stop, and the reply says so.
- Breakpoints are global, so `xdbg_breakpoint_remove` removes from every
  session. With more than one session, it returns an error when `session` is
  set.
- `xdbg_stop` and `xdbg_detach` end one session only.

### Example: debug a sub-request

`public/order.php` calls `public/price.php` over HTTP. Both are on the same
server:

```php
<?php // public/order.php
$id = 7;
$price = file_get_contents("http://nginx/price.php?id=$id");
echo "total: $price\n";
```

```php
<?php // public/price.php
$id = (int) ($_GET['id'] ?? 0);
$price = $id * 10;
echo $price;
```

The URL `http://nginx/` is the web server as the PHP container sees it. The
agent calls these tools:

| # | Call | Reply |
|---|---|---|
| 1 | `set_breakpoint {"file": "public/price.php", "line": 3}` | `breakpoint queued q1 …` |
| 2 | `request {"url": "http://localhost:8888/order.php"}` | `request fired; session paused at script start — call run/step to drive` |
| 3 | `run` | `session 1 still running; session 2 paused at …/price.php:3` |
| 4 | `sessions_list` | the two lines below |
| 5 | `session_select {"session": 2}` | the status of session 2 |
| 6 | `stack` | `session=2` and `#0 {main}  …/price.php:3` |
| 7 | `run` | `state=stopping`, `(script finished)`, and a note that asks for `stop` |
| 8 | `stop {"session": 2}` | `stopped`, `active session is now 1 (…)`, `call status for its result; …` |
| 9 | `status` | `last_run: state=stopping …` |
| 10 | `stop` | `stopped` |

The reply of call 4:

```
  1 state=running location=- fileuri=/home/me/app/public/order.php appid=7
* 2 state=break location=/home/me/app/public/price.php:3 fileuri=/home/me/app/public/price.php appid=8
```

Call 5 is not necessary here, because session 2 is already active. When call 9
shows `state=running` and no `last_run`, call `status` again. If it stays
`running`, the script still runs or waits; `stop` or `detach` ends the session
(see [Stop and detach of a running script](#stop-and-detach-of-a-running-script)).

Cost and limits:

- The port now also opens during `xdbg_run` and the steps, and the default
  `--listen-addr` `0.0.0.0` accepts connections from the network. Where the
  container can reach it, use `--listen-addr 127.0.0.1` (see the
  [flags](#flags-reference)).
- After its `<init>` packet, an engine gets 2 s to answer each setup command,
  and the whole handshake has 10 s. A tool that sets or removes a breakpoint
  waits for a running setup, in the worst case up to these 10 s. `status`, `run`,
  the steps, `stop` and `detach` do not wait.
- A connection that stays silent holds a place in `--max-sessions` until it
  fails these limits.
- **Every paused or waiting session holds one PHP worker.** Many development
  images set a small `pm.max_children` (2 to 5). Then three sessions can use the
  whole pool, and further requests hang. Raise `pm.max_children` or lower
  `--max-sessions`.
- PHP locks its session file. Two requests with the same session cookie cannot
  run at the same time: the second one waits for the first before it reaches
  your code.
- `--max-sessions 1` debugs one connection at a time, and `xdbg_run` and the
  steps do not open the port.

## Scripts without breakpoints

With no breakpoints set, xdbg runs the script of a new connection. The script
runs to its end, unless it [stops](#stops-without-breakpoints).
This run has no time limit of its own. The 10 s handshake limit does not apply
to it. `xdbg_request`, `xdbg_request_from_files`, `xdbg_listen` and
`xdbg_run_command` wait for the script until their `timeoutMs` ends. If the
handshake ends after that time, they give the script 500 ms more. `xdbg_status`
does not wait.

| The script at the end of the call | `request` and `run_command` result (`… fired;`) | `listen` result |
|---|---|---|
| Ended | `request fired; script ran to completion`, or the command output | `state=no session` |
| [Stopped](#stops-without-breakpoints) | `… fired; session paused at <file>:<line> — call run/step to drive` | `state=break` and the location |
| Still runs | `… fired; session still running — check status` | `state=running` |
| The connection closed first | `… fired; the Xdebug connection closed before the script reported its end; the script may still run` | `state=no session`, then the same sentence |
| `stop` or `detach` ended the session | `… fired; stop or detach ended the session before the script reported its end; the script may still run` | `state=no session`, then the same sentence |

When xdbg closes the connection itself because the `run` got an error reply or an
unexpected status, the sentence is `xdbg closed the connection before the script
reported its end: <cause>; the script may still run`, with the cause.

When the connection closed first, or `stop` or `detach` ended the session, `run_command` also returns the command output.
When the session still runs or stopped, `run_command` adds `output so far: …`
with the command output until then, for example stderr. At a stop, this text
includes the script output, so the reply has no stdout block. If the command
output does not have all of the script output, the reply has the stdout block
instead, and `xdbg_status` shows the command output
[after the end of the command](#late-results). An example is an outside request
that connects first. Binary script output keeps the `stdout` block, because the
command output has no text to compare.

xdbg does not close the connection of a script that still runs. The script, the
HTTP request and the command continue. When the script ends, xdbg closes the
connection, and `xdbg_status` shows `state=no session` and, one time, the
[report of the end](#late-results). The session stays live until then: with
`--max-sessions 1`, a new call returns `debug session already active`.
`xdbg_stop` or `xdbg_detach` ends the session earlier. Use one of them also for
an engine that stays silent and does not close the connection.

### Stops without breakpoints

A script that started without breakpoints can stop, for example at
`xdebug_break()`. `xdbg_pause` can stop it too, if the engine supports it.
xdbg then keeps the session paused. A
[breakpoint set during the run](#breakpoints-set-during-a-run) does not stop the
script by itself. xdbg sets it at this stop. The call that waits reports the
location.
The request or the command stays blocked until you continue or end the session.
Use `xdbg_run` or a step to continue, or `xdbg_stop` or `xdbg_detach` to end
the session. If no xdbg call waits at that time, `xdbg_status` shows the stop.

A driven session stays open after the end of the script. Use `xdbg_stop` or
`xdbg_detach` to let the request finish.

### Late results

A script or a command can end after the call that started it. `xdbg_status`
(and `xdbg_session_select`, which returns the status) shows such an end one time,
after its other lines. It also shows the data of a
[cancelled call](#cancelled-calls) there:

```
state=no session
location=-
breakpoints=0
ended: session 1: script completed
--- stdout (11 bytes) ---
| late words
--- end of stdout ---
command_ended: bin/console app:import: exit status 1
--- command output (6 bytes) ---
| after
--- end of command output ---
```

- `ended: session N: script completed` or `ended: session N: the connection
  closed before the script reported its end`. The `stdout` block has the
  [script output](#script-output) that no result showed. When the connection
  closed at a pause that no result showed, `last_run: session N: …` says where.
- xdbg makes this report when a result said that the script runs or is paused,
  or when output is unread. A session that `stop` or `detach` ended has no
  report. A call that returns the end of the script leaves no report.
- `command_running: <command>`: a `run_command` command still runs after its
  call. Each `status` shows this line.
- `command_ended: <command>: completed` (or the exit error): that command ended.
  The block has the command output that no result showed. xdbg keeps the last
  64 KiB of command output. A command that xdbg stops has no report.
- xdbg treats the first connection of `run_command` as the script of the
  command. The report of that session has no `stdout` block, because the command
  output usually has the same text. When an outside request connects first, its
  session is that first connection. Then no report shows its script output. The
  `script:` line of the `run_command` result names the script that connected.
- `cancelled_call: <tool> (session N)`: the data of a
  [cancelled call](#cancelled-calls) of `status`, `session_select`, `eval`,
  `stop` or `detach`. Each line below it starts with `> `.
- xdbg keeps 5 unread reports. When there are more, it first drops the oldest
  report that no result announced. Such a report is for a session that no result
  called running or paused. A `cancelled_call` report and a `command_ended`
  report are not such reports. After that, xdbg drops the oldest report. It then
  shows `reports_dropped=N`.
- The same text can show two times, because xdbg cannot match the two streams:
  - `run` and the steps show the script output of a paused `run_command`
    session. `command_ended` shows that text again in the command output.
  - With more than one session, a PHP child process of the command has its own
    session. Its report can show text that the `run_command` result or
    `command_ended` also shows.

### Breakpoints set during a run

A script that runs does not read commands. Thus xdbg queues a line, exception or
function breakpoint that you set then. The reply says so. xdbg sets it in the
session at the next stop of that session, before the result of the stop goes to
the caller. After `state=unknown`, a late reply can stop the script without a
result. Then xdbg sets the breakpoint before the next `run` or step. The result
then has one or more of these lines:

```
note: queued breakpoints are active now: q2, q3
note: the engine rejected breakpoint q4 /home/me/app/src/a.php:9: breakpoint_set error <code>: <message>
```

`breakpoint_list` shows the rejected breakpoint as `rejected`. With several sessions, each session gets the breakpoint
at its own next stop. A paused session gets it at once. When the script ends
and does not stop again, xdbg sends nothing, and the breakpoint waits for the
next session. A script that started without breakpoints
[keeps its session at the stop](#stops-without-breakpoints), so the breakpoint
takes effect there.
If the engine refuses a removal at the next stop, the result has a
`note: removed breakpoint <id> is still set in the engine: …` line.
When the connection ends before xdbg sets a queued breakpoint, the `run` or step
that follows returns `no active session` with a note that names the cause:
`note: the connection ended before breakpoint <qid> <file>:<line> was set: …`.

### Stop and detach of a running script

A script that runs does not read commands. `xdbg_stop` and `xdbg_detach` wait
500 ms for the reply and then close the connection. The script continues. This
is not an error. The reply then has a second line:

```
stopped
the engine did not answer, so xdbg dropped the connection; the script may still run
```

`xdbg_detach` shows `detached` as the first line. The second line does not
appear if the engine reported the end of the script before. With unread output,
the reply ends with the [script output](#script-output) block.

The engine can also stop to read while xdbg writes another command to it.
`xdbg_stop` and `xdbg_detach` wait 500 ms in total for the write and the reply,
and then close the connection. The reply has the same second line. Another
command, for example `eval` or `run`, returns an error when the engine does not
read it for 30 s, and xdbg drops the connection. The wait for its reply has no
limit.

When the engine answers with an error, xdbg closes the connection too. The second
line then shows that error:

```
stopped
stop error 4: <message of the engine>
```

The script can still run then. Check its effects before you run it again.

These results are from Xdebug 3.3.2:

- After `detach`, the script runs to its end.
- After `stop`, the script reads the command at its next breakpoint and ends
  there. A script that reaches no breakpoint runs to its end.

### End of the server

xdbg ends after EOF on stdin, and after `SIGINT`, `SIGTERM` or `SIGHUP`. A
signal that the parent process ignores stays ignored.

1. After EOF, pending calls have 500 ms to finish. A call that finishes in this
   time gets its response. A signal gives no such time.
2. xdbg stops all waits and closes the DBGp port. A call that ends because of
   this can get no response.
3. xdbg kills the process groups of the `run_command` and `container_*`
   commands. After a signal, xdbg first sends that signal to each group and
   waits 200 ms. This also applies to the command of a paused script.
4. xdbg detaches **every** live session, not only the active one. The script
   then runs to its end. xdbg does not use `stop`, because `stop` can end a
   script at its next breakpoint. See
   [Stop and detach of a running script](#stop-and-detach-of-a-running-script).

The HTTP connection of `request` closes when xdbg ends. PHP can then abort the
script when it writes output, unless `ignore_user_abort` is on.

After a signal, xdbg exits with code 0.

Steps 2 to 4 have a limit of 2 s. `SIGKILL` of xdbg skips all these steps: the
commands then stay alive.

### Cancelled calls

An MCP client can cancel a tool call with `notifications/cancelled`. The
`requestId` has the same JSON value as the `id` of the call: `1` and `"1"` are
different. xdbg ignores a cancel of an unknown or finished call, and a malformed
one. xdbg writes the `reason` to its log, cut at 200 bytes. xdbg does not cancel
`initialize`. A client must not use the `id` of a pending call again. If it does,
a cancel of that `id` stops the first call only.

xdbg sends no response for a cancelled call. If a call finishes before the
cancel takes effect, xdbg can send its response.

| Cancelled call | What it leaves behind |
|---|---|
| `listen` that waits for a connection | Nothing. xdbg releases the DBGp port, as at the time limit |
| `request`, `request_from_files`, `run_command` that wait for a connection | Nothing. xdbg cancels the HTTP request, or kills the local command with its child processes. The process inside the container can still run |
| The same calls, and `listen`, during the DBGp handshake | Nothing. xdbg closes the connection, no session remains, and the script runs without the debugger |
| The same calls, and `listen`, after the session exists | The session, as at the time limit. The script, the HTTP request and the command go on. `status` shows their end later (see [Late results](#late-results)) |
| `run`, `run_to_line`, `step_into`, `step_over`, `step_out` | The script continues, because Xdebug cannot take the command back. `status` shows `state=running`, and later the result one time as `last_run:`. The script output stays for the next result. `run_to_line` removes its temporary breakpoint at that stop |
| `container_status`, `container_enable`, `container_disable` | Nothing. xdbg kills the local command with its child processes |
| All other tools | The tool runs to its end. xdbg drops the response, but keeps the data that xdbg shows one time. The next `status` shows it one time (see below) |

xdbg keeps this data of a cancelled call:

- `eval`, `stop` and `detach` with script output: the whole text of the response,
  or its error.
- `stop` and `detach` of a session with an unread [late result](#late-results)
  or `last_run`: the whole text of the response. xdbg does not show that result
  again, because the session ended with `stop` or `detach`.
- `stop` and `detach` that the engine refused or did not answer: the whole text
  of the response.
- `status` and `session_select`: the `last_run:` line and the
  [late results](#late-results). The late results stay as they were. The other
  lines of the status are old, so xdbg does not keep them.

A call without such data leaves nothing. The kept text is one more late result.
Each of its lines starts with `> `, so it cannot pass for a line of the current
status:

```
state=no session
location=-
breakpoints=0
cancelled_call: stop (session 1)
> stopped
> --- stdout (6 bytes) ---
> | words
> --- end of stdout ---
```

If the client cancels a `run` or a step before xdbg sends it to the engine, the
script stays paused. With several sessions, a cancelled `run` or step no longer
keeps the DBGp port open for sub-requests.

## Tools (`xdbg_*`)

The server registers short tool names (`status`, `set_breakpoint`, …). The MCP
client adds a prefix: opencode shows `xdbg_status`, Claude Code shows
`mcp__xdbg__status`. This README uses the opencode names; the skill in
`skills/xdbg/SKILL.md` uses the short names.

### Unknown arguments

A tool returns an error when a call has an argument that the tool does not
list. The tool then does nothing. The error names the unknown arguments and
lists the valid ones. It shows at most 10 names, then `and N more`, and cuts
each name at 64 characters. It uses the tool name without the client prefix:

```
set_breakpoint: unknown argument "conditon"; valid arguments: condition, file, hit_condition, hit_value, line
```

The names in the `headers` map are header names, not arguments. Fields of the MCP request
`params`, such as `_meta`, are not arguments.

### Argument types

A tool returns an error when an argument value does not have the type of the
tool schema. The tool then does nothing. The error names the argument and the
type that xdbg received. It does not show the value:

```
set_breakpoint: argument "line" must be an integer, got a number with a fraction
```

| Schema type | Accepted values |
|---|---|
| string | a string |
| integer | a number without a fraction (`3`, `3.0`), or an integer as text (`"5"`, `"-1"`) |
| boolean | `true`, `false`, `"true"`, `"false"` |

`null` is the same as a missing argument. `session` and `headers` have their own
error texts.

A tool also returns an error when a required argument is missing or `null`, and
does nothing. An empty string is a value, and the tool gets it:

```
property_set: value required
```

### Script output

With `--capture-stdout` (the default), xdbg asks Xdebug for a copy of what the
script prints (DBGp `stdout -c 1`). The application keeps its output: the HTTP
response body and the output of a CLI command do not change.

`xdbg_run`, `xdbg_step_*`, `xdbg_run_to_line`, `xdbg_eval`, `xdbg_request`,
`xdbg_request_from_files`, `xdbg_run_command`, `xdbg_listen`, `xdbg_stop` and
`xdbg_detach` add the output that no earlier result showed, at the end of the
reply:

```
state=break reason=ok
location=/home/me/app/src/Foo.php:42
--- stdout (20 bytes) ---
| OUT-start
| OUT-loop-0
--- end of stdout ---
```

The text comes from the debugged application, not from xdbg. Each of its lines
starts with `| `, so it cannot pass for a line of xdbg. CR and CRLF become line
breaks, as do U+2028 and U+2029. Tabs, spaces and the zero width joiners
(U+200C, U+200D) stay. Other control and non-printing characters are dropped.
The size in the header counts the bytes that the script printed.

- Only the first 64 KiB (as printed) of the unread output are kept. The block text
  can be longer, because of the `| ` prefixes and the markers. Then the block has the
  line `[... <N> bytes dropped ...]`. The cut does not split a UTF-8 character.
- Output that is not valid UTF-8, or that has a NUL byte, shows as
  `[<N> bytes of binary output]`. An incomplete UTF-8 character at the very end
  of the script is not shown and not counted.
- When a command fails, its error has the block.
- `xdbg_status` shows `stdout_buffered=N bytes` for unread output of a session
  and keeps it. `xdbg_pause` and the other tools keep it too. When the session
  ends without a result that shows the output, `xdbg_status` shows it in a
  [report](#late-results).
- `xdbg_stop` and `xdbg_detach` show the unread output of the session that they
  end. The block comes after the text lines, so the first line stays `stopped`
  or `detached`. The block includes output that arrives while xdbg waits for the
  answer of Xdebug. A pending `xdbg_run` of the same session can show the output
  instead. Only one of the two results shows it.
- `xdbg_run_command` adds no block when the script ran to the end: the command
  output that it returns has the same stdout text. stderr is only in the command
  output. At a stop, `output so far: …` replaces the block in the same way (see
  [Scripts without breakpoints](#scripts-without-breakpoints)).

Limits:

- **stderr cannot be captured.** Xdebug answers the DBGp `stderr` command with
  `success="0"` (checked with 3.3.2). So `STDERR`, `error_log()` and messages
  that PHP writes to stderr are not in the block. `xdbg_run_command` returns
  them in the command output when the script stops or runs to the end.
- Under php-fpm, Xdebug also sends the **response headers** as output (checked
  with 3.3.2). So the block of a web request starts with them.
- xdbg masks cookie values **in the stdout block only**. From `Set-Cookie:`
  (any case) to the end of its line, wherever it is in the line, the block
  hides the cookie value and shows each usual attribute with its full text, up
  to the next `;` or the end of the line:
  `Set-Cookie: PHPSESSID=<hidden>; path=/`. Text after a shown attribute, such
  as `token=…` after `path=/`, is shown too. `DEBUG Set-Cookie: …` and the
  output of `print_r(headers_list())` are masked too.
- Indented lines that follow such a line are hidden, with one `<hidden>` line
  for them. In `print_r` output, this also hides the next array items.
- The mask protects against accidental exposure, not against a hostile script.
  For example, a script that prints a bare CR directly after a cookie line can
  show the text that follows.
- **All other secrets that the script sends or prints are shown**, for example
  an `Authorization` or `X-Auth-Token` response header, or a token in a
  `Location` URL. The command output that `xdbg_run_command` returns is shown as
  printed, with no mask. `--capture-stdout=false` turns the capture off.
- Output that the script writes before xdbg set up the session is not captured.
- With `ob_start()` or the `output_buffering` setting, Xdebug gets the output
  only when PHP flushes its buffer. So it can show in a later result. To send it
  at once, call `ob_flush()`; `flush()` alone does not empty the PHP buffer.
- Output that the script writes after `xdbg_detach` or `xdbg_stop` returns is
  not captured.
- If Xdebug refuses the `stdout` command, the session runs without capture and
  xdbg logs one line.

### `xdbg_status(int? session)`
Returns the current debugger state (`no session`, `started`, `break`,
`running`, `stopping`, `unknown`), the file and line where execution is paused (or `-` when
not paused), and the number of breakpoints xdbg knows (queued and applied). The
reply has three lines: `state=…`, `location=…`, `breakpoints=N`. With unread
[script output](#script-output), a `stdout_buffered=N bytes` line follows. After xdbg
rejected an extra connection, it has two more lines: `rejected=N` (since the
xdbg process started) and `last_rejected=…` with the time, `fileuri`, `appid`
and `idekey` of the last one, for example
`last_rejected=10:41:07 file:///var/www/app/public/index.php appid=123 idekey=PHPSTORM`.
`?` means that the `<init>` packet had no `fileuri`, or could not be read (the
log then says `init unreadable`). Use it as the
first call after firing a request or running a command to see whether the
session was adopted and where the engine stopped. It's safe to call any time,
with or without an active session. It does not advance execution or mutate
state. It reports the active session, or `session`. With more than one session it adds
`sessions=N` and one line per session (with `session` set, the first line is
`session=N`), and after a `run` or step that returned
early it shows that result once as `last_run: …` (see
[Multiple sessions](#multiple-sessions)). At the end, it shows the
[late results](#late-results) one time.

| State | Meaning | Allowed | How to leave it |
|---|---|---|---|
| `no session` | No engine is connected. | `request`, `request_from_files`, `run_command`, `listen`. Breakpoints are queued, listed and removed locally. Watch tools. Other engine commands return `no active session`. | An engine connects. |
| `started` | The script is paused at its start. | All engine commands (`stack` is empty), `run`, `step_*`, `run_to_line`, breakpoint and watch tools. | `run`, `step_*`, `run_to_line`, `detach`, `stop`. |
| `running` | The script runs: `run`, `step_*` or `run_to_line` started it, or it has no breakpoints. A pending call is not certain. | `status`, `stop`, `detach`, `pause` (an error at once with Xdebug 3.3.2, see [`xdbg_pause`](#xdbg_pause)), watch tools (`watch_list` shows no values), `breakpoint_list` (local entries only). `set_*breakpoint` queues until the [next stop](#breakpoints-set-during-a-run). `breakpoint_remove` and `breakpoint_clear` work only when they touch no breakpoint that the engine has. With [several sessions](#multiple-sessions) they work, and the running session removes the breakpoint at its next stop. | The script stops or ends, or `stop`, `detach`. |
| `break` | The script is paused. | As `started`; `watch_list` shows values. | As `started`. |
| `stopping` | The script finished; the session is still open. | Commands go to the engine, which has little left to answer. | `detach` or `stop`. |
| `unknown` | `run`, `step_*` or `run_to_line` failed with `no response with transaction_id … after 1000 other packets`, or because of a malformed packet. The script may be running or paused. | As `running`. | The late reply arrives, or `stop`, `detach`. If the damaged packet was the reply, no late reply comes: only `stop` or `detach`. |

In `running` and `unknown`, the other commands that need the engine (`stack`,
`context`, `eval`, `property_get`, `property_set`, `run`,
`step_*`, `run_to_line`, and a removal of a breakpoint that the engine has)
return an error at once and send nothing. The error is
`the script is still running: check status, or use stop or detach` (with
several sessions, `session N: ` comes first), or in
`unknown`, `state=unknown, the script may be running or paused; check status, and if it stays unknown, use stop or detach to end the session`.
If the damaged packet was the reply to `run` or a step, the state stays
`unknown` while the engine is connected, even if the script is paused. Only
`stop` or `detach` end this state.
`run`, `step_*` and `run_to_line` put their tool name before it. A refused
`breakpoint_clear` removes nothing. `breakpoint_list` shows the queued and
rejected entries, and a note that the engine entries are not listed. After
`run_to_line` fails this way, its temporary breakpoint may still be set; the error gives its id for
`xdbg_breakpoint_remove`.

### `xdbg_set_breakpoint(string file, int line, string? condition, int? hit_value, string? hit_condition)`
`file` is a host path (absolute or project-relative, auto-translated to the
container path); `line` is 1-based (at least 1). Sets a line breakpoint. If a session is
already active, the breakpoint is applied immediately and its engine-assigned
id is returned. If no session is active, the breakpoint is queued and applied
automatically on the next session (the next `xdbg_request`,
`xdbg_request_from_files`, `xdbg_run_command` or `xdbg_listen`). Multiple
breakpoints can be set before triggering the request; xdbg sends them to the engine when it connects.
In a session in state `running` or `unknown`, the breakpoint is queued. The
current session gets it at its next stop, if the script stops again (see
[Breakpoints set during a run](#breakpoints-set-during-a-run)). The reply says so.
This also applies to `xdbg_set_exception_breakpoint` and
`xdbg_set_function_breakpoint`.
The queued reply includes a stable local handle, such as `q1`, `q2`, or `q3`.
Use this handle to remove the breakpoint without an active session.
The handle stays the same across sessions and xdbg does not reuse it in the same process.
If the engine rejects a live breakpoint, the tool returns an error and does not store it.
If the engine rejects a queued breakpoint, xdbg logs the rejection to stderr and marks it as `rejected`.

Optional filters:

- `condition` is a PHP expression; the engine stops only when it is true, for
  example `$i == 5`. Xdebug does not report condition syntax errors or
  undefined variables: an invalid condition is accepted and never stops. Test
  the expression with `xdbg_eval` during a break instead. xdbg adds a warning
  line to the reply when a condition is set.
- `hit_value` is a hit count to compare with (at least 0). 0 is the same as no hit filter. `hit_condition` is
  `>=`, `==`, or `%`. When `hit_value` is set, xdbg uses `>=` if you give no `hit_condition`.
  With a condition, only the hits where the condition is true count. A
  `hit_condition` without `hit_value` is rejected.

Example: `{file:"src/Service/Importer.php", line:6, condition:"$i == 5"}`
returns `breakpoint set id=10001 /home/dev/app/src/Service/Importer.php:6 if $i == 5`.
Example: `{file:"src/Service/Importer.php", line:6, hit_value:3, hit_condition:"=="}`
queues `breakpoint queued q1 /home/dev/app/src/Service/Importer.php:6 hit==3 (applied on next session)`.

### `xdbg_set_exception_breakpoint(string exception, int? hit_value, string? hit_condition)`
`exception` is required. It is an exception class name without a leading
backslash, `*` for all exceptions and PHP errors, or a PHP error type such as
`Warning`, `Notice`, `Deprecated` or `Fatal error`. Subclasses match too: for
example `RuntimeException` also stops on `MyEx extends RuntimeException`. Use
`Fatal error` to stop only on uncaught exceptions. Caught and uncaught
exceptions look the same and both stop at the throw point. There is no
condition filter. `hit_value` is a hit count to compare with (at least 0). 0 is the same as no hit filter.
`hit_condition` is `>=`, `==`, or `%`. When `hit_value` is set, xdbg uses `>=`
if you give no `hit_condition`. A `hit_condition` without `hit_value` is
rejected. Both work like in `xdbg_set_breakpoint`.
The tool works live and queued like `xdbg_set_breakpoint`. An empty
`exception` returns `exception required`. A live breakpoint returns
`exception breakpoint set id=<id> <name> (subclasses match; caught and uncaught both stop at the throw point)`.
A queued breakpoint returns `exception breakpoint queued "<name>" (applied on next session)`.
An engine `<error>` reply, for example a parse error, returns an error and does
not store the breakpoint. The name is quoted in DBGp, so `Fatal error` is sent
as `-x "Fatal error"`. `*` also stops on PHP warnings, notices and the fatal
error of an uncaught exception, so it can be noisy.
Example: `{exception:"RuntimeException"}` or `{exception:"Fatal error"}`.

### `xdbg_set_function_breakpoint(string function, string? class, string? on, int? hit_value, string? hit_condition)`
Sets a breakpoint on a function or method call or return. Use it when you know
the function or method name from a stack trace or a log, but not the file and
line. `function` is required. It is a function or method name, for example
`f` or `bar`. When `class` is empty, `Foo::bar` is split at the last `::`
into class `Foo` and method `bar`. Use `class` for an instance or static
method. `on` is `call` or `return`. `on` defaults to `call`. A `call` stop is inside the
callee, so its arguments and `$this` are in the context. A `return` stop is
at the end of the function; Xdebug shows the return value on a
`return_value=(<type>) <value>` line only when the caller uses the result.
When the caller discards the result, there is no `return_value=` line.
`hit_value` is a hit count to compare with (at least 0). 0 is the same as no hit filter.
`hit_condition` is `>=`, `==`, or `%`. When `hit_value` is set, xdbg uses `>=`
if you give no `hit_condition`. A `hit_condition` without `hit_value` is
rejected. Both work like in `xdbg_set_breakpoint`.
There is no `condition` parameter: Xdebug ignores conditions on call and
return breakpoints. Use `hit_value`, or a conditional line breakpoint inside
the function. Function and method names are not validated: a typo gives a
breakpoint that never stops. At a return stop, `location` is the caller line
while stack frame 0 is the function. This is Xdebug behaviour.
The tool works live and queued like `xdbg_set_breakpoint`. An empty `function`
returns `function required`; an `on` other than `call` or `return`
returns `on must be call or return`. A live breakpoint returns
`function breakpoint set id=<id> <describe>`, for example
`function breakpoint set id=10002 call Foo::bar`. A queued breakpoint returns
`function breakpoint queued <describe> (applied on next session)`.
An engine `<error>` reply returns an error and does not store the breakpoint.
The class and function are quoted in DBGp, so namespaced classes work.
Example: `{function:"bar", class:"Foo"}` or
`{function:"App\\Service\\Importer::import", on:"return"}`.

### `xdbg_breakpoint_list(int? session)`
Lists all breakpoints known to the engine, with their ids, state
(`enabled`/`disabled`), host path, line, condition, hit filter, and hit count.
Engine entries look like `id=10002 enabled src/Service/Importer.php:4 hit>=3 hits=4`
or `id=10001 enabled src/Service/Importer.php:6 if $i == 5 hits=0`.
Exception breakpoints look like `id=10003 enabled exception RuntimeException hits=0`.
Function breakpoints look like `id=10002 enabled call Foo::bar hits=1` or
`id=10004 enabled return f hits=0`.
With an active session, it also lists queued breakpoints that have no engine id.
When no session is active, it lists the local queue instead.
Queued entries appear as `queued <handle> <file>:<line>`, followed by ` if <condition>`
and ` hit<cond><value>` when set, for example `queued q1 /home/dev/app/src/Foo.php:10 hit==3`.
A queued exception breakpoint appears as `queued q1 exception RuntimeException`, with ` hit<cond><value>` when set.
A queued function breakpoint appears as `queued q1 call Foo::bar` or `queued q1 return f`.
An empty list returns `(none)`.
Use it to check breakpoints before a request. Safe to call any time.
Rejected queued breakpoints appear as `rejected <handle> <file>:<line>: <error>` with or without an active session.

With more than one session, the list without `session` shows each breakpoint
once, by handle, without state and hit count, and ends with
`(all sessions; for the hit counts of one, pass session)`. With `session`, it
starts with `session=N` and shows the engine entries of that session, with their
hit counts and the handle as the id.

### `xdbg_breakpoint_remove(string id, int? session)`
`id` is an engine id or a local handle from `xdbg_set_breakpoint` or `xdbg_breakpoint_list`.
To remove a queued or rejected breakpoint without a session, pass its handle, for example `{id:"q1"}`.
The handle also works after xdbg applies the breakpoint to an engine.
With an active session, xdbg removes an applied breakpoint from the engine before it removes the local entry.
If the engine call fails, the tool returns an error and keeps the local entry.
Without an active session, xdbg removes a known breakpoint only from the local queue.
The tool rejects an empty id without a state change.
Engine ids must contain only ASCII digits; known local handles such as `q1` remain valid.
An unknown numeric id goes to the engine if a session is active; otherwise, it returns an error.
Returns `removed <id>` on success. Call `xdbg_breakpoint_list` first to find the id or handle.
Breakpoints are global. With more than one session, pass the handle and omit
`session`: the tool removes from every session, and returns an error when
`session` is set.
If a new session replaces the current one during the removal, the call can return
`session was replaced during the removal; breakpoint <qid> is still set, retry with <qid>`.

### `xdbg_breakpoint_clear()`
Removes every breakpoint: queued (not yet applied) and applied (active in
the engine). Safe to call with or without an active session. Use it to reset
state between debugging scenarios. Returns the number of breakpoints cleared.
An invalid engine id returns an error before xdbg clears the local queue.
Engine ids are sent only to the session that issued them. If a new session
replaces it during the clear, the reply adds a note, and the breakpoints of
the new session stay.

With one session, if the engine refuses to remove a breakpoint, the reply has a
note line with its id and the error: `note: the engine did not remove breakpoint
<id> …`. The script can still stop there.
If the connection ends during the clear, the reply adds `note: session <id> lost
the connection during the clear; its breakpoints may stay in the engine`. With
more than one session, the same note, with `during the removal`, appears when a
removal loses the connection.

### `xdbg_watch_add(string expression)`
Adds a watch expression and returns `watch <id> added: <expr>`. xdbg evaluates
each watch with the DBGp `eval` command in the current frame after every
`xdbg_run` or `xdbg_step_*` that stops with `status=break`. Watches persist
across sessions until removed, and there can be at most 20. The expression is
trimmed; an empty expression returns `expression required`, a NUL byte returns
`expression must not contain NUL`, and a full list returns `too many watches (max 20)`.
WARNING: expressions with side effects (`$i++`, method calls that change state)
run on every step and change the debugged program. A watch runs in frame 0
(the current frame) only; Xdebug `eval` ignores a depth argument, so a watch
on a caller variable shows `(null) null` after `xdbg_step_into`. An undefined
variable also shows `(null) null` with no error; to tell them apart use
`isset($x) ? $x : '<undefined>'`. Only expressions are allowed: `echo`,
`return` and statements return error 206. Warnings from the expression are
silent.

### `xdbg_watch_remove(int id)`
Removes one watch expression by its id from `xdbg_watch_list` and returns
`watch <id> removed`. An unknown id returns `no watch with id <id>`.

### `xdbg_watch_list(int? session)`
Lists watch expressions with their ids, one per line as `[<id>] <expr>`.
When a session is paused (`state=break`), it evaluates the watches now in
frame 0 only and returns the `watches:` block with values. Otherwise it adds
`(not paused; values are shown after the next run/step)`. With no watches it
returns `(no watches)`. With `session`, it evaluates in that session.

### `xdbg_watch_clear()`
Removes all watch expressions and returns `cleared <N> watch(es)`.

### `xdbg_request(string url, string? method, map<string,string>? headers, string? body, int? timeoutMs)`
`url` is required; `method` defaults to `GET`; `headers` is an object of
string→string. A `headers` argument that is not an object is an error. A value
that is not a string is an error. If `headers` is absent or `null`, xdbg adds no
headers.
`body` is a raw string; `timeoutMs` defaults to 15000. A `timeoutMs` of 0 or less uses the default, and a value too large for the timer (above 9223372036854) returns an error. Fires an HTTP request at the app with full control over method, headers, and body.
Because the container has `xdebug.start_with_request=yes`, the request makes
php-fpm dial the DBGp port; xdbg adopts the connection and applies queued
breakpoints. When no breakpoints are set, the script runs to completion and
the tool returns `request fired; script ran to completion`. A script that
[stops](#stops-without-breakpoints), for example at `xdebug_break()`, gives
`request fired; session paused at <file>:<line> — call run/step to drive`. A
script that still runs at `timeoutMs`, or a lost connection, gives a different result (see
[Scripts without breakpoints](#scripts-without-breakpoints)). When breakpoints
are set, the tool returns `request fired; session paused at script start —
call run/step to drive`: the engine waits at the first line of the script.
Call `xdbg_run` to go to the first breakpoint, then use `xdbg_step_*`,
`xdbg_stack`, `xdbg_context`, `xdbg_eval`. When you are done, call
`xdbg_detach` or `xdbg_stop` so the HTTP request can finish.
A `Host` header sets the request Host, regardless of case, without a change to the destination URL.
Header names must use RFC 7230 token characters. For an invalid name, xdbg
returns an error and does not send the request. A header value with a control
character other than a tab is an error too. So is a `Host` value that Go cannot
send, for example one with a space. The error names the header and does not show
the value.
In an error, xdbg cuts a header name at the first character that is not valid in
a header name, and after 64 characters. `...` shows the cut.
Header names that differ only in case (`X-A` and `x-a`, `Host` and `host`) are an error, and no request is sent. The error shows the names, not the values.
HTTP client errors, which include a response body that ends early, return immediately as `request failed: <error>` instead of an Xdebug connection timeout.
When the request finishes and Xdebug did not connect, the tool returns a
`no Xdebug connection` error with the HTTP status. It does not wait for `timeoutMs`.
When the tool fails because of the timeout or the DBGp handshake, it cancels the HTTP request.
A request with an established session is not cancelled.
The reply ends with the [script output](#script-output), if there is any. xdbg
does not add the response body itself: you see the body only as far as the
script printed it and Xdebug sent it.

### `xdbg_request_from_files(string url, string? method, string? headers_file, string? body_file, int? timeoutMs)`
`url` is required. `headers_file` is a path to a JSON object with string values
(one line or multiple lines), or a file with `Name: Value` lines.
The line format ignores blank lines and lines that start with `#`.
Header names must use RFC 7230 token characters. In the line format, an empty or invalid name, or a line without a colon, returns an error with the line number. The error does not show the text of the line. In a JSON file, an invalid name returns an error that shows the start of the name, cut as for `xdbg_request`. xdbg ignores a UTF-8 BOM at the start of the file.
An error in a JSON file shows the byte offset or the header name, not the values.
As in `xdbg_request`, names that differ only in case are an error. When the same spelling occurs more than once in the file, the last value wins.
`method` defaults to `GET`. `body_file` is a path to raw body bytes; `timeoutMs` defaults to 15000. A `timeoutMs` of 0 or less uses the default, and a value too large for the timer (above 9223372036854) returns an error.
Like `xdbg_request`, this tool supports a `Host` override and returns HTTP client errors immediately.
It handles a finished or failed request in the same way as `xdbg_request`.
With breakpoints set, it returns `request fired; session paused at script start — call run/step to drive` (call `xdbg_run` to reach the first breakpoint); without breakpoints it returns `request fired; script ran to completion`, or one of the other results in [Scripts without breakpoints](#scripts-without-breakpoints).
It reads headers and body from disk once, at call time.
Each file must be a regular file, or a symlink to one. A FIFO, a directory or a device returns an error. Do not use process substitution such as `<(...)` or `/dev/stdin`. They do not give xdbg a regular file with your data, so the call returns an error.
The limit is 1 MiB (1048576 bytes) for `headers_file` and 100 MiB (104857600 bytes) for `body_file`. The error names the argument, for example `body_file: not a regular file`.
xdbg checks both files before it opens the DBGp port and before it sends the request.
Use files to keep sensitive header values (JWT tokens, cookies, API keys) out of the chat and tool arguments.
xdbg uses the two paths as written and does not expand `~` or `$HOME`, so give full paths.
Keep these files in a private directory below your home directory (mode 700, files 600), and delete them after the call.

### `xdbg_listen(int? timeoutMs)`
`timeoutMs` defaults to 30000. A `timeoutMs` of 0 or less uses the default, and a value too large for the timer (above 9223372036854) returns an error. Arms the DBGp listener and blocks until the
next engine connection is adopted or the timeout ends. Use it for CLI / Symfony
command debugging: call `xdbg_listen` and, while it waits, launch the command
separately (e.g. `docker compose exec -T php php bin/console app:cmd`) in
another terminal or a separate shell call. With breakpoints set, the tool
returns with `state=started`: the script is paused at its start with
breakpoints applied, not at the first breakpoint. Call `xdbg_run` to continue
to the first breakpoint, then drive it with `xdbg_run` / `xdbg_step_*` / etc.
With no breakpoints set, the script runs to completion and the tool returns
`state=no session`. A script that [stops](#stops-without-breakpoints) gives
`state=break`. See also the other results in
[Scripts without breakpoints](#scripts-without-breakpoints). The reply ends
with the [script output](#script-output), if there is any. If no engine connects within the timeout, it returns the
error `no engine connected within <timeout>`. Once Xdebug connects, the DBGp handshake has its
own 10s deadline; if it does not finish, the connection is dropped and the
session is left with no session, so a later `xdbg_listen` works instead of
failing with "debug session already active".

### `xdbg_run_command(string command, int? timeoutMs)`
`command` is required (e.g. `"bin/console app:my-command --option=value"`);
`timeoutMs` defaults to 30000. A `timeoutMs` of 0 or less uses the default, and a value too large for the timer (above 9223372036854) returns an error. Runs the command inside the container (prefixed
with `--container-exec`) and waits for the resulting Xdebug connection. When
no breakpoints are set, the script runs to completion and the command output
is returned. A script that [stops](#stops-without-breakpoints) keeps the
session paused (see [Scripts without breakpoints](#scripts-without-breakpoints)
for a script that did not report its end). When the command still runs after the
call, `xdbg_status` shows its [late result](#late-results). When breakpoints are set, the tool returns `command fired; session
paused at script start — call run/step to drive`. Call `xdbg_run` to go to the
first breakpoint. The command output is not available until the command ends.
Then `xdbg_status` shows it ([late results](#late-results)). The
[script output](#script-output) shows in later results. Thus the same text can
show two times. The [late results](#late-results) section also describes a child
process and an outside request that connects first. If the command exits before Xdebug connects (a bad service, a typo, or Xdebug off in the container), it returns
promptly with the command output and exit status instead of waiting for
`timeoutMs`. This is the CLI equivalent of `xdbg_request`.

xdbg removes terminal control characters (ESC, BEL, bidi controls and other
non-printing characters) from the command output. Newlines and tabs stay. CR and
CRLF become newlines. The visible rest of an escape sequence, such as `[31m`,
stays. The command output has no `| ` marks, so a command can print text that
looks like text from xdbg.

When a script connected, the result has the line `script: <path>` after the
command output. It names the script of the session that the result describes.
When an outside request connects before the command, this is the script of that
request, not of your command.

If no engine connects within the timeout, or the DBGp handshake fails, the tool
cancels the command and returns the error with the output so far. A command
with an established session, such as one paused at a breakpoint, stays alive
until xdbg ends.

**Process group:** the command runs in its own process group. The cancel kills
the whole group: `sh` and its child processes. It also kills a background job
when `sh` has ended and xdbg still reads the output. A command that ends by
itself keeps its background jobs, unless its time limit or a cancel comes while
xdbg still reads its output. A child that makes its own process group or
session survives. The command has no terminal of its own: if xdbg runs in a
terminal, a command that opens `/dev/tty` (for example for a password) stops
until its time limit. `docker exec` and `docker compose exec` do
not stop the process inside the container. That process keeps running and can
change data. Check it before you run the command again, for example with
`docker compose top php`.

With breakpoints set, the output of the script shows in the results of `xdbg_run`
and `xdbg_step_*` (see [script output](#script-output)).

The output is limited to its last 64 KiB. xdbg stops reading it 1 second after
the command exits or is killed, even if a child process keeps the pipe open.

### `xdbg_run(bool? locals, int? session)`
Resumes execution after a break — the engine runs until the next breakpoint
or until the script finishes. Returns the new state (`break`/`stopping`) and
the current location. When the script finishes, the state becomes `stopping`
and the response notes `(script finished)`. The session stays open
(`state=stopping`) until you call `xdbg_detach` or `xdbg_stop`, and the request
of the script waits until then. With `--max-sessions 1`, `xdbg_request` and
`xdbg_run_command` also fail until then with `debug session already active
— the script has finished: call detach or stop first`. Call it repeatedly to step through breakpoints.
Every step tool returns the location as `location=<host path>:<line>` (or `-`
when there is no location, also when the engine stops and sends none).
If the engine sends a line number or a stack level
that is not a valid number, xdbg shows `?` in its place (also in `xdbg_stack`), for example
`location=/home/me/app/t.php:?`. When one breakpoint caused the stop, the reply adds
`breakpoint=id=<id> <describe>` after the location, for example
`breakpoint=id=10004 return f` or `breakpoint=id=10002 call Foo::bar`.
At a return breakpoint stop, a `return_value=(<type>) <value>` line follows
when Xdebug sends the return value (only when the caller uses the result), for
example `return_value=(int) 3`. The type has the same format as in
`xdbg_context`, so an object shows its class name. At a return stop, `location` is the caller
line while stack frame 0 is the function. When the engine stops on an exception or PHP
error, the reply adds `exception=<class>: <message>` after the location; a PHP
error code adds ` (code <code>)` before the colon, for example
`exception=Warning (code 2): Undefined array key "missing"`. Long messages are
cut at 500 bytes plus `…`. A `Fatal error` break also adds
`note: script is in shutdown; stack and context are not available, eval still works`.
At that break, `xdbg_stack` returns `(no stack: script is in shutdown after a fatal error)`,
and `xdbg_context` and `xdbg_property_get` return an error, and step locals shows
a `locals: (error: ...)` line, without sending `context_get` or `property_get`
(Xdebug 3.5 crashes there); `xdbg_eval` still works. `locals` defaults to `false`. Set `locals` to `true` to also list the top-level
local variables of frame 0 in the same reply. The list has at most 30 lines,
and each value is cut at 120 bytes. Arrays and objects show only their child
count, for example `$big (array) = array {300 children}`. More variables add
`  (N more; call context for all)`. The tool restores the session `max_depth`
after the locals lookup. Without `locals`, the output is the same as before.
The reply ends with the [script output](#script-output), if there is any.
No locals appear when the status is `stopping` or `stopped`. If the locals
lookup fails, the step still succeeds and adds `locals: (error: <text>)`.
A frame with no variables shows `locals: (no variables)`.
Example with `{locals: true}`:
```
state=break reason=ok
location=/home/me/app/t.php:19
locals:
  $local (uninitialized) = <uninitialized>
  $x (int) = 1
```
Example when stopped on an exception:
```
state=break reason=ok
location=src/Service/Importer.php:11
exception=MyEx: caught one
```
Example when stopped on a fatal error:
```
state=break reason=ok
location=src/Service/Importer.php:14
exception=Fatal error (code 1): Uncaught MyEx: uncaught boom in /app/t.php:14 ...
note: script is in shutdown; stack and context are not available, eval still works
```
Example at a return breakpoint stop:
```
state=break reason=ok
location=src/t.php:6
breakpoint=id=10004 return f
return_value=(int) 3
```
When watches are registered, every `xdbg_run` and `xdbg_step_*` that stops
with `status=break` adds a `watches:` block after the location and any
`locals:` block. A line with a value is `  [<id>] <expr> = (<type>) <value>`. The
type has the same format as in `xdbg_context`. A watch error shows in place of the
value (for example `eval error 206: ...`), and does not stop the
other watches or fail the step. A null or undefined result shows `(null) null` (see
[value markers](#value-markers)); a result without a property shows
`(no result)`; a long value is cut at 200 bytes plus `…`. The type does not count
in this limit. CR and LF in
expressions and errors show as [escapes](#control-characters), and values follow
the [quoting rule](#value-markers), so each watch stays on one line. Watches are
not evaluated after `xdbg_pause` or for any status other than `break`. With no
watches, the output is identical to the output without this feature.
```
state=break reason=ok
location=/home/me/app/src/Loop.php:14
watches:
  [1] $i = (int) 3
  [2] count($items) = (int) 10
```

### Value markers
`xdbg_context`, `xdbg_eval`, `xdbg_property_get`, step locals, watches and
`return_value` never show a blank value for these:

| Value | Shown as |
|---|---|
| Empty string | `""` |
| null | `null` |
| Uninitialized variable | `<uninitialized>` |

`xdbg_eval` and watches show the type before the value, for example
`(null) null` or `(string) ""`.

A string on a `name = value` line of `xdbg_property_get` is always in quotes.
The other outputs show a string as it is. They show it in quotes when one of
these is true:

- The string has only whitespace, for example `"   "`.
- The string has a line break, a tab or another control character, a bidi
  control, or bytes that are not valid UTF-8. The zero width joiners and the
  Unicode spaces do not count.
- The text is `null`, `<uninitialized>` or `""`, or a quoted form of a string
  in this list. So the string `null` shows as `"null"`.

The quoted form is a Go string. It uses escapes such as `\n`, `\r`, `\t`,
`\x1b`, `\u202e`, `\"` and `\\`.

```
$a (string) = hello
$b (string) = "   "
$c (string) = "x\nstate=break"
```

A value of another type that has no text shows as nothing after `=`, or after
the type in `xdbg_eval` and watches.

Xdebug decides which of these values you get (checked with Xdebug 3.3.2):
- A local that has no value yet shows `<uninitialized>` in `xdbg_context` and
  step locals. `xdbg_eval` and watches show `(null) null` for it. `xdbg_property_get`
  returns `property_get error 300: can not get property`.
- An uninitialized typed property is not in the child list of its object.
  `xdbg_property_get` with its full name shows `<uninitialized>`. `xdbg_eval`
  returns error 206.

### Multi-line strings

`xdbg_eval` shows a string result with a line break as a block.
`xdbg_property_get` does the same for the variable that you ask for:

```
$sql (string) =
--- string (15 bytes) ---
| SELECT *
| FROM t
--- end of string ---
```

`xdbg_eval` shows the block without the `$sql (string) =` line and without a
`(string)` label, because the header names the type. Each line of the
value starts with `| `, so it cannot pass for a line of xdbg. The text of these
lines is data of the debugged application.

- The header gives the number of value bytes that the reply has.
- A final line break shows as a last line with `| ` only.
- When all line ends are CRLF, the header is
  `--- string (N bytes, CRLF line ends) ---`.
- A value stays on one quoted line when it has only whitespace, mixed line ends,
  a lone CR, invalid UTF-8 or a control character other than LF and tab. The
  block never drops a character.
- When the engine cut the value, a line such as `(20 bytes, showing 15)` follows
  the block.
- The block shows all bytes that Xdebug sends: 4096 by default for `xdbg_eval`,
  and `maxData` for `xdbg_property_get`.
- `xdbg_eval` never cuts a string, also not on one line. When the engine sent
  less than the full value, `(N bytes, showing M)` follows it.
- `xdbg_eval` cuts a one-line value of another type at 300 characters.
- `xdbg_property_get` cuts its reply at 64 KB. A cut block still ends with
  `--- end of string ---`, and the line `… (string and output cut at 64 KB)`
  follows it.

Children, `xdbg_context`, step locals, watches and `return_value` always use one
line.

### Control characters

xdbg shows names, class names, function names, file names, breakpoint
conditions, exception messages and engine error messages on one line. It writes
each control character there as an escape, for example `\n` or `\x1b`. Tabs stay.

A backslash shows as it is in this text. So `\n` there can be a line break or a
backslash and `n`, for example in a PHP class name. Strings in quotes do not have
this limit. A name with an escape is not the exact name: pass the real character
to `xdbg_property_get`.

### `xdbg_run_to_line(string file, int line, int? session)`
Continues a paused session (`state=started` or `state=break`) until `line`
of `file`, using a temporary breakpoint and `run`. `line` is 1-based (at least 1). `file` is a host path
(absolute or project-relative), translated like `xdbg_set_breakpoint`. The
temporary breakpoint is removed in every case, so it is never left behind and
is not added to the queued breakpoints. Other breakpoints still stop first.
The reply has the same `state` and `location` lines as `xdbg_run`. When
another breakpoint stops before the line, it adds
`note: stopped at another breakpoint before line <line>; the temporary breakpoint was removed`.
When the script ends before the line, it adds
`note: the script finished before line <line>`. Without a paused session it
returns `run_to_line needs a paused session (state=<state>)`.
```
state=break reason=ok
location=/home/me/app/src/Service/Importer.php:9
```

### `xdbg_step_into(bool? locals, int? session)`
Steps into the next line — if the next line is a function call, execution
pauses at the first line inside the called function. Returns the new state
and location. When the stop is on an exception or PHP error, it also shows the
`exception=` line. Use it to follow execution into callees. When there's nothing
to step into, behaves like `xdbg_step_over`. `locals` defaults to `false`. Set `locals` to `true` to also
list the top-level local variables. See `xdbg_run` for the format and limits.
Watches, if any, are evaluated and shown in a `watches:` block after a break.

### `xdbg_step_over(bool? locals, int? session)`
Steps over the next line — if the line is a function call, the function runs
to completion and execution pauses on the next line of the caller. Returns
the new state and location, and the `exception=` line when the stop is on an
exception or PHP error. Use it to advance without descending into
callees. `locals` defaults to `false`. Set `locals` to `true` to also list the top-level local variables.
Watches, if any, are evaluated and shown in a `watches:` block after a break.
Use it while stepping through short functions, and use `xdbg_context` when
you need full detail. See `xdbg_run` for the format and limits.

### `xdbg_step_out(bool? locals, int? session)`
Steps out of the current function — execution runs until the current
function returns, then pauses at the caller. Returns the new state and
location, and the `exception=` line when the stop is on an exception or PHP
error. Use it to escape a function you stepped into by mistake.
`locals` defaults to `false`. Set
`locals` to `true` to also list the top-level local variables. Watches, if
any, are evaluated and shown in a `watches:` block after a break. See
`xdbg_run` for the format and limits.

### `xdbg_pause(int? session)`
Sends the DBGp `break` command. A running script is interrupted only if the
engine supports asynchronous commands (`supports_async`). Xdebug 3.3.2 does
not: `xdbg_pause` returns
`engine does not support async break (supports_async=0)` at once, sends nothing
to the engine, and the script continues. If a `run` or step is pending, wait for
it. Otherwise check `xdbg_status`. To end the session, use `xdbg_stop` or
`xdbg_detach`.

`xdbg_pause` has 500 ms in total. This time includes the wait for the write of
another command and the wait for the reply to `break`. Then it returns an error:

- `break: not sent within 500ms: the write of another command is blocked`. xdbg
  sent nothing, and the connection stays.
- `break: not sent within 500ms: the engine did not read it`. xdbg sent nothing,
  and the connection stays.
- `break: no response within 500ms`. The connection stays, and a pending `run`
  continues. The engine can read the command later and stop the script then.

If xdbg writes only a part of the `break` command, it drops the connection.

MCP calls are handled
concurrently, so `xdbg_status`, `xdbg_stop` and `xdbg_detach` also answer while
an `xdbg_run` is pending. With an engine that accepts `break`, the reply is
`pause sent; …` and the pending call reports where the script stops. xdbg keeps
the session at that stop, also when the script started without breakpoints.

To check this with the [example stack](example/), start it with
`docker compose up -d --build` in `example/` (Xdebug connects to port 9003, so
use `--dbg-port 9003`; run xdbg with `--local-root` set to `example/` and
`--docker-root /var/www/html`), call these tools:

1. `xdbg_container_enable` (needs `--xdebug-enable-cmd xdebug-on`, as in `example/opencode.json`).
2. `xdbg_set_function_breakpoint` `{function:"never_called"}`, so that the script stays paused at its start.
3. `xdbg_run_command` `{command:"php -r 'for ($i = 0; $i < 10; $i++) { sleep(1); }'"}`.
4. `xdbg_run`, and while it is pending, `xdbg_pause`. `xdbg_pause` returns the
   error above at once. `xdbg_run` returns `(script finished)` after about 10 s.

### `xdbg_stack(int? session)`
Returns the call stack at the current pause point, with each frame's depth,
function name, file (translated to a host path) and line. Returns the error `no active session` when there is no session, `(no stack — not paused?)` when the session is not at a break (for example right after `xdbg_request` returns at the script start), and `(no stack: script is in shutdown after a fatal error)` after a `Fatal error` break. Use it to understand
how you got to the current location. Safe to call any time, but only
meaningful while paused.

### `xdbg_context(int? stackDepth, int? context, int? session)`
`stackDepth` defaults to 0, the top frame (at least 0). A negative `stackDepth` returns an error without sending an engine command. `context` defaults to 0 and selects
what to list (at least 0, at most 2): 0 = locals, 1 = superglobals (`$_SERVER`, `$_GET`, `$_POST`,
`$_COOKIE`, `$_FILES`, `$_ENV`, `$_REQUEST`, `$argv`, `$argc`), 2 = user-defined
constants. `$GLOBALS` is not in any context. Context 2 lists only user
constants, not built-in constants such as `PHP_VERSION`; use `xdbg_eval` for
those.
Returns the variables in the given context and stack frame, with their full
names, types, and a summarized value. Use it to inspect the local state at the
current pause point. For nested values, the summary shows the type, the class
name for objects, and the child count (e.g. `object Node {3 children}`) — use
`xdbg_property_get` to drill in. An empty result is `(no variables)` for
contexts 0 and 1, and `(no user constants)` for context 2. Any other context
value returns an error without sending an engine command.
After a `Fatal error` break, context is unavailable and the tool returns
`context not available: script is in shutdown after a fatal error (Xdebug 3.5 crashes on context_get here); use eval`
without sending a command. Use `xdbg_eval` instead.

### `xdbg_eval(string expression, int? session)`
`expression` is a PHP expression (e.g. `$foo->bar()` or `count($items)`).
Evaluates the expression in the current scope and returns the result. Use it
to test hypotheses, call methods, inspect computed values, or probe framework
state. The expression is base64-encoded and sent via the DBGp `eval` command.
Returns an error if the expression throws.
The result starts with the PHP type, in the same format as in `xdbg_context`:

```
(string) 42
(int) 42
(bool) 1
(null) null
(array) array {3 children}
(object Foo) object Foo {2 children}
```

A [multi-line string](#multi-line-strings) has no such label.
What the expression prints shows as [script output](#script-output) after the result.
The expression runs in the current frame only (frame 0); Xdebug ignores a
depth argument for `eval`. Side effects are real: `$counter++`, a method call
that changes state, or a new variable assignment changes the debugged program.
Strings, null and uninitialized are shown as described in
[value markers](#value-markers) and [multi-line strings](#multi-line-strings).
An undefined variable returns `(null) null` with no error; use
`isset($x) ? $x : '<undefined>'` to tell undefined from a real null. Only
expressions are allowed: `echo`, `return` and statements return error 206,
`$a; $b` evaluates only `$a`, and warnings from the expression are silent.
Do not drill into `xdbg_eval` results with `xdbg_property_get`: their full
names are not usable.

### `xdbg_property_get(string name, int? stackDepth, int? page, int? depth, int? maxData, int? context, int? session)`
`name` is a variable name or a full name as xdbg prints it (e.g. `$foo` or
`$order->items[0]["sku"]`); `stackDepth` defaults to 0, the top frame (at least 0). A negative `stackDepth` returns an error without sending an engine command. `page` defaults to
0 and shows one page of 100 children. `depth` defaults to 1 and sets the
number of child levels to show (at least 0, at most 5). `maxData` defaults to 4096 and sets
the maximum bytes of a string value; 0 means no limit. `maxData` is a byte count
(at least 0). `page` is a page number (at least 0). xdbg reads a lower number for
`page`, `depth` or `maxData` as 0, and a `depth` above 5 as 5. `context` defaults
to 0 (at least 0, at most 2) and has the same values as `xdbg_context`. Use `context=1` for superglobals
(for example `$_SERVER["argv"]`) and `context=2` for user constants. `$GLOBALS`
is not in any context.

Returns one variable or property in the given stack frame. The header shows
the name, type, class name for objects, child count, and page information.
Each child line shows its full name, type, facet, and value.
A multi-line string that you ask for shows as a [block](#multi-line-strings).
Pass the full name of a child back to `xdbg_property_get` to drill in. This works
for array keys with spaces, quotes, backslashes, and brackets. Large arrays show
`(more: page=N+1)` when more pages exist and `(no children on this page)`
for an empty page.

A truncated string shows the real size and the shown size, for example
`(5000 bytes, showing 4096; use maxData=0 for all)`. The result is cut at
64 KB and ends with `… (output cut at 64 KB)`.
Returns `(not found)` only when the engine returns no property and no error.
An engine error, including code 300 for a missing property, returns an error result.
Property names support spaces, quotes, backslashes, and non-ASCII characters, for example `$arr['a b']` or `$arr["k"]`.
Pass the original name; xdbg quotes and escapes it for DBGp.
A name with a NUL byte returns `name must not contain NUL` without an engine command.
After a `Fatal error` break, the tool returns the same shutdown error as `xdbg_context` without sending a command.

### `xdbg_property_set(string name, string value, int? session)`
`name` is a variable name; `value` is a PHP literal (e.g. `"bar"` or `42`).
Sets the variable to the given value in the current scope. Use it to test how
the code behaves with different inputs without editing the source. The value
is base64-encoded and sent via the DBGp `property_set` command. Returns
`<name> = <value>` on success. Control characters in the name and the value show
as [escapes](#control-characters), so the reply stays on one line.
An engine `<error>` response or `success="0"` returns an error result instead.
Property names have the same support and NUL restriction as `xdbg_property_get`.
For example, `{name:"$arr['a b']", value:"99"}` changes the array entry with the key `a b`.

### `xdbg_detach(int? session)`
Detaches from the engine: lets the script finish on its own and drops the
session. xdbg closes the DBGp connection (the listener on port 9003 already closed after the setup of the session). Use it when you're done
debugging but want the request/command to complete normally. Returns
`detached`. With unread output, the reply ends with the
[script output](#script-output) block.

### `xdbg_stop(int? session)`
Stops the debugged script and ends the session. xdbg closes the DBGp
connection. A paused script ends at once. A script that runs does not end at
once, see [Stop and detach of a running script](#stop-and-detach-of-a-running-script).
Returns `stopped`. With unread output, the reply ends with the
[script output](#script-output) block.

### `xdbg_sessions_list()`
Lists the live sessions, one line each: the number, state, location, `fileuri`
and `appid`. `*` marks the active session. With no live session it returns
`(no live sessions)`. `appid` is the process id of PHP and is not unique. See
[Multiple sessions](#multiple-sessions).
```
* 1 state=break location=/home/me/app/src/Api/Foo.php:42 fileuri=/home/me/app/public/index.php appid=123
  2 state=started location=- fileuri=/home/me/app/bin/console appid=456
```

### `xdbg_session_select(int session)`
`session` is a session number (at least 1).
Makes `session` the active one, and returns its status. The tools without
`session` then act on it. A session that stops at a breakpoint later becomes
active when the selected one is not paused.

### `xdbg_container_status()` / `xdbg_container_enable()` / `xdbg_container_disable()`
No arguments. Available only when the corresponding `--xdebug-*-cmd` flag is
configured. `_status` runs the status command and returns its output (e.g.
whether Xdebug is currently on or off). `_enable` / `_disable` run the
enable/disable commands to toggle Xdebug in the container at runtime, so the
agent can turn it on for a debug session and off again afterwards without
shell access. xdbg removes terminal control characters from the output, as for
[`xdbg_run_command`](#xdbg_run_commandstring-command-int-timeoutms).

Each of these commands has a limit of 30 seconds. You cannot change this limit.
At the limit, xdbg kills the local command with its child processes and returns
an error with the output so far. The process inside the container can still be
running. Run `xdbg_container_status` to see the state before you try again.
As in `xdbg_run_command`, xdbg keeps only the last 64 KiB of the output.

## Typical flows

**Web (POST/GET/…)** — the tool fires the request itself:

1. `xdbg_container_status` — check Xdebug is enabled in the container
2. `xdbg_container_enable` — turn it on if it's off
3. `xdbg_set_breakpoint` `{file:"src/.../FooController.php", line:42}`
4. `xdbg_request` `{url:"http://127.0.0.1:8090/api/foo", method:"POST", headers:{"Content-Type":"application/json","Authorization":"Bearer …"}, body:"{…}"}` → `session paused at script start`; then `xdbg_run` → breaks at `FooController:42`
5. `xdbg_stack` / `_context` / `_eval` / `_step_*` / `_run` — inspect and step
6. `xdbg_detach` or `xdbg_stop` — end the session and free port 9003
7. `xdbg_container_disable` — turn Xdebug off (restore container performance)

**CLI / Symfony command (manual launch):**

1. `xdbg_container_status` — check Xdebug is enabled in the container
2. `xdbg_container_enable` — turn it on if it's off
3. `xdbg_set_breakpoint` …
4. `xdbg_listen` — blocks until Xdebug connects (or the timeout ends)
5. while `xdbg_listen` waits, launch the command in a separate terminal or shell call: `docker compose exec -T php php bin/console app:cmd`
6. `xdbg_run` — continue from the script start to the first breakpoint
7. drive with `_run` / `_step_*` / `_stack` / `_context` / `_eval`
8. `xdbg_detach` or `xdbg_stop` — end the session and free port 9003
9. `xdbg_container_disable` — turn Xdebug off (restore container performance)

**CLI / Symfony command (agent-driven):**

1. `xdbg_container_status` — check Xdebug is enabled in the container
2. `xdbg_container_enable` — turn it on if it's off
3. `xdbg_set_breakpoint` …
4. `xdbg_run_command` `{command:"bin/console app:my-command --option=value"}` → `session paused at script start`; then `xdbg_run` → pauses at the breakpoint
5. `xdbg_stack` / `_context` / `_eval` / `_step_*` / `_run` — inspect and step
6. `xdbg_detach` or `xdbg_stop` — end the session and free port 9003
7. `xdbg_container_disable` — turn Xdebug off (restore container performance)

## Contributing

The development and release process is described in [docs/workflow.md](docs/workflow.md) and [docs/release-workflow.md](docs/release-workflow.md). Project commands are in [AGENTS.md](AGENTS.md).

## License

MIT — see [LICENSE](LICENSE).