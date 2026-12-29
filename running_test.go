package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	runningStatus = "state=running\nlocation=-\nbreakpoints=1"
	runningErr    = "the script is still running: check status, or use stop or detach"
	pauseSent     = "pause sent; if a run or step is pending, that call reports where the script stops"
)

// await returns the next value of ch, or fails the test when none arrives.
func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("the call did not return")
		panic("unreachable")
	}
}

func callAsync(call func() (string, error)) <-chan string {
	done := make(chan string, 1)
	go func() {
		out, err := call()
		if err != nil {
			out = "error: " + err.Error()
		}
		done <- out
	}()
	return done
}

// startRun returns a paused session with one applied breakpoint and a run whose
// reply the engine holds.
func startRun(t *testing.T) (s *session, eng *fakeEngine, runTx string, run <-chan string) {
	t.Helper()
	s, eng = newActiveSession(t, "break")
	s.cur.file, s.cur.line = "/l/a.php", 3
	s.pending = []bp{applied(s, "3", bp{file: "/d/a.php", line: 3, qid: "q1"})}
	s.nextQID = 1
	run = callAsync(func() (string, error) { return s.step("run", false) })
	_, runTx = eng.readCmd()
	return s, eng, runTx, run
}

// refusedCalls need a paused engine.
func refusedCalls(s *session) map[string]func() (string, error) {
	return map[string]func() (string, error){
		"eval":              func() (string, error) { return s.Eval("1") },
		"stack":             s.Stack,
		"context":           func() (string, error) { return s.Context(0, 0) },
		"property_get":      func() (string, error) { return s.PropertyGet("$a", 0, 0, 1, 10, 0) },
		"property_set":      func() (string, error) { return s.PropertySet("$a", "1") },
		"breakpoint_remove": func() (string, error) { return s.BreakpointRemove("q1") },
		"breakpoint_clear":  s.BreakpointClearAll,
		"run":               func() (string, error) { return s.step("run", false) },
		"step_over":         func() (string, error) { return s.step("step_over", false) },
		"run_to_line":       func() (string, error) { return s.RunToLine("/l/a.php", 9) },
	}
}

func TestCommandsWhileRunning(t *testing.T) {
	s, eng, runTx, run := startRun(t)
	if got := s.Status(); got != runningStatus {
		t.Errorf("status = %q; want %q", got, runningStatus)
	}
	for name, call := range refusedCalls(s) {
		if got := await(t, callAsync(call)); !strings.HasPrefix(got, "error: ") || !strings.HasSuffix(got, runningErr) {
			t.Errorf("%s = %q; want the running error", name, got)
		}
	}

	// breakpoint_list shows the local entries only.
	s.mu.Lock()
	s.pending = append(s.pending, bp{file: "/d/c.php", line: 7, qid: "q0"})
	s.mu.Unlock()
	wantList := "queued q0 /l/c.php:7\nnote: breakpoints that the engine has are not listed: " + runningErr + "\n"
	if got := await(t, callAsync(s.BreakpointList)); got != wantList {
		t.Errorf("breakpoint_list = %q; want %q", got, wantList)
	}
	if got := await(t, callAsync(func() (string, error) { return s.BreakpointRemove("q0") })); got != "removed q0" {
		t.Errorf("remove of a queued breakpoint = %q", got)
	}

	// Queued-only changes and watches keep working and send nothing.
	for name, set := range map[string]func() (string, error){
		"set_breakpoint":           func() (string, error) { return s.SetBreakpoint(bp{file: "b.php", line: 9}) },
		"set_exception_breakpoint": func() (string, error) { return s.SetExceptionBreakpoint("E", 0, "") },
		"set_function_breakpoint":  func() (string, error) { return s.SetFunctionBreakpoint("f", "", "", 0, "") },
	} {
		if got := await(t, callAsync(set)); !strings.Contains(got, "queued") || !strings.Contains(got, "the script is running") {
			t.Errorf("%s = %q; want a queued breakpoint and the reason", name, got)
		}
	}
	if got := await(t, callAsync(func() (string, error) { return s.BreakpointRemove("q2") })); got != "removed q2" {
		t.Errorf("remove of a queued breakpoint = %q", got)
	}
	if _, err := s.WatchAdd("$a"); err != nil {
		t.Error(err)
	}
	if got := await(t, callAsync(s.WatchList)); !strings.Contains(got, "not paused") {
		t.Errorf("watch_list = %q; want no values", got)
	}
	if _, err := s.WatchClear(); err != nil {
		t.Error(err)
	}
	if ids := []string{engineIDAt(s, 0), s.pending[0].qid}; !slices.Equal(ids, []string{"3", "q1"}) {
		t.Errorf("applied breakpoint = %v; want it kept", ids)
	}

	// pause is the next command the engine gets, so nothing was sent before.
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	cmd, tx := eng.readCmd()
	if cmd != "break" {
		t.Fatalf("engine got %q; want break", cmd)
	}
	eng.send(xmlProlog + withTx(`<response command="break" success="1"/>`, tx))
	if got := await(t, paused); got != pauseSent {
		t.Errorf("pause = %q; want %q", got, pauseSent)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="break"><message filename="file:///d/a.php" lineno="4"/></response>`, runTx))
	// The two breakpoints that were set during the run, and not removed again.
	for range 2 {
		_, tx = eng.readCmd()
		eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="8"/>`, tx))
	}
	if got := await(t, run); !strings.HasPrefix(got, "state=break") {
		t.Errorf("run = %q", got)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=break\nlocation=/l/a.php:4\n") {
		t.Errorf("status = %q; want the new state", got)
	}
}

