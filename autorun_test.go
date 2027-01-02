package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// autoRunCalls are the tool calls that wait for a run without breakpoints. Each
// entry names what the result says that it fired.
var autoRunCalls = map[string]func(t *testing.T, s *session, limit time.Duration) <-chan string{
	"request": func(t *testing.T, s *session, limit time.Duration) <-chan string {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		return callAsync(func() (string, error) { return s.DoRequest(server.URL, "GET", nil, "", limit) })
	},
	"run_command": func(_ *testing.T, s *session, limit time.Duration) <-chan string {
		s.containerExec = "echo printed; exec sleep 1.5 #"
		return callAsync(func() (string, error) { return s.RunCommand("x", limit) })
	},
	"listen": func(_ *testing.T, s *session, limit time.Duration) <-chan string {
		return callAsync(func() (string, error) { return s.ListenWait(limit) })
	},
}

// startAutoRun makes call and returns when its engine has got run. The
// handshake deadline is short, so it passes before the limit of the call.
func startAutoRun(t *testing.T, sessions int, call string, limit time.Duration) (s *session, e *multiEngine, run string, result <-chan string) {
	t.Helper()
	s = newMultiSession(t, sessions, false)
	s.handshakeTimeout, s.handshakeGrace = 300*time.Millisecond, 0
	result = autoRunCalls[call](t, s, limit)
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	e = dialMulti(t, listenerAddr(s), "a.php")
	return s, e, e.next("run"), result
}

func TestAutoRunLongerThanTheCall(t *testing.T) {
	want := map[string]string{
		"request":     "request fired; session still running — check status",
		"run_command": "command fired; session still running — check status\noutput so far: printed\nscript: /l/a.php",
		"listen":      "state=running\nlocation=-\nbreakpoints=0",
	}
	for call := range autoRunCalls {
		for name, sessions := range map[string]int{"one": 1, "several": 3} {
			t.Run(call+"/"+name, func(t *testing.T) {
				t.Parallel()
				limit := time.Minute
				if call == "run_command" {
					limit = time.Second // the command has to print before the call ends
				}
				s, e, run, result := startAutoRun(t, sessions, call, limit)
				if call != "run_command" {
					giveUp(s)
				}
				if got := await(t, result); got != want[call] {
					t.Fatalf("%s = %q; want %q", call, got, want[call])
				}
				if got := await(t, callAsync(func() (string, error) { return s.Status(), nil })); got != wantStatus(call, want["listen"]) {
					t.Fatalf("status = %q; want running", got)
				}
				// The connection stays, and the script ends as usual.
				e.finishRun(run)
				e.stopped()
				e.wantGone()
				waitFor(t, "the end of the session", func() bool { return strings.HasPrefix(s.Status(), "state=no session") })
			})
		}
	}
}

// wantStatus adds the line of a command that still runs to status.
func wantStatus(call, status string) string {
	if call == "run_command" {
		status += "\ncommand_running: x"
	}
	return status
}

// The limit of the call applies to the run, not the handshake deadline.
func TestAutoRunLongerThanTheHandshakeDeadline(t *testing.T) {
	s, e, run, result := startAutoRun(t, 1, "request", 5*time.Second)
	time.Sleep(2 * s.handshakeTimeout)
	e.finishRun(run)
	e.stopped()
	if got := await(t, result); got != "request fired; script ran to completion" {
		t.Fatalf("request = %q", got)
	}
}

func TestAutoRunLostConnection(t *testing.T) {
	const lost = "the Xdebug connection closed before the script reported its end; the script may still run"
	want := map[string]string{
		"request":     "request fired; " + lost,
		"run_command": "command fired; " + lost + "\ncommand output: printed\nscript: /l/a.php",
		"listen":      "state=no session\nlocation=-\nbreakpoints=0\n" + lost,
	}
	for call := range autoRunCalls {
		for name, sessions := range map[string]int{"one": 1, "several": 3} {
			t.Run(call+"/"+name, func(t *testing.T) {
				t.Parallel()
				_, e, _, result := startAutoRun(t, sessions, call, 5*time.Second)
				_ = e.conn.Close()
				if got := await(t, result); got != want[call] {
					t.Fatalf("%s = %q; want %q", call, got, want[call])
				}
			})
		}
	}
}

// A stop or a detach during the run is not a completion of the script, also when
// the engine answers the command with status="stopping".
func TestAutoRunStopped(t *testing.T) {
	want := "request fired; stop or detach ended the session before the script reported its end; the script may still run"
	for name, end := range map[string]func(*session) (string, error){"stop": (*session).Stop, "detach": (*session).Detach} {
		for _, status := range []string{"stopped", "stopping"} {
			t.Run(name+"/"+status, func(t *testing.T) {
				t.Parallel()
				s, e, _, result := startAutoRun(t, 1, "request", 5*time.Second)
				ended := callAsync(func() (string, error) { return end(s) })
				e.reply(e.next(name), `<response command="`+name+`" status="`+status+`"/>`)
				await(t, ended)
				if got := await(t, result); got != want {
					t.Fatalf("request = %q; want %q", got, want)
				}
			})
		}
	}
}

