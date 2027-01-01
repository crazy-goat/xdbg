package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // empty => notification
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpServer struct {
	sess  *session
	tools []mcpTool

	// calls cancels a live tool call, by the key of its request id.
	callMu sync.Mutex
	calls  map[string]context.CancelCauseFunc
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if props == nil {
		m["properties"] = map[string]any{}
	}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

// stepLocalsSchema is the optional locals argument shared by run and step_*.
func stepLocalsSchema() map[string]any {
	return map[string]any{"locals": map[string]any{"type": "boolean", "default": false, "description": "also list top-level local variables (max 30 lines) after the step; default false"}}
}

func newMCP(s *session) *mcpServer {
	strMap := map[string]any{"type": "object", "description": "HTTP headers with string values; names must use RFC 7230 token characters; names that differ only in case are an error", "additionalProperties": map[string]any{"type": "string"}}
	t := []mcpTool{
		{"status", "Current debug session state and location. Also shows, one time, each script or run_command command that ended after its call, with the output that no result showed, and each such command that still runs. Also shows, one time, the script output or last_run that a cancelled call took, below cancelled_call. Late results that a cancelled status took show again as before.", obj(nil)},
		{"set_breakpoint", "Set a line breakpoint, optionally with a PHP condition expression and/or a hit count. `file` is a HOST path (absolute or project-relative); it is auto-translated to the container path. Queued if no session is active yet. Queued while the script runs; that session gets it at its next stop, if the script stops again, and xdbg keeps that session at the stop, also when the script started without breakpoints. Xdebug does not validate conditions: a condition with a syntax error or an undefined variable never stops.", obj(map[string]any{
			"file":      prop("string", "host path, e.g. src/Foo/Bar.php"),
			"line":      map[string]any{"type": "integer", "minimum": 1, "description": "1-based line"},
			"condition": prop("string", "PHP expression; the engine stops only when it is true, e.g. \"$i == 5\". Xdebug does not report syntax errors: an invalid condition never stops."),
			"hit_value": map[string]any{"type": "integer", "minimum": 0, "description": "hit count to compare with; 0 = no hit filter"},
			// No "default" key in the hit_condition schemas: >= applies only with
			// hit_value. A client that fills schema defaults into a call would send
			// hit_condition alone, and xdbg refuses that call.
			"hit_condition": map[string]any{"type": "string", "enum": []string{">=", "==", "%"}, "description": "how to compare the hit count; default >= when hit_value is set. Valid only together with hit_value. With a condition, only hits where the condition is true count."},
		}, "file", "line")},
		{"set_exception_breakpoint", "Set an exception breakpoint. Stops at the throw point when an exception is thrown, or when a PHP error occurs. `exception` is a class name without a leading backslash (subclasses match too, for example RuntimeException also stops on MyEx), or * for all exceptions and PHP errors. PHP error types are also allowed: Warning, Notice, Deprecated, Fatal error. Use Fatal error to stop only on uncaught exceptions; caught and uncaught exceptions both stop at the throw point. There is no condition filter; hit_value and hit_condition work like in set_breakpoint. Queued if no session is active yet. Queued while the script runs; that session gets it at its next stop, if the script stops again, and xdbg keeps that session at the stop, also when the script started without breakpoints.", obj(map[string]any{
			"exception":     prop("string", "exception class name (subclasses match), * for all exceptions and PHP errors, or a PHP error type such as Warning, Notice, Deprecated or Fatal error"),
			"hit_value":     map[string]any{"type": "integer", "minimum": 0, "description": "hit count to compare with; 0 = no hit filter"},
			"hit_condition": map[string]any{"type": "string", "enum": []string{">=", "==", "%"}, "description": "how to compare the hit count; default >= when hit_value is set. Valid only together with hit_value."},
		}, "exception")},
		{"set_function_breakpoint", "Set a breakpoint on a function or method call or return. Stops when the function is called (on: call, default) or returns (on: return). `function` is a function or method name, for example f or bar; Foo::bar is also accepted and is split into class Foo and method bar. Use `class` for an instance or static method. On a return stop, the return value is shown on a return_value= line only when the caller uses the result. Quirks: conditions are ignored on call and return breakpoints, so there is no condition parameter (use hit_value, or a conditional line breakpoint inside the function); function and method names are not validated, so a typo gives a breakpoint that never stops; at a return stop, location is the caller line while stack frame 0 is the function. Works live and queued like set_breakpoint. Queued while the script runs; that session gets it at its next stop, if the script stops again, and xdbg keeps that session at the stop, also when the script started without breakpoints. Reports DBGp errors.", obj(map[string]any{
			"function":      prop("string", "function or method name, e.g. f or bar; Foo::bar is also accepted and is split into class Foo and method bar"),
			"class":         prop("string", "class name for an instance or static method, e.g. Foo"),
			"on":            map[string]any{"type": "string", "enum": []string{"call", "return"}, "default": "call", "description": "stop on call (default) or on return; on return the return value is shown when the caller uses it"},
			"hit_value":     map[string]any{"type": "integer", "minimum": 0, "description": "hit count to compare with; 0 = no hit filter"},
			"hit_condition": map[string]any{"type": "string", "enum": []string{">=", "==", "%"}, "description": "how to compare the hit count; default >= when hit_value is set. Valid only together with hit_value."},
		}, "function")},
		{"breakpoint_list", "List engine, queued, and rejected breakpoints (host paths). Safe with or without an active session.", obj(nil)},
		{"breakpoint_remove", "Remove a breakpoint by engine id or local handle (e.g. q1). Use the handle from set_breakpoint or breakpoint_list to remove queued breakpoints without a session. Engine errors leave the local queue unchanged.", obj(map[string]any{"id": prop("string", "engine id or local handle (e.g. q1)")}, "id")},
		{"breakpoint_clear", "Clear ALL breakpoints (queued and applied). Safe with or without an active session.", obj(nil)},
		{"watch_add", "Add a watch expression. It is evaluated with eval in the current frame (frame 0 only) after every run/step. WARNING: expressions with side effects ($i++, method calls that change state) run on every step.", obj(map[string]any{"expression": prop("string", "PHP expression")}, "expression")},
		{"watch_remove", "Remove one watch expression.", obj(map[string]any{"id": prop("integer", "watch id from watch_list")}, "id")},
		{"watch_list", "List watch expressions with their ids. Values are evaluated now in frame 0 only when a session is paused.", obj(nil)},
		{"watch_clear", "Remove all watch expressions.", obj(nil)},
		{"request", "Fire an HTTP request at the app (any method, headers, body) and wait for the Xdebug connection. When no breakpoints are set, the script runs to completion; if it still runs at timeoutMs, or the connection is lost, the result says so. If the script stops during the run, for example at xdebug_break() or at pause, the session stays paused and the call ends at that stop: call run/step to drive, or stop/detach. When breakpoints are set, the session pauses at script start with breakpoints applied — call run/step to drive, and stop/detach when done so the HTTP request can finish.", obj(map[string]any{
			"url":       prop("string", "full URL, e.g. http://127.0.0.1:8090/api/foo"),
			"method":    map[string]any{"type": "string", "default": "GET", "description": "HTTP method (default GET)"},
			"headers":   strMap,
			"body":      prop("string", "raw request body (e.g. JSON)"),
			"timeoutMs": map[string]any{"type": "integer", "default": 15000, "description": "max wait for the Xdebug connection (default 15000)"},
		}, "url")},
		{"request_from_files", "Like request but reads headers and body from files on disk. Use files to keep sensitive header values (JWT tokens, cookies) out of tool arguments. headers_file: a JSON object with string values (one line or multiple lines), or \"Name: Value\" lines. The line format ignores blank lines and lines that start with #. Header names must use RFC 7230 token characters. Host sets the request Host, regardless of case. Names that differ only in case are an error; for a repeat of the same spelling, the last value wins. body_file: raw request body bytes. Both files must be regular files (or symlinks to them), at most 1 MiB for headers_file and 100 MiB for body_file.", obj(map[string]any{
			"url":          prop("string", "full URL, e.g. http://127.0.0.1:8090/api/foo"),
			"method":       map[string]any{"type": "string", "default": "GET", "description": "HTTP method (default GET)"},
			"headers_file": prop("string", "path to a JSON object with string values (one line or multiple lines), or Name: Value lines; the line format ignores blank lines and lines that start with #; header names must use RFC 7230 token characters; Host sets the request Host, regardless of case; names that differ only in case are an error; a regular file of at most 1 MiB; ~ and $HOME are not expanded"),
			"body_file":    prop("string", "path to body file (raw bytes), a regular file of at most 100 MiB; ~ and $HOME are not expanded"),
			"timeoutMs":    map[string]any{"type": "integer", "default": 15000, "description": "max wait for the Xdebug connection (default 15000)"},
		}, "url")},
		{"listen", "Arm the listener and block until the NEXT engine connection is adopted or the timeout ends — use for CLI/Symfony commands launched separately while listen waits. With breakpoints set, returns state=started with the script paused at its start (not the first breakpoint) — call run/step to drive. With no breakpoints set, returns state=no session when the script runs to completion, state=running if it still runs at timeoutMs, state=break if it stopped, for example at xdebug_break() or at pause (the session stays paused), and adds a line if the connection is lost. Returns an error if no engine connects within timeout.", obj(map[string]any{"timeoutMs": map[string]any{"type": "integer", "default": 30000, "description": "max wait (default 30000)"}})},
		{"run_command", "Run a command inside the container (e.g. a Symfony console command) and wait for the Xdebug connection. Like request but for CLI commands. When no breakpoints are set, the script runs to completion and the command output is returned; if it still runs at timeoutMs, or the connection is lost, the result says so. If the script stops during the run, for example at xdebug_break() or at pause, the session stays paused and the call ends at that stop: call run/step to drive, or stop/detach. A script that still runs or stopped comes with the command output so far. The line `script:` names the script that connected; an outside request can connect before the command. status shows the later end of the command. When breakpoints are set, the session pauses — call run/step to drive. On a connection timeout or a failed handshake xdbg kills the local command with its child processes and the error carries its output; the process inside the container can still be running.", obj(map[string]any{
			"command":   prop("string", "command to run in the container, e.g. \"bin/console app:my-command --option=value\""),
			"timeoutMs": map[string]any{"type": "integer", "default": 30000, "description": "max wait for the Xdebug connection (default 30000)"},
		}, "command")},
		{"run", "Resume to the next breakpoint or end. Returns the state and location (file:line). Set locals to also list top-level local variables of the current frame. If watches exist, they are evaluated and shown in a watches block after a break. When the script calls another PHP process (sub-request) that stops at a breakpoint, run, step_* and run_to_line return early; the reply names the next call.", obj(stepLocalsSchema())},
		{"run_to_line", "Continue a paused session (state started or break) until the given host file and line. Uses a temporary breakpoint and removes it afterwards, so no permanent breakpoint is left behind. Another breakpoint can stop execution first; the reply then shows that location and a note. Returns the state and location (file:line).", obj(map[string]any{
			"file": prop("string", "host path, e.g. src/Foo/Bar.php"),
			"line": map[string]any{"type": "integer", "minimum": 1, "description": "1-based line"},
		}, "file", "line")},
		{"step_into", "Step into the next line. Returns the state and location (file:line). Set locals to also list top-level local variables of the current frame. If watches exist, they are evaluated and shown in a watches block after a break.", obj(stepLocalsSchema())},
		{"step_over", "Step over the next line. Returns the state and location (file:line). Set locals to also list top-level local variables of the current frame. If watches exist, they are evaluated and shown in a watches block after a break.", obj(stepLocalsSchema())},
		{"step_out", "Step out of the current function. Returns the state and location (file:line). Set locals to also list top-level local variables of the current frame. If watches exist, they are evaluated and shown in a watches block after a break.", obj(stepLocalsSchema())},
		{"pause", "Break/pause execution. A running script is interrupted only if the engine supports asynchronous commands. Xdebug 3.3.2 does not: pause returns an error at once and the run stays pending. When pause stops the script, xdbg keeps the session, also when the script started without breakpoints. If a run or step is pending, wait for it. Otherwise check status. Use stop or detach to end the session.", obj(nil)},
		{"stack", "Call stack (host paths).", obj(nil)},
		{"context", "Variables in scope. context: 0 = locals (default), 1 = superglobals, 2 = user constants.", obj(map[string]any{
			"stackDepth": map[string]any{"type": "integer", "default": 0, "minimum": 0, "description": "stack frame, default 0"},
			"context":    map[string]any{"type": "integer", "default": 0, "minimum": 0, "maximum": 2, "description": "0 = locals (default), 1 = superglobals ($_SERVER, $_GET, $_POST, $_COOKIE, $_FILES, $_ENV, $_REQUEST, $argv, $argc), 2 = user-defined constants"},
		})},
		{"eval", "Evaluate a PHP expression in the current scope. Runs in the current frame only (frame 0); has side effects ($i++, method calls that change state).", obj(map[string]any{"expression": prop("string", "PHP expression")}, "expression")},
		{"property_get", "Get one variable/property by name. Children are listed with their full names: pass a full name back to drill in. Large arrays are paged (100 per page). Use context=1 for superglobals ($_SERVER[...]) and context=2 for constants.", obj(map[string]any{
			"name":       prop("string", "variable name or fullname as xdbg prints it, e.g. $order->items[0][\"sku\"]. xdbg quotes it."),
			"stackDepth": map[string]any{"type": "integer", "default": 0, "minimum": 0, "description": "stack frame, default 0 (0 = current function)"},
			"page":       map[string]any{"type": "integer", "default": 0, "minimum": 0, "description": "page of children, default 0. Page size is 100."},
			"depth":      map[string]any{"type": "integer", "default": 1, "minimum": 0, "maximum": 5, "description": "levels of children to show, default 1, max 5"},
			"maxData":    map[string]any{"type": "integer", "default": 4096, "minimum": 0, "description": "max bytes of a string value, default 4096, 0 = no limit"},
			"context":    map[string]any{"type": "integer", "default": 0, "minimum": 0, "maximum": 2, "description": "0 = locals (default), 1 = superglobals, 2 = user-defined constants"},
		}, "name")},
		{"property_set", "Set a variable to a PHP literal value.", obj(map[string]any{"name": prop("string", "variable name"), "value": prop("string", "PHP value")}, "name", "value")},
		{"detach", "Detach: let the script finish, drop the session.", obj(nil)},
		{"stop", "Stop: terminate the debugged script and end the session. A script that runs is not terminated at once: it ends at its next breakpoint, or runs to its end.", obj(nil)},
		{"sessions_list", "List the live debug sessions, one line each: id, state, location, fileuri, appid. `*` marks the active session. Each PHP process (sub-request, worker, parallel request) is its own session.", obj(nil)},
		{"session_select", "Make a session the active one, so that the tools without `session` act on it. Returns its status.", obj(map[string]any{"session": map[string]any{"type": "integer", "minimum": 1, "description": "session id from sessions_list"}}, "session")},
	}
	if s.statusCmd != "" {
		t = append(t, mcpTool{"container_status", "Check whether Xdebug is enabled in the container.", obj(nil)})
	}
	if s.enableCmd != "" {
		t = append(t, mcpTool{"container_enable", "Enable Xdebug in the container.", obj(nil)})
	}
	if s.disableCmd != "" {
		t = append(t, mcpTool{"container_disable", "Disable Xdebug in the container.", obj(nil)})
	}
	for _, tool := range t {
		if sessionTools[tool.Name] {
			desc := "session id from sessions_list (a positive integer, also as a string); missing or 0 = the active session"
			if tool.Name == "breakpoint_remove" {
				desc = "breakpoints are global: with several live sessions this is an error, so omit it"
			}
			tool.InputSchema["properties"].(map[string]any)["session"] = map[string]any{"type": "integer", "default": 0, "minimum": 0, "description": desc}
		}
	}
	return &mcpServer{sess: s, tools: t}
}

// sessionTools are the tools that act on one session and take `session`.
var sessionTools = map[string]bool{
	"status": true, "run": true, "run_to_line": true, "step_into": true, "step_over": true,
	"step_out": true, "pause": true, "stack": true, "context": true, "eval": true,
	"property_get": true, "property_set": true, "detach": true, "stop": true,
	"breakpoint_list": true, "breakpoint_remove": true, "watch_list": true,
}

// sessionArg reads the `session` argument; 0, also when missing, is the active
// session. A string with such a number works too, as for the other integer
// arguments. Any other value that is not a positive integer is an error, so that a
// wrong value never acts on the active session.
func sessionArg(a map[string]any) (int, error) {
	n := -1
	switch v := a["session"].(type) {
	case nil:
		n = 0
	case float64:
		if v == math.Trunc(v) && v <= math.MaxInt32 {
			n = int(v)
		}
	case int:
		n = v
	case string:
		if i, err := strconv.Atoi(v); err == nil {
			n = i
		}
	}
	if n < 0 {
		got, _ := json.Marshal(a["session"]) //nolint:errcheck // the value came from JSON
		return 0, fmt.Errorf("session must be a positive integer (see sessions_list), got %s", got)
	}
	return n, nil
}

func (m *mcpServer) serve() { m.serveIO(os.Stdin, os.Stdout) }

// serveIO runs the JSON-RPC loop: one request per line from in, one response
// per line to out. tools/call runs in its own goroutine so a blocking debug
// command (run) cannot stop the loop from reading the next request (pause,
// status, stop, detach). Response writes are serialized so lines never
// interleave.
//
// It returns after EOF or after the cancel of the session context (a signal).
// After EOF the pending calls have eofGrace to finish. Then the session shuts
// down (see session.shutdown). Nothing is written to w after the return.
func (m *mcpServer) serveIO(in io.Reader, w io.Writer) {
	rd := bufio.NewReaderSize(in, 1<<20)
	out := json.NewEncoder(w)
	var outMu sync.Mutex
	var closed atomic.Bool // no more writes
	write := func(resp *rpcResp) {
		outMu.Lock()
		defer outMu.Unlock()
		if closed.Load() {
			return
		}
		// Encode appends the newline. The client may be gone; there is nobody
		// to tell, so log.
		if err := out.Encode(resp); err != nil {
			log.Printf("write response: %v", err)
		}
	}
	var wg sync.WaitGroup
	var wgMu sync.Mutex // orders wg.Add before the last wg.Wait
	ending := false
	// The read can block after a signal, so it has its own goroutine.
	eof := make(chan struct{})
	go func() {
		defer close(eof)
		m.readRequests(rd, write, func(call func()) {
			wgMu.Lock()
			defer wgMu.Unlock()
			if !ending {
				wg.Add(1)
				go func() {
					defer wg.Done()
					call()
				}()
			}
		})
	}()
	s := m.sess
	calls := make(chan struct{})
	waitCalls := func() {
		wgMu.Lock()
		ending = true
		wgMu.Unlock()
		wg.Wait()
		close(calls)
	}
	select {
	case <-eof:
		go waitCalls()
		select {
		case <-calls:
		case <-s.ctx.Done():
		case <-time.After(s.eofGrace):
		}
	case <-s.ctx.Done():
		go waitCalls()
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.shutdownLimit)
	defer cancel()
	s.shutdown(ctx)
	select {
	case <-calls:
	case <-ctx.Done():
	}
	closed.Store(true)
	// Wait for a write that runs, unless the client does not read it.
	idle := make(chan struct{})
	go func() {
		outMu.Lock()
		defer outMu.Unlock()
		close(idle)
	}()
	select {
	case <-idle:
	case <-ctx.Done():
	}
}

// readRequests handles the requests of rd until it ends. spawn runs a tool call
// in the background.
func (m *mcpServer) readRequests(rd *bufio.Reader, write func(*rpcResp), spawn func(func())) {
	for {
		line, err := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req rpcReq
			if uerr := json.Unmarshal(line, &req); uerr != nil {
				// No usable id: JSON-RPC 2.0 wants a null id. Syntax errors are parse
				// errors; valid JSON of the wrong shape is an invalid request.
				code, msg := -32700, "parse error: "
				if json.Valid(line) {
					code, msg = -32600, "invalid request: "
				}
				log.Printf("%s%v", msg, uerr)
				write(&rpcResp{JSONRPC: "2.0", Error: &rpcErr{Code: code, Message: msg + uerr.Error()}})
			} else if req.Method == "" {
				// Valid JSON that decodes to a request without a method, e.g. `{}` or `null`.
				// Without this check it would pass for a notification and get no reply.
				log.Printf("invalid request: missing method")
				write(&rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{Code: -32600, Message: "invalid request: missing method"}})
			} else if req.Method == "tools/call" && len(req.ID) != 0 {
				// Before the next line is read, which can cancel this call.
				ctx, end := m.register(req.ID)
				spawn(func() {
					resp := m.handle(ctx, req)
					end() // before the write: the client can then use the id again
					if resp != nil {
						write(resp)
					}
				})
			} else {
				if resp := m.handle(m.sess.ctx, req); resp != nil {
					write(resp)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// handle returns the response to req, or nil when it gets none. ctx is the
// context of the call, see register.
func (m *mcpServer) handle(ctx context.Context, req rpcReq) *rpcResp {
	if len(req.ID) == 0 {
		if req.Method == "notifications/cancelled" {
			m.cancelCall(req.Params)
		}
		return nil // notification (e.g. notifications/initialized) — no reply
	}
	resp := &rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "xdbg", "version": resolvedVersion()},
		}
	case "tools/list":
		resp.Result = map[string]any{"tools": m.tools}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcErr{Code: -32602, Message: "invalid params: " + err.Error()}
			return resp
		}
		var t taken
		text, err := m.dispatch(ctx, p.Name, p.Arguments, &t)
		// A cancelled call gets no response, see waitingTools.
		if errors.Is(err, errCancelled) {
			return nil
		}
		if !waitingTools[p.Name] && m.sess.callCancelled(ctx) {
			m.sess.keepCancelled(p.Name, text, err, &t)
			return nil
		}
		if err != nil {
			resp.Result = map[string]any{"content": []any{textContent(err.Error())}, "isError": true}
		} else {
			resp.Result = map[string]any{"content": []any{textContent(text)}}
		}
	case "ping":
		resp.Result = map[string]any{}
	default:
		resp.Error = &rpcErr{Code: -32601, Message: "method not found: " + req.Method}
	}
	return resp
}

