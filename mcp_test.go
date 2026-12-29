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
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func decodeResponses(t *testing.T, raw string) []rpcResp {
	t.Helper()
	var out []rpcResp
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var r rpcResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("bad response line %q: %v", line, err)
		}
		out = append(out, r)
	}
	return out
}

func TestToolsCallMalformedParams(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for name, params := range map[string]string{
		"string params": `"nope"`,
		"array params":  `[1,2]`,
		"bad name type": `{"name":42}`,
		"bad arguments": `{"name":"status","arguments":"x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(params)})
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("want JSON-RPC error -32602, got %+v", resp)
			}
			if resp.Result != nil {
				t.Fatalf("an error response must carry no result, got %v", resp.Result)
			}
		})
	}
}

func TestToolsCallValidParams(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"status","arguments":{}}`)})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("valid call failed: %+v", resp)
	}
}

func TestSetBreakpointSchemaHasConditionParams(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %T", resp.Result)
	}
	tools, ok := res["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools/list tools = %T", res["tools"])
	}
	for _, tool := range tools {
		if tool.Name != "set_breakpoint" {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("set_breakpoint schema has no properties")
		}
		for _, name := range []string{"condition", "hit_value", "hit_condition"} {
			if _, ok := props[name]; !ok {
				t.Errorf("set_breakpoint schema is missing %q", name)
			}
		}
		hv, ok := props["hit_value"].(map[string]any)
		if !ok {
			t.Fatalf("hit_value schema = %T", props["hit_value"])
		}
		if hv["type"] != "integer" || hv["minimum"] != 0 {
			t.Errorf("hit_value schema = %v; want type integer with minimum 0", hv)
		}
		hc, ok := props["hit_condition"].(map[string]any)
		if !ok {
			t.Fatalf("hit_condition schema = %T", props["hit_condition"])
		}
		enum, ok := hc["enum"].([]string)
		if !ok || len(enum) != 3 || enum[0] != ">=" || enum[1] != "==" || enum[2] != "%" {
			t.Errorf("hit_condition enum = %v; want >=, ==, %%", hc["enum"])
		}
		return
	}
	t.Fatal("tools/list has no set_breakpoint tool")
}

func TestBreakpointSchemasAcceptZeroHitValue(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	found := 0
	for _, tool := range resp.Result.(map[string]any)["tools"].([]mcpTool) {
		switch tool.Name {
		case "set_breakpoint", "set_exception_breakpoint", "set_function_breakpoint":
		default:
			continue
		}
		found++
		hv, ok := tool.InputSchema["properties"].(map[string]any)["hit_value"].(map[string]any)
		if !ok || hv["type"] != "integer" || hv["minimum"] != 0 {
			t.Errorf("%s hit_value schema = %v; want type integer with minimum 0", tool.Name, hv)
		}
	}
	if found != 3 {
		t.Fatalf("found %d breakpoint tools, want 3", found)
	}
}

// The keys state what the code does with the argument; see the readers in
// mcp.go, multi.go, httpreq.go and session.go.
func TestSchemaDefaultsAndLimits(t *testing.T) {
	want := map[string]string{
		"request.method":                     "default=GET",
		"request.timeoutMs":                  "default=15000",
		"request_from_files.method":          "default=GET",
		"request_from_files.timeoutMs":       "default=15000",
		"listen.timeoutMs":                   "default=30000",
		"run_command.timeoutMs":              "default=30000",
		"run.locals":                         "default=false",
		"step_into.locals":                   "default=false",
		"step_over.locals":                   "default=false",
		"step_out.locals":                    "default=false",
		"set_breakpoint.line":                "minimum=1",
		"set_breakpoint.hit_value":           "minimum=0",
		"set_exception_breakpoint.hit_value": "minimum=0",
		"set_function_breakpoint.on":         "default=call",
		"set_function_breakpoint.hit_value":  "minimum=0",
		"run_to_line.line":                   "minimum=1",
		"context.stackDepth":                 "default=0 minimum=0",
		"context.context":                    "default=0 minimum=0 maximum=2",
		"property_get.stackDepth":            "default=0 minimum=0",
		"property_get.page":                  "default=0 minimum=0",
		"property_get.depth":                 "default=1 minimum=0 maximum=5",
		"property_get.maxData":               "default=4096 minimum=0",
		"property_get.context":               "default=0 minimum=0 maximum=2",
		"session_select.session":             "minimum=1",
	}
	for name := range sessionTools {
		want[name+".session"] = "default=0 minimum=0"
	}
	got := map[string]string{}
	for _, tool := range allTools() {
		for name, p := range tool.InputSchema["properties"].(map[string]any) {
			var keys []string
			for _, key := range []string{"default", "minimum", "maximum"} {
				if v, ok := p.(map[string]any)[key]; ok {
					keys = append(keys, fmt.Sprintf("%s=%v", key, v))
				}
			}
			if keys != nil {
				got[tool.Name+"."+name] = strings.Join(keys, " ")
			}
		}
	}
	all := maps.Clone(want)
	maps.Copy(all, got)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if got[name] != want[name] {
			t.Errorf("%s: keys %q, want %q", name, got[name], want[name])
		}
	}
}