func TestPauseRefusedByEngine(t *testing.T) {
	s, eng, runTx, run := startRun(t)
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	_, tx := eng.readCmd()
	eng.send(xmlProlog + withTx(`<response command="break" success="0"/>`, tx))
	want := `error: the engine did not accept break (success="0")`
	if got := await(t, paused); got != want {
		t.Errorf("pause = %q; want %q", got, want)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, runTx))
	await(t, run)
}

func TestStatusAfterRunEnds(t *testing.T) {
	const before = "state=break\nlocation=/l/a.php:3\nbreakpoints=1"
	const gone = "state=no session\nlocation=-\nbreakpoints=1"
	for name, tc := range map[string]struct {
		end  func(s *session, eng *fakeEngine, runTx string)
		want string
	}{
		"finished": {func(_ *session, eng *fakeEngine, tx string) {
			eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, tx))
		}, "state=stopping\nlocation=-\nbreakpoints=1"},
		"engine error": {func(_ *session, eng *fakeEngine, tx string) {
			eng.send(xmlProlog + withTx(`<response command="run"><error code="5"><message>no</message></error></response>`, tx))
		}, before},
		"connection lost": {func(_ *session, eng *fakeEngine, _ string) { _ = eng.conn.Close() }, gone},
		"detach": {func(s *session, eng *fakeEngine, _ string) {
			eng.drain()
			_, _ = s.Detach()
		}, gone},
		"stop": {func(s *session, eng *fakeEngine, _ string) {
			eng.drain()
			_, _ = s.Stop()
		}, gone},
	} {
		t.Run(name, func(t *testing.T) {
			s, eng, tx, run := startRun(t)
			tc.end(s, eng, tx)
			await(t, run)
			if got := s.Status(); got != tc.want {
				t.Errorf("status = %q; want %q", got, tc.want)
			}
			if err := s.cur.seqMu.LockPaused(); err != nil {
				t.Errorf("commands are still refused: %v", err)
			} else {
				s.cur.seqMu.Unlock()
			}
		})
	}
}

// A malformed packet may be the reply or not, so the state is unknown until
// the reply arrives.
func TestMalformedPacketDuringRunIsUnknown(t *testing.T) {
	s, eng, tx, run := startRun(t)
	eng.send("<response")
	if got := await(t, run); !strings.HasPrefix(got, "error: parse run response") {
		t.Errorf("run = %q", got)
	}
	if got := s.Status(); got != "state=unknown\nlocation=-\nbreakpoints=1" {
		t.Errorf("status = %q; want unknown", got)
	}
	if got := await(t, callAsync(func() (string, error) { return s.Eval("1") })); got != "error: "+errStateUnknown.Error() {
		t.Errorf("eval = %q; want it refused", got)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, tx))
	eng.flood(1) // read only after the late reply was applied
	if got := s.Status(); !strings.HasPrefix(got, "state=stopping\n") {
		t.Errorf("status = %q; want the state of the reply", got)
	}
}