// checkArgs refuses a call that leaves out an argument the schema requires, the
// arguments that the schema of the tool does not list, and the values that do not
// have the type of the schema, so that a typing error never makes a tool act on
// another target or on an empty value. A null value is the same as a missing
// argument. An unknown tool passes; dispatch reports it.
func (m *mcpServer) checkArgs(name string, a map[string]any) error {
	i := slices.IndexFunc(m.tools, func(t mcpTool) bool { return t.Name == name })
	if i < 0 {
		return nil
	}
	props, _ := m.tools[i].InputSchema["properties"].(map[string]any)
	var unknown []string
	for _, k := range slices.Sorted(maps.Keys(a)) {
		if _, ok := props[k]; !ok && (k != "session" || a[k] != nil) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		// A tool must not act on a call that leaves out an argument its schema requires:
		// property_set without value would set an empty string. A null counts as missing, and the
		// text is the one the tools use for it ("command required"); an empty string the client
		// sends is a value and still reaches the tool.
		if required, ok := m.tools[i].InputSchema["required"].([]string); ok {
			for _, k := range required {
				// sessionArg checks session and has its own text.
				if k == "session" {
					continue
				}
				if v, present := a[k]; !present || v == nil {
					return fmt.Errorf("%s: %s required", name, k)
				}
			}
		}
		// Sorted, so that the error names the same argument on every run.
		for _, k := range slices.Sorted(maps.Keys(a)) {
			// sessionArg checks session and has its own text.
			if k == "session" || a[k] == nil {
				continue
			}
			p, _ := props[k].(map[string]any)
			if err := checkType(p["type"], a[k]); err != nil {
				return fmt.Errorf("%s: argument %q %w", name, k, err)
			}
		}
		return nil
	}
	if len(unknown) == 1 && unknown[0] == "session" {
		why := ""
		switch {
		case strings.Contains(name, "breakpoint"):
			why = ": breakpoints are global"
		case strings.HasPrefix(name, "watch_"):
			why = ": watches are global"
		}
		return fmt.Errorf("%s takes no session%s; call it again without session", name, why)
	}
	word := "argument"
	if len(unknown) > 1 {
		word = "arguments"
	}
	valid := "it takes no arguments"
	if len(props) > 0 {
		valid = "valid arguments: " + strings.Join(slices.Sorted(maps.Keys(props)), ", ")
	}
	return fmt.Errorf("%s: unknown %s %s; %s", name, word, quoteNames(unknown), valid)
}

