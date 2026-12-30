package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// multiEngine plays one Xdebug process over TCP. It answers the handshake by
// itself and hands every other command to the test.
type multiEngine struct {
	t    *testing.T
	conn net.Conn
	cmds chan string // closed when xdbg closes the connection
	sets chan string // the breakpoint_set commands, which get an answer at once
	hold atomic.Bool // hand breakpoint_set to the test instead
}

// dialMulti connects an engine to addr. Every breakpoint_set gets the engine id
// 70001, as two real Xdebug processes can both answer.
func dialMulti(t *testing.T, addr, script string) *multiEngine {
	t.Helper()
	return playMulti(t, dialEngine(t, addr), script)
}

// playMulti is dialMulti on a connection that is open already.
func playMulti(t *testing.T, conn net.Conn, script string) *multiEngine {
	t.Helper()
	// An engine of a long test must not fail on the deadline of the dial.
	_ = conn.SetDeadline(time.Time{})
	e := &multiEngine{t: t, conn: conn, cmds: make(chan string, 100), sets: make(chan string, 100)}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	go func() {
		defer close(done)
		defer close(e.cmds)
		e.write(`<init fileuri="file:///d/` + script + `" appid="7"/>`)
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString(0)
			if err != nil {
				return
			}
			line = strings.TrimSuffix(line, "\x00")
			name, _, _ := strings.Cut(line, " ")
			switch name {
			case "feature_set":
				e.reply(line, `<response command="feature_set" success="1"/>`)
			case "feature_get":
				e.reply(line, featureAsyncResponse)
			case "breakpoint_set":
				select {
				case e.sets <- line:
				default:
				}
				if e.hold.Load() {
					e.cmds <- line
					continue
				}
				e.reply(line, `<response command="breakpoint_set" id="70001"/>`)
			case "stdout":
				e.reply(line, `<response command="stdout" success="1"/>`)
			default:
				e.cmds <- line
			}
		}
	}()
	return e
}

func (e *multiEngine) write(xml string) {
	_, _ = e.conn.Write([]byte(dbgpPacket(xmlProlog + xml))) // fails when xdbg closed first
}

func (e *multiEngine) reply(cmd, response string) {
	e.write(withTx(response, txOf(cmd)))
}

// next returns the next command after the handshake, which must be name.
func (e *multiEngine) next(name string) string {
	e.t.Helper()
	cmd := await(e.t, e.cmds)
	if got, _, _ := strings.Cut(cmd, " "); got != name {
		e.t.Fatalf("engine got %q; want %s", cmd, name)
	}
	return cmd
}

func (e *multiEngine) breakAt(cmd, script string, line string) {
	e.reply(cmd, `<response command="run" status="break" reason="ok"><message filename="file:///d/`+script+`" lineno="`+line+`"/></response>`)
}

// finishRun ends the script and acknowledges the stop that follows.
func (e *multiEngine) finishRun(cmd string) {
	e.reply(cmd, `<response command="run" status="stopping" reason="ok"/>`)
}

func (e *multiEngine) stopped() {
	e.t.Helper()
	e.reply(e.next("stop"), `<response command="stop" status="stopped"/>`)
}

// stoppedAndClosed answers stop and closes at once, as Xdebug does.
func (e *multiEngine) stoppedAndClosed() {
	e.t.Helper()
	e.stopped()
	_ = e.conn.Close()
}

func (e *multiEngine) wantGone() {
	e.t.Helper()
	select {
	case cmd, ok := <-e.cmds:
		if ok {
			e.t.Fatalf("engine got %q; want the connection closed", cmd)
		}
	case <-time.After(2 * time.Second):
		e.t.Fatal("the connection was not closed")
	}
}

// waitFor polls cond, which reads session state that has no signal of its own.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func newMultiSession(t *testing.T, limit int, breakpoint bool) *session {
	t.Helper()
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.maxSessions = limit
	if breakpoint {
		if _, err := s.SetBreakpoint(bp{file: "b.php", line: 4}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.closeLn)
	return s
}

// listen starts a listen call and returns once the port is open.
func listen(t *testing.T, s *session) (addr string, result <-chan string) {
	t.Helper()
	result = callAsync(func() (string, error) { return s.ListenWait(10 * time.Second) })
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	return listenerAddr(s), result
}

