package main

import (
	"strings"
	"testing"
	"time"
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
		"\nnote: the script is running (state=running); the current session gets the breakpoint at its next stop, if the script stops again"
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

// A run_to_line whose run fails still returns the notes of the queued breakpoints.
func TestRunToLineFailureKeepsQueuedNote(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{{file: "/d/a.php", line: 9, qid: "q2"}}
	run := callAsync(func() (string, error) { return s.RunToLine("/l/a.php", 5) })
	eng.expect(`breakpoint_set -t line -f "file:///d/a.php" -n 5 -r 1`, `<response command="breakpoint_set" id="4"/>`)
	eng.expect(setLine9, bpReply7)
	eng.expect("run", `<response command="run"><error code="200"><message>no script</message></error></response>`)
	eng.expect("breakpoint_remove -d 4", bpRemoved)
	want := "error: run error 200: no script\n" + activeQ2
	if got := await(t, run); got != want {
		t.Errorf("run_to_line = %q; want %q", got, want)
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
	runA := callAsync(func() (string, error) { return s.stepOf(s.ctx, 1, "run", false) })
	cmdA := a.next("run")
	runB := callAsync(func() (string, error) { return s.stepOf(s.ctx, 2, "run", false) })
	cmdB := b.next("run")
	b.breakAt(cmdB, "b.php", "4")
	await(t, runB)
	if got := await(t, runA); !strings.Contains(got, "session 1 still running") {
		t.Fatalf("run of session 1 = %q", got)
	}
	// Session 2 is paused and gets it now.
	got, err := s.SetBreakpoint(bp{file: "b.php", line: 9})
	want := "breakpoint set id=q2 /l/b.php:9\nnote: session 1 gets the breakpoint at its next stop, if its script stops again (state=running)"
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

// The queued path sends the condition and the hit count.
func TestQueuedBreakpointKeepsConditionAndHitCount(t *testing.T) {
	s, eng, runTx, run := startRun(t)
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 9, condition: "$a > 1", hitValue: 2, hitCond: "=="}); err != nil {
		t.Fatal(err)
	}
	eng.replyRun(runTx, breakAt5)
	eng.expect(`breakpoint_set -t conditional -f "file:///d/a.php" -n 9 -h 2 -o == -- JGEgPiAx`, bpReply7)
	await(t, run)
}

func TestQueuedBreakpointWithMaxSessionsOne(t *testing.T) {
	s, a := pausedA(t, 1)
	a.wantSets("4")
	run := callAsync(func() (string, error) { return s.step("run", false) })
	cmd := a.next("run")
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 9}); err != nil {
		t.Fatal(err)
	}
	a.breakAt(cmd, "a.php", "4")
	if got := await(t, run); !strings.HasSuffix(got, "\n"+activeQ2) {
		t.Errorf("run = %q", got)
	}
	a.wantSets("9")
}