// checkType reports whether v, a decoded JSON value that is not null, has the
// schema type typ. Integers and booleans can also come as text, in the forms
// that getInt and getBool read. getStrMap checks an object and has its own text.
// The error never shows the value, which can be long or secret.
func checkType(typ, v any) error {
	got := ""
	switch v.(type) {
	case string:
		got = "a string"
	case float64, int:
		got = "a number"
	case bool:
		got = "a boolean"
	case []any:
		got = "an array"
	case map[string]any:
		got = "an object"
	}
	want := ""
	switch typ {
	case "string":
		if _, ok := v.(string); ok {
			return nil
		}
		want = "a string"
	case "integer":
		switch n := v.(type) {
		case int:
			return nil
		case float64:
			switch {
			case n != math.Trunc(n):
				got = "a number with a fraction"
			// float64(math.MaxInt) is MaxInt+1 on 64-bit, so it does not fit.
			case n < math.MinInt || n >= math.MaxInt:
				got = "a number that is out of range"
			default:
				return nil
			}
		case string:
			_, err := strconv.Atoi(n)
			if err == nil {
				return nil
			}
			got = "a string that is not an integer"
			if errors.Is(err, strconv.ErrRange) {
				got = "a number that is out of range"
			}
		}
		want = "an integer"
	case "boolean":
		if _, ok := v.(bool); ok || v == "true" || v == "false" {
			return nil
		}
		want = "true or false"
	default:
		return nil
	}
	return fmt.Errorf("must be %s, got %s", want, got)
}