// pausedA is a session whose first engine is paused at the script start.
func pausedA(t *testing.T, limit int) (*session, *multiEngine) {
	t.Helper()
	s := newMultiSession(t, limit, true)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	if got := await(t, result); !strings.HasPrefix(got, "state=started\n") {
		t.Fatalf("listen = %q", got)
	}
	return s, a
}

// twoSessions adds a second engine that stops at the breakpoint.
func twoSessions(t *testing.T) (s *session, a, b *multiEngine) {
	t.Helper()
	s, a = pausedA(t, 3)
	addr, result := listen(t, s)
	b = dialMulti(t, addr, "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	if got := await(t, result); !strings.Contains(got, "session 2 paused at /l/b.php:4") {
		t.Fatalf("second listen = %q", got)
	}
	return s, a, b
}

func TestTwoSessionsIndependentTx(t *testing.T) {
	s, a, b := twoSessions(t)
	for _, call := range []struct {
		id   int
		eng  *multiEngine
		want string
	}{{1, a, "8"}, {2, b, "9"}, {1, a, "9"}, {2, b, "10"}} {
		got := callAsync(func() (string, error) { return s.stackOf(call.id) })
		cmd := call.eng.next("stack_get")
		if tx := txOf(cmd); tx != call.want {
			t.Errorf("session %d: command %q; want transaction %s", call.id, cmd, call.want)
		}
		call.eng.reply(cmd, `<response command="stack_get"/>`)
		await(t, got)
	}
}

func TestPickDefaultsToActive(t *testing.T) {
	s, a, b := twoSessions(t)
	// Session 1 is paused, so it stays active.
	for id, want := range map[int]int{0: 1, 1: 1, 2: 2} {
		if c, err := s.pick(id); err != nil || c.id != want {
			t.Errorf("pick(%d) = %v, %v; want session %d", id, c, err, want)
		}
	}
	if _, err := s.pick(5); err == nil || err.Error() != "no session 5 (live: 1, 2)" {
		t.Errorf("pick(5) = %v", err)
	}
	m := newMCP(s)
	got := callAsync(func() (string, error) {
		return m.call(context.Background(), "stack", map[string]any{"session": float64(2)})
	})
	b.reply(b.next("stack_get"), `<response command="stack_get"><stack where="{main}" level="0" filename="file:///d/b.php" lineno="4"/></response>`)
	if out := await(t, got); out != "session=2\n#0 {main}  /l/b.php:4\n" {
		t.Errorf("stack = %q", out)
	}
	select {
	case cmd := <-a.cmds:
		t.Errorf("engine 1 got %q", cmd)
	default:
	}

	status := s.Status()
	for _, want := range []string{
		"state=started\n", "\nsessions=2\n",
		"\n* 1 state=started location=- fileuri=/l/a.php appid=7\n",
		"\n  2 state=break location=/l/b.php:4 fileuri=/l/b.php appid=7",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("status = %q; want %q", status, want)
		}
	}
}

func TestBreakpointIDsMapPerSession(t *testing.T) {
	s, a, b := twoSessions(t)
	if _, err := s.BreakpointRemove("70001"); err == nil || !strings.Contains(err.Error(), "q1") {
		t.Errorf("remove by engine id = %v; want the handle named", err)
	}
	if got, err := s.BreakpointList(); err != nil || got != "id=q1 /l/b.php:4\n(all sessions; for the hit counts of one, pass session)\n" {
		t.Errorf("list = %q, %v", got, err)
	}
	got := callAsync(func() (string, error) { return s.BreakpointRemove("q1") })
	for _, e := range []*multiEngine{a, b} {
		cmd := e.next("breakpoint_remove")
		if !strings.HasSuffix(cmd, " -d 70001") {
			t.Errorf("command = %q", cmd)
		}
		e.reply(cmd, `<response command="breakpoint_remove"/>`)
	}
	if out := await(t, got); out != "removed q1" {
		t.Errorf("remove = %q", out)
	}

	// A new breakpoint goes to both, and the reply names the handle.
	out, err := s.SetBreakpoint(bp{file: "c.php", line: 9})
	if err != nil || !strings.HasPrefix(out, "breakpoint set id=q2 /l/c.php:9") {
		t.Errorf("set = %q, %v", out, err)
	}
	for _, id := range []int{1, 2} {
		c, err := s.pick(id)
		if err != nil || c.engineBP("q2").id != "70001" {
			t.Errorf("session %d: breakpoint q2 = %+v, %v", id, c.engineBP("q2"), err)
		}
	}
}

