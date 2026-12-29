package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets a test run the test binary as xdbg, see TestSignalEndsServer.
func TestMain(m *testing.M) {
	if os.Getenv("XDBG_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func toolLine(id int, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", id, name, args)
}

// serveUntilEOF starts serveIO and returns the input and a function that closes
// it, waits for the end of the server and returns its output.
func serveUntilEOF(t *testing.T, s *session) (send func(string), eof func() string) {
	t.Helper()
	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		newMCP(s).serveIO(inR, &out)
	}()
	t.Cleanup(func() { _ = inW.Close() })
	send = func(line string) {
		t.Helper()
		if _, err := io.WriteString(inW, line); err != nil {
			t.Fatal(err)
		}
	}
	return send, func() string {
		t.Helper()
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("serveIO did not end after EOF")
		}
		return out.String()
	}
}

func shutdownSession(t *testing.T, sessions int, breakpoint bool) *session {
	t.Helper()
	s := newMultiSession(t, sessions, breakpoint)
	s.eofGrace = 50 * time.Millisecond
	s.projectDir = t.TempDir()
	s.containerExec = "env"
	return s
}

// readPIDs waits for the file that a command of pidCommand writes.
func readPIDs(t *testing.T, file string) []int {
	t.Helper()
	if !waitForFile(file) {
		t.Fatal("the command did not start")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, f := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	return pids
}

// hangingServer is an HTTP server that does not answer until the test ends.
func hangingServer(t *testing.T) string {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server.URL
}

// pidCommand is a compound shell command with a child process. It writes both
// process ids to the file pids.
const pidCommand = `sleep 30 & echo $$ $! >pids.tmp; mv pids.tmp pids; wait`

func wantNoProcess(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		waitFor(t, fmt.Sprintf("the end of process %d", pid), func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		})
	}
}

func TestEOFAnswersFastCalls(t *testing.T) {
	s := shutdownSession(t, 1, false)
	var out bytes.Buffer
	newMCP(s).serveIO(strings.NewReader(toolLine(1, "status", "{}")+toolLine(2, "run_command", `{"command":"true"}`)), &out)
	if got := decodeResponses(t, out.String()); len(got) != 2 {
		t.Fatalf("got %d responses, want 2: %s", len(got), out.String())
	}
}

func TestEOFEndsPendingListen(t *testing.T) {
	s := shutdownSession(t, 1, false)
	send, eof := serveUntilEOF(t, s)
	send(toolLine(1, "listen", `{"timeoutMs":60000}`))
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	eof()
	if addr := listenerAddr(s); addr != "" {
		t.Fatalf("the listener %s is still open", addr)
	}
}

func TestEOFEndsPendingRequest(t *testing.T) {
	s := shutdownSession(t, 1, false)
	send, eof := serveUntilEOF(t, s)
	send(toolLine(1, "request", `{"url":"`+hangingServer(t)+`","timeoutMs":60000}`))
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	eof()
}

// A script without breakpoints: the call waits for its run.
func TestEOFDetachesScriptWithoutBreakpoints(t *testing.T) {
	s := shutdownSession(t, 1, false)
	send, eof := serveUntilEOF(t, s)
	send(toolLine(1, "listen", `{"timeoutMs":60000}`))
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	e := dialMulti(t, listenerAddr(s), "a.php")
	e.next("run")
	eof()
	e.next("detach")
	e.wantGone()
}

// All live sessions are detached, also one with a pending run.
func TestEOFDetachesEverySession(t *testing.T) {
	s := shutdownSession(t, 3, true)
	send, eof := serveUntilEOF(t, s)
	listen := func(id int) *multiEngine {
		send(toolLine(id, "listen", `{"timeoutMs":60000}`))
		waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
		return dialMulti(t, listenerAddr(s), "a.php")
	}
	paused := listen(1)
	waitFor(t, "the first session", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.liveConnsLocked()) == 1 && len(s.waiting) == 0
	})
	// A second connection runs at once, and its listen waits for that run.
	running := listen(2)
	running.next("run")
	engines := []*multiEngine{paused, running}
	send(toolLine(3, "run", "{}"))
	engines[0].next("run")
	eof()
	for _, e := range engines {
		e.next("detach")
		e.wantGone()
	}
}

func TestEOFKillsCommandTree(t *testing.T) {
	calls := map[string]func(s *session) string{
		"run_command": func(*session) string {
			return toolLine(1, "run_command", `{"command":"sh -c '`+pidCommand+`'","timeoutMs":60000}`)
		},
		"container_status": func(s *session) string {
			s.statusCmd = `sh -c '` + pidCommand + `'`
			return toolLine(1, "container_status", "{}")
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			s := shutdownSession(t, 1, false)
			line := call(s)
			send, eof := serveUntilEOF(t, s)
			send(line)
			pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
			eof()
			wantNoProcess(t, pids)
		})
	}
}

func TestContainerTimeoutKillsCommandTree(t *testing.T) {
	s := shutdownSession(t, 1, false)
	s.containerTimeout = time.Second
	if _, err := s.runShell(`sh -c '` + pidCommand + `'`); err == nil {
		t.Fatal("want a timeout error")
	}
	wantNoProcess(t, readPIDs(t, filepath.Join(s.projectDir, "pids")))
}

// The command exits by itself when the time limit ends: xdbg did not stop it.
func TestCommandThatExitedIsNotStopped(t *testing.T) {
	s := shutdownSession(t, 1, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _, killed := s.shellCommand(ctx, "exit 3")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // it has exited, and Wait has not seen it
	cancel()
	time.Sleep(20 * time.Millisecond)
	_ = c.Wait()
	if killed() {
		t.Fatal("killed() = true for a command that exited by itself")
	}
}

func TestSignalEndsServer(t *testing.T) {
	// A shell starts a background job with SIGINT ignored, and xdbg keeps an
	// ignored signal ignored. A caught signal has the default in a child.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGINT, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(caught) })
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// The command records the signal, so that Ctrl-C still reaches it.
			name := map[syscall.Signal]string{syscall.SIGINT: "INT", syscall.SIGTERM: "TERM", syscall.SIGHUP: "HUP"}[sig]
			script := `trap "echo >got; exit" ` + name + "\n" + pidCommand + "\n"
			if err := os.WriteFile(filepath.Join(dir, "cmd.sh"), []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			xdbg := exec.Command(os.Args[0], "mcp", "--dbg-port", "0", "--listen-addr", "127.0.0.1", "--local-root", dir, "--container-exec", "env")
			xdbg.Env = append(os.Environ(), "XDBG_TEST_MAIN=1")
			stdin, err := xdbg.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			xdbg.Stderr = &stderr
			if err := xdbg.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- xdbg.Wait() }()
			t.Cleanup(func() { _ = xdbg.Process.Kill() })
			w := bufio.NewWriter(stdin)
			_, _ = w.WriteString(toolLine(1, "run_command", `{"command":"sh cmd.sh","timeoutMs":60000}`))
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			pids := readPIDs(t, filepath.Join(dir, "pids"))
			if err := xdbg.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("xdbg ended with %v: %s", err, stderr.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("xdbg did not end after " + sig.String())
			}
			wantNoProcess(t, pids)
			if _, err := os.Stat(filepath.Join(dir, "got")); err != nil {
				t.Fatalf("the command did not get %s: %v", name, err)
			}
		})
	}
}