func TestPathArgumentsSayThatTheyAreNotExpanded(t *testing.T) {
	found := 0
	for _, tool := range allTools() {
		if tool.Name != "request_from_files" {
			continue
		}
		for _, name := range []string{"headers_file", "body_file"} {
			p, _ := tool.InputSchema["properties"].(map[string]any)[name].(map[string]any)
			if d, _ := p["description"].(string); !strings.Contains(d, "~ and $HOME are not expanded") {
				t.Errorf("%s description = %q", name, d)
			}
			found++
		}
	}
	if found != 2 {
		t.Fatalf("found %d path arguments, want 2", found)
	}
}

func TestRunToLineSchemaRequiresFileAndLine(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res := resp.Result.(map[string]any)
	tools := res["tools"].([]mcpTool)
	for _, tool := range tools {
		if tool.Name != "run_to_line" {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("run_to_line schema has no properties")
		}
		for _, name := range []string{"file", "line"} {
			if _, ok := props[name]; !ok {
				t.Errorf("run_to_line schema is missing %q", name)
			}
		}
		required, ok := tool.InputSchema["required"].([]string)
		if !ok || !slices.Equal(required, []string{"file", "line"}) {
			t.Errorf("run_to_line required = %v; want [file line]", tool.InputSchema["required"])
		}
		return
	}
	t.Fatal("tools/list has no run_to_line tool")
}

func TestToolDescriptions_RequestMentionsBreakpoints(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, tool := range m.tools {
		if tool.Name != "request" {
			continue
		}
		desc := tool.Description
		if strings.Contains(desc, "Does NOT pause") {
			t.Fatalf("request description still says it never pauses: %q", desc)
		}
		for _, want := range []string{"no breakpoints", "runs to completion", "breakpoints are set", "pauses at script start", "run/step", "stop/detach", "a breakpoint was set during the run", "pause stopped it"} {
			if !strings.Contains(desc, want) {
				t.Errorf("request description missing %q: %q", want, desc)
			}
		}
		return
	}
	t.Fatal("tools/list has no request tool")
}

// A script that started without breakpoints can stop, and xdbg can keep its
// session. Both calls that wait for a run say so (#240).
func TestToolDescriptions_RunCommandMentionsPause(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, tool := range m.tools {
		if tool.Name != "run_command" {
			continue
		}
		for _, want := range []string{"no breakpoints", "runs to completion", "breakpoints are set", "a breakpoint was set during the run", "pause stopped it"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("run_command description missing %q: %q", want, tool.Description)
			}
		}
		return
	}
	t.Fatal("tools/list has no run_command tool")
}

func TestToolDescriptions_ListenBlocks(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, tool := range m.tools {
		if tool.Name != "listen" {
			continue
		}
		desc := tool.Description
		for _, want := range []string{"block until", "state=started", "state=no session", "paused at its start", "not the first breakpoint", "run/step"} {
			if !strings.Contains(desc, want) {
				t.Errorf("listen description missing %q: %q", want, desc)
			}
		}
		return
	}
	t.Fatal("tools/list has no listen tool")
}

func TestPropertyGetToolSchema(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %T", resp.Result)
	}
	tools, ok := res["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools/list tools = %T", res["tools"])
	}
	for _, tool := range tools {
		if tool.Name != "property_get" {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("property_get schema has no properties")
		}
		for _, name := range []string{"page", "depth", "maxData"} {
			if _, ok := props[name]; !ok {
				t.Errorf("property_get schema is missing %q", name)
			}
		}
		return
	}
	t.Fatal("tools/list has no property_get tool")
}