func TestSessionLimitRejects(t *testing.T) {
	logs := captureLog(t)
	s, a := pausedA(t, 2)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	cmd := a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	addr := listenerAddr(s)
	b := dialMulti(t, addr, "b.php")
	bRun := b.next("run")
	// A sub-request over the limit is turned away; the run goes on waiting.
	rejectExtra(t, addr, dbgpPacket(xmlProlog+`<init fileuri="file:///c.php"/>`))
	if got := logs.String(); !strings.Contains(got, "(limit 2): fileuri=file:///c.php") {
		t.Errorf("log = %q", got)
	}
	b.finishRun(bRun)
	b.stopped()
	b.wantGone()
	a.breakAt(cmd, "a.php", "3")
	if got := await(t, run); got != "state=break reason=ok\nlocation=/l/a.php:3" {
		t.Errorf("run = %q", got)
	}
	if got := s.Status(); !strings.Contains(got, "rejected=1") || strings.Contains(got, "sessions=") {
		t.Errorf("status = %q; want one rejection and one session", got)
	}
	if listenerAddr(s) != "" {
		t.Error("the listener is open after run returned")
	}
}

func TestSessionEndRemovesFromList(t *testing.T) {
	s, a, b := twoSessions(t)
	_ = a.conn.Close()
	waitFor(t, "session 1 to go", func() bool { _, err := s.pick(1); return err != nil })
	got := s.Status()
	if !strings.HasPrefix(got, "state=break\nlocation=/l/b.php:4\n") || strings.Contains(got, "sessions=") {
		t.Errorf("status = %q; want session 2 alone and active", got)
	}
	_ = b.conn.Close()
}

func TestStopMovesTheActiveSession(t *testing.T) {
	s, a, b := twoSessions(t)
	stop := callAsync(s.Stop)
	a.stopped()
	if got := await(t, stop); got != "stopped\nactive session is now 2 (state=break)" {
		t.Errorf("stop = %q", got)
	}
	a.wantGone()
	detach := callAsync(s.Detach)
	b.reply(b.next("detach"), `<response command="detach" status="stopped"/>`)
	if got := await(t, detach); got != "detached" {
		t.Errorf("detach = %q", got)
	}
}

// Xdebug closes the connection right after it answers stop, so the reader can
// drop it before the command returns.
func TestEngineClosesAfterStop(t *testing.T) {
	for range 20 {
		s, a, b := twoSessions(t)
		stop := callAsync(s.Stop)
		a.stoppedAndClosed()
		if got := await(t, stop); got != "stopped\nactive session is now 2 (state=break)" {
			t.Fatalf("stop = %q", got)
		}
		_ = b.conn.Close()

		s = newMultiSession(t, 3, false)
		addr, result := listen(t, s)
		c := dialMulti(t, addr, "c.php")
		c.finishRun(c.next("run"))
		c.stoppedAndClosed()
		if got := await(t, result); got != "state=no session\nlocation=-\nbreakpoints=0" {
			t.Fatalf("listen = %q", got)
		}
	}
}

func TestNewSessionAutoRunsWhilePaused(t *testing.T) {
	s, _ := pausedA(t, 3)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	b.finishRun(b.next("run"))
	b.stopped()
	if got := await(t, result); !strings.HasPrefix(got, "state=started\n") || strings.Contains(got, "sessions=") {
		t.Errorf("listen = %q; want session 1 alone", got)
	}
	b.wantGone()
	if listenerAddr(s) != "" {
		t.Error("the listener is open after listen returned")
	}
}