// A breakpoint that is set during the run of a script that started without
// breakpoints is set in that session at its next stop, for example at
// xdebug_break().
func TestBreakpointForScriptWithoutBreakpoints(t *testing.T) {
	s := newMultiSession(t, 1, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	cmd := a.next("run")
	got, err := s.SetBreakpoint(bp{file: "a.php", line: 9})
	want := "breakpoint queued q1 /l/a.php:9\nnote: the script is running (state=running); the current session gets the breakpoint at its next stop, if the script stops again"
	if err != nil || got != want {
		t.Errorf("SetBreakpoint = %q, %v; want %q", got, err, want)
	}
	a.breakAt(cmd, "a.php", "5")
	if got, want := await(t, result), "state=break\nlocation=/l/a.php:5\nbreakpoints=1"; got != want {
		t.Fatalf("listen = %q; want %q", got, want)
	}
	a.wantSets("9")
	if got := engineIDAt(s, 0); got != "70001" {
		t.Errorf("engine id of q1 = %q; want 70001", got)
	}
	// The kept session can be driven to the breakpoint that was queued.
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.breakAt(a.next("run"), "a.php", "9")
	if got := await(t, run); !strings.HasPrefix(got, "state=break reason=ok\nlocation=/l/a.php:9") {
		t.Errorf("run = %q; want a stop at the breakpoint", got)
	}
}

// A breakpoint that arrives exactly when a session ends waits for the gate that
// autoRun holds. autoRun then drops the session, so the set finds no active
// session. The breakpoint is queued for the next session instead of being lost
// with that error (#239).
func TestBreakpointQueuedWhenSessionEndsDuringSet(t *testing.T) {
	s, _ := newActiveSession(t, "break")
	// The gate as autoRun holds it between the stop and the drop.
	s.cur.seqMu.Lock()
	set := callAsync(func() (string, error) { return s.SetBreakpoint(bp{file: "a.php", line: 9}) })
	time.Sleep(50 * time.Millisecond) // let the set reach the gate
	s.dropConn(s.cur)
	s.cur.seqMu.Unlock()
	want := "breakpoint queued q1 /l/a.php:9 (applied on next session)"
	if got := await(t, set); got != want {
		t.Fatalf("SetBreakpoint = %q; want %q", got, want)
	}
	if len(s.pending) != 1 || s.pending[0].qid != "q1" {
		t.Fatalf("pending = %+v; want q1 queued", s.pending)
	}
}

// The reader of a connection ends a moment before the connection leaves the
// registry. A set in between is queued too (#239).
func TestBreakpointQueuedWhenReaderEndedBeforeDrop(t *testing.T) {
	s, _ := newActiveSession(t, "break")
	s.cur.rmu.Lock()
	s.cur.reading = false
	s.cur.rmu.Unlock()
	out, err := s.SetBreakpoint(bp{file: "a.php", line: 9})
	if err != nil || !strings.HasPrefix(out, "breakpoint queued q1 ") {
		t.Fatalf("SetBreakpoint = %q, %v; want a queued breakpoint", out, err)
	}
	if len(s.pending) != 1 {
		t.Fatalf("pending = %+v; want q1 queued", s.pending)
	}
}

// Nobody gets the gate of a session that runs on its own between its stop and
// its queued breakpoints.
func TestAutoRunHoldsTheGateForQueuedBreakpoints(t *testing.T) {
	s, a := pausedA(t, 3)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	cmd := b.next("run")
	b.wantSets("4")
	if _, err := s.SetBreakpoint(bp{file: "b.php", line: 9}); err != nil {
		t.Fatal(err)
	}
	a.wantSets("4", "9")
	b.hold.Store(true)
	b.breakAt(cmd, "b.php", "4")
	set := b.next("breakpoint_set")
	stack := callAsync(func() (string, error) { return s.stackOf(2) })
	select {
	case got := <-b.cmds:
		t.Fatalf("engine got %q before the answer to breakpoint_set", got)
	case <-time.After(50 * time.Millisecond):
	}
	b.reply(set, `<response command="breakpoint_set" id="70002"/>`)
	b.reply(b.next("stack_get"), `<response command="stack_get"/>`)
	await(t, stack)
	await(t, result)
}

// A removal during the run of a session reaches its engine at the next stop,
// before the queued breakpoints.
func TestRemovalDuringRunIsSentAtTheNextStop(t *testing.T) {
	const note = "\nnote: session 1 can still stop at a removed breakpoint one time; xdbg removes it at the next stop of the session"
	for _, tt := range []struct {
		name, want string
		remove     func(s *session) (string, error)
	}{
		{"remove", "removed q1", func(s *session) (string, error) { return s.BreakpointRemove("q1") }},
		{"clear", "cleared 1 breakpoint(s)", (*session).BreakpointClearAll},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, a, b := twoSessions(t)
			a.wantSets("4")
			run := callAsync(func() (string, error) { return s.stepOf(s.ctx, 1, "run", false) })
			cmd := a.next("run")
			removed := callAsync(func() (string, error) { return tt.remove(s) })
			b.reply(b.next("breakpoint_remove"), bpRemoved)
			if got := await(t, removed); got != tt.want+note {
				t.Fatalf("reply = %q; want %q", got, tt.want+note)
			}
			if _, err := s.SetBreakpoint(bp{file: "a.php", line: 9}); err != nil {
				t.Fatal(err)
			}
			a.breakAt(cmd, "a.php", "4")
			rm := a.next("breakpoint_remove")
			if !strings.HasSuffix(rm, " -d 70001") || len(a.sets) != 0 {
				t.Fatalf("engine got %q with %d sets before it", rm, len(a.sets))
			}
			a.reply(rm, bpRemoved)
			if got := await(t, run); !strings.Contains(got, "location=/l/a.php:4") || !strings.HasSuffix(got, "\n"+activeQ2) {
				t.Errorf("run = %q", got)
			}
			a.wantSets("9")
			// It is sent one time.
			next := callAsync(func() (string, error) { return s.stepOf(s.ctx, 1, "run", false) })
			a.breakAt(a.next("run"), "a.php", "9")
			await(t, next)
		})
	}
}

