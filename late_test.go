package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	completedReport = "ended: session 1: script completed"
	lostReport      = "ended: session 1: the connection closed before the script reported its end"
	idleStatus      = "state=no session\nlocation=-\nbreakpoints=0"
)

func (e *multiEngine) output(text string) {
	_, _ = e.conn.Write([]byte(dbgpPacket(stdoutPacket(text))))
}

// finishScript ends the script of run and waits until xdbg closed the connection.
func (e *multiEngine) finishScript(run string) {
	e.t.Helper()
	e.finishRun(run)
	e.stopped()
	e.wantGone()
}

// statusWith waits until the status contains part, and returns that status.
// Reports show only once, so the caller gets the only status that has it.
func statusWith(t *testing.T, s *session, part string) string {
	t.Helper()
	var got string
	waitFor(t, "the status with "+part, func() bool {
		got = s.Status()
		return strings.Contains(got, part)
	})
	return got
}

// outlasted starts a listen call without breakpoints and returns when the call
// has given up on the script, which still runs.
func outlasted(t *testing.T) (s *session, e *multiEngine, run string) {
	t.Helper()
	s = newMultiSession(t, 1, false)
	s.captureStdout = true
	addr, result := listen(t, s)
	e = dialMulti(t, addr, "a.php")
	run = e.next("run")
	giveUp(s)
	if got := await(t, result); got != idleRunning {
		t.Fatalf("listen = %q; want %q", got, idleRunning)
	}
	return s, e, run
}

const idleRunning = "state=running\nlocation=-\nbreakpoints=0"

// giveUp is the end of the time limit of the call that waits for its engine.
func giveUp(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.acceptAttempt
	s.settleLocked(a, a.first, nil)
}

func TestLateScriptReport(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(e *multiEngine, run string)
		want string
	}{
		"completed":       {func(e *multiEngine, run string) { e.finishScript(run) }, completedReport},
		"connection lost": {func(e *multiEngine, _ string) { _ = e.conn.Close() }, lostReport},
	} {
		t.Run(name, func(t *testing.T) {
			s, e, run := outlasted(t)
			e.output("late words\n")
			tc.end(e, run)
			want := idleStatus + "\n" + tc.want + "\n--- stdout (11 bytes) ---\n| late words\n--- end of stdout ---"
			if got := statusWith(t, s, "ended:"); got != want {
				t.Fatalf("status = %q; want %q", got, want)
			}
			if got := s.Status(); got != idleStatus {
				t.Fatalf("second status = %q; want %q", got, idleStatus)
			}
		})
	}
}

// The end of the script and the limit of the call happen at the same time: the
// call or the status reports the output, never none and never both.
func TestLateScriptReportRace(t *testing.T) {
	for i := range 50 {
		s := newMultiSession(t, 1, false)
		s.captureStdout = true
		addr, result := listen(t, s)
		e := dialMulti(t, addr, "a.php")
		run := e.next("run")
		e.output("once\n")
		gaveUp := make(chan struct{})
		limit := func() {
			go func() {
				defer close(gaveUp)
				giveUp(s)
			}()
		}
		// The limit races with the reply to run, or with the end that follows.
		if i%2 == 0 {
			limit()
		}
		e.finishRun(run)
		if i%2 != 0 {
			limit()
		}
		e.stopped()
		e.wantGone()
		await(t, gaveUp)
		got := await(t, result)
		later := s.Status()
		if n := strings.Count(got+later, "| once"); n != 1 {
			t.Fatalf("round %d: output shown %d times; listen = %q, status = %q", i, n, got, later)
		}
		// A report comes only after a call that did not see the end.
		if strings.Contains(later, "ended:") != !strings.Contains(got, "| once") {
			t.Fatalf("round %d: listen = %q, status = %q", i, got, later)
		}
		s.closeLn()
	}
}

