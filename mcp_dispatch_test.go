package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestGetStr(t *testing.T) {
	args := map[string]any{"s": "abc", "n": 1.0, "empty": ""}
	for _, c := range []struct{ key, want string }{
		{"s", "abc"}, {"n", ""}, {"empty", ""}, {"missing", ""},
	} {
		if got := getStr(args, c.key); got != c.want {
			t.Errorf("getStr(%q) = %q, want %q", c.key, got, c.want)
		}
	}
	if got := getStr(nil, "s"); got != "" {
		t.Errorf("getStr(nil) = %q, want empty", got)
	}
}

func TestGetInt(t *testing.T) {
	args := map[string]any{
		"float": 42.0, "fraction": 2.9, "int": 7, "str": "15", "badstr": "x",
		"bool": true, "neg": -3.0,
	}
	for _, c := range []struct {
		key  string
		want int
	}{
		{"float", 42}, {"fraction", 2}, {"int", 7}, {"str", 15}, {"badstr", 0},
		{"bool", 0}, {"neg", -3}, {"missing", 0},
	} {
		if got := getInt(args, c.key); got != c.want {
			t.Errorf("getInt(%q) = %d, want %d", c.key, got, c.want)
		}
	}
}

func TestGetStrMap(t *testing.T) {
	args := map[string]any{
		"h":     map[string]any{"A": "1", "B": "2"},
		"notmp": "x",
	}
	got, err := getStrMap(args, "h")
	if want := map[string]string{"A": "1", "B": "2"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("getStrMap(h) = %v, %v; want %v", got, err, want)
	}
	if got, err := getStrMap(args, "notmp"); err == nil || got != nil {
		t.Errorf("getStrMap(notmp) = %#v, %v; want an error", got, err)
	}
	if got, err := getStrMap(args, "missing"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("getStrMap(missing) = %#v, %v; want an empty non-nil map", got, err)
	}
}

func TestHandleInitialize(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "initialize"})
	res, ok := resp.Result.(map[string]any)
	if resp.Error != nil || !ok {
		t.Fatalf("got %+v", resp)
	}
	if res["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocolVersion = %v", res["protocolVersion"])
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Errorf("capabilities has no tools: %v", res["capabilities"])
	}
}

func TestHandleUnknownMethod(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`5`), Method: "nope/nope"})
	if resp.Error == nil || resp.Error.Code != -32601 || string(resp.ID) != "5" {
		t.Fatalf("got %+v, want error -32601 with id 5", resp)
	}
	if !strings.Contains(resp.Error.Message, "nope/nope") {
		t.Errorf("message %q does not name the method", resp.Error.Message)
	}
}

func TestHandleNotificationNoReply(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	if resp := m.handle(context.Background(), rpcReq{Method: "tools/list"}); resp != nil {
		t.Fatalf("a request without id must get no reply, got %+v", resp)
	}
}

func TestHandleToolsList(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/list"})
	res, _ := resp.Result.(map[string]any)
	tools, _ := res["tools"].([]mcpTool)
	if len(tools) != 30 {
		t.Fatalf("got %d tools, want 30", len(tools))
	}
	seen := map[string]bool{}
	for _, tl := range tools {
		if seen[tl.Name] {
			t.Errorf("duplicate tool %q", tl.Name)
		}
		seen[tl.Name] = true
		if tl.Description == "" || tl.InputSchema["type"] != "object" {
			t.Errorf("tool %q: empty description or schema type %v", tl.Name, tl.InputSchema["type"])
		}
	}
}