func TestRefusedLateRemovalIsReported(t *testing.T) {
	s, a, b := twoSessions(t)
	run := callAsync(func() (string, error) { return s.stepOf(s.ctx, 1, "run", false) })
	cmd := a.next("run")
	removed := callAsync(func() (string, error) { return s.BreakpointRemove("q1") })
	b.reply(b.next("breakpoint_remove"), bpRemoved)
	await(t, removed)
	a.breakAt(cmd, "a.php", "4")
	a.reply(a.next("breakpoint_remove"), `<response command="breakpoint_remove"><error code="205"><message>no such`+"\n"+`breakpoint</message></error></response>`)
	got := await(t, run)
	_, after, ok := strings.Cut(got, "\nnote: removed breakpoint 70001 is still set in the engine: ")
	if !ok || !strings.Contains(after, `no such\nbreakpoint`) || strings.Contains(after, "\n") {
		t.Errorf("run = %q", got)
	}
}

// A long engine error in a clear or removal note is cut at 200 bytes, as the
// note of applyQueued.
func TestBreakpointClearErrorIsCut(t *testing.T) {
	s, eng := newActivePipe(t)
	long := strings.Repeat("e", 300)
	s.pending = []bp{applied(s, "1001", bp{file: "/d/b.php", line: 4, qid: "q1"})}
	go eng.respond("<response command=\"breakpoint_remove\"><error code=\"205\"><message>" + long + "</message></error></response>")
	text, err := s.BreakpointClearAll()
	const prefix = "cleared 1 breakpoint(s)\nnote: the engine did not remove breakpoint q1 /l/b.php:4: breakpoint_remove error 205: "
	if err != nil || !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, "…") || len(text) > len(prefix)+200 {
		t.Fatalf("BreakpointClearAll = %q, %v; want the error cut at 200 bytes", text, err)
	}
}

func TestBreakpointRemoveErrorIsCut(t *testing.T) {
	s, a, b := twoSessions(t)
	long := strings.Repeat("e", 300)
	remove := callAsync(func() (string, error) { return s.BreakpointRemove("q1") })
	a.reply(a.next("breakpoint_remove"), "<response command=\"breakpoint_remove\"><error code=\"205\"><message>"+long+"</message></error></response>")
	b.reply(b.next("breakpoint_remove"), bpRemoved)
	got := await(t, remove)
	const prefix = "removed q1\nnote: session 1 keeps the breakpoint: breakpoint_remove error 205: "
	if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, "…") || len(got) > len(prefix)+200 {
		t.Fatalf("BreakpointRemove = %q; want the error cut at 200 bytes", got)
	}
}

// A connection that ends during a clear or a removal leaves a note that names
// the lost connection.
func TestBreakpointEndLostConnection(t *testing.T) {
	t.Run("clear", func(t *testing.T) {
		s, a := pausedA(t, 1)
		clear := callAsync(s.BreakpointClearAll)
		a.next("breakpoint_remove")
		_ = a.conn.Close()
		want := "cleared 1 breakpoint(s)\nnote: session 1 lost the connection during the clear; its breakpoints may stay in the engine"
		if got := await(t, clear); got != want {
			t.Fatalf("breakpoint_clear = %q; want %q", got, want)
		}
	})
	t.Run("remove", func(t *testing.T) {
		s, a, b := twoSessions(t)
		remove := callAsync(func() (string, error) { return s.BreakpointRemove("q1") })
		a.reply(a.next("breakpoint_remove"), bpRemoved)
		b.next("breakpoint_remove")
		_ = b.conn.Close()
		want := "removed q1\nnote: session 2 lost the connection during the removal; its breakpoints may stay in the engine"
		if got := await(t, remove); got != want {
			t.Fatalf("breakpoint_remove = %q; want %q", got, want)
		}
	})
}

// When applyQueued loses the connection, the run that follows names the cause
// instead of only reporting no active session.
func TestQueuedBreakpointLostConnectionBeforeRun(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{{file: "/d/a.php", line: 9, qid: "q2"}}
	run := callAsync(func() (string, error) { return s.step("run", false) })
	eng.readCmd() // the breakpoint_set
	_ = eng.conn.Close()
	const want = "error: no active session\nnote: the connection ended before breakpoint q2 /l/a.php:9 was set: "
	got := await(t, run)
	if !strings.HasPrefix(got, want) || strings.Count(got, "\n") != 1 {
		t.Fatalf("run = %q; want %q and the cause", got, want)
	}
}
