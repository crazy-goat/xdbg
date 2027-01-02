package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// unreadLastRun pauses session 1 after its run has returned early, because
// session 2, the active one now, paused. No status has shown that pause.
func unreadLastRun(t *testing.T) (s *session, a, b *multiEngine) {
	t.Helper()
	s, a = pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	cmd := a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	b = dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	await(t, run)
	c, err := s.pick(1)
	if err != nil {
		t.Fatal(err)
	}
	a.breakAt(cmd, "a.php", "8")
	waitFor(t, "the reply of session 1", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.lastRun != ""
	})
	return s, a, b
}

const unreadStop = "last_run: state=break location=/l/a.php:8"

// The report of a lost session has the last_run that no status showed.
func TestLateReportKeepsLastRun(t *testing.T) {
	s, a, _ := unreadLastRun(t)
	_ = a.conn.Close()
	a.wantGone()
	waitFor(t, "the report", func() bool { return s.hasReportOf(1) })
	wantErr := "no session 1 (live: 2); it ended: call status without session for its report"
	if _, err := s.statusOf(1); err == nil || err.Error() != wantErr {
		t.Fatalf("status of session 1 = %v; want %q", err, wantErr)
	}
	want := lostReport + "\nlast_run: session 1: state=break location=/l/a.php:8"
	if got := s.Status(); !strings.HasSuffix(got, "\n"+want) {
		t.Fatalf("status = %q; want suffix %q", got, want)
	}
	if got := s.Status(); strings.Contains(got, "last_run") || strings.Contains(got, "ended:") {
		t.Fatalf("second status = %q", got)
	}
	if _, err := s.statusOf(1); err == nil || err.Error() != "no session 1 (live: 2)" {
		t.Fatalf("status of session 1 = %v", err)
	}
}

// A last_run that only repeats the end of the session is not in its report.
func TestLateReportWithoutLastRun(t *testing.T) {
	c := &engineConn{id: 1, finished: true, lastRun: "state=stopping location=-"}
	if got := (lateReport{conn: c, awaited: true}).text(); got != "\n"+completedReport {
		t.Errorf("report = %q; want %q", got, "\n"+completedReport)
	}
}

// An error that a command returned while the connection lived stays in the
// report of the lost session.
func TestLateReportKeepsErrorLastRun(t *testing.T) {
	c := &engineConn{id: 1, lastRun: "error: run: timed out"}
	want := "\n" + lostReport + "\nlast_run: session 1: error: run: timed out"
	if got := (lateReport{conn: c, awaited: true}).text(); got != want {
		t.Errorf("report = %q; want %q", got, want)
	}
}