// Script A calls endpoint B; only B stops at a breakpoint.
func TestContinuationReturnsWhenOtherSessionPauses(t *testing.T) {
	for _, command := range []string{"run", "step_over"} {
		t.Run(command, func(t *testing.T) {
			s, a := pausedA(t, 3)
			run := callAsync(func() (string, error) { return s.step(command, false) })
			cmdA := a.next(command)
			waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
			b := dialMulti(t, listenerAddr(s), "b.php")
			b.breakAt(b.next("run"), "b.php", "4")

			got := await(t, run)
			want := "session 1 still running; session 2 paused at /l/b.php:4\nsession 2 is now the active session"
			if !strings.HasPrefix(got, want) {
				t.Fatalf("%s = %q; want prefix %q", command, got, want)
			}
			if next := "\nsession 1 can wait for session 2: run session 2 until its script finishes, then call stop with session=2"; !strings.HasSuffix(got, next) {
				t.Errorf("%s = %q; want suffix %q", command, got, next)
			}
			if listenerAddr(s) != "" {
				t.Error("the listener is open after the early return")
			}
			if _, err := s.stepOf(s.ctx, 1, "run", false); err == nil || err.Error() != "run: session 1: "+runningErr {
				t.Errorf("run on session 1 = %v", err)
			}

			// B runs to its end, then A gets its answer.
			runB := callAsync(func() (string, error) { return s.step("run", false) })
			b.finishRun(b.next("run"))
			wantB := "state=stopping reason=ok\nlocation=-\nsession=2\n(script finished)\n" +
				"note: the request of session 2 stays open until you call stop with session=2; a session that waits for it cannot continue before that"
			if got := await(t, runB); got != wantB {
				t.Errorf("run B = %q; want %q", got, wantB)
			}
			stop := callAsync(s.Stop)
			b.stopped()
			if got := await(t, stop); got != "stopped\nactive session is now 1 (state=running)\ncall status for its result; while it shows state=running, call status again. "+
				"If it stays running, the script still runs or waits: stop or detach with session=1 ends the session" {
				t.Errorf("stop = %q", got)
			}
			a.breakAt(cmdA, "a.php", "8")
			waitFor(t, "the reply of A", func() bool {
				c, err := s.pick(1)
				if err != nil {
					return false
				}
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.lastRun != ""
			})
			if got := s.Status(); !strings.Contains(got, "\nlast_run: state=break location=/l/a.php:8") {
				t.Errorf("status = %q; want last_run", got)
			}
			if got := s.Status(); strings.Contains(got, "last_run") {
				t.Errorf("status = %q; want last_run only once", got)
			}
		})
	}
}

// A session that was paused before the call started does not end it.
func TestRunWaitsWhileOtherSessionWasPausedBefore(t *testing.T) {
	s, a, _ := twoSessions(t)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.breakAt(a.next("run"), "a.php", "3")
	if got := await(t, run); got != "state=break reason=ok\nlocation=/l/a.php:3\nsession=1" {
		t.Errorf("run = %q", got)
	}
}

func TestStopDuringRunWithTwoSessions(t *testing.T) {
	s, a, b := twoSessions(t)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	stop := callAsync(s.Stop)
	a.stopped()
	if got := await(t, stop); got != "stopped\nactive session is now 2 (state=break)" {
		t.Errorf("stop = %q", got)
	}
	if got := await(t, run); !strings.HasPrefix(got, "error: session 1 ended: ") || !strings.HasSuffix(got, "; it is closed and needs no stop; the active session is now 2") {
		t.Errorf("run = %q", got)
	}
	_ = b.conn.Close()
}