func TestCallUnknownTool(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	_, err := m.call(context.Background(), "no_such_tool", nil)
	if err == nil || !strings.Contains(err.Error(), `unknown tool "no_such_tool"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestCallWithoutSession(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for tool, args := range map[string]map[string]any{
		"run": nil, "step_into": nil, "step_over": nil, "step_out": nil, "pause": nil, "stack": nil, "context": nil,
		"eval":         {"expression": "1"},
		"property_get": {"name": "$x"},
		"property_set": {"name": "$x", "value": "1"},
	} {
		t.Run(tool, func(t *testing.T) {
			_, err := m.call(context.Background(), tool, args)
			if err == nil || !strings.Contains(err.Error(), "no active session") {
				t.Fatalf("err = %v, want no active session", err)
			}
		})
	}
}

func TestCallSendsDBGpCommand(t *testing.T) {
	for _, c := range []struct {
		tool string
		args map[string]any
		want string // the DBGp command line the engine receives
	}{
		{"run", nil, "run -i 1"},
		{"step_into", nil, "step_into -i 1"},
		{"step_over", nil, "step_over -i 1"},
		{"step_out", nil, "step_out -i 1"},
		{"pause", nil, "break -i 1"},
		{"stack", nil, "stack_get -i 1"},
		{"context", nil, "context_get -i 1 -d 0"},
		{"context", map[string]any{"stackDepth": 2.0}, "context_get -i 1 -d 2"},
		{"eval", map[string]any{"expression": "1+1"}, "eval -i 1 -- MSsx"},
		{"property_get", map[string]any{"name": "$x", "stackDepth": "1", "depth": 3.0}, "property_get -i 1 -d 1 -p 0 -m 4096 -n \"$x\""},
		{"property_get", map[string]any{"name": "$x", "depth": 3.0, "maxData": -1.0}, "property_get -i 1 -d 0 -p 0 -m 0 -n \"$x\""},
		{"property_get", map[string]any{"name": "$x", "depth": 3.0, "maxData": 0.0}, "property_get -i 1 -d 0 -p 0 -m 0 -n \"$x\""},
		{"property_get", map[string]any{"name": "$x", "depth": 3.0, "maxData": 128.0}, "property_get -i 1 -d 0 -p 0 -m 128 -n \"$x\""},
		{"property_set", map[string]any{"name": "$x", "value": "5"}, "property_set -i 1 -n \"$x\" -- NQ=="},
		{"set_breakpoint", map[string]any{"file": "src/A.php", "line": 3.0}, "breakpoint_set -i 1 -t line -f \"file:///d/src/A.php\" -n 3"},
	} {
		t.Run(c.tool+" "+c.want, func(t *testing.T) {
			s, eng := newActiveSession(t, "break")
			got := eng.answer(xmlProlog + `<response command="x" transaction_id="1" status="break" id="1"/>`)
			if _, err := newMCP(s).call(context.Background(), c.tool, c.args); err != nil {
				t.Fatalf("call: %v", err)
			}
			if cmd := <-got; cmd != c.want {
				t.Fatalf("engine got %q, want %q", cmd, c.want)
			}
		})
	}
}

func TestCallToolsWithoutEngine(t *testing.T) {
	for _, c := range []struct {
		tool    string
		args    map[string]any
		want    string // expected text, or a part of the error message
		wantErr bool
	}{
		{"status", nil, "state=no session\nlocation=-\nbreakpoints=0", false},
		{"breakpoint_clear", nil, "cleared 0 breakpoint(s)", false},
		{"detach", nil, "detached", false},
		{"stop", nil, "stopped", false},
		{"request", map[string]any{}, "url required", true},
		{"request_from_files", map[string]any{}, "url required", true},
		{"run_command", map[string]any{}, "command required", true},
		{"run_command", map[string]any{"command": "ls"}, "container-exec not configured", true},
		{"listen", map[string]any{"timeoutMs": 50.0}, "no engine connected within 50ms", true},
		{"container_status", nil, "command not configured", true},
		{"container_enable", nil, "command not configured", true},
		{"container_disable", nil, "command not configured", true},
	} {
		t.Run(c.tool, func(t *testing.T) {
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0" // listen: let the kernel pick a free port
			out, err := newMCP(s).call(context.Background(), c.tool, c.args)
			if c.wantErr {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err = %v, want it to contain %q", err, c.want)
				}
				return
			}
			if err != nil || out != c.want {
				t.Fatalf("call = %q, %v; want %q", out, err, c.want)
			}
		})
	}
}

func TestToolsCallRequestRejectsNonStringHeader(t *testing.T) {
	for name, value := range map[string]any{"number": 12345.0, "null": nil, "object": map[string]any{"k": "s3cret"}} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("the request must not be sent")
			}))
			defer server.Close()
			s := newHTTPSession()
			ready := s.ready
			_, err := newMCP(s).call(context.Background(), "request", map[string]any{
				"url":     server.URL,
				"headers": map[string]any{"X-A": value, "x-a": "2"},
			})
			if want := `headers: header "X-A" must have a string value`; err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if listenerAddr(s) != "" || s.ready != ready {
				t.Fatal("the DBGp listener must not be opened")
			}
		})
	}
}

// An unknown argument is refused by every tool, and every argument of the schema
// passes the check.
func TestUnknownArgumentEveryTool(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.statusCmd, s.enableCmd, s.disableCmd = "true", "true", "true"
	m := newMCP(s)
	for _, tool := range m.tools {
		t.Run(tool.Name, func(t *testing.T) {
			_, err := m.call(context.Background(), tool.Name, map[string]any{"no_such_arg": "x"})
			want := tool.Name + `: unknown argument "no_such_arg"; `
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("err = %v, want prefix %q", err, want)
			}
			all := map[string]any{}
			props := tool.InputSchema["properties"].(map[string]any)
			required, _ := tool.InputSchema["required"].([]string)
			for name := range props {
				// A required argument needs a value of its own type; the rest can be null.
				if slices.Contains(required, name) {
					all[name] = argValue(props[name].(map[string]any))
					continue
				}
				all[name] = nil
			}
			if err := m.checkArgs(tool.Name, all); err != nil {
				t.Errorf("schema properties refused: %v", err)
			}
		})
	}
}

func TestUnknownArgumentText(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"set_breakpoint", map[string]any{"file": "a.php", "line": 3.0, "conditon": "$i"},
			`set_breakpoint: unknown argument "conditon"; valid arguments: condition, file, hit_condition, hit_value, line`},
		{"run_to_line", map[string]any{"z": 1.0, "a\nstate=break": nil},
			`run_to_line: unknown arguments "a\nstate=break", "z"; valid arguments: file, line, session`},
		{"sessions_list", map[string]any{"session": 1.0, "x": 1.0},
			`sessions_list: unknown arguments "session", "x"; it takes no arguments`},
		{"watch_clear", map[string]any{"session": 1.0},
			"watch_clear takes no session: watches are global; call it again without session"},
	} {
		if _, err := m.call(context.Background(), c.tool, c.args); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.tool, err, c.want)
		}
	}
	// A null session is no session, also for a tool that does not take it.
	if _, err := m.call(context.Background(), "breakpoint_clear", map[string]any{"session": nil}); err != nil {
		t.Errorf("null session: %v", err)
	}
	if out, err := m.call(context.Background(), "breakpoint_list", nil); err != nil || strings.Contains(out, "a.php") {
		t.Errorf("a refused set_breakpoint changed the state: %q, %v", out, err)
	}
}

// Extra fields of params, such as _meta of the MCP protocol, are not arguments.
func TestUnknownArgumentIgnoresParamsFields(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	resp := m.handle(context.Background(), rpcReq{ID: json.RawMessage(`1`), Method: "tools/call", Params: json.RawMessage(`{"name":"status","arguments":{},"_meta":{"progressToken":1}}`)})
	if res, ok := resp.Result.(map[string]any); !ok || res["isError"] != nil {
		t.Fatalf("result = %+v", resp)
	}
}

// A long name is cut and a long list of names is shortened. The many names also
// make a missing sort fail: a random order cannot give this text.
func TestUnknownArgumentTextStaysShort(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	many := map[string]any{}
	for _, k := range "onmlkjihgfedcba" {
		many[string(k)] = 1.0
	}
	exact := strings.Repeat("é", 64)
	for _, c := range []struct {
		args map[string]any
		want string // the names part of the error
	}{
		{many, `arguments "a", "b", "c", "d", "e", "f", "g", "h", "i", "j" and 5 more`},
		{map[string]any{exact: 1.0}, `argument "` + exact + `"`},
		{map[string]any{exact + strings.Repeat("x", 300): 1.0}, `argument "` + exact + `"...`},
	} {
		want := "stack: unknown " + c.want + "; valid arguments: session"
		if _, err := m.call(context.Background(), "stack", c.args); err == nil || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// The check runs before the session is picked.
func TestUnknownArgumentBeforeSessionPick(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	_, err := m.call(context.Background(), "stack", map[string]any{"session": 99.0, "no_such_arg": 1.0})
	if want := `stack: unknown argument "no_such_arg"; valid arguments: session`; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// The type check knows the type of every property. A new type needs a new case
// in checkType, or xdbg accepts every value for it.
func TestEverySchemaPropertyHasKnownType(t *testing.T) {
	s := newSession("/l", "/d")
	s.statusCmd, s.enableCmd, s.disableCmd = "true", "true", "true"
	for _, tool := range newMCP(s).tools {
		for name, p := range tool.InputSchema["properties"].(map[string]any) {
			switch typ := p.(map[string]any)["type"]; typ {
			case "string", "integer", "boolean", "object":
			default:
				t.Errorf("%s: property %s has the unknown type %v", tool.Name, name, typ)
			}
		}
	}
}

func TestArgumentTypeRefused(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	const (
		str     = `must be a string, got `
		integer = `must be an integer, got `
		boolean = `must be true or false, got `
	)
	bp := func(k string, v any) map[string]any {
		a := map[string]any{"file": "a.php", "line": 3.0}
		a[k] = v
		return a
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want string // after "<tool>: argument "
	}{
		{"set_breakpoint", bp("condition", 5.0), `"condition" ` + str + "a number"},
		{"set_breakpoint", bp("condition", true), `"condition" ` + str + "a boolean"},
		{"set_breakpoint", bp("file", []any{"a.php"}), `"file" ` + str + "an array"},
		{"set_breakpoint", bp("hit_condition", map[string]any{}), `"hit_condition" ` + str + "an object"},
		{"set_breakpoint", bp("line", "abc"), `"line" ` + integer + "a string that is not an integer"},
		{"set_breakpoint", bp("line", ""), `"line" ` + integer + "a string that is not an integer"},
		{"set_breakpoint", bp("line", " 3"), `"line" ` + integer + "a string that is not an integer"},
		{"set_breakpoint", bp("line", "3.0"), `"line" ` + integer + "a string that is not an integer"},
		{"set_breakpoint", bp("line", "99999999999999999999"), `"line" ` + integer + "a number that is out of range"},
		{"set_breakpoint", bp("line", 3.7), `"line" ` + integer + "a number with a fraction"},
		{"set_breakpoint", bp("line", 1e300), `"line" ` + integer + "a number that is out of range"},
		{"set_breakpoint", bp("line", -1e300), `"line" ` + integer + "a number that is out of range"},
		{"set_breakpoint", bp("line", float64(1<<63)), `"line" ` + integer + "a number that is out of range"},
		{"set_breakpoint", bp("line", true), `"line" ` + integer + "a boolean"},
		{"set_breakpoint", bp("hit_value", map[string]any{}), `"hit_value" ` + integer + "an object"},
		{"listen", map[string]any{"timeoutMs": "1m"}, `"timeoutMs" ` + integer + "a string that is not an integer"},
		{"context", map[string]any{"stackDepth": "x"}, `"stackDepth" ` + integer + "a string that is not an integer"},
		{"run", map[string]any{"locals": "yes"}, `"locals" ` + boolean + "a string"},
		{"run", map[string]any{"locals": "TRUE"}, `"locals" ` + boolean + "a string"},
		{"run", map[string]any{"locals": 1.0}, `"locals" ` + boolean + "a number"},
		// The error does not show the value: it can hold a secret.
		{"eval", map[string]any{"expression": []any{"s3cret"}}, `"expression" ` + str + "an array"},
		{"property_set", map[string]any{"name": "$x", "value": 12345.0}, `"value" ` + str + "a number"},
		{"request", map[string]any{"url": "http://127.0.0.1:1", "body": map[string]any{"token": "s3cret"}}, `"body" ` + str + "an object"},
	} {
		want := c.tool + ": argument " + c.want
		if _, err := m.call(context.Background(), c.tool, c.args); err == nil || err.Error() != want {
			t.Errorf("%s %v: err = %v, want %q", c.tool, c.args, err, want)
		}
	}
	// No refused set_breakpoint call set a breakpoint.
	if out, err := m.call(context.Background(), "breakpoint_list", nil); err != nil || strings.Contains(out, "a.php") {
		t.Errorf("a refused set_breakpoint changed the state: %q, %v", out, err)
	}
}

func TestArgumentTypeAccepted(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"set_breakpoint", map[string]any{"file": "a.php", "line": 3.0, "condition": "$i", "hit_value": "2"}},
		{"set_breakpoint", map[string]any{"file": "a.php", "line": "5", "condition": nil, "hit_value": nil}},
		{"set_breakpoint", map[string]any{"file": "a.php", "line": 7, "hit_value": "-0"}},
		{"context", map[string]any{"stackDepth": "-1", "context": nil}},
		{"run", map[string]any{"locals": true}},
		{"run", map[string]any{"locals": "false"}},
		{"run", map[string]any{"locals": "true"}},
		{"run", map[string]any{"locals": nil}},
	} {
		if err := m.checkArgs(c.tool, c.args); err != nil {
			t.Errorf("%s %v: %v", c.tool, c.args, err)
		}
	}
}

// session and headers keep their own error texts.
func TestArgumentTypeOwnTexts(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"stack", map[string]any{"session": true}, "session must be a positive integer (see sessions_list), got true"},
		{"request", map[string]any{"url": "http://127.0.0.1:1", "headers": "x"}, "headers: must be an object with string values"},
	} {
		if _, err := m.call(context.Background(), c.tool, c.args); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.tool, err, c.want)
		}
	}
}

func TestTimeoutMsUsesDefaultAndRefusesOverflow(t *testing.T) {
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"listen", map[string]any{"timeoutMs": 1e16}},
		{"request", map[string]any{"url": "http://127.0.0.1:1", "timeoutMs": 1e16}},
		{"request_from_files", map[string]any{"url": "http://127.0.0.1:1", "timeoutMs": "9223372036854775807"}},
		{"run_command", map[string]any{"command": "x", "timeoutMs": 1e16}},
	} {
		t.Run(c.tool, func(t *testing.T) {
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			_, err := newMCP(s).call(t.Context(), c.tool, c.args)
			if err == nil || !strings.Contains(err.Error(), "timeoutMs must be at most 9223372036854") {
				t.Fatalf("err = %v, want a timeoutMs range error", err)
			}
			if addr := listenerAddr(s); addr != "" {
				t.Fatalf("a refused call opened listener %s", addr)
			}
		})
	}

	// A negative timeoutMs in listen must use the default, not end at once.
	t.Run("listen negative", func(t *testing.T) {
		s := newSession("/l", "/d")
		s.dbgAddr = "127.0.0.1:0"
		if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
			t.Fatal(err)
		}
		requireConnected := slowEngine(t, s, 0, 1)
		out, err := newMCP(s).call(t.Context(), "listen", map[string]any{"timeoutMs": -1.0})
		requireConnected()
		if err != nil {
			t.Fatalf("listen = %v; a negative timeoutMs must use the default", err)
		}
		if !strings.Contains(out, "state=started") {
			t.Fatalf("listen = %q, want an adopted paused session", out)
		}
	})
}

func TestCallRejectsNegativeStackDepth(t *testing.T) {
	s, _ := newActiveSession(t, "break")
	m := newMCP(s)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"context", map[string]any{"stackDepth": -1.0}},
		{"context", map[string]any{"stackDepth": "-1"}},
		{"property_get", map[string]any{"name": "$x", "stackDepth": -1.0}},
	} {
		_, err := m.call(t.Context(), c.tool, c.args)
		if err == nil || err.Error() != "stackDepth must be 0 or more" {
			t.Errorf("%s %v: err = %v, want stackDepth must be 0 or more", c.tool, c.args, err)
		}
	}
}