// Nothing shows an unread last_run after stop or detach, so their reply does.
func TestEndShowsUnreadLastRun(t *testing.T) {
	for tool, done := range map[string]string{"stop": "stopped", "detach": "detached"} {
		t.Run(tool, func(t *testing.T) {
			s, a, _ := unreadLastRun(t)
			end := callAsync(func() (string, error) { return s.end(1, tool, done, &taken{}) })
			a.reply(a.next(tool), `<response command="`+tool+`" status="stopped"/>`)
			if got, want := await(t, end), done+"\n"+unreadStop; got != want {
				t.Fatalf("%s = %q; want %q", tool, got, want)
			}
			if got := s.Status(); strings.Contains(got, "last_run") {
				t.Fatalf("status = %q", got)
			}
		})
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
			if got, want := await(t, result), "command fired; session still running — check status\noutput so far: before\nscript: /l/a.php"; got != want {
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

// The reply at a stop shows the command output, for example stderr, and shows
// the script output one time (#258).
func TestRunCommandShowsItsOutputAtAStop(t *testing.T) {
	const paused = "command fired; session paused at /l/a.php:5 — call run/step to drive"
	const block = "\n--- stdout (13 bytes) ---\n| script words\n--- end of stdout ---"
	const ended = "\ncommand_ended: x: completed"
	for name, tc := range map[string]struct {
		command string // prints, then waits for the gate
		capture bool
		script  string // the copy of the engine
		want    string
		late    string // the report of the end in status
	}{
		"stderr only": {
			"echo warning >&2; %s", true, "",
			paused + "\noutput so far: warning\nscript: /l/a.php", ended,
		},
		"script output and stderr": {
			"echo script words; echo warning >&2; %s", true, "script words\n",
			paused + "\noutput so far: script words\nwarning\nscript: /l/a.php", ended,
		},
		"stderr in a line of the script": {
			"printf 'script '; printf 'warning ' >&2; echo words; %s", true, "script words\n",
			paused + "\noutput so far: script warning words\nscript: /l/a.php", ended,
		},
		"the command output is later than the engine": {
			"echo warning >&2; sleep 0.2; echo script words; %s", true, "script words\n",
			paused + "\noutput so far: warning\nscript words\nscript: /l/a.php", ended,
		},
		"without capture": {
			"echo script words; %s", false, "",
			paused + "\noutput so far: script words\nscript: /l/a.php", ended,
		},
		"no output": {
			"%s", true, "",
			paused + "\nscript: /l/a.php", ended,
		},
		"output after the stop": {
			"echo warning >&2; %s; echo after", true, "",
			paused + "\noutput so far: warning\nscript: /l/a.php",
			ended + "\n--- command output (6 bytes) ---\n| after\n--- end of command output ---",
		},
		// The script of an outside request does not print to the command output.
		"script output of an outside request": {
			"echo warning >&2; %s", true, "script words\n",
			paused + "\nscript: /l/a.php" + block,
			ended + "\n--- command output (8 bytes) ---\n| warning\n--- end of command output ---",
		},
		// Binary script output has no text to find in the command output, so
		// the stdout block stays.
		"binary script output": {
			"printf '\\377\\376' >&2; %s", true, "\xff\xfe",
			paused + "\nscript: /l/a.php\n--- stdout (2 bytes) ---\n[2 bytes of binary output]\n--- end of stdout ---",
			ended + "\n--- command output (2 bytes) ---\n--- end of command output ---",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newMultiSession(t, 1, false)
			s.captureStdout = tc.capture
			gate := filepath.Join(t.TempDir(), "gate")
			wait := fmt.Sprintf("while [ ! -e '%s' ]; do sleep 0.01; done", gate)
			s.containerExec = fmt.Sprintf(tc.command, wait) + " #"
			t.Cleanup(func() {
				s.stopWaits(errShutdown)
				s.cmds.Wait()
			})
			result := callAsync(func() (string, error) { return s.RunCommand("x", 5*time.Second) })
			waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
			e := dialMulti(t, listenerAddr(s), "a.php")
			run := e.next("run")
			if tc.script != "" {
				e.output(tc.script)
			}
			e.breakAt(run, "a.php", "5")
			if got := await(t, result); got != tc.want {
				t.Fatalf("run_command = %q; want %q", got, tc.want)
			}
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := statusWith(t, s, "command_ended"); !strings.HasSuffix(got, tc.late) {
				t.Fatalf("status = %q; want the end %q", got, tc.late)
			}
		})
	}
}

// Empty text has no words to find, also when the output is still empty.
func TestCommandOutputHasNeedsWords(t *testing.T) {
	var out commandOutput
	if out.has("") || out.has("   \n") {
		t.Error("has(empty) = true; want false")
	}
	_, _ = out.Write([]byte("warning"))
	if !out.has("warning") || out.has("other") {
		t.Error("has did not compare the words of the output")
	}
}

// waitForOutput with empty text waits for output that arrives later.
func TestWaitForOutputWaitsForAnyOutput(t *testing.T) {
	var out commandOutput
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = out.Write([]byte("warning"))
	}()
	if !waitForOutput(t.Context(), &out, "") {
		t.Fatal("waitForOutput = false; want true")
	}
	if got := out.show(); got != "warning" {
		t.Errorf("show = %q; want warning", got)
	}
}

// An outside request that connects before the command is the session that the
// result describes. The result names its script, not that of the command.
func TestRunCommandNamesTheScriptOfAnOutsideRequest(t *testing.T) {
	for code, want := range map[int]string{
		0: "before\nafter\nscript: /l/web.php",
		3: "before\nafter: exit status 3\nscript: /l/web.php",
	} {
		t.Run(fmt.Sprintf("exit status %d", code), func(t *testing.T) {
			t.Parallel()
			s := newMultiSession(t, 2, false)
			release, started := gatedCommand(t, s, code)
			result := callAsync(func() (string, error) {
				out, err := s.RunCommand("job", 5*time.Second)
				if err != nil {
					return err.Error(), nil
				}
				return out, nil
			})
			waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
			waitFor(t, "the command", started)
			web := dialMulti(t, listenerAddr(s), "web.php")
			run := web.next("run")
			release()
			waitCommand(s)
			web.finishScript(run)
			if got := await(t, result); got != want {
				t.Fatalf("run_command = %q; want %q", got, want)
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
		if got, want := await(t, result), "before\nafter\nscript: /l/a.php"; got != want {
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

// lostReportOf is the report of session id whose connection closed.
func lostReportOf(id int) string {
	return fmt.Sprintf("\nended: session %d: the connection closed before the script reported its end", id)
}

// The connection closes after the reply to run, while the call still reads the
// locals. The result says break, so the status reports the end.
func TestLateReportOfLossDuringRun(t *testing.T) {
	s, a := pausedA(t, 1)
	run := callAsync(func() (string, error) { return s.step("run", true) })
	a.breakAt(a.next("run"), "a.php", "4")
	await(t, a.cmds) // the first command for the locals
	_ = a.conn.Close()
	if got := await(t, run); !strings.HasPrefix(got, "state=break") {
		t.Fatalf("run = %q", got)
	}
	if got := s.Status(); !strings.HasSuffix(got, lostReportOf(1)) {
		t.Fatalf("status = %q; want the report", got)
	}
}

// A run that returned the end as its error leaves no report.
func TestNoReportAfterRunSawTheLoss(t *testing.T) {
	s, a := pausedA(t, 1)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	_ = a.conn.Close()
	if got := await(t, run); !strings.HasPrefix(got, "error: ") {
		t.Fatalf("run = %q; want an error", got)
	}
	if got := s.Status(); strings.Contains(got, "ended:") {
		t.Fatalf("status = %q; want no report", got)
	}
}

// A run that returned a stop releases its claim: a later loss has a report.
func TestLateReportAfterRun(t *testing.T) {
	s, a := pausedA(t, 1)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.breakAt(a.next("run"), "a.php", "4")
	await(t, run)
	_ = a.conn.Close()
	statusWith(t, s, lostReportOf(1))
}

// A run that returned early releases its claim too.
func TestLateReportAfterEarlyRun(t *testing.T) {
	s, a := pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	if got := await(t, run); !strings.HasPrefix(got, "session 1 still running") {
		t.Fatalf("run = %q", got)
	}
	_ = a.conn.Close()
	statusWith(t, s, lostReportOf(1))
}

// A session that a breakpoint stopped is awaited: its loss has a report also
// without output. No call of its own waits for this one, which joins during a
// run.
func TestLateReportOfLostSessionWithoutOutput(t *testing.T) {
	s, a := pausedA(t, 3)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	b := dialMulti(t, listenerAddr(s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	await(t, run)
	_ = b.conn.Close()
	statusWith(t, s, lostReportOf(2))
}

// The call reports another session, and its first one has ended already.
func TestLateReportOfEndedFirstConnection(t *testing.T) {
	s := newSession("/l", "/d")
	_, conn := newPipe(t)
	first := newEngineConn(s, conn)
	first.id, first.claims = 1, 1
	first.close()
	s.outcome(&acceptAttempt{first: first, conn: s.cur}, false)
	if got := s.Status(); !strings.HasSuffix(got, lostReportOf(1)) {
		t.Fatalf("status = %q; want the report", got)
	}
}

// listen does not take the reports: the next status shows them.
func TestListenKeepsReports(t *testing.T) {
	s, e, run := outlasted(t)
	e.finishScript(run)
	waitFor(t, "the report", func() bool { return s.hasReport(s.current()) })
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	b.finishScript(b.next("run"))
	if got := await(t, result); strings.Contains(got, "ended:") {
		t.Fatalf("listen = %q; want no report", got)
	}
	if got := s.Status(); !strings.Contains(got, completedReport) {
		t.Fatalf("status = %q; want the report", got)
	}
}

// The name and the error of a command cannot add a line, and are not long.
func TestLateCommandReportText(t *testing.T) {
	s := newSession("/l", "/d")
	bad := "x\nstate=forged"
	s.running = []*lateCommand{{name: "run " + bad, out: &commandOutput{}}}
	s.addReport(lateReport{cmd: &lateCommand{name: "end " + bad, out: &commandOutput{}, err: errors.New(bad + strings.Repeat("e", 5000))}})
	got := s.Status()
	if strings.Contains(got, "\nstate=forged") || !strings.Contains(got, "command_running: run x") || !strings.Contains(got, "command_ended: end x") {
		t.Fatalf("status = %q", got)
	}
	if len(got) > 1000 {
		t.Fatalf("status has %d bytes", len(got))
	}
}

// A character that is split at the end of the shown output comes whole in the
// report.
func TestCommandOutputSplitCharacter(t *testing.T) {
	o := &commandOutput{}
	_, _ = o.Write([]byte("za\xc5"))
	if got := o.show(); got != "za" {
		t.Fatalf("show = %q; want %q", got, "za")
	}
	_, _ = o.Write([]byte("\x82 ok\n"))
	want := "--- command output (6 bytes) ---\n| \u0142 ok\n--- end of command output ---"
	if got := o.takeUnseen(); got != want {
		t.Fatalf("takeUnseen = %q; want %q", got, want)
	}
}

// A full list loses a report that nobody awaits before any other one.
func TestLateReportsDropTheUnawaitedFirst(t *testing.T) {
	s := newSession("/l", "/d")
	names := func() (got []int) {
		for _, r := range s.reports {
			if r.cmd != nil {
				got = append(got, 0)
			} else {
				got = append(got, r.conn.id)
			}
		}
		return got
	}
	add := func(id int, awaited bool) {
		s.addReport(lateReport{conn: &engineConn{id: id}, awaited: awaited})
	}
	s.addReport(lateReport{cmd: &lateCommand{}}) // a command counts as awaited
	add(1, true)
	add(2, false)
	add(3, true)
	add(4, false)
	for _, step := range []struct {
		id      int
		awaited bool
		want    []int
	}{
		{5, true, []int{0, 1, 3, 4, 5}},
		{6, true, []int{0, 1, 3, 5, 6}},
		{7, false, []int{0, 1, 3, 5, 6}}, // the new one is the only one not awaited
		{8, true, []int{1, 3, 5, 6, 8}},  // all awaited: the oldest goes
	} {
		add(step.id, step.awaited)
		if got := names(); !slices.Equal(got, step.want) {
			t.Fatalf("after %d: reports = %v; want %v", step.id, got, step.want)
		}
	}
	if s.reportsDropped != 4 {
		t.Fatalf("dropped = %d; want 4", s.reportsDropped)
	}
}

// An engine that joins while the other sessions have finished pauses at its
// start, and no call waits for it. A run of it that returns early says that it
// still runs, so its loss has a report.
func TestLateReportOfEarlyRunOfUnownedSession(t *testing.T) {
	s, a := pausedA(t, 3)
	runA := callAsync(func() (string, error) { return s.step("run", false) })
	cmd := a.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	// The setup of b waits until the script of a has finished.
	s.setupMu.Lock()
	unlock := sync.OnceFunc(s.setupMu.Unlock)
	defer unlock()
	b := dialMulti(t, listenerAddr(s), "b.php")
	waitFor(t, "the accept of b", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.joining) == 1
	})
	a.finishRun(cmd)
	await(t, runA)
	unlock()
	waitFor(t, "session 2 at its start", func() bool {
		c, err := s.pick(2)
		return err == nil && c.currentState() == "started"
	})
	runB := callAsync(func() (string, error) { return s.stepOf(s.ctx, 2, "run", false) })
	b.next("run")
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	c := dialMulti(t, listenerAddr(s), "c.php")
	c.breakAt(c.next("run"), "c.php", "4")
	if got := await(t, runB); !strings.HasPrefix(got, "session 2 still running") {
		t.Fatalf("run = %q", got)
	}
	_ = b.conn.Close()
	statusWith(t, s, lostReportOf(2))
}
