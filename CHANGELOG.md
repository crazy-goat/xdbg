# Changelog

All notable changes to this project are documented in this file.
The format is based on [Keep a Changelog](https://keepachangelog.com/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Fixed
- When `stop` or `detach` ends a session, a pending `run` or step call now says so. Before, it returned a raw network error, for example `use of closed network connection` (#207)
- The `run_command` result now names the script that connected, in the line `script: <path>` after the command output. When an outside request connects before the command, the result describes that request, and before nothing showed it. **This can break a client that compares the whole result.** (#246)
- At a stop, `run_command` now returns `output so far: …` with the command output until then, for example stderr. Before, only `status` showed it, after the end of the command. The script output is in this text, so the reply has the `stdout` block only when the command output does not have all of it. **This can break a client that compares the whole result.** (#258)
- `breakpoint_clear` and `breakpoint_remove` now add a note when the connection ends during the operation. Their `note:` lines for an engine error now cut a long message at 200 bytes, as the notes of a queued breakpoint do (#229)
- When the connection ends before xdbg sets a queued breakpoint, the `run` or step that follows now returns `no active session` with the note that names the cause (#229)
- When xdbg closes the connection after a `run` error reply or an unexpected status, the result and the `status` report now name the cause. Before, they said that the Xdebug connection closed (#229)
- `stop` and `detach` now show a `last_run` that no `status` showed, and `status` shows it with the end of a session that it lost (`last_run: session N: …`). Before, that result was lost (#247)
- A cancelled `stop` or `detach` no longer loses the engine error or `the engine did not answer …`. The next `status` shows it (#247)
- The error `no session N` now says when `status` without `session` has the report of that session (#247)

## [0.8.0] - 2026-12-30

### Changed
- A script that started without breakpoints now stays paused when it stops, for example at `xdebug_break()`. `request`, `request_from_files`, `listen`, `run_command` and `status` report the location. **The request or command now stays open until `run`, `stop` or `detach`.** Before, xdbg dropped the session at that stop (#208)

### Fixed
- `request_from_files` now returns an error for a `headers_file` or `body_file` that is not a regular file, or that is above its limit (1 MiB for `headers_file`, 100 MiB for `body_file`). Before, a FIFO blocked the call without an end, and xdbg read a file of any size. **A FIFO that has a writer no longer works. Write the data to a regular file. `<(...)` and `/dev/stdin` are also not supported.** A symlink to a regular file works (#253)
- A `request` or `run_command` whose time limit ends just after a stop no longer reports `paused at script start` for that stop. The reply now has the location of the stop (#208)
- A command without its own time limit, for example `eval` or `run`, now returns an error when the engine does not read it for 30 s, and xdbg drops the connection. Before, the call waited until `stop`, `detach` or the end of the connection. The wait for the reply still has no limit (#222)
- A late reply to a `pause` that timed out no longer counts as a skipped packet of the pending run (#222)
- With an empty `--container-exec`, the `container_*` tools now return `container-exec not configured`, as `run_command` does. Before, they ran the command on the host (#210)
- A cancelled `eval`, `stop` or `detach` no longer loses script output, and a cancelled `status` or `session_select` no longer loses `last_run` and the late results. The next `status` shows them (#252)

## [0.7.0] - 2026-12-30

### Added
- `status` now shows once how a script ended after the call that waited for it, with its unread script output (`ended: session N: …`). This includes a session whose engine closed the connection by itself. xdbg keeps 5 unread reports (#206)
- A client can now cancel a tool call with `notifications/cancelled`. The cancelled call ends and gets no response. `listen`, `request`, `run_command` and `container_*` stop their wait and their work when no session exists. `run` and the step tools leave the script running, and `status` shows the result later. Other tools run to their end. See "Cancelled calls" in the README (#230)
- `status` now shows a `run_command` command that still runs after its call (`command_running: …`). When the command ends, `status` shows once its result and the output that no result showed (`command_ended: …`) (#206)

### Changed
- `run_command` now returns `output so far: …` when the session still runs at `timeoutMs`. **This can break a client that compares the whole result.** (#206)
- A tool now returns an error when an argument value does not have the type of the schema, and the tool does nothing. **Calls that passed before can now fail.** Examples are `condition: 5`, `value: 5`, `line: 3.7`, `timeoutMs: "1m"` and `locals: "yes"`. Before, xdbg read such a value as missing, as 0 or as `false`, or removed the fraction. Integers as text (`"5"`), `"true"`, `"false"` and `null` still work (#203)
- A tool now returns an error when a required argument is missing or `null`, and the tool does nothing. Before, xdbg read a missing argument as an empty value: `property_set` without `value` set the variable to an empty string (#242)

### Fixed
- `listen` with a `timeoutMs` of 0 or less now uses the default 30000 ms, as `request`, `request_from_files` and `run_command` do. Before, a negative value ended the call at once (#212)
- `context` and `property_get` now return an error for a negative `stackDepth`, and their schema has `minimum: 0`. Before, xdbg sent the value to the engine (#212)
- A `timeoutMs` too large for the timer now returns an error. Before, the duration overflowed and could become negative (#212)
- `stop` and `detach` now show the error of the engine on a second line when the engine answers with one. Before, xdbg only wrote the error to its log. xdbg ends the session in both cases. The first line stays `stopped` or `detached` (#223)
- xdbg now keeps the session of a script that started without breakpoints at a stop when a breakpoint was set during the run, for example when the script stops at `xdebug_break()`, and when `pause` caused the stop. The breakpoint is set in that session. Before, xdbg dropped the session at that stop and the breakpoint waited for the next session. The `note:` text of the set reply changed (#227)
- A breakpoint that is set exactly when a script without breakpoints stops is now queued for the next session. Before, `set_breakpoint` returned `no active session` and the breakpoint was lost, so you had to set it again (#239)

## [0.6.0] - 2026-12-29

### Changed
- The reply of `stop` and `detach` now ends with the `stdout` block when the session has unread script output. The first line stays `stopped` or `detached`. Before, this output was lost (#190)
- **This can break a client that compares the reply of `stop` or `detach` with `stopped` or `detached`.** (#190)
- After EOF on stdin, pending calls have 500 ms to finish. Then xdbg stops them, and a stopped call can get no response. Before, xdbg waited until each call ended (#173)
- After `SIGINT`, `SIGTERM` or `SIGHUP`, xdbg exits with code 0. Before, the signal ended the process (#173)
- A command that opens `/dev/tty` stops until its time limit when xdbg runs in a terminal (#173)
- At the end, xdbg detaches every live session, so that its script runs to its end (#173)
- `run_command` and `container_*` commands run in their own process group. A timeout or a cancel kills the whole group, so a compound command leaves no child process. A command that ends by itself keeps its background jobs, unless its time limit or a cancel comes while xdbg still reads its output. After `SIGINT`, `SIGTERM` or `SIGHUP`, xdbg sends the signal to the group first (#173)
- A line, exception or function breakpoint that you set while a script runs is now set in that session at its next stop, if the script stops again. xdbg does not keep the session of a script that started without breakpoints at a stop. Before, you had to remove it and set it again. The result of the run or step says so, or says that the engine rejected it. The `note:` text of the set reply changed (#178)
- With several sessions, `breakpoint_remove` and `breakpoint_clear` now remove the breakpoint from a running session at its next stop. Before, that session kept it (#178)
- `eval` and watches show the PHP type before the value, as `context` does, for example `(string) 42` or `(int) 42`. A multi-line string block has no new label, because its header names the type (#165)
- **This can break a client that reads the `eval` result as the raw value.** (#165)
- `return_value` shows the class name of an object, as `context` does, for example `return_value=(object Foo) object Foo {2 children}` (#165)
- The `property_set` reply shows control characters of the name and the value as escapes, so it stays on one line (#165)
- A frame with no variables shows `locals: (no variables)` in the replies with `locals: true`. Before, it showed only `locals:` (#166)
- The tool schemas now have `default`, `minimum` and `maximum` keys for the parameters that have a default or a limit (#194)
- The schema of `hit_value` now has `minimum: 0`, because the server accepts 0 as no hit filter. Before, it had `minimum: 1` (#194)
- A client that checks the schema now refuses values that xdbg corrects itself: a `property_get` `depth` above 5, and a negative `depth`, `page` or `maxData` (#194)
- The descriptions of `headers_file` and `body_file` now say that xdbg does not expand `~` or `$HOME` (#194)
- Without breakpoints, the run of the script has no 10 s limit now. `request`, `request_from_files`, `listen` and `run_command` wait for it until their `timeoutMs` ends. Then they report `session still running — check status` (`listen`: `state=running`), and xdbg keeps the connection until the script ends. With `--max-sessions 1`, a new call returns `debug session already active` until then, or until `stop` or `detach` (#182)
- The running error now says `the script is still running: check status, or use stop or detach`. The end of the `already active` errors now depends on the state: a script that may still run, a paused session, a finished script, or another call that waits for an engine (#182)
- The `stop` tool description and the docs now say that `stop` and `detach` do not end a running script at once (checked with Xdebug 3.3.2) (#182)
- A tool call with an unknown argument now returns an error, and the tool does nothing. Before, xdbg ignored the argument (#189)
- **This can break a client that sends extra fields in `arguments`.** (#189)
- Fields of `params`, such as `_meta`, still work (#189)
- When the engine does not answer, the reply of `stop` and `detach` now has a second line: `the engine did not answer, so xdbg dropped the connection; the script may still run`. The first line stays `stopped` or `detached` (#168)
- A string that has only whitespace, a line break, a tab or another control character shows in quotes with escapes in `context`, `eval`, step locals, watches and `return_value` (#164, #183)
- `eval` and `property_get` show a multi-line string as a block. Each line starts with `| `, and the header gives the byte count. `eval` does not cut a string at 300 characters now, on one line or in a block (#164, #183)
- Exception messages, engine error messages, names, class names, function names, file names, breakpoint conditions, and the status, reason, breakpoint state and breakpoint id from the engine show control characters as escapes. Before, the `run` note for another session and `last_run` replaced line breaks with spaces (#164, #183)
- `run_command` and the `container_*` tools remove terminal control characters from the command output. Newlines and tabs stay; CR and CRLF become newlines (#183)

### Fixed
- With one session, `breakpoint_clear` now names each breakpoint that the engine did not remove in a note in the reply. Before, the reply said `cleared` and the engine could still stop there (#228)
- xdbg ends in a short time after EOF on stdin and after `SIGINT`, `SIGTERM` or `SIGHUP`, also with pending calls. It leaves no local command process (#173)
- A command that exits by itself at the moment of its time limit is no longer reported as stopped by xdbg (#173)
- When the engine stops after `run` or `step_*` and sends no location, the result and `status` now show `location=-`, not the location of the previous stop (#218)
- The log and the errors of `request` and `request_from_files` no longer show the user info, the query values or the fragment of the URL. They show the scheme, host, path and query names, and a URL that does not parse is not shown at all (#216)
- `stop`, `detach` and `pause` no longer wait without a limit for a blocked write of another command. `stop` and `detach` drop the connection after 500 ms (#168)
- `pause` now returns an error when the engine does not take or answer `break` within 500 ms (#168)
- A line number, stack level, `hit_count` or `hit_value` from the engine that is not a valid number does not fail the response now. An unknown line or level shows as `?`, and an unknown `hit_count` or `hit_value` counts as 0 (#160)
- `request` now returns an error when `headers` is not an object. Before, it sent the request without the headers (#175)
- `request` and `request_from_files` now reject an invalid header name from `headers` or a JSON file before they open the DBGp port (#175)
- `request` and `request_from_files` now reject a header value with a control character other than a tab before they open the DBGp port (#175)
- An error about a header now cuts the name at the first invalid character and after 64 characters, so that the part after a colon or a space, which can hold a value, is not shown (#175)
- `request` and `request_from_files` now reject a `Host` value that cannot be sent, for example one with a space. Before, xdbg sent an empty Host without an error, or failed after it opened the DBGp port (#175)
- A UTF-8 BOM at the start of a `headers_file` no longer breaks the first header (#175)
- A line with only spaces or tabs in a `headers_file` is now a blank line, and xdbg ignores it (#175)
- A value of the debugged script cannot start a new line that looks like text from xdbg (#164, #183)
- `container_enable`, `container_disable` and `container_status` now stop a command after 30 seconds and return an error with the output so far. The process inside the container can still be running (#172)
- A child process that keeps the output open no longer blocks these tools (#172)
- These tools now keep only the last 64 KiB of the command output (#172)
- A script without breakpoints that ran longer than 10 s, or lost its Xdebug connection, is no longer reported as completed. The result now says that the connection closed before the script reported its end (#182)

## [0.5.0] - 2026-12-29

### Added
- Several debug sessions at once, so that you can debug sub-requests and parallel requests (#45). **This changes behaviour by default**; `--max-sessions 1` keeps one connection at a time.
  - xdbg holds up to `--max-sessions` Xdebug connections (new flag, default 3). A connection that joins while another session is running or paused gets the breakpoints and stops only at one. When the other sessions have all finished their scripts, it pauses at the script start.
  - `run`, `step_*` and `run_to_line` return early when another session stops at a breakpoint, and the reply names the next call. `status` later shows the result once as `last_run: ...`. With `--max-sessions` above 1, these calls open the DBGp port while they run.
  - New tools `sessions_list` and `session_select`. The session tools and `watch_list` accept an optional `session`; without it they act on the active session.
  - With more than one session, `status` adds `sessions=N` and one line per session. Results that name a location add `session=N`. A finished script reports that its request stays open until `stop`.
  - Breakpoints apply to all sessions. With more than one session, xdbg shows and removes them by their handle (`q1`), and `breakpoint_remove` does not accept `session`.
  - The tools that do not take `session` return an error when it is set.
  - After `stop` or `detach`, `status` no longer shows `stdout_buffered` for that session.
- xdbg now captures the script output (DBGp `stdout -c 1`, copy mode) and returns it in a `--- stdout (N bytes) ---` block at the end of the `run`, `step_*`, `run_to_line`, `eval`, `request`, `request_from_files`, `run_command` and `listen` results. `status` shows `stdout_buffered=N bytes`. The HTTP response and the command output do not change. stderr cannot be captured. Under php-fpm the block also has the response headers. In this block only, cookie values after `Set-Cookie:`, anywhere in a line, show as `<hidden>`; other secrets, and the command output of `run_command`, are shown as printed. Control characters except newline and tab are dropped from the block; U+2028 and U+2029 become line breaks. **This changes existing results and is on by default**; `--capture-stdout=false` turns it off (#48)
- While the DBGp port is open, xdbg now accepts every extra Xdebug connection, logs its `fileuri`, `appid` and `idekey`, and closes it, so its script runs on without a debugger. `status` shows `rejected=N` and `last_rejected=...` when N is more than 0 (#44)
- `status` reports `state=running`, with no location, while `run`, `step_*` or `run_to_line` is pending (#112)

### Changed
- Each setup command after `<init>` now has a limit of 2 s, inside the 10 s limit of the whole handshake. A connection lost during the setup now gives an error that names the command. An `<init>` packet over 64 KiB is refused (#45)
- `status` and the other tools no longer wait while a script without breakpoints runs to its end; `status` shows `state=running` then, and commands that need a paused script return the running error (#45)
- The DBGp port now stays open until the setup of the first connection ends, not only until Xdebug connects. With no breakpoints, this includes the run of the script (at most 10 s). Connections in this time are closed by xdbg instead of refused by the OS (#44)
- While the state is `running` or `unknown`, `stack`, `context`, `eval`, `property_get`, `property_set`, `run`, `step_*`, `run_to_line`, and `breakpoint_remove` or `breakpoint_clear` of a breakpoint that the engine has, return an error at once. Before, they waited until the script stopped. A refused `breakpoint_clear` removes nothing (#112)
- `set_breakpoint`, `set_exception_breakpoint` and `set_function_breakpoint` now say in the reply when a running script means that the current session does not get the queued breakpoint (#112)
- A malformed DBGp packet during `run` or `step_*` now leaves the state `unknown` until the reply arrives, instead of the previous state. If the damaged packet was the reply itself, only `stop` or `detach` end this state (#112)
- `breakpoint_list` in `running` or `unknown` lists only the queued and rejected entries, with a note (#112)
- The `pause` description and docs no longer promise to interrupt a running script: Xdebug 3.3.2 does not support this (#112)
- `request` and `request_from_files` now reject header names that differ only in case, such as `X-A` and `x-a`, and send no request (#83)
- `request` now rejects a header value that is not a string, instead of dropping the header (#83)
- The `run_command` output is now limited to its last 64 KiB, also when the command succeeds. Earlier output is dropped and the reply says so (#94)

### Fixed
- An engine that closes the connection during the DBGp setup commands is no longer reported as a successful connection. `listen`, `request` and `run_command` return the error, and `status` shows `no session` (#110)
- `set_breakpoint` now shows the host path in its reply, for a queued and for an applied breakpoint, as the other tools do. Before, it showed the container path (#188)
- The busy-port message no longer names a wrong process: only a line of `lsof` whose address ends in the port counts. BusyBox `lsof` (Alpine), which lists every open file, and `lsof` warnings give no name now. A listen address that is a host name is resolved before it is compared (#170). The port stays busy when `lsof` cannot name a holder, while a holder on another address still does not block the bind
- A DBGp length line that never ends with NUL is now rejected after 20 bytes, so a client cannot grow xdbg's memory without bound. The `session started` log line now cleans control characters from `fileuri`, so a client cannot forge log lines (#180)
- `pause` during a run now returns `engine does not support async break (supports_async=0)` at once with Xdebug 3.3.2. Before, xdbg did not read the `supports_async` value of the engine, so `pause` waited until the script stopped and then returned `break error 4: unimplemented command`. A `break` that an engine accepts now replies `pause sent; ...` (#113)
- The limit of 1000 non-matching DBGp packets now applies to each command separately. A reply to another command no longer resets the count, and only the command that reaches the limit fails. The session stays open. The result of a late reply to the failed command is dropped. The error names the command. When `run` or `step_*` (also inside `run_to_line`) fails this way, the script may still be running: `status` shows the new state `unknown` with no location until the late reply arrives and restores the state. Until then, `run`, `step_*` and `run_to_line` are refused, and `stop` or `detach` are the way out (#111)
- `run_command` now cancels the command when the Xdebug connection times out or the DBGp handshake fails, and returns the output so far with the error. It kills only the local process that it started; its child processes and the process inside the container can still be running, and the error says so. A command with an established session, such as one paused at a breakpoint, stays alive (#94)
- A child that keeps the output pipe open no longer blocks the `run_command` reply: xdbg stops reading 1 s after the command exits or is killed (#94)
- `run_command` now reports the exit status and output of a command that fails just before Xdebug connects, without an extra 5 s wait (#94)
- Errors for an invalid headers file no longer show file text, which can hold a secret (#83)
- Binding a free fixed DBGp port no longer runs `lsof`, which took about 0.4-0.8 s on macOS for every `listen`, `request` and `run_command`. xdbg now first tries to listen on each conflicting address, and runs `lsof` only when that finds the port taken (#108)
- A stalled `lsof` can no longer block the DBGp port check: each `lsof` run stops at the end of the port wait, but always gets at least 2 s and never more than 5 s. When `lsof` is stopped, the port is reported as busy without a holder name (#108)
- `breakpoint_clear`, `breakpoint_remove` and the temporary breakpoint cleanup of `run_to_line` no longer send engine breakpoint ids of a previous session to a replacement engine. When the session is replaced during `breakpoint_clear`, the reply adds a note; breakpoints of the new session stay (#87)
- `set_breakpoint`, `set_exception_breakpoint` and `set_function_breakpoint` no longer record an engine id of a session that was replaced or ended while the call was in progress. The breakpoint is set again in the new session, or stays queued (#87)
- A `breakpoint_remove` that runs concurrently with another change of the breakpoint list no longer removes the wrong entry or panics (#87)
- `breakpoint_remove` no longer reports `removed` for a breakpoint that a replacement session applied again during the call. It keeps the entry and returns an error that asks for a retry with the handle (#87)
- `context`, `eval`, step locals, watches and `return_value` now show an empty string as `""`, null as `null` and an uninitialized value as `<uninitialized>`, instead of no value. `property_get` now does the same for null and uninitialized; it already showed strings in quotes. Outside `property_get`, a string is shown in quotes when its text is `null`, `<uninitialized>` or `""`, or a double-quoted Go string of one of these, at any depth. Other strings are unchanged (#101)
- `request` and `request_from_files` now cancel the HTTP request and a stalled response body read when the Xdebug connection times out or the DBGp handshake fails. A request with an established session, such as one paused at a breakpoint, stays alive (#82)
- `request` and `request_from_files` now return a `no Xdebug connection` error with the HTTP status as soon as the request finishes without an engine connection, instead of waiting for the full timeout (#82)
- `request` and `request_from_files` now report a response body that cannot be read in full as `request failed`, instead of as a finished request. An established session is not affected (#82)
- A DBGp connection that is accepted at the moment a tool gives up is no longer adopted afterwards (#82)
- A malformed, negative or out-of-range `size`, `page` or `pagesize` attribute in a DBGp `property` element no longer fails the whole `property_get` response with `parse <cmd> response`. Surrounding spaces are still accepted, and an invalid value is read as 0 (#134)
- `breakpoint_list` no longer prints an undecodable condition as if it were the condition. When the engine returns an `<expression>` that is not valid base64, the raw text is shown as `if (raw: ...)` and the decode error is logged to stderr (#132)
- The `set_breakpoint`, `set_exception_breakpoint` and `set_function_breakpoint` schemas now declare `"minimum": 1` for `hit_value`, so MCP clients that validate arguments locally reject `0` instead of it silently meaning "no hit filter" (#131)

## [0.4.0] - 2026-12-18

### Added
- `set_function_breakpoint` sets a breakpoint on a function or method call or return (`on: "call"` or `"return"`). It works live and queued, splits `Foo::bar` into class and method, rejects an empty `function` or bad `on`, validates hit counts, quotes class and function names, reports DBGp errors, and has no `condition` parameter because Xdebug ignores conditions on these breakpoints. `adopt` enables `breakpoint_details` and `breakpoint_include_return_value` (best-effort). `run` and `step_*` show `breakpoint=id=<id> <describe>` when one breakpoint fired and `return_value=(<type>) <value>` when Xdebug sends it; `breakpoint_list` shows call and return breakpoints, engine and queued (#49)
- `set_exception_breakpoint` sets an exception breakpoint for a class (subclasses match), `*` for all exceptions and PHP errors, or a PHP error type such as `Warning` or `Fatal error`. It works live and queued, shares hit-count validation with `set_breakpoint`, quotes names such as `Fatal error`, and reports DBGp errors. `run` and `step_*` show an `exception=` line with the class, code when present, and message cut at 500 bytes. After a `Fatal error` break, the reply adds a shutdown note, `stack` returns a shutdown no-stack message, and `context`, `property_get` and step locals return an error without sending `context_get` or `property_get` (Xdebug 3.5 crashes there); `eval` still works. `breakpoint_list` shows engine and queued exception breakpoints (#39)
- `run_to_line` continues a paused session to a host file and line with a temporary DBGp breakpoint (`breakpoint_set -r 1`) and `run`. It removes the temporary breakpoint in every case, never queues it, reports another breakpoint that stops first, and reports when the script ends before the line (#42)
- Watch expressions: `watch_add`, `watch_remove`, `watch_list` and `watch_clear` manage up to 20 watch expressions that persist across sessions. Every `run` and `step_*` that stops with `status=break` evaluates the watches in frame 0 with DBGp `eval` and appends a `watches:` block after the location and locals. An error in one watch shows in its line and does not hide the others. Watches are not evaluated after `pause` or any status other than `break`. The tool descriptions and docs warn about side effects and frame 0 (#47)
- `run`, `step_into`, `step_over` and `step_out` accept an optional `locals` parameter (default false). When it is true and the step pauses at a break, the reply also lists up to 30 top-level local variables of frame 0 with values cut at 120 bytes. The tool sets the session `max_depth` to 0 for the lookup and restores it afterwards. The step reply always includes the location (#43)

## [0.3.2] - 2026-12-18

### Changed
- The README now recommends the prebuilt release binary as the primary install method and links to `install.md` for the full steps and checksum verification. `go install` is no longer marked as recommended (#52)

### Fixed
- The MCP config examples, the flags reference and the `--xdebug-*-cmd` flag help no longer repeat the `--container-exec` prefix, and the flags reference shows the real `--local-root` default (#61)

## [0.3.1] - 2026-12-18

### Added
- `context` and `property_get` accept a `context` parameter: 0 = locals (default), 1 = superglobals (`$_SERVER`, `$_GET`, `$_POST`, and others), 2 = user-defined constants. `property_get` uses the context for the DBGp `-c` flag, so superglobal entries and constants can be read by name. An invalid context id returns an error (#41)
- `property_get` lists children with their full names, supports paging with `page`, child depth with `depth` (restoring the session `max_depth` afterwards), and string size limits with `maxData`. It shows object class names, page information, string size notes, and cuts output at 64 KB (#40)
- `set_breakpoint` accepts optional `condition`, `hit_value` and `hit_condition` parameters for conditional and hit-count breakpoints. Live and queued breakpoints share one `bp.setArgs()` builder, `breakpoint_list` shows conditions, hit filters and hit counts, and the tool warns that Xdebug does not validate conditions (#38)
- `--listen-addr` chooses the address the DBGp listener binds to, `0.0.0.0` by default, so a laptop can keep the debug port off the network with `--listen-addr 127.0.0.1`. It takes an IP literal, so a name such as `localhost` is rejected instead of binding whichever address it resolves to first (#46)

### Changed
- The port-conflict check compares the address the DBGp listener binds to with the address lsof reports for the holder, so a debugger listening on another address is no longer reported as holding the port (#46)

### Fixed
- A base64-encoded string value keeps its leading and trailing whitespace after decoding, so a string such as `"  x  "` or one made only of spaces is no longer shown trimmed or empty in `context`, `eval` and `property_get` (#88)
- The DBGp handshake only accepts an `<init>` packet as the first packet of a connection. Any other root element now fails the handshake with a `parse init` error and drops the connection, instead of starting the session (#103)
- A relative or empty `--local-root` is resolved against the working directory and a relative `--docker-root` is rejected before the session starts, so a breakpoint can no longer be sent with a relative `file://` URI that Xdebug never matches (#78)
- The DBGp reader now gives up after exactly `maxSkippedPackets` (1000) non-matching packets, as the `no response with transaction_id` error says, instead of reading one more (#102)
- A malformed or out-of-range `numchildren` attribute in a DBGp `property` element no longer fails the whole response with `parse <cmd> response`. Surrounding spaces are still accepted, and an invalid or negative value falls back to the number of child elements that were received (#100)

## [0.3.0] - 2026-10-07

### Fixed
- MCP `tools/call` requests now run concurrently and DBGp replies are routed to the right command by `transaction_id` through a per-connection reader goroutine. `xdbg_pause` can now interrupt a running `xdbg_run`, and `status`, `stop` and `detach` answer while a `run` is pending. When the engine reports `supports_async=0`, `xdbg_pause` returns `engine does not support async break (supports_async=0)` instead of blocking (#25)
- `run_command` now watches the container command and returns as soon as it exits when no Xdebug connection arrives, reporting the command output and exit status (or that Xdebug is off) instead of waiting for the full timeout and losing the output. A short grace still honours an engine that connects just before the process exits (#58)
- The DBGp listener now closes as soon as the first Xdebug connection is accepted, so a second Xdebug connection is refused at once instead of hanging in the listen backlog while `adopt()` runs a breakpoint-free script to completion. This no longer delays an unrelated PHP request by the full runtime of the first script (#34)
- DBGp replies are now matched by root element and `transaction_id` instead of taking the next packet. `<stream>`, `<notify>` and non-matching `<response>` packets are skipped (and logged), so an unsolicited or injected reply can no longer desync the session (#33)
- A client error racing Xdebug's `Accept` now cancels an accepted connection that has not yet been reported, preventing an orphan paused session from blocking later requests (#95)
- `xdbg --version` and the MCP `serverInfo.version` now fall back to the module build info when the `-ldflags` value is absent, so `go install github.com/crazy-goat/xdbg@vX.Y.Z` reports the tag instead of `dev`. Local builds and branch installs such as `@main` still report `dev`, and release binaries keep reporting the tag from `-ldflags` (#54)
- `listen`, `request`, `request_from_files` and `run_command` now keep waiting when Xdebug connects just before the accept timeout and the DBGp handshake finishes after it, instead of reporting "no engine connected" and leaving an orphan paused session. The handshake has its own deadline, and a timeout drops the accepted connection so the next `listen` works (#27)
- `xdbg` without the `mcp` subcommand accepts the same flags as `xdbg mcp` (#60)
- Session status now clears the last paused source location when Xdebug resumes, stops, detaches, or disconnects (#36)
- `summarize` now truncates long property values at 300 runes instead of 300 bytes and adds an ellipsis without splitting UTF-8 characters (#56)
- `context_get`, `property_get` and `eval` now report a property's real child count from `numchildren` instead of the size of the first received page, so a 300-element array shows `array {300 children}`; empty arrays and objects show `{0 children}` instead of an empty value (#35)
- DBGp commands now quote and escape property names and encode file URIs. Breakpoints and property access support spaces, quotes, backslashes, and non-ASCII characters. Host locations decode file URIs, but plain paths retain literal percent sequences. Property names reject NUL bytes; breakpoint removal rejects non-numeric engine ids and retains local handles (#26)
- `breakpoint_remove` now accepts stable local handles (`q1`, `q2`, ...) to remove queued breakpoints without a session. Queued replies and queued or rejected list entries show the handles. Empty ids return an error without a state change. Failed engine removal leaves the local queue unchanged; `breakpoint_clear` remains best-effort (#29)
- `example/bin/set-xdebug-on` and `set-xdebug-off` now call the `xdebug-on` / `xdebug-off` scripts in the container and fail when the change fails (#59)
- `request_from_files` now accepts JSON headers files on one line or multiple lines. JSON files reject non-string values, including `null`, but accept empty strings. The line format rejects empty or invalid header names. Both request tools now honor `Host` headers, regardless of case. HTTP client errors return immediately instead of a misleading Xdebug timeout. The headers file descriptions now agree with the supported formats (#30)
- `breakpoint_list` now lists queued breakpoints as host paths without an active session and returns `(none)` for an empty list. With an active session, it lists engine breakpoints and queued entries without engine ids. Rejected entries retain their error text in both cases (#28)
- DBGp `<error>` responses now return command errors with the engine code and message instead of success. Engine errors do not close the session. A failed live breakpoint is not stored. Rejected queued breakpoints appear in stderr logs and `breakpoint_list`. `property_set` also returns an error for `success="0"` (#24)
- Path translation now respects directory boundaries and preserves `/` as a root. Root comparisons and suffix extraction use clean paths, so dot segments and repeated separators do not select the wrong root. An empty `--docker-root` resolves relative paths under the local root and leaves engine paths unchanged. When roots overlap, the more specific root takes precedence for breakpoint paths (#23)
- Invalid DBGp payload lengths no longer crash the MCP server or cause excessive allocation. xdbg rejects negative lengths and lengths above 64 MiB. A missing or invalid trailing NUL now causes an error and closes the engine connection (#22)

## [0.2.0] - 2026-10-06

### Added
- Unit tests for DBGp packet framing and XML parsing (`dbgp.go`), property decoding/summarizing, and the `--local-root` / `--docker-root` path translation (`session.go`), including malformed and truncated input (#3)
- `xdbg --version` prints the release version, and the MCP `serverInfo` reports the same value; `release.yaml` injects it from the tag with `-X main.version` (local builds report `dev`) (#4)
- `install.md` documents installing from the prebuilt release binaries (linux/darwin, amd64/arm64) and verifying them with `checksums.txt` (#5)
- `bin/lint.sh` runs `go vet`, golangci-lint (with the gofmt check) and shellcheck; `--fix` runs `golangci-lint fmt` first. CI has a single `lint` job that runs it; `dbgp.go` is now gofmt-formatted (#11)
- `docs/workflow.md` and `docs/release-workflow.md` follow the shared crazy-goat templates; project commands live in the new `AGENTS.md` (#1)
- `bin/` has the shared issue and worktree helper scripts, plus `worktree-setup.sh` and `worktree-teardown.sh` (#1)
- CI: `go vet`, `golangci-lint`, `go test -race` and `go build` with the aggregate `ci-ok` check; heavy jobs are skipped for documentation-only changes (#1)
- Release workflow: pushing a `vX.Y.Z` tag builds `xdbg` for linux and darwin (amd64, arm64) and publishes a GitHub release with notes from this file (#1)
- Dependabot for Go modules and GitHub Actions (#1)
- Issue forms and a pull request template (#1)

### Changed
- The example Docker Compose stack publishes its host port through `XDBG_EXAMPLE_PORT` (default `8888`) (#1)
- The MCP server reports itself as `xdbg` instead of `docker-xdebug` in `serverInfo.name` (#4)

### Fixed
- A JSON message without a `method` (for example `{}` or `null`) now gets a `-32600` invalid request error instead of being taken for a notification and dropped silently (#18)
- The MCP server answers a line that is not valid JSON with a `-32700` parse error (or `-32600` for valid JSON that is not a request) and a null id, and logs it, instead of dropping it silently and leaving the client waiting (#15)
- A failed DBGp handshake (unreadable or malformed init packet) now wakes `request`, `listen` and `run_command` at once with a "handshake failed" error, instead of letting them wait for the full timeout and report a misleading "is Xdebug enabled?" message (#14)
- Malformed `tools/call` params now return a JSON-RPC `-32602` error instead of calling a tool named `""`; a failed write of a response to stdout is logged to stderr; a malformed DBGp init packet drops the connection and a malformed DBGp response is returned as an error instead of an empty response. The four `//nolint:errcheck` comments are gone (#2)