// A call that sees the end of its script leaves no report.
func TestNoReportForSeenEnd(t *testing.T) {
	s := newMultiSession(t, 1, false)
	s.captureStdout = true
	addr, result := listen(t, s)
	e := dialMulti(t, addr, "a.php")
	run := e.next("run")
	e.output("seen\n")
	e.finishScript(run)
	if got := await(t, result); !strings.Contains(got, "| seen") {
		t.Fatalf("listen = %q; want the output", got)
	}
	if got := s.Status(); got != idleStatus {
		t.Fatalf("status = %q; want %q", got, idleStatus)
	}
}

// stop returns the unread output, so the status has no report.
func TestNoReportAfterStop(t *testing.T) {
	s, e, _ := outlasted(t)
	e.output("stopped words\n")
	waitFor(t, "the output", func() bool { return strings.Contains(s.Status(), "stdout_buffered=") })
	stopped := callAsync(s.Stop)
	e.reply(e.next("stop"), `<response command="stop" status="stopped"/>`)
	if got := await(t, stopped); !strings.Contains(got, "| stopped words") {
		t.Fatalf("stop = %q; want the output", got)
	}
	if got := s.Status(); got != idleStatus {
		t.Fatalf("status = %q; want %q", got, idleStatus)
	}
}

// A paused session whose engine closes the connection by itself leaves the
// registry. Its unread output reaches the next status.
func TestLateReportOfLostSession(t *testing.T) {
	s, _, b := twoSessions(t)
	for _, c := range s.liveConnsForTest() {
		c.mu.Lock()
		c.stdout = &stdoutBuffer{}
		c.stdout.write([]byte("from " + c.fileuri + "\n"))
		c.mu.Unlock()
	}
	_ = b.conn.Close()
	got := statusWith(t, s, "ended:")
	want := "\nended: session 2: the connection closed before the script reported its end\n--- stdout (21 bytes) ---\n| from file:///d/b.php\n--- end of stdout ---"
	if !strings.HasPrefix(got, "state=started\n") || !strings.HasSuffix(got, want) {
		t.Fatalf("status = %q; want session 1 and %q", got, want)
	}
}

// A run that returns the end of the script leaves no report when the engine
// closes the connection later.
func TestNoReportAfterRunSawTheEnd(t *testing.T) {
	s, a := pausedA(t, 1)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.finishRun(a.next("run"))
	if got := await(t, run); !strings.Contains(got, "(script finished)") {
		t.Fatalf("run = %q", got)
	}
	_ = a.conn.Close()
	waitFor(t, "the end of the session", func() bool { return len(s.liveConnsForTest()) == 0 })
	if got, want := s.Status(), "state=no session\nlocation=-\nbreakpoints=1"; got != want {
		t.Fatalf("status = %q; want %q", got, want)
	}
}

func TestLateReportsDropTheOldest(t *testing.T) {
	s := newSession("/l", "/d")
	for i := range maxReports + 2 {
		s.addReport(lateReport{cmd: &lateCommand{name: fmt.Sprintf("job%d", i), out: &commandOutput{}, done: true}})
	}
	got := s.Status()
	if !strings.Contains(got, "\nreports_dropped=2\ncommand_ended: job2: completed\n") || strings.Contains(got, "job1:") {
		t.Fatalf("status = %q", got)
	}
	if got := s.Status(); got != idleStatus {
		t.Fatalf("second status = %q; want %q", got, idleStatus)
	}
}