func TestContextToolSchema(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %T", resp.Result)
	}
	tools, ok := res["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools/list tools = %T", res["tools"])
	}
	for _, name := range []string{"context", "property_get"} {
		found := false
		for _, tool := range tools {
			if tool.Name != name {
				continue
			}
			found = true
			props, ok := tool.InputSchema["properties"].(map[string]any)
			if !ok {
				t.Fatalf("%s schema has no properties", name)
			}
			p, ok := props["context"].(map[string]any)
			if !ok || p["type"] != "integer" {
				t.Errorf("%s schema context = %v; want an integer property", name, props["context"])
			}
		}
		if !found {
			t.Fatalf("tools/list has no %s tool", name)
		}
	}
}

func TestToolsCallBadContextIsError(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, body := range []string{
		`{"name":"context","arguments":{"context":5}}`,
		`{"name":"property_get","arguments":{"name":"$x","context":5}}`,
	} {
		resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(body)})
		if resp == nil || resp.Error != nil {
			t.Fatalf("tools/call failed: %+v", resp)
		}
		res, ok := resp.Result.(map[string]any)
		if !ok || res["isError"] != true {
			t.Fatalf("%s must return isError: true, got %+v", body, resp.Result)
		}
	}
}

func TestToolsCallSetBreakpointEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="breakpoint_set"><error code="200"><message>breakpoint could not be set</message></error></response>`)
	m := newMCP(s)

	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"set_breakpoint","arguments":{"file":"a.php","line":3}}`)})
	if resp == nil || resp.Error != nil {
		t.Fatalf("set_breakpoint must return a tool result, got %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok || res["isError"] != true {
		t.Fatalf("set_breakpoint must return isError: true, got %+v", resp)
	}
	if text := fmt.Sprint(res["content"]); !strings.Contains(text, "breakpoint_set error 200: breakpoint could not be set") {
		t.Fatalf("set_breakpoint result = %v, want the engine code and message", res)
	}
	if len(s.pending) != 0 {
		t.Fatalf("a rejected breakpoint must not be stored, got %+v", s.pending)
	}
}

func TestToolsCallBreakpointRemoveEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	s.pending = []bp{applied(s, "1001", bp{file: "/d/a.php", line: 3, qid: "q1"})}
	go eng.respond(`<response command="breakpoint_remove"><error code="205"><message>no such breakpoint</message></error></response>`)
	m := newMCP(s)

	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"breakpoint_remove","arguments":{"id":"q1"}}`)})
	if resp == nil || resp.Error != nil {
		t.Fatalf("breakpoint_remove must return a tool result, got %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok || res["isError"] != true {
		t.Fatalf("breakpoint_remove must return isError: true, got %+v", resp)
	}
	if text := fmt.Sprint(res["content"]); !strings.Contains(text, "breakpoint_remove error 205: no such breakpoint") {
		t.Fatalf("breakpoint_remove result = %v; want the engine code and message", res)
	}
	if len(s.pending) != 1 || engineIDAt(s, 0) != "1001" || s.pending[0].qid != "q1" {
		t.Fatalf("pending = %+v; an engine error must retain the local breakpoint", s.pending)
	}
}

func TestToolsCallBreakpointRemoveEmptyID(t *testing.T) {
	s := newSession("/l", "/d")
	for _, file := range []string{"a.php", "b.php"} {
		if _, err := s.SetBreakpoint(bp{file: file, line: 3}); err != nil {
			t.Fatal(err)
		}
	}
	m := newMCP(s)

	for _, arguments := range []string{`{}`, `{"id":""}`} {
		resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"breakpoint_remove","arguments":` + arguments + `}`)})
		if resp == nil || resp.Error != nil {
			t.Fatalf("breakpoint_remove must return a tool result, got %+v", resp)
		}
		res, ok := resp.Result.(map[string]any)
		if !ok || res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "id required") {
			t.Fatalf("breakpoint_remove result = %v; want an id required tool error", resp)
		}
		if len(s.pending) != 2 {
			t.Fatalf("pending = %+v; an empty or missing id must not change state", s.pending)
		}
	}
}

