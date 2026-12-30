package main

import (
	"context"
	"strings"
	"testing"
)

func callTool(m *mcpServer, name string, args map[string]any) <-chan string {
	return callAsync(func() (string, error) { return m.call(context.Background(), name, args) })
}

func TestToolsListHasSessionParam(t *testing.T) {
	tools := map[string]mcpTool{}
	for _, tool := range allTools() {
		tools[tool.Name] = tool
	}
	for name, tool := range tools {
		p, has := tool.InputSchema["properties"].(map[string]any)["session"].(map[string]any)
		want := sessionTools[name] || name == "session_select"
		if has != want {
			t.Errorf("%s: has session = %v, want %v", name, has, want)
		}
		if has && p["type"] != "integer" {
			t.Errorf("%s: session type = %v", name, p["type"])
		}
		required, _ := tool.InputSchema["required"].([]string)
		for _, r := range required {
			if r == "session" && name != "session_select" {
				t.Errorf("%s: session is required", name)
			}
		}
	}
	for name := range sessionTools {
		if _, ok := tools[name]; !ok {
			t.Errorf("no tool %q", name)
		}
	}
	for _, name := range []string{"sessions_list", "session_select"} {
		if _, ok := tools[name]; !ok {
			t.Errorf("no tool %q", name)
		}
	}
}

func TestSessionArgumentErrors(t *testing.T) {
	s, a, b := twoSessions(t)
	m := newMCP(s)
	for _, value := range []any{float64(-1), 1.5, "x", true, []any{}} {
		for _, tool := range []string{"stack", "stop", "run", "session_select"} {
			_, err := m.call(context.Background(), tool, map[string]any{"session": value})
			if err == nil || !strings.HasPrefix(err.Error(), "session must be a positive integer") {
				t.Errorf("%s session=%#v: %v", tool, value, err)
			}
		}
	}
	for tool := range sessionTools {
		// The other required arguments are filled, so the call reaches the session check.
		args := map[string]any{"session": float64(5)}
		for _, t2 := range m.tools {
			if t2.Name != tool {
				continue
			}
			required, _ := t2.InputSchema["required"].([]string)
			props, _ := t2.InputSchema["properties"].(map[string]any)
			for _, k := range required {
				if k == "session" {
					continue
				}
				p, _ := props[k].(map[string]any)
				args[k] = argValue(p)
			}
		}
		if _, err := m.call(context.Background(), tool, args); err == nil || err.Error() != "no session 5 (live: 1, 2)" {
			t.Errorf("%s: %v", tool, err)
		}
	}
	if _, err := m.call(context.Background(), "session_select", nil); err == nil || !strings.HasPrefix(err.Error(), "session is required") {
		t.Errorf("select without session: %v", err)
	}
	// None of these calls reached an engine.
	for i, e := range []*multiEngine{a, b} {
		select {
		case cmd := <-e.cmds:
			t.Errorf("engine %d got %q", i+1, cmd)
		default:
		}
	}
	empty := newMCP(newSession("/l", "/d"))
	if _, err := empty.call(context.Background(), "stack", map[string]any{"session": float64(1)}); err == nil || err.Error() != "no session 1 (no live sessions)" {
		t.Errorf("no sessions: %v", err)
	}
}

func TestSessionsListAndSelect(t *testing.T) {
	if got, err := newMCP(newSession("/l", "/d")).call(context.Background(), "sessions_list", nil); err != nil || got != "(no live sessions)" {
		t.Errorf("zero sessions = %q, %v", got, err)
	}
	one, _ := pausedA(t, 3)
	if got := one.SessionsList(); got != "* 1 state=started location=- fileuri=/l/a.php appid=7" {
		t.Errorf("one session = %q", got)
	}

	s, a, b := twoSessions(t)
	m := newMCP(s)
	want := "* 1 state=started location=- fileuri=/l/a.php appid=7\n  2 state=break location=/l/b.php:4 fileuri=/l/b.php appid=7"
	if got, err := m.call(context.Background(), "sessions_list", nil); err != nil || got != want {
		t.Errorf("two sessions = %q, %v", got, err)
	}
	got, err := m.call(context.Background(), "session_select", map[string]any{"session": float64(2)})
	if err != nil || !strings.HasPrefix(got, "session=2\nstate=break\nlocation=/l/b.php:4\n") || !strings.Contains(got, "\n* 2 ") {
		t.Errorf("select = %q, %v", got, err)
	}
	// The tools without `session` act on the selected one.
	evaluated := callTool(m, "eval", map[string]any{"expression": "1"})
	b.reply(b.next("eval"), `<response command="eval"><property type="int">1</property></response>`)
	await(t, evaluated)

	stopped := callTool(m, "stop", map[string]any{"session": float64(1)})
	a.stopped()
	if out := await(t, stopped); out != "stopped" {
		t.Errorf("stop of the other session = %q", out)
	}
}