// The commands during the run and after the call that gave up say what to do.
func TestAutoRunBusyTexts(t *testing.T) {
	s, _, _, result := startAutoRun(t, 1, "listen", time.Minute)
	giveUp(s)
	await(t, result)
	_, err := s.step("run", false)
	if want := "run: the script is still running: check status, or use stop or detach"; err == nil || err.Error() != want {
		t.Errorf("run = %v; want %q", err, want)
	}
	_, err = s.ListenWait(time.Second)
	if want := "debug session already active — the script may still run: check status, or call detach or stop first"; err == nil || err.Error() != want {
		t.Errorf("listen = %v; want %q", err, want)
	}
}

// A handshake that ends after the limit of the call leaves the script
// commandExitGrace to finish.
func TestAutoRunLateHandshake(t *testing.T) {
	for name, tc := range map[string]struct {
		finish bool
		want   string
	}{
		"ends in the grace time": {true, "request fired; script ran to completion"},
		"still runs":             {false, "request fired; session still running — check status"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const limit = time.Second // wide enough to connect on a loaded machine
			s := newMultiSession(t, 1, false)
			result := autoRunCalls["request"](t, s, limit)
			waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
			conn := dialEngine(t, listenerAddr(s))
			time.Sleep(limit + 100*time.Millisecond) // the limit passes before <init>
			e := playMulti(t, conn, "a.php")
			run := e.next("run")
			if tc.finish {
				// The margin is the grace time minus this sleep.
				time.Sleep(commandExitGrace / 5)
				e.finishRun(run)
				e.stopped()
			}
			if got := await(t, result); got != tc.want {
				t.Fatalf("request = %q; want %q", got, tc.want)
			}
		})
	}
}

// With several sessions, listen names the lost session when the status is of
// another one.
func TestAutoRunLostConnectionOfAnotherSession(t *testing.T) {
	s, _ := pausedA(t, 3)
	addr, result := listen(t, s)
	b := dialMulti(t, addr, "b.php")
	b.next("run")
	_ = b.conn.Close()
	want := "\nsession 2: the Xdebug connection closed before the script reported its end; the script may still run"
	if got := await(t, result); !strings.HasPrefix(got, "state=started\n") || !strings.HasSuffix(got, want) {
		t.Fatalf("listen = %q; want the status of session 1 and %q", got, want)
	}
}

// A script without breakpoints that stops, for example at xdebug_break(), stays
// paused. Every call reports the location, and run goes to the next stop.
func TestAutoRunBreakKeepsSession(t *testing.T) {
	want := map[string]string{
		"request":     "request fired; session paused at /l/a.php:5 — call run/step to drive",
		"run_command": "command fired; session paused at /l/a.php:5 — call run/step to drive\noutput so far: printed\nscript: /l/a.php",
		"listen":      "state=break\nlocation=/l/a.php:5\nbreakpoints=0",
	}
	for call := range autoRunCalls {
		for name, sessions := range map[string]int{"one": 1, "several": 3} {
			t.Run(call+"/"+name, func(t *testing.T) {
				t.Parallel()
				s, e, run, result := startAutoRun(t, sessions, call, 5*time.Second)
				e.breakAt(run, "a.php", "5")
				got := await(t, result)
				// With --max-sessions > 1 listen also names the paused session.
				if call == "listen" && sessions > 1 {
					got, _, _ = strings.Cut(got, "\nsession")
				}
				if got != want[call] {
					t.Fatalf("%s = %q; want %q", call, got, want[call])
				}
				next := callAsync(func() (string, error) { return s.step("run", false) })
				e.breakAt(e.next("run"), "a.php", "9")
				if got := await(t, next); !strings.HasPrefix(got, "state=break reason=ok\nlocation=/l/a.php:9") {
					t.Fatalf("run = %q; want the second stop", got)
				}
				last := callAsync(func() (string, error) { return s.step("run", false) })
				e.finishRun(e.next("run"))
				if got := await(t, last); !strings.HasPrefix(got, "state=stopping") {
					t.Fatalf("run = %q; want the end of the script", got)
				}
				stopped := callAsync(s.Stop)
				e.reply(e.next("stop"), `<response command="stop" status="stopped"/>`)
				if got := await(t, stopped); got != "stopped" {
					t.Errorf("stop = %q; want stopped", got)
				}
			})
		}
	}
}