// Without breakpoints, a sub-request runs while the first script runs.
func TestSubRequestDuringAutoRun(t *testing.T) {
	s := newMultiSession(t, 3, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	runA := a.next("run")
	b := dialMulti(t, addr, "b.php")
	b.finishRun(b.next("run"))
	b.stopped()
	b.wantGone()
	a.finishRun(runA)
	a.stopped()
	if got := await(t, result); got != "state=no session\nlocation=-\nbreakpoints=0" {
		t.Errorf("listen = %q", got)
	}
	if listenerAddr(s) != "" {
		t.Error("the listener is open after listen returned")
	}
}

// The call follows its first engine, but returns when a later one stops at a
// breakpoint: the first one can wait for it.
func TestListenReturnsWhenSubRequestPauses(t *testing.T) {
	s, _ := pausedA(t, 3)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	b.next("run")
	c := dialMulti(t, addr, "c.php")
	c.breakAt(c.next("run"), "c.php", "4")
	got := await(t, result)
	if !strings.Contains(got, "session 3 paused at /l/c.php:4") || !strings.Contains(got, "2 state=running") {
		t.Errorf("listen = %q", got)
	}
	if listenerAddr(s) != "" {
		t.Error("the listener is open after listen returned")
	}
}

// An engine that never finishes its handshake blocks nobody else.
func TestStuckHandshakeDoesNotBlockStatus(t *testing.T) {
	s, a := pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	cmd := a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	silent := dialEngine(t, listenerAddr(s))
	waitFor(t, "the accept", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.joining) == 1
	})
	status := callAsync(func() (string, error) { return s.Status(), nil })
	if got := await(t, status); !strings.HasPrefix(got, "state=running\n") {
		t.Errorf("status = %q", got)
	}
	a.breakAt(cmd, "a.php", "3")
	await(t, run)
	_ = silent.Close()
}

// initOnly connects an engine that sends <init> and then nothing.
func initOnly(t *testing.T, addr string) net.Conn {
	t.Helper()
	c := dialEngine(t, addr)
	if _, err := c.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///d/x.php"/>`))); err != nil {
		t.Fatal(err)
	}
	return c
}

// runningA is a paused first session that now runs, so the port is open.
func runningA(t *testing.T, limit int) (s *session, a *multiEngine, cmd, addr string, run <-chan string) {
	t.Helper()
	s, a = pausedA(t, limit)
	run = callAsync(func() (string, error) { return s.step("run", false) })
	cmd = a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	return s, a, cmd, listenerAddr(s), run
}

// setStepTimeout sets the limit of one setup command.
func setStepTimeout(s *session, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setupStepTimeout = d
}

// delayedEngine connects an engine that answers each command after delay, except
// the commands named mute.
func delayedEngine(t *testing.T, addr string, delay time.Duration, mute string) {
	t.Helper()
	c := initOnly(t, addr)
	_ = c.SetDeadline(time.Time{})
	go func() {
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString(0)
			if err != nil {
				return
			}
			f := strings.Fields(strings.TrimRight(line, "\x00"))
			if f[0] == mute {
				continue
			}
			time.Sleep(delay) // the latency under test
			reply := fmt.Sprintf(`<response command="%s" transaction_id="%s" success="1" id="7"/>`, f[0], f[2])
			if _, err := c.Write([]byte(dbgpPacket(xmlProlog + reply))); err != nil {
				return
			}
		}
	}()
}