func TestBreakpointToolsWithSession(t *testing.T) {
	s, _, b := twoSessions(t)
	m := newMCP(s)
	_, err := m.call(context.Background(), "breakpoint_remove", map[string]any{"session": float64(2), "id": "q1"})
	if err == nil || !strings.HasPrefix(err.Error(), "breakpoints are global") {
		t.Errorf("remove with session = %v", err)
	}
	list := callTool(m, "breakpoint_list", map[string]any{"session": float64(2)})
	b.reply(b.next("breakpoint_list"), `<response command="breakpoint_list"><breakpoint id="70001" type="line" state="enabled" filename="file:///d/b.php" lineno="4" hit_count="1"/></response>`)
	if got := await(t, list); got != "session=2\nid=q1 enabled /l/b.php:4 hits=1\n" {
		t.Errorf("list = %q", got)
	}
	for tool, want := range map[string]string{
		"breakpoint_clear": "breakpoint_clear takes no session: breakpoints are global; call it again without session",
		"set_breakpoint":   "set_breakpoint takes no session: breakpoints are global; call it again without session",
		"watch_add":        "watch_add takes no session: watches are global; call it again without session",
		"sessions_list":    "sessions_list takes no session; call it again without session",
	} {
		args := map[string]any{"session": float64(2)}
		switch tool {
		case "set_breakpoint":
			args["file"], args["line"] = "c.php", float64(1)
		case "watch_add":
			args["expression"] = "$a"
		}
		if _, err := m.call(context.Background(), tool, args); err == nil || err.Error() != want {
			t.Errorf("%s = %v", tool, err)
		}
	}
	if got, err := m.call(context.Background(), "breakpoint_list", nil); err != nil || !strings.HasPrefix(got, "id=q1 /l/b.php:4\n(all") {
		t.Errorf("list after refused calls = %q, %v", got, err)
	}
	if got, err := m.call(context.Background(), "watch_list", nil); err != nil || got != "(no watches)" {
		t.Errorf("watches after refused calls = %q, %v", got, err)
	}
	select {
	case cmd := <-b.cmds:
		t.Errorf("engine got %q", cmd)
	default:
	}
}

// With one session, `session` changes nothing and no result names a session.
func TestOneSessionResultsUnchanged(t *testing.T) {
	s, a := pausedA(t, 3)
	m := newMCP(s)
	for _, args := range []map[string]any{{}, {"session": float64(0)}, {"session": float64(1)}} {
		step := callTool(m, "step_over", args)
		cmd := a.next("step_over")
		a.reply(cmd, `<response command="step_over" status="break" reason="ok"><message filename="file:///d/a.php" lineno="3"/></response>`)
		if got := await(t, step); got != "state=break reason=ok\nlocation=/l/a.php:3" {
			t.Errorf("%v: step = %q", args, got)
		}
		stack := callTool(m, "stack", args)
		a.reply(a.next("stack_get"), `<response command="stack_get"/>`)
		if got := await(t, stack); got != "(no stack — not paused?)" {
			t.Errorf("%v: stack = %q", args, got)
		}
		if got, err := m.call(context.Background(), "status", args); err != nil || got != "state=break\nlocation=/l/a.php:3\nbreakpoints=1" {
			t.Errorf("%v: status = %q, %v", args, got, err)
		}
	}
	stop := callTool(m, "stop", map[string]any{"session": float64(1)})
	a.stopped()
	if got := await(t, stop); got != "stopped" {
		t.Errorf("stop = %q", got)
	}
}