// The damaged packet is the reply itself: no other reply comes, so only stop or
// detach end the unknown state.
func TestDamagedRunReplyStaysUnknown(t *testing.T) {
	s, eng, tx, run := startRun(t)
	eng.send(`<response command="run" transaction_id="` + tx + `" status="break"`)
	if got := await(t, run); !strings.Contains(got, "use stop or detach") {
		t.Errorf("run = %q; want the way out", got)
	}
	eng.flood(1)
	eng.flood(1) // the reader has handled the packet before this one
	if got := s.Status(); !strings.HasPrefix(got, "state=unknown\n") {
		t.Errorf("status = %q; want unknown", got)
	}
	if got := await(t, callAsync(func() (string, error) { return s.Eval("1") })); got != "error: "+errStateUnknown.Error() {
		t.Errorf("eval = %q; want it refused", got)
	}
	eng.drain()
	if _, err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=no session\n") {
		t.Errorf("status = %q; want no session after stop", got)
	}
}

// R3: a new engine is adopted while the old one has not answered run.
func TestSessionReplacedWhileRunning(t *testing.T) {
	s, _, _, run := startRun(t)
	commands := replaceSession(t, s)
	if got := await(t, run); !strings.Contains(got, "closed") {
		t.Errorf("run = %q; want the closed connection", got)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=started\n") {
		t.Errorf("status = %q; want the new session", got)
	}
	s.cur.rmu.Lock()
	contTx := s.cur.contTx
	s.cur.rmu.Unlock()
	if contTx != 0 {
		t.Errorf("contTx = %d on the new connection; want 0", contTx)
	}
	if got := await(t, callAsync(func() (string, error) { return s.Eval("1") })); got != "(no result)" {
		t.Errorf("eval on the new engine = %q", got)
	}
	if cmd := await(t, commands); !strings.HasPrefix(cmd, "eval ") {
		t.Errorf("new engine got %q; want eval", cmd)
	}
}

// A call that waits for the sequence lock when a continuation is sent must not
// stay blocked behind it.
func TestWaitingCallIsRefusedWhenRunStarts(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	got := make(chan string, 1)
	s.cur.seqMu.Lock()
	waiting := callAsync(func() (string, error) { return s.Eval("1") })
	waitBlockedOnSeq(t, "Eval")
	writer := callAsync(func() (string, error) { return s.PropertyGet("$a", 0, 0, 1, 10, 0) })
	waitBlockedOnSeq(t, "PropertyGet")
	go func() {
		_, _, err := s.cmdLocked("run", "", 0)
		got <- fmt.Sprint(err)
	}()
	_, tx := eng.readCmd()
	if out := await(t, waiting); out != "error: "+runningErr {
		t.Errorf("eval = %q; want the running error", out)
	}
	if out := await(t, writer); out != "error: "+runningErr {
		t.Errorf("property_get = %q; want the running error", out)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="break"/>`, tx))
	await(t, got)
	s.cur.seqMu.Unlock()
}

// The reply has arrived but run still reads the locals: a call waits for it
// and does not fail.
func TestCallAfterRunReplyWaits(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	run := callAsync(func() (string, error) { return s.step("run", true) })
	_, tx := eng.readCmd()
	eng.send(xmlProlog + withTx(`<response command="run" status="break"/>`, tx))
	_, depthTx := eng.readCmd() // the locals lookup holds the sequence lock
	if got := s.Status(); !strings.HasPrefix(got, "state=break\n") {
		t.Errorf("status = %q; want break", got)
	}
	eval := callAsync(func() (string, error) { return s.Eval("1") })
	waitBlockedOnSeq(t, "Eval")
	eng.send(xmlProlog + withTx(`<response command="feature_set"/>`, depthTx))
	answerSequence(eng, func(cmd string) string {
		name, _, _ := strings.Cut(cmd, " ")
		return `<response command="` + name + `"/>`
	}, 3)
	await(t, run)
	if got := await(t, eval); got != "(no result)" {
		t.Errorf("eval = %q; want it to run after the step", got)
	}
}

func TestClearQueuedBreakpointsWhileRunning(t *testing.T) {
	s, eng, tx, run := startRun(t)
	s.mu.Lock()
	s.pending = []bp{{file: "/d/b.php", line: 9, qid: "q2"}}
	s.mu.Unlock()
	if got := await(t, callAsync(s.BreakpointClearAll)); got != "cleared 1 breakpoint(s)" {
		t.Errorf("breakpoint_clear = %q", got)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, tx))
	await(t, run)
}
