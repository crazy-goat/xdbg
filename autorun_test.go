package main

import (
	"net/http"
	"net/http/httptest"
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
		"run_command": "command fired; session still running — check status\noutput so far: printed",
		"listen":      "state=running\nlocation=-\nbreakpoints=0",
	}
	for call := range autoRunCalls {
		for name, sessions := range map[string]int{"one": 1, "several": 3} {
			t.Run(call+"/"+name, func(t *testing.T) {
				t.Parallel()
				s, e, run, result := startAutoRun(t, sessions, call, time.Second)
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
		"run_command": "command fired; " + lost + "\ncommand output: printed",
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
	s, _, _, result := startAutoRun(t, 1, "listen", time.Second)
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

// Pause keeps the session of a script that started without breakpoints at
// the stop that pause causes. A pause that the engine refuses does not.
func TestAutoRunPauseKeepsSession(t *testing.T) {
	for name, tc := range map[string]struct {
		success string
		kept    bool
	}{
		"accepted": {"1", true},
		"refused":  {"0", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMultiSession(t, 1, false)
			addr, result := listen(t, s)
			a := dialMulti(t, addr, "a.php")
			cmd := a.next("run")
			paused := callAsync(func() (string, error) { return s.step("break", false) })
			a.reply(a.next("break"), `<response command="break" success="`+tc.success+`"/>`)
			if tc.kept {
				if got := await(t, paused); got != pauseSent {
					t.Fatalf("pause = %q; want %q", got, pauseSent)
				}
			} else if got, want := await(t, paused), `error: the engine did not accept break (success="0")`; got != want {
				t.Fatalf("pause = %q; want %q", got, want)
			}
			a.breakAt(cmd, "a.php", "5")
			got := await(t, result)
			if !tc.kept {
				if !strings.HasPrefix(got, "state=no session\n") {
					t.Errorf("listen = %q; want no session", got)
				}
				a.wantGone()
				return
			}
			if want := "state=break\nlocation=/l/a.php:5\nbreakpoints=0"; got != want {
				t.Fatalf("listen = %q; want %q", got, want)
			}
			// The kept session can be driven and ended as usual.
			stopped := callAsync(s.Stop)
			a.reply(a.next("stop"), `<response command="stop" status="stopped"/>`)
			if got := await(t, stopped); got != "stopped" {
				t.Errorf("stop = %q; want stopped", got)
			}
		})
	}
}

// A pause that got no reply in time can still stop the script, and a refused
// pause does not cancel an earlier one: xdbg keeps the session in both cases.
func TestAutoRunPauseStillCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		first, second string // success of the reply; "" = no reply
	}{
		"no reply":                  {"", "-"},
		"refused after an accepted": {"1", "0"},
		"refused after no reply":    {"", "0"},
		"no reply after a refused":  {"0", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMultiSession(t, 1, false)
			addr, result := listen(t, s)
			a := dialMulti(t, addr, "a.php")
			cmd := a.next("run")
			for _, success := range []string{tc.first, tc.second} {
				if success == "-" {
					continue
				}
				paused := callAsync(func() (string, error) { return s.step("break", false) })
				tx := a.next("break")
				want := "error: break: no response within 500ms"
				if success != "" {
					a.reply(tx, `<response command="break" success="`+success+`"/>`)
					want = pauseSent
				}
				if success == "0" {
					want = `error: the engine did not accept break (success="0")`
				}
				if got := await(t, paused); got != want {
					t.Fatalf("pause = %q; want %q", got, want)
				}
			}
			a.breakAt(cmd, "a.php", "5")
			if got, want := await(t, result), "state=break\nlocation=/l/a.php:5\nbreakpoints=0"; got != want {
				t.Fatalf("listen = %q; want %q", got, want)
			}
		})
	}
}

// A pause that the engine answers with an error does not count, so the stop
// that follows does not keep the session (#240).
func TestAutoRunPauseAnsweredWithErrorDropsSession(t *testing.T) {
	s := newMultiSession(t, 1, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	cmd := a.next("run")
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	a.reply(a.next("break"), `<response command="break" status="error"><error code="5"><message>the script is not running</message></error></response>`)
	if got, want := await(t, paused), "error: break error 5: the script is not running"; got != want {
		t.Fatalf("pause = %q; want %q", got, want)
	}
	a.breakAt(cmd, "a.php", "5")
	if got := await(t, result); !strings.HasPrefix(got, "state=no session\n") {
		t.Errorf("listen = %q; want no session", got)
	}
	a.wantGone()
}

// A pause that xdbg did not send does not count either (#240).
func TestAutoRunPauseNotSentDropsSession(t *testing.T) {
	s := newMultiSession(t, 1, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	cmd := a.next("run")
	c := s.current()
	c.wmu.Lock() // the write of another command is blocked
	got := await(t, callAsync(func() (string, error) { return s.step("break", false) }))
	c.wmu.Unlock()
	if want := "error: break: not sent within 500ms: the write of another command is blocked"; got != want {
		t.Fatalf("pause = %q; want %q", got, want)
	}
	a.breakAt(cmd, "a.php", "5")
	if got := await(t, result); !strings.HasPrefix(got, "state=no session\n") {
		t.Errorf("listen = %q; want no session", got)
	}
	a.wantGone()
}

// A stop that no pause asked for does not keep the session either, so a script
// without breakpoints that stops on its own ends the wait (#240).
func TestAutoRunStopWithoutPauseDropsSession(t *testing.T) {
	s := newMultiSession(t, 1, false)
	addr, result := listen(t, s)
	a := dialMulti(t, addr, "a.php")
	cmd := a.next("run")
	a.breakAt(cmd, "a.php", "5")
	if got := await(t, result); !strings.HasPrefix(got, "state=no session\n") {
		t.Errorf("listen = %q; want no session", got)
	}
	a.wantGone()
}

// A command that outlasts its lost connection is not reported as completed.
func TestAutoRunLostConnectionCommandStillRuns(t *testing.T) {
	s := newMultiSession(t, 1, false)
	s.containerExec = "echo printed; exec sleep 2 #"
	s.commandDoneWait = 500 * time.Millisecond
	result := callAsync(func() (string, error) { return s.RunCommand("x", 5*time.Second) })
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	e := dialMulti(t, listenerAddr(s), "a.php")
	e.next("run")
	_ = e.conn.Close()
	want := "command fired; the Xdebug connection closed before the script reported its end; the script may still run\nthe command still runs; output so far: printed"
	if got := await(t, result); got != want {
		t.Fatalf("run_command = %q; want %q", got, want)
	}
}
