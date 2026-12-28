package main

import (
	"strings"
	"testing"
	"time"
)

func callTool(m *mcpServer, name string, args map[string]any) <-chan string {
	return callAsync(func() (string, error) { return m.call(name, args) })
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
			_, err := m.call(tool, map[string]any{"session": value})
			if err == nil || !strings.HasPrefix(err.Error(), "session must be a positive integer") {
				t.Errorf("%s session=%#v: %v", tool, value, err)
			}
		}
	}
	for tool := range sessionTools {
		if _, err := m.call(tool, map[string]any{"session": float64(5)}); err == nil || err.Error() != "no session 5 (live: 1, 2)" {
			t.Errorf("%s: %v", tool, err)
		}
	}
	if _, err := m.call("session_select", nil); err == nil || !strings.HasPrefix(err.Error(), "session is required") {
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
	if _, err := empty.call("stack", map[string]any{"session": float64(1)}); err == nil || err.Error() != "no session 1 (no live sessions)" {
		t.Errorf("no sessions: %v", err)
	}
}

func TestSessionsListAndSelect(t *testing.T) {
	if got, err := newMCP(newSession("/l", "/d")).call("sessions_list", nil); err != nil || got != "(no live sessions)" {
		t.Errorf("zero sessions = %q, %v", got, err)
	}
	one, _ := pausedA(t, 3)
	if got := one.SessionsList(); got != "* 1 state=started location=- fileuri=/l/a.php appid=7" {
		t.Errorf("one session = %q", got)
	}

	s, a, b := twoSessions(t)
	m := newMCP(s)
	want := "* 1 state=started location=- fileuri=/l/a.php appid=7\n  2 state=break location=/l/b.php:4 fileuri=/l/b.php appid=7"
	if got, err := m.call("sessions_list", nil); err != nil || got != want {
		t.Errorf("two sessions = %q, %v", got, err)
	}
	got, err := m.call("session_select", map[string]any{"session": float64(2)})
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
	_, err := m.call("breakpoint_remove", map[string]any{"session": float64(2), "id": "q1"})
	if err == nil || !strings.HasPrefix(err.Error(), "breakpoints are global") {
		t.Errorf("remove with session = %v", err)
	}
	list := callTool(m, "breakpoint_list", map[string]any{"session": float64(2)})
	b.reply(b.next("breakpoint_list"), `<response command="breakpoint_list"><breakpoint id="70001" type="line" state="enabled" filename="file:///d/b.php" lineno="4" hit_count="1"/></response>`)
	if got := await(t, list); got != "session=2\nid=q1 enabled /l/b.php:4 hits=1\n" {
		t.Errorf("list = %q", got)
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
		if got, err := m.call("status", args); err != nil || got != "state=break\nlocation=/l/a.php:3\nbreakpoints=1" {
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

// A run that returned early and was then stopped leaves no last_run.
func TestStoppedRunLeavesNoLastRun(t *testing.T) {
	s, a := pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	await(t, run)
	c, err := s.pick(1)
	if err != nil {
		t.Fatal(err)
	}
	stop := callTool(newMCP(s), "stop", map[string]any{"session": float64(1)})
	a.stopped()
	await(t, stop)
	// The abandoned run stores its result after it lets go of the gate. The
	// sleep can only hide a failure, never cause one.
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	time.Sleep(50 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastRun != "" {
		t.Errorf("lastRun = %q", c.lastRun)
	}
}