func TestToolsCallListenBadInit(t *testing.T) {
	for _, length := range []string{"-1", "999999999999999", "9999999999"} {
		t.Run(length, func(t *testing.T) {
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			t.Cleanup(s.closeLn)
			requireConnected := startEngine(t, s, func(c net.Conn) {
				if _, err := c.Write([]byte(length + "\x00")); err != nil {
					t.Errorf("engine write: %v", err)
				}
			})

			m := newMCP(s)
			start := time.Now()
			resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"listen","arguments":{"timeoutMs":10000}}`)})
			requireConnected()
			if resp == nil || resp.Error != nil {
				t.Fatalf("listen must return a tool result, got %+v", resp)
			}
			res, ok := resp.Result.(map[string]any)
			if !ok || res["isError"] != true {
				t.Fatalf("listen must return an error result, got %+v", resp)
			}
			text := fmt.Sprint(res["content"])
			if !strings.Contains(text, "handshake failed") || !strings.Contains(text, "read init") || !strings.Contains(text, "bad length "+length) {
				t.Fatalf("listen result = %v, want a handshake error for the bad length", res)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("listen took %s, it must not wait for the timeout", time.Since(start))
			}
		})
	}
}

func TestInitializeServerInfo(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	serverInfo := func() map[string]any {
		t.Helper()
		resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "initialize"})
		if resp.Error != nil || resp.Result == nil {
			t.Fatalf("initialize failed: %+v", resp)
		}
		res, ok := resp.Result.(map[string]any)
		if !ok {
			t.Fatalf("result is not an object: %T", resp.Result)
		}
		info, ok := res["serverInfo"].(map[string]any)
		if !ok {
			t.Fatalf("serverInfo is not an object: %T", res["serverInfo"])
		}
		return info
	}

	info := serverInfo()
	if info["name"] != "xdbg" {
		t.Fatalf("serverInfo.name = %v, want xdbg", info["name"])
	}
	if info["version"] != resolvedVersion() {
		t.Fatalf("serverInfo.version = %v, want the resolved version %q", info["version"], resolvedVersion())
	}

	// The version is injected at build time (-ldflags -X main.version); the
	// serverInfo must read it rather than a hardcoded string.
	old := version
	version = "1.2.3"
	t.Cleanup(func() { version = old })
	if got := serverInfo()["version"]; got != "1.2.3" {
		t.Fatalf("serverInfo.version = %v, want the injected 1.2.3", got)
	}
}

func TestServeIORepliesPerLine(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	in := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":"bad"}` + "\n"
	var out bytes.Buffer
	m.serveIO(strings.NewReader(in), &out)
	got := decodeResponses(t, out.String())
	if len(got) != 2 || got[0].Error != nil || got[1].Error == nil || got[1].Error.Code != -32602 {
		t.Fatalf("unexpected responses: %+v", got)
	}
}

func TestServeIOParseError(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	in := `{"jsonrpc":"2.0","id":1,"method":` + "\n" + // truncated JSON
		"\n" + // blank lines get no reply
		`[1,2]` + "\n" + // valid JSON, not a request object
		`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"
	var out bytes.Buffer
	m.serveIO(strings.NewReader(in), &out)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d responses, want 3: %q", len(lines), out.String())
	}
	for i, want := range []int{-32700, -32600} {
		var r struct {
			ID    json.RawMessage `json:"id"`
			Error *rpcErr         `json:"error"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
			t.Fatalf("response %d: %v", i, err)
		}
		if string(r.ID) != "null" || r.Error == nil || r.Error.Code != want {
			t.Fatalf("response %d = %s, want error %d with id null", i, lines[i], want)
		}
	}
	// The server keeps serving after bad input.
	got := decodeResponses(t, lines[2])
	if len(got) != 1 || got[0].Error != nil || string(got[0].ID) != "2" {
		t.Fatalf("ping after garbage: %+v", got)
	}
}