// No result can show the output of a stopped session, so status drops it.
func TestStatusAfterStopHidesStdout(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.cur.stdout = &stdoutBuffer{}
	s.cur.stdout.write([]byte("out"))
	if got := s.Status(); !strings.Contains(got, "stdout_buffered=3 bytes") {
		t.Fatalf("status = %q", got)
	}
	eng.answer(`<response command="stop" status="stopped"/>`)
	if _, err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := s.Status(); strings.Contains(got, "stdout_buffered") {
		t.Errorf("status = %q", got)
	}
}

// The connection closes on stop, which ends the pending run: its error is not a
// last_run, and no output is announced.
func TestStoppedRunLeavesNoLastRun(t *testing.T) {
	s, a := pausedA(t, 3)
	c, err := s.pick(1)
	if err != nil {
		t.Fatal(err)
	}
	c.stdout = &stdoutBuffer{}
	c.stdout.write([]byte("out"))
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	await(t, run)
	c.mu.Lock()
	settled := c.settled
	c.mu.Unlock()
	// Session 1 goes last, so that status reports it.
	stopB := callAsync(s.Stop)
	b.stopped()
	await(t, stopB)
	stopA := callAsync(s.Stop)
	a.next("stop")
	_ = a.conn.Close()
	await(t, stopA)
	await(t, settled)
	if got := s.Status(); got != "state=no session\nlocation=-\nbreakpoints=1" {
		t.Errorf("status = %q", got)
	}
}

func TestRefusalNamesTheSession(t *testing.T) {
	s, a, cmd, _, run := runningA(t, 3)
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	await(t, run)
	_, err := newMCP(s).call(context.Background(), "step_over", map[string]any{"session": float64(1)})
	if err == nil || err.Error() != "step_over: session 1: "+runningErr {
		t.Errorf("step_over = %v", err)
	}
	select {
	case got := <-a.cmds:
		t.Errorf("engine got %q after %q", got, cmd)
	default:
	}
}

// The early return says that an exception stopped the other session.
func TestEarlyReturnNamesTheException(t *testing.T) {
	s, _, _, _, run := runningA(t, 3)
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.reply(b.next("run"), `<response xmlns:xdebug="https://xdebug.org/dbgp/xdebug" command="run" status="break" reason="ok">`+
		`<xdebug:message filename="file:///d/b.php" lineno="4" exception="RuntimeException">bo&#x202E;om&#x2028;&#10;state=break</xdebug:message></response>`)
	want := "session 1 still running; session 2 paused at /l/b.php:4\nexception=RuntimeException: bo\\u202eom\\u2028\\nstate=break\n"
	if got := await(t, run); !strings.HasPrefix(got, want) {
		t.Errorf("run = %q; want prefix %q", got, want)
	}
}

// Xdebug can close a session by itself: the reply says that no stop is needed.
func TestSessionClosedByTheEngine(t *testing.T) {
	s, a, b := twoSessions(t)
	run := callTool(newMCP(s), "run", map[string]any{"session": float64(2)})
	b.next("run")
	_ = b.conn.Close()
	got := await(t, run)
	if !strings.HasPrefix(got, "error: session 2 ended: ") || !strings.HasSuffix(got, "; it is closed and needs no stop; the active session is now 1") {
		t.Errorf("run = %q", got)
	}
	_ = a.conn.Close()
}

func TestFinishedSessionErrorNamesStop(t *testing.T) {
	s, _, b := twoSessions(t)
	m := newMCP(s)
	run := callTool(m, "run", map[string]any{"session": float64(2)})
	b.finishRun(b.next("run"))
	await(t, run)
	for tool, command := range map[string]string{"stack": "stack_get", "context": "context_get"} {
		got := callTool(m, tool, map[string]any{"session": float64(2)})
		b.reply(b.next(command), `<response command="`+command+`"><error code="5"><message>command is not available</message></error></response>`)
		if out := await(t, got); !strings.HasSuffix(out, "; the script of session 2 has finished: call stop with session=2") {
			t.Errorf("%s = %q", tool, out)
		}
	}
}