// The limit is per command, so a slow engine with many breakpoints connects.
func TestSlowSetupWithManyBreakpoints(t *testing.T) {
	s := newMultiSession(t, 1, false)
	for i := range 20 {
		if _, err := s.SetBreakpoint(bp{file: "a.php", line: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	setStepTimeout(s, 300*time.Millisecond)
	addr, result := listen(t, s)
	delayedEngine(t, addr, 20*time.Millisecond, "") // 27 commands, over 500 ms in all
	if got := await(t, result); !strings.HasPrefix(got, "state=started\n") {
		t.Errorf("listen = %q", got)
	}
}

func TestSilentSetupCommandFails(t *testing.T) {
	for _, limit := range []int{1, 3} {
		for _, mute := range []string{"feature_set", "breakpoint_set"} {
			s := newMultiSession(t, limit, true)
			setStepTimeout(s, 200*time.Millisecond)
			addr, result := listen(t, s)
			delayedEngine(t, addr, 0, mute)
			got := await(t, result)
			if !strings.Contains(got, "DBGp handshake failed after Xdebug connected ("+mute+" -") || !strings.Contains(got, "i/o timeout") {
				t.Errorf("limit %d, silent %s: listen = %q", limit, mute, got)
			}
		}
	}
}

// A connection that dies during its setup is not a session.
func TestConnectionLostDuringSetup(t *testing.T) {
	s, a, cmd, addr, run := runningA(t, 2)
	b := initOnly(t, addr)
	_ = b.Close()
	waitFor(t, "the failed handshake", func() bool {
		err := s.handshakeError()
		return err != nil && strings.Contains(err.Error(), "handshake failed") && strings.Contains(err.Error(), "(feature_set -")
	})
	s.mu.Lock()
	others, joining := len(s.others), len(s.joining)
	s.mu.Unlock()
	if others != 0 || joining != 0 {
		t.Errorf("others = %d, joining = %d; want no trace of the lost connection", others, joining)
	}
	// The limit still has room for a second session.
	c := dialMulti(t, addr, "c.php")
	c.breakAt(c.next("run"), "c.php", "4")
	if got := await(t, run); !strings.Contains(got, "paused at /l/c.php:4") {
		t.Errorf("run = %q", got)
	}
	a.breakAt(cmd, "a.php", "3")
}

// The caller learns that its only connection was lost.
func TestOnlyConnectionLostDuringSetup(t *testing.T) {
	for _, limit := range []int{1, 3} {
		s := newMultiSession(t, limit, true)
		addr, result := listen(t, s)
		_ = initOnly(t, addr).Close()
		if got := await(t, result); !strings.Contains(got, "DBGp handshake failed after Xdebug connected (") {
			t.Errorf("limit %d: listen = %q", limit, got)
		}
		if got := s.Status(); !strings.HasPrefix(got, "state=no session\n") {
			t.Errorf("limit %d: status = %q", limit, got)
		}
	}
}

// An engine that is silent after <init> blocks no other session.
func TestSilentSetupDoesNotBlockOtherSessions(t *testing.T) {
	s, a, cmd, addr, run := runningA(t, 3)
	setStepTimeout(s, 30*time.Second)
	silent := initOnly(t, addr)
	// Its first setup command has arrived, so the setup is under way.
	if _, err := bufio.NewReader(silent).ReadString(0); err != nil {
		t.Fatal(err)
	}
	if got := await(t, callAsync(func() (string, error) { return s.Status(), nil })); !strings.HasPrefix(got, "state=running\n") {
		t.Errorf("status = %q", got)
	}
	a.breakAt(cmd, "a.php", "3")
	if got := await(t, run); got != "state=break reason=ok\nlocation=/l/a.php:3" {
		t.Errorf("run = %q", got)
	}
	stop := callAsync(s.Stop)
	a.stopped()
	if got := await(t, stop); got != "stopped" {
		t.Errorf("stop = %q", got)
	}
	_ = silent.Close()
}

// A breakpoint tool waits for a setup, but only until the setup ends.
func TestBreakpointToolWaitsForSetup(t *testing.T) {
	s, a, cmd, _, run := runningA(t, 3)
	setStepTimeout(s, 300*time.Millisecond)
	a.breakAt(cmd, "a.php", "3")
	await(t, run)
	_, result := listen(t, s)
	silent := initOnly(t, listenerAddr(s))
	if _, err := bufio.NewReader(silent).ReadString(0); err != nil {
		t.Fatal(err)
	}
	set := callAsync(func() (string, error) { return s.SetBreakpoint(bp{file: "c.php", line: 9}) })
	// The engine of session 1 answers breakpoint_set by itself.
	if got := await(t, set); !strings.HasPrefix(got, "breakpoint set id=70001 /l/c.php:9") {
		t.Errorf("set = %q", got)
	}
	if got := await(t, result); !strings.Contains(got, "DBGp handshake failed") {
		t.Errorf("listen = %q; want the silent engine dropped", got)
	}
}

// A finished session cannot wait for a newcomer, so the newcomer pauses.
func TestNewSessionPausesWhenTheOtherHasFinished(t *testing.T) {
	s, a := pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.finishRun(a.next("run"))
	await(t, run)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	got := await(t, result)
	if !strings.HasPrefix(got, "state=started\n") || !strings.Contains(got, "\n* 2 state=started ") {
		t.Errorf("listen = %q; want session 2 paused at the start and active", got)
	}
	select {
	case cmd := <-b.cmds:
		t.Errorf("engine got %q; want no run", cmd)
	default:
	}
}

// A busy port costs run and step one bind attempt: no lsof, one log line.
func TestStepWithBusyPort(t *testing.T) {
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	logs := captureLog(t)
	s, eng := newActiveSession(t, "break")
	s.maxSessions = 3
	s.dbgAddr = holder.Addr().String()
	s.lsofCommand = func(ctx context.Context, args ...string) *exec.Cmd {
		t.Error("lsof was run")
		return lsofCommand(ctx, args...)
	}
	step := func() {
		t.Helper()
		got := callAsync(func() (string, error) { return s.step("step_over", false) })
		_, tx := eng.readCmd()
		eng.send(xmlProlog + withTx(`<response command="step_over" status="break"/>`, tx))
		if out := await(t, got); !strings.HasPrefix(out, "state=break") {
			t.Fatalf("step = %q", out)
		}
	}
	step()
	step()
	if n := strings.Count(logs.String(), "is busy"); n != 1 {
		t.Errorf("busy lines = %d in %q; want 1", n, logs.String())
	}
	_ = holder.Close()
	step()
	step()
	if n := strings.Count(logs.String(), "is free again"); n != 1 {
		t.Errorf("free lines = %d in %q; want 1", n, logs.String())
	}
}

func TestOversizedInitIsRefused(t *testing.T) {
	s := newSession("/l", "/d")
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.adopt(server)
	}()
	// Only the length line: the refusal must not wait for the data.
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Write([]byte("65537\x00")); err != nil {
		t.Fatal(err)
	}
	await(t, done)
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "bad length 65537 (max 65536)") {
		t.Errorf("handshakeError = %v", err)
	}
	wantClosed(t, client, time.Second)
}

// Rejections that wait for <init> are limited; the rest close at once.
func TestRejectionsAreCapped(t *testing.T) {
	s, a, cmd, addr, run := runningA(t, 2)
	b := dialMulti(t, addr, "b.php")
	bRun := b.next("run")
	for range 4 { // twice the limit, silent
		dialEngine(t, addr)
	}
	waitFor(t, "the rejections", func() bool { return s.rejecting.Load() == 4 })
	over := dialEngine(t, addr)
	wantClosed(t, over, rejectTimeout/2)
	if got := s.Status(); !strings.Contains(got, "rejected=1") || !strings.Contains(got, "not read") {
		t.Errorf("status = %q; want the unread rejection counted", got)
	}
	b.finishRun(bRun)
	b.stopped()
	a.breakAt(cmd, "a.php", "3")
	await(t, run)
}

// Two calls that wait for an engine at the same time each get one.
func TestTwoListenCalls(t *testing.T) {
	s := newMultiSession(t, 3, true)
	addr, first := listen(t, s)
	second := callAsync(func() (string, error) { return s.ListenWait(10 * time.Second) })
	a := dialMulti(t, addr, "a.php")
	if got := await(t, first); !strings.HasPrefix(got, "state=started\n") {
		t.Errorf("first = %q", got)
	}
	waitFor(t, "the second listener", func() bool { return listenerAddr(s) != "" })
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	if got := await(t, second); !strings.Contains(got, "session 2 paused at /l/b.php:4") {
		t.Errorf("second = %q", got)
	}
	_ = a.conn.Close()
}

func TestListenAtTheLimit(t *testing.T) {
	s, _, _ := twoSessions(t)
	s.mu.Lock()
	s.maxSessions = 2
	s.mu.Unlock()
	_, err := s.ListenWait(time.Second)
	if err == nil || err.Error() != "2 debug sessions already active (--max-sessions 2) — the session is paused: call detach or stop first" {
		t.Errorf("listen = %v", err)
	}
}

func TestMaxSessionsFlag(t *testing.T) {
	if got := newRootCmd().PersistentFlags().Lookup("max-sessions"); got == nil || got.DefValue != "3" {
		t.Fatalf("--max-sessions = %+v; want default 3", got)
	}
	for _, value := range []string{"0", "-1"} {
		root := newRootCmd()
		root.SetArgs([]string{"mcp", "--max-sessions", value})
		root.SetOut(&strings.Builder{})
		root.SetErr(&strings.Builder{})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--max-sessions") {
			t.Errorf("--max-sessions %s: err = %v", value, err)
		}
	}
}
