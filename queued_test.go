package main

import (
	"strings"
	"testing"
)

const (
	breakAt5  = `<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="5"/></response>`
	activeQ2  = "note: queued breakpoints are active now: q2"
	setLine9  = `breakpoint_set -t line -f "file:///d/a.php" -n 9`
	bpReply7  = `<response command="breakpoint_set" id="7"/>`
	bpRemoved = `<response command="breakpoint_remove"/>`
)

// startRunAndQueue is startRun with q2 set while the script runs.
func startRunAndQueue(t *testing.T) (s *session, eng *fakeEngine, runTx string, run <-chan string) {
	t.Helper()
	s, eng, runTx, run = startRun(t)
	got, err := s.SetBreakpoint(bp{file: "a.php", line: 9})
	want := "breakpoint queued q2 /l/a.php:9" +
		"\nnote: the script is running (state=running); the current session gets the breakpoint at its next stop"
	if err != nil || got != want {
		t.Fatalf("SetBreakpoint = %q, %v; want %q", got, err, want)
	}
	return s, eng, runTx, run
}

// expect reads the next command, which must be want, and answers it.
func (e *fakeEngine) expect(want, response string) {
	e.t.Helper()
	cmd, tx := e.readCmd()
	if cmd != want {
		e.t.Fatalf("engine got %q; want %q", cmd, want)
	}
	e.send(xmlProlog + withTx(response, tx))
}

func (e *fakeEngine) replyRun(tx, response string) {
	e.send(xmlProlog + withTx(response, tx))
}

func TestQueuedBreakpointIsSetAtTheNextStop(t *testing.T) {
	s, eng, runTx, run := startRunAndQueue(t)
	eng.replyRun(runTx, breakAt5)
	eng.expect(setLine9, bpReply7)
	want := "state=break reason=ok\nlocation=/l/a.php:5\n" + activeQ2
	if got := await(t, run); got != want {
		t.Errorf("run = %q; want %q", got, want)
	}
	if got := engineIDAt(s, 1); got != "7" {
		t.Errorf("engine id of q2 = %q; want 7", got)
	}
	// A later stop has nothing to set and says nothing.
	next := callAsync(func() (string, error) { return s.step("run", false) })
	eng.expect("run", breakAt5)
	if got := await(t, next); strings.Contains(got, "note:") {
		t.Errorf("second run = %q; want no note", got)
	}
}

func TestQueuedBreakpointRejected(t *testing.T) {
	s, eng, runTx, run := startRunAndQueue(t)
	eng.replyRun(runTx, breakAt5)
	eng.expect(setLine9, `<response command="breakpoint_set"><error code="200"><message>no code`+"\n"+`state=fake</message></error></response>`)
	got := await(t, run)
	const line = "\nnote: the engine rejected breakpoint q2 /l/a.php:9: "
	_, after, ok := strings.Cut(got, line)
	if !ok || !strings.Contains(after, `no code\nstate=fake`) || strings.Contains(after, "\n") || strings.Contains(got, "active now") {
		t.Errorf("run = %q", got)
	}
	list := callAsync(s.BreakpointList)
	eng.expect("breakpoint_list", `<response command="breakpoint_list"/>`)
	if got := await(t, list); !strings.Contains(got, "rejected q2 /l/a.php:9: ") {
		t.Errorf("breakpoint_list = %q", got)
	}
}

func TestQueuedBreakpointStaysWhenTheScriptFinishes(t *testing.T) {
	s, eng, runTx, run := startRunAndQueue(t)
	// net.Pipe blocks a write without a reader, so a command of xdbg would
	// keep run from returning.
	eng.replyRun(runTx, `<response command="run" status="stopping" reason="ok"/>`)
	if got := await(t, run); strings.Contains(got, "note:") {
		t.Errorf("run = %q; want no note", got)
	}
	if got := s.cur.engineBP("q2"); got != (engineBP{}) {
		t.Errorf("q2 = %+v; want it queued", got)
	}
	if len(s.pending) != 2 {
		t.Errorf("pending = %d; want 2", len(s.pending))
	}
}

func TestQueuedBreakpointRemovedWhileItIsSet(t *testing.T) {
	s, eng, runTx, run := startRunAndQueue(t)
	eng.replyRun(runTx, breakAt5)
	cmd, tx := eng.readCmd()
	if cmd != setLine9 {
		t.Fatalf("engine got %q; want %q", cmd, setLine9)
	}
	removed := callAsync(func() (string, error) { return s.BreakpointRemove("q2") })
	if got := await(t, removed); got != "removed q2" {
		t.Fatalf("breakpoint_remove = %q", got)
	}
	eng.send(xmlProlog + withTx(bpReply7, tx))
	eng.expect("breakpoint_remove -d 7", bpRemoved)
	if got := await(t, run); strings.Contains(got, "note:") {
		t.Errorf("run = %q; want no note", got)
	}
	if got := s.cur.engineBP("q2"); got != (engineBP{}) || engineIDAt(s, 0) != "3" {
		t.Errorf("q2 = %+v, q1 = %q", got, engineIDAt(s, 0))
	}
}

