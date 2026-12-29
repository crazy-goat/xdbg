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
		"run_command": "command fired; session still running — check status",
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
				if got := await(t, callAsync(func() (string, error) { return s.Status(), nil })); got != want["listen"] {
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

// A stop during the run is not a completion of the script.
func TestAutoRunStopped(t *testing.T) {
	s, e, _, result := startAutoRun(t, 1, "request", 5*time.Second)
	stopped := callAsync(s.Stop)
	e.stoppedAndClosed()
	await(t, stopped)
	want := "request fired; stop or detach ended the session before the script reported its end"
	if got := await(t, result); got != want {
		t.Fatalf("request = %q; want %q", got, want)
	}
}