func TestServeIOMissingMethod(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	in := `{}` + "\n" +
		`null` + "\n" +
		`{"jsonrpc":"2.0","id":7}` + "\n" + // id but no method: the reply keeps the id
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" // a real notification: no reply
	var out bytes.Buffer
	m.serveIO(strings.NewReader(in), &out)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d responses, want 3: %q", len(lines), out.String())
	}
	for i, wantID := range []string{"null", "null", "7"} {
		var r struct {
			ID    json.RawMessage `json:"id"`
			Error *rpcErr         `json:"error"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
			t.Fatalf("response %d: %v", i, err)
		}
		if string(r.ID) != wantID || r.Error == nil || r.Error.Code != -32600 {
			t.Fatalf("response %d = %s, want error -32600 with id %s", i, lines[i], wantID)
		}
	}
}

type failingWriter struct{ calls int }

func (w *failingWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, errors.New("broken pipe")
}

func TestServeIOLogsWriteErrors(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	in := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"
	w := &failingWriter{}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	m.serveIO(strings.NewReader(in), w)
	if !strings.Contains(logs.String(), "write response: broken pipe") {
		t.Fatalf("write error was not logged: %q", logs.String())
	}
	// json.Encoder keeps its first error, so only one write reaches the writer. The point is
	// that serveIO logs the failure and returns at EOF instead of panicking or hanging.
	if w.calls < 1 {
		t.Fatalf("want the first response attempted, got %d writes", w.calls)
	}
}

// TestServeIOConcurrentCalls checks that a blocking tools/call (run) does not
// stop the loop from handling the next request (status): the status reply must
// arrive first, and every emitted line must be valid JSON.
func TestServeIOConcurrentCalls(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.startReader()
	m := newMCP(s)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outW.Close() })
	lines := make(chan string, 8)
	go func() {
		br := bufio.NewReader(outR)
		for {
			line, err := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				lines <- string(line)
			}
			if err != nil {
				return
			}
		}
	}()
	serveDone := make(chan struct{})
	go func() {
		m.serveIO(inR, outW)
		close(serveDone)
	}()

	// The engine reads the run command but never answers it. Signal when it has
	// the command so the test never tears down while readCmd is still blocked
	// (which would make it report an error after the test completed).
	runRead := make(chan struct{})
	go func() {
		eng.readCmd()
		close(runRead)
	}()

	write := func(id, name string) {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"%s","arguments":{}}}`, id, name)
		if _, err := inW.Write([]byte(req + "\n")); err != nil {
			t.Errorf("write request: %v", err)
		}
	}
	write("1", "run")
	write("2", "status")

	var first string
	select {
	case first = <-lines:
	case <-time.After(time.Second):
		t.Fatal("no response within 1s; the status call did not run while run was pending")
	}
	got := decodeResponses(t, first)
	if len(got) != 1 || string(got[0].ID) != "2" {
		t.Fatalf("first response = %s; want the status reply (id 2) before the pending run", first)
	}
	if got[0].Error != nil {
		t.Fatalf("status reply error: %+v", got[0].Error)
	}

	// The engine must have read the run command before we tear anything down.
	select {
	case <-runRead:
	case <-time.After(time.Second):
		t.Fatal("the engine did not receive the run command")
	}

	// Any further line must also be valid JSON.
	select {
	case line := <-lines:
		_ = decodeResponses(t, line)
	default:
	}

	// Release the pending run so serveIO can finish, then end the input.
	_ = eng.conn.Close()
	_ = inW.Close()
	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("serveIO did not return after the run was released")
	}
}

func TestWatchToolsListed(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %T", resp.Result)
	}
	tools, ok := res["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools/list tools = %T", res["tools"])
	}
	want := map[string]bool{"watch_add": false, "watch_remove": false, "watch_list": false, "watch_clear": false}
	for _, tool := range tools {
		if _, relevant := want[tool.Name]; relevant {
			want[tool.Name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tools/list has no %s tool", name)
		}
	}
}

func TestWatchToolDescriptionsWarnSideEffectsAndFrame0(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, tool := range m.tools {
		switch tool.Name {
		case "watch_add":
			for _, want := range []string{"side effect", "frame 0"} {
				if !strings.Contains(strings.ToLower(tool.Description), want) {
					t.Errorf("watch_add description missing %q: %q", want, tool.Description)
				}
			}
		case "watch_list":
			if !strings.Contains(strings.ToLower(tool.Description), "frame 0") {
				t.Errorf("watch_list description missing frame 0 warning: %q", tool.Description)
			}
		case "eval":
			for _, want := range []string{"side effect", "frame 0"} {
				if !strings.Contains(strings.ToLower(tool.Description), want) {
					t.Errorf("eval description missing %q: %q", want, tool.Description)
				}
			}
		}
	}
}