// A stop after the end of the call shows in status.
func TestAutoRunBreakAfterTheCall(t *testing.T) {
	for call := range autoRunCalls {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			s, e, run, result := startAutoRun(t, 1, call, time.Second)
			await(t, result)
			e.breakAt(run, "a.php", "5")
			want := wantStatus(call, "state=break\nlocation=/l/a.php:5\nbreakpoints=0")
			waitFor(t, "the stop", func() bool { return s.current().currentState() == "break" })
			if got := s.Status(); got != want {
				t.Fatalf("status = %q; want %q", got, want)
			}
		})
	}
}

// A call whose limit ends before xdbg has set the queued breakpoints still
// reports the location of the stop.
func TestAutoRunLimitEndsAtTheStop(t *testing.T) {
	s, e, run, result := startAutoRun(t, 1, "request", time.Second)
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 9}); err != nil {
		t.Fatal(err)
	}
	e.hold.Store(true)
	e.breakAt(run, "a.php", "5")
	set := e.next("breakpoint_set")
	want := "request fired; session paused at /l/a.php:5 — call run/step to drive"
	if got := await(t, result); got != want {
		t.Errorf("request = %q; want %q", got, want)
	}
	e.reply(set, `<response command="breakpoint_set" id="70001"/>`)
}

// A script without breakpoints also stays paused when another session is
// active.
func TestAutoRunBreakInSecondSession(t *testing.T) {
	s := newMultiSession(t, 3, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	a.breakAt(a.next("run"), "a.php", "5")
	await(t, result)
	addr, result = listen(t, s)
	b := dialMulti(t, addr, "b.php")
	b.breakAt(b.next("run"), "b.php", "7")
	got := await(t, result)
	want := "\nsession 2 paused at /l/b.php:7\nsession 1 stays the active session"
	if !strings.HasPrefix(got, "state=break\nlocation=/l/a.php:5\n") || !strings.Contains(got, want) {
		t.Fatalf("listen = %q; want session 1 and %q", got, want)
	}
	if got, err := s.statusOf(2); err != nil || !strings.HasPrefix(got, "session=2\nstate=break\nlocation=/l/b.php:7\n") {
		t.Errorf("status of session 2 = %q, %v", got, err)
	}
}

// A command that outlasts its lost connection is not reported as completed.
func TestAutoRunLostConnectionCommandStillRuns(t *testing.T) {
	s := newMultiSession(t, 1, false)
	printed := filepath.Join(t.TempDir(), "printed")
	s.containerExec = "echo printed; : >'" + printed + "'; exec sleep 2 #"
	s.commandDoneWait = 500 * time.Millisecond
	result := callAsync(func() (string, error) { return s.RunCommand("x", 5*time.Second) })
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	e := dialMulti(t, listenerAddr(s), "a.php")
	e.next("run")
	waitFor(t, "the output of the command", func() bool {
		_, err := os.Stat(printed)
		return err == nil
	})
	_ = e.conn.Close()
	want := "command fired; the Xdebug connection closed before the script reported its end; the script may still run\nthe command still runs; output so far: printed\nscript: /l/a.php"
	if got := await(t, result); got != want {
		t.Fatalf("run_command = %q; want %q", got, want)
	}
}

// An error reply or an unexpected status of the run of autoRun names its cause
// in the result and in a later status report.
func TestAutoRunRunFailureNamesCause(t *testing.T) {
	for name, tt := range map[string]struct{ reply, cause string }{
		"error reply":       {"<response command=\"run\"><error code=\"200\"><message>no script</message></error></response>", "run error 200: no script"},
		"unexpected status": {"<response command=\"run\" status=\"running\"/>", "the run reply had status \"running\""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, e, run, result := startAutoRun(t, 1, "listen", 5*time.Second)
			e.reply(run, tt.reply)
			want := "state=no session\nlocation=-\nbreakpoints=0\nxdbg closed the connection before the script reported its end: " + tt.cause + "; the script may still run"
			if got := await(t, result); got != want {
				t.Fatalf("listen = %q; want %q", got, want)
			}
		})
	}
}

func TestAutoRunRunFailureInLateReport(t *testing.T) {
	s, e, run, result := startAutoRun(t, 1, "request", time.Second)
	if got := await(t, result); !strings.HasPrefix(got, "request fired; session still running") {
		t.Fatalf("request = %q", got)
	}
	e.reply(run, "<response command=\"run\"><error code=\"200\"><message>no script</message></error></response>")
	want := "\nended: session 1: xdbg closed the connection before the script reported its end: run error 200: no script"
	waitFor(t, "the report", func() bool { return s.hasReport(s.current()) })
	if got := s.Status(); !strings.HasSuffix(got, want) {
		t.Fatalf("status = %q; want %q", got, want)
	}
}