// quoteNames joins the names for an error text. The names come from the client:
// quoting keeps them on one line, and the limits keep the text short.
func quoteNames(names []string) string {
	const maxNames, maxRunes = 10, 64
	out := make([]string, 0, maxNames)
	for _, name := range names[:min(len(names), maxNames)] {
		if r := []rune(name); len(r) > maxRunes {
			out = append(out, strconv.Quote(string(r[:maxRunes]))+"...")
		} else {
			out = append(out, strconv.Quote(name))
		}
	}
	text := strings.Join(out, ", ")
	if more := len(names) - maxNames; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// maxTimeoutMs is the largest number of milliseconds that time.Duration can hold.
const maxTimeoutMs = math.MaxInt64 / int64(time.Millisecond)

// timeoutArg reads timeoutMs. A value of 0 or less uses def. It refuses a value
// that overflows time.Duration when xdbg multiplies it by time.Millisecond.
func timeoutArg(a map[string]any, def int) (time.Duration, error) {
	t := getInt(a, "timeoutMs")
	if t <= 0 {
		t = def
	}
	if int64(t) > maxTimeoutMs {
		return 0, fmt.Errorf("timeoutMs must be at most %d", maxTimeoutMs)
	}
	return time.Duration(t) * time.Millisecond, nil
}

func (m *mcpServer) call(ctx context.Context, name string, a map[string]any) (string, error) {
	return m.dispatch(ctx, name, a, &taken{})
}

// dispatch runs the tool. t gets the data that no later result shows again.
func (m *mcpServer) dispatch(ctx context.Context, name string, a map[string]any, t *taken) (string, error) {
	s := m.sess
	id := 0
	if err := m.checkArgs(name, a); err != nil {
		return "", err
	}
	if sessionTools[name] || name == "session_select" {
		var err error
		if id, err = sessionArg(a); err != nil {
			return "", err
		}
		// The same text for every tool; the method picks the session again.
		if id != 0 {
			if _, err := s.pick(id); err != nil {
				return "", err
			}
		}
	}
	switch name {
	case "status":
		return s.status(id, true, t)
	case "sessions_list":
		return s.SessionsList(), nil
	case "session_select":
		return s.SessionSelect(id, t)
	case "set_breakpoint":
		b := bp{file: getStr(a, "file"), line: getInt(a, "line"), condition: getStr(a, "condition"), hitValue: getInt(a, "hit_value"), hitCond: getStr(a, "hit_condition")}
		return s.SetBreakpoint(b)
	case "set_exception_breakpoint":
		return s.SetExceptionBreakpoint(getStr(a, "exception"), getInt(a, "hit_value"), getStr(a, "hit_condition"))
	case "set_function_breakpoint":
		return s.SetFunctionBreakpoint(getStr(a, "function"), getStr(a, "class"), getStr(a, "on"), getInt(a, "hit_value"), getStr(a, "hit_condition"))
	case "breakpoint_list":
		return s.breakpointListOf(id)
	case "breakpoint_remove":
		return s.breakpointRemoveOf(id, getStr(a, "id"))
	case "breakpoint_clear":
		return s.BreakpointClearAll()
	case "watch_add":
		return s.WatchAdd(getStr(a, "expression"))
	case "watch_remove":
		return s.WatchRemove(getInt(a, "id"))
	case "watch_list":
		return s.watchListOf(id)
	case "watch_clear":
		return s.WatchClear()
	case "request":
		headers, err := getStrMap(a, "headers")
		if err != nil {
			return "", fmt.Errorf("headers: %w", err)
		}
		timeout, err := timeoutArg(a, 15000)
		if err != nil {
			return "", err
		}
		return s.doRequest(ctx, getStr(a, "url"), getStr(a, "method"), headers, getStr(a, "body"), timeout)
	case "request_from_files":
		timeout, err := timeoutArg(a, 15000)
		if err != nil {
			return "", err
		}
		return s.doRequestFromFiles(ctx, getStr(a, "url"), getStr(a, "method"), getStr(a, "headers_file"), getStr(a, "body_file"), timeout)
	case "listen":
		timeout, err := timeoutArg(a, 30000)
		if err != nil {
			return "", err
		}
		return s.listenWait(ctx, timeout)
	case "run_command":
		timeout, err := timeoutArg(a, 30000)
		if err != nil {
			return "", err
		}
		return s.runCommand(ctx, getStr(a, "command"), timeout)
	case "run":
		return s.stepOf(ctx, id, "run", getBool(a, "locals"))
	case "run_to_line":
		return s.runToLineOf(ctx, id, getStr(a, "file"), getInt(a, "line"))
	case "step_into":
		return s.stepOf(ctx, id, "step_into", getBool(a, "locals"))
	case "step_over":
		return s.stepOf(ctx, id, "step_over", getBool(a, "locals"))
	case "step_out":
		return s.stepOf(ctx, id, "step_out", getBool(a, "locals"))
	case "pause":
		return s.stepOf(ctx, id, "break", false)
	case "stack":
		return s.stackOf(id)
	case "context":
		return s.contextOf(id, getInt(a, "stackDepth"), getInt(a, "context"))
	case "eval":
		return s.evalOf(id, getStr(a, "expression"), t)
	case "property_get":
		page := getInt(a, "page")
		if page < 0 {
			page = 0
		}
		depth := 1
		if a["depth"] != nil {
			depth = getInt(a, "depth")
		}
		if depth < 0 {
			depth = 0
		}
		if depth > 5 {
			depth = 5
		}
		maxData := 4096
		if a["maxData"] != nil {
			maxData = getInt(a, "maxData")
		}
		if maxData < 0 {
			maxData = 0
		}
		return s.propertyGetOf(id, getStr(a, "name"), getInt(a, "stackDepth"), page, depth, maxData, getInt(a, "context"))
	case "property_set":
		return s.propertySetOf(id, getStr(a, "name"), getStr(a, "value"))
	case "detach":
		return s.end(id, "detach", "detached", t)
	case "stop":
		return s.end(id, "stop", "stopped", t)
	case "container_status":
		return s.runShell(ctx, s.statusCmd)
	case "container_enable":
		return s.runShell(ctx, s.enableCmd)
	case "container_disable":
		return s.runShell(ctx, s.disableCmd)
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func textContent(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func getStr(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

func getInt(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

func getBool(m map[string]any, k string) bool {
	switch v := m[k].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

func getStrMap(m map[string]any, k string) (map[string]string, error) {
	out := map[string]string{}
	if m[k] == nil {
		return out, nil
	}
	mm, ok := m[k].(map[string]any)
	if !ok {
		return nil, errors.New("must be an object with string values")
	}
	// Sorted, so that the error names the same header on every run.
	for _, kk := range slices.Sorted(maps.Keys(mm)) {
		s, ok := mm[kk].(string)
		if !ok {
			return nil, fmt.Errorf("header %s must have a string value", shownHeaderName(kk))
		}
		out[kk] = s
	}
	return out, nil
}