func TestToolsCallWatchAddAndList(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"watch_add","arguments":{"expression":"$i"}}`)})
	if resp == nil || resp.Error != nil {
		t.Fatalf("watch_add call failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("watch_add result = %T", resp.Result)
	}
	content, ok := res["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("watch_add content = %v", res["content"])
	}
	text, ok := content[0].(map[string]any)["text"].(string)
	if !ok || text != "watch 1 added: $i" {
		t.Fatalf("watch_add text = %q; want watch 1 added: $i", text)
	}

	resp = m.handle(context.Background(), rpcReq{ID: json.RawMessage(`2`), Method: "tools/call", Params: json.RawMessage(`{"name":"watch_list","arguments":{}}`)})
	res, _ = resp.Result.(map[string]any)
	content, _ = res["content"].([]any)
	text, _ = content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "[1] $i") || !strings.Contains(text, "not paused") {
		t.Fatalf("watch_list text = %q; want the watch and not paused note", text)
	}

	resp = m.handle(context.Background(), rpcReq{ID: json.RawMessage(`3`), Method: "tools/call", Params: json.RawMessage(`{"name":"watch_remove","arguments":{"id":1}}`)})
	res, _ = resp.Result.(map[string]any)
	content, _ = res["content"].([]any)
	text, _ = content[0].(map[string]any)["text"].(string)
	if text != "watch 1 removed" {
		t.Fatalf("watch_remove text = %q; want watch 1 removed", text)
	}

	resp = m.handle(context.Background(), rpcReq{ID: json.RawMessage(`4`), Method: "tools/call", Params: json.RawMessage(`{"name":"watch_clear","arguments":{}}`)})
	res, _ = resp.Result.(map[string]any)
	content, _ = res["content"].([]any)
	text, _ = content[0].(map[string]any)["text"].(string)
	if text != "cleared 0 watch(es)" {
		t.Fatalf("watch_clear text = %q; want cleared 0 watch(es)", text)
	}
}

func TestStepToolsHaveLocals(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %T", resp.Result)
	}
	tools, ok := res["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("tools/list tools = %T", res["tools"])
	}
	wantLocals := map[string]bool{"run": true, "step_into": true, "step_over": true, "step_out": true, "pause": false}
	for _, tool := range tools {
		want, relevant := wantLocals[tool.Name]
		if !relevant {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s schema has no properties", tool.Name)
		}
		locals, hasLocals := props["locals"]
		if hasLocals != want {
			t.Errorf("%s schema locals present = %v; want %v", tool.Name, hasLocals, want)
			continue
		}
		if !want {
			continue
		}
		prop, ok := locals.(map[string]any)
		if !ok || prop["type"] != "boolean" {
			t.Errorf("%s schema locals = %v; want a boolean property", tool.Name, locals)
		}
	}
}
func TestSetExceptionBreakpointSchemaRequiresException(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res := resp.Result.(map[string]any)
	tools := res["tools"].([]mcpTool)
	for _, tool := range tools {
		if tool.Name != "set_exception_breakpoint" {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("set_exception_breakpoint schema has no properties")
		}
		for _, name := range []string{"exception", "hit_value", "hit_condition"} {
			if _, ok := props[name]; !ok {
				t.Errorf("set_exception_breakpoint schema is missing %q", name)
			}
		}
		if _, ok := props["condition"]; ok {
			t.Error("set_exception_breakpoint schema must not have a condition parameter")
		}
		required, ok := tool.InputSchema["required"].([]string)
		if !ok || !slices.Equal(required, []string{"exception"}) {
			t.Errorf("set_exception_breakpoint required = %v; want [exception]", tool.InputSchema["required"])
		}
		hc, ok := props["hit_condition"].(map[string]any)
		if !ok {
			t.Fatalf("hit_condition schema = %T", props["hit_condition"])
		}
		enum, ok := hc["enum"].([]string)
		if !ok || len(enum) != 3 || enum[0] != ">=" || enum[1] != "==" || enum[2] != "%" {
			t.Errorf("hit_condition enum = %v; want >=, ==, %%", hc["enum"])
		}
		return
	}
	t.Fatal("tools/list has no set_exception_breakpoint tool")
}

func TestSetExceptionBreakpointToolCall(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call",
		Params: json.RawMessage(`{"name":"set_exception_breakpoint","arguments":{"exception":"RuntimeException"}}`)})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("set_exception_breakpoint call failed: %+v", resp)
	}
	res := resp.Result.(map[string]any)
	if res["isError"] == true {
		t.Fatalf("set_exception_breakpoint returned an error: %v", res)
	}
	want := `exception breakpoint queued "RuntimeException" (applied on next session)`
	if got := fmt.Sprint(res["content"]); !strings.Contains(got, want) {
		t.Fatalf("set_exception_breakpoint content = %q; want %q", got, want)
	}
}

func TestSetFunctionBreakpointSchemaRequiresFunction(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	res := resp.Result.(map[string]any)
	tools := res["tools"].([]mcpTool)
	for _, tool := range tools {
		if tool.Name != "set_function_breakpoint" {
			continue
		}
		props, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("set_function_breakpoint schema has no properties")
		}
		for _, name := range []string{"function", "class", "on", "hit_value", "hit_condition"} {
			if _, ok := props[name]; !ok {
				t.Errorf("set_function_breakpoint schema is missing %q", name)
			}
		}
		if _, ok := props["condition"]; ok {
			t.Error("set_function_breakpoint schema must not have a condition parameter")
		}
		required, ok := tool.InputSchema["required"].([]string)
		if !ok || !slices.Equal(required, []string{"function"}) {
			t.Errorf("set_function_breakpoint required = %v; want [function]", tool.InputSchema["required"])
		}
		on, ok := props["on"].(map[string]any)
		if !ok {
			t.Fatalf("on schema = %T", props["on"])
		}
		enum, ok := on["enum"].([]string)
		if !ok || len(enum) != 2 || enum[0] != "call" || enum[1] != "return" {
			t.Errorf("on enum = %v; want call, return", on["enum"])
		}
		if !strings.Contains(tool.Description, "conditions are ignored") {
			t.Errorf("description must explain that conditions are ignored: %q", tool.Description)
		}
		if !strings.Contains(tool.Description, "caller line") {
			t.Errorf("description must explain the return caller-line quirk: %q", tool.Description)
		}
		return
	}
	t.Fatal("tools/list has no set_function_breakpoint tool")
}

func TestSetFunctionBreakpointToolCall(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call",
		Params: json.RawMessage(`{"name":"set_function_breakpoint","arguments":{"function":"Foo::bar","on":"return"}}`)})
	if resp.Error != nil || resp.Result == nil {
		t.Fatalf("set_function_breakpoint call failed: %+v", resp)
	}
	res := resp.Result.(map[string]any)
	if res["isError"] == true {
		t.Fatalf("set_function_breakpoint returned an error: %v", res)
	}
	want := "function breakpoint queued return Foo::bar (applied on next session)"
	if got := fmt.Sprint(res["content"]); !strings.Contains(got, want) {
		t.Fatalf("set_function_breakpoint content = %q; want %q", got, want)
	}
}

// A client can fill the schema defaults into the arguments. Such a call must do
// the same as a call without them. No engine connects here, so this covers the
// argument checks and the work that needs no engine.
func TestSchemaDefaultsDoNotChangeACall(t *testing.T) {
	required := map[string]any{
		"file": "a.php", "line": 1.0, "exception": "*", "function": "f", "id": "q1",
		"url": "http://127.0.0.1:1/", "command": "c", "expression": "1", "name": "$a", "value": "1",
	}
	call := func(name string, args map[string]any) string {
		s := newSession("/l", "/d")
		s.dbgAddr = "256.0.0.1:0" // the listener fails, so no call waits for an engine
		s.containerExec = "true"
		s.statusCmd, s.enableCmd, s.disableCmd = "status", "enable", "disable"
		text, err := newMCP(s).call(context.Background(), name, args)
		return fmt.Sprintf("text=%q err=%v", text, err)
	}
	for _, tool := range allTools() {
		bare, filled := map[string]any{}, map[string]any{}
		names, ok := tool.InputSchema["required"].([]string)
		if !ok && tool.InputSchema["required"] != nil {
			t.Fatalf("%s: required = %#v", tool.Name, tool.InputSchema["required"])
		}
		for _, name := range names {
			if required[name] != nil {
				bare[name], filled[name] = required[name], required[name]
			}
		}
		defaults := map[string]any{}
		for name, p := range tool.InputSchema["properties"].(map[string]any) {
			if v, ok := p.(map[string]any)["default"]; ok {
				defaults[name] = v
			}
		}
		if len(defaults) == 0 {
			continue
		}
		// Through JSON, so that the values have the types that a client sends.
		raw, err := json.Marshal(defaults)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &filled); err != nil {
			t.Fatal(err)
		}
		if want, got := call(tool.Name, bare), call(tool.Name, filled); got != want {
			t.Errorf("%s with the defaults %s:\n got %s\nwant %s", tool.Name, raw, got, want)
		}
	}
}