func TestQueuedBreakpointClearedWhileItIsSet(t *testing.T) {
	s, eng, runTx, run := startRunAndQueue(t)
	eng.replyRun(runTx, breakAt5)
	cmd, tx := eng.readCmd()
	if cmd != setLine9 {
		t.Fatalf("engine got %q; want %q", cmd, setLine9)
	}
	cleared := callAsync(s.BreakpointClearAll)
	eng.send(xmlProlog + withTx(bpReply7, tx))
	// The clear waits for the gate of the run, so it removes both.
	eng.expect("breakpoint_remove -d 3", bpRemoved)
	eng.expect("breakpoint_remove -d 7", bpRemoved)
	await(t, run)
	if got := await(t, cleared); got != "cleared 2 breakpoint(s)" {
		t.Errorf("breakpoint_clear = %q", got)
	}
}

func TestQueuedBreakpointAfterRunToLine(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	run := callAsync(func() (string, error) { return s.RunToLine("/l/a.php", 5) })
	eng.expect(`breakpoint_set -t line -f "file:///d/a.php" -n 5 -r 1`, `<response command="breakpoint_set" id="4"/>`)
	_, runTx := eng.readCmd()
	s.nextQID = 1
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 9}); err != nil {
		t.Fatal(err)
	}
	eng.replyRun(runTx, breakAt5)
	eng.expect("breakpoint_remove -d 4", bpRemoved)
	eng.expect(setLine9, bpReply7)
	if got := await(t, run); !strings.HasSuffix(got, "\n"+activeQ2) {
		t.Errorf("run_to_line = %q", got)
	}
}

// A late reply leaves a paused session that has not got the breakpoint.
func TestQueuedBreakpointIsSetBeforeTheNextRun(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{{file: "/d/a.php", line: 9, qid: "q2"}}
	run := callAsync(func() (string, error) { return s.step("run", false) })
	eng.expect(setLine9, bpReply7)
	eng.expect("run", breakAt5)
	if got := await(t, run); !strings.HasSuffix(got, "\n"+activeQ2) {
		t.Errorf("run = %q", got)
	}
}

// wantSets checks the breakpoint_set commands that e has got so far.
func (e *multiEngine) wantSets(lines ...string) {
	e.t.Helper()
	for _, line := range lines {
		if got := await(e.t, e.sets); !strings.HasSuffix(got, " -n "+line) {
			e.t.Errorf("engine got %q; want line %s", got, line)
		}
	}
	if n := len(e.sets); n != 0 {
		e.t.Errorf("engine got %d more breakpoint_set", n)
	}
}

func TestQueuedBreakpointWithTwoSessions(t *testing.T) {
	s, a, b := twoSessions(t)
	a.wantSets("4")
	b.wantSets("4")
	runA := callAsync(func() (string, error) { return s.stepOf(1, "run", false) })
	cmdA := a.next("run")
	runB := callAsync(func() (string, error) { return s.stepOf(2, "run", false) })
	cmdB := b.next("run")
	b.breakAt(cmdB, "b.php", "4")
	await(t, runB)
	if got := await(t, runA); !strings.Contains(got, "session 1 still running") {
		t.Fatalf("run of session 1 = %q", got)
	}
	// Session 2 is paused and gets it now.
	got, err := s.SetBreakpoint(bp{file: "b.php", line: 9})
	want := "breakpoint set id=q2 /l/b.php:9\nnote: session 1 gets the breakpoint at its next stop because its script is running (state=running)"
	if err != nil || got != want {
		t.Fatalf("SetBreakpoint = %q, %v; want %q", got, err, want)
	}
	b.wantSets("9")
	a.wantSets()
	a.breakAt(cmdA, "a.php", "4")
	waitFor(t, "the end of the run", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.pickLocked(1)
		if err != nil {
			return false
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.lastRun != ""
	})
	a.wantSets("9")
	if got, err := s.statusOf(1); err != nil || !strings.Contains(got, "last_run: state=break location=/l/a.php:4\n"+activeQ2) {
		t.Errorf("status = %q, %v", got, err)
	}
}

// A session that runs on its own gets the breakpoint before the waiting call
// reports the stop.
func TestQueuedBreakpointInNewSession(t *testing.T) {
	s, a := pausedA(t, 3)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	cmd := b.next("run")
	b.wantSets("4")
	if _, err := s.SetBreakpoint(bp{file: "b.php", line: 9}); err != nil {
		t.Fatal(err)
	}
	a.wantSets("4", "9")
	b.breakAt(cmd, "b.php", "4")
	got := await(t, result)
	if !strings.Contains(got, "session 2 paused at /l/b.php:4") || !strings.Contains(got, activeQ2) {
		t.Errorf("listen = %q", got)
	}
	b.wantSets("9")
}