// gatedCommand is a container command that prints before, waits for the returned
// release, prints after and ends with code. started reports that it runs.
func gatedCommand(t *testing.T, s *session, code int) (release func(), started func() bool) {
	t.Helper()
	dir := t.TempDir()
	mark, gate := filepath.Join(dir, "started"), filepath.Join(dir, "gate")
	s.containerExec = fmt.Sprintf("echo before; : > '%s'; while [ ! -e '%s' ]; do sleep 0.01; done; echo after; exit %d #", mark, gate, code)
	t.Cleanup(func() {
		s.stopWaits(errShutdown)
		s.cmds.Wait()
	})
	release = func() {
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return release, func() bool {
		_, err := os.Stat(mark)
		return err == nil
	}
}

// waitCommand waits for the end of the commands that have started.
func waitCommand(s *session) {
	s.cmdMu.Lock()   // orders the Add of startCommand before the Wait
	s.cmdMu.Unlock() //nolint:staticcheck // empty critical section on purpose
	s.cmds.Wait()
}

// runGated starts run_command and returns when its engine has got run.
func runGated(t *testing.T, code int) (s *session, e *multiEngine, run string, result <-chan string, release func()) {
	t.Helper()
	s = newMultiSession(t, 1, false)
	s.captureStdout = true
	release, started := gatedCommand(t, s, code)
	result = callAsync(func() (string, error) { return s.RunCommand("job", time.Second) })
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	waitFor(t, "the command", started)
	e = dialMulti(t, listenerAddr(s), "a.php")
	return s, e, e.next("run"), result, release
}

func TestLateCommandReport(t *testing.T) {
	for code, end := range map[int]string{0: "completed", 3: "exit status 3"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			s, e, run, result, release := runGated(t, code)
			if got, want := await(t, result), "command fired; session still running — check status\noutput so far: before"; got != want {
				t.Fatalf("run_command = %q; want %q", got, want)
			}
			if got, want := s.Status(), idleRunning+"\ncommand_running: job"; got != want {
				t.Fatalf("status = %q; want %q", got, want)
			}
			// The command output has the script output already.
			e.output("script words\n")
			e.finishScript(run)
			want := idleStatus + "\n" + completedReport + "\ncommand_running: job"
			if got := statusWith(t, s, "ended:"); got != want {
				t.Fatalf("status = %q; want %q", got, want)
			}
			release()
			want = idleStatus + "\ncommand_ended: job: " + end +
				"\n--- command output (6 bytes) ---\n| after\n--- end of command output ---"
			if got := statusWith(t, s, "command_ended"); got != want {
				t.Fatalf("status = %q; want %q", got, want)
			}
			if got := s.Status(); got != idleStatus {
				t.Fatalf("last status = %q; want %q", got, idleStatus)
			}
		})
	}
}

// The command of a paused session outlasts the call too. The call showed no
// command output, so the report has all of it.
func TestLateCommandReportOfPausedSession(t *testing.T) {
	s := newMultiSession(t, 1, true)
	release, started := gatedCommand(t, s, 0)
	result := callAsync(func() (string, error) { return s.RunCommand("job", 5*time.Second) })
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	waitFor(t, "the command", started)
	dialMulti(t, listenerAddr(s), "a.php")
	if got := await(t, result); !strings.HasPrefix(got, "command fired; session paused at script start") {
		t.Fatalf("run_command = %q", got)
	}
	release()
	want := "\ncommand_ended: job: completed\n--- command output (13 bytes) ---\n| before\n| after\n--- end of command output ---"
	if got := statusWith(t, s, "command_ended"); !strings.HasSuffix(got, want) {
		t.Fatalf("status = %q; want the suffix %q", got, want)
	}
}

// A command that ends within the call, or that xdbg kills, leaves no report.
func TestNoLateCommandReport(t *testing.T) {
	t.Run("ended within the call", func(t *testing.T) {
		s, e, run, result, release := runGated(t, 0)
		release()
		waitCommand(s)
		e.finishScript(run)
		if got, want := await(t, result), "before\nafter"; got != want {
			t.Fatalf("run_command = %q; want %q", got, want)
		}
		if got := s.Status(); got != idleStatus {
			t.Fatalf("status = %q; want %q", got, idleStatus)
		}
	})
	t.Run("killed at shutdown", func(t *testing.T) {
		s, _, _, result, _ := runGated(t, 0)
		await(t, result)
		s.stopWaits(errShutdown)
		waitCommand(s)
		if got := s.Status(); strings.Contains(got, "command_") {
			t.Fatalf("status = %q; want no command report", got)
		}
	})
	t.Run("killed without a connection", func(t *testing.T) {
		s := newMultiSession(t, 1, false)
		gatedCommand(t, s, 0)
		if _, err := s.RunCommand("job", 200*time.Millisecond); err == nil {
			t.Fatal("RunCommand = nil error")
		}
		if got := s.Status(); got != idleStatus {
			t.Fatalf("status = %q; want %q", got, idleStatus)
		}
	})
}

func (s *session) liveConnsForTest() []*engineConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveConnsLocked()
}
