package main

import (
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
	if _, err := s.runShell(s.ctx, `sh -c '`+pidCommand+`'`); err == nil {
		t.Fatal("want a timeout error")
	}
	wantNoProcess(t, readPIDs(t, filepath.Join(s.projectDir, "pids")))
}

// sh exits while its background job still holds the output pipe, so os/exec
// does not call Cancel any more. The cancel still kills the job.
func TestCancelKillsJobOfExitedShell(t *testing.T) {
	s := shutdownSession(t, 1, false)
	done := callAsync(func() (string, error) {
		return s.runShell(s.ctx, `true; sleep 30 & echo $$ $! >pids.tmp; mv pids.tmp pids; exit 3`)
	})
	pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	wantNoProcess(t, pids[:1]) // sh is reaped
	s.stopWaits(errShutdown)
	await(t, done)
	wantNoProcess(t, pids[1:])
}

// A command that ends by itself keeps its background jobs.
func TestCommandEndKeepsBackgroundJob(t *testing.T) {
	s := shutdownSession(t, 1, false)
	s.commandWaitDelay = 50 * time.Millisecond
	if _, err := s.runShell(s.ctx, `true; sleep 30 & echo $! >pids`); err != nil {
		t.Fatal(err)
	}
	pid := readPIDs(t, filepath.Join(s.projectDir, "pids"))[0]
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the background job is gone: %v", err)
	}
}

// The command exits by itself when the time limit ends: xdbg did not stop it.
func TestCommandThatExitedIsNotStopped(t *testing.T) {
	s := shutdownSession(t, 1, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The job keeps the process group alive, so that the kill succeeds.
	c, _, killed := s.shellCommand(ctx, `sleep 30 & echo $! >pids.tmp; mv pids.tmp pids; exit 3`)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	job := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	waitFor(t, "the exit of sh", func() bool {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(c.Process.Pid)).Output()
		return err == nil && strings.HasPrefix(string(out), "Z")
	})
	cancel()
	wantNoProcess(t, job) // Cancel has run
	_ = c.Wait()
	if killed() {
		t.Fatal("killed() = true for a command that exited by itself")
	}
}

// shutdown waits for the end of a command that no call waits for any more, such
// as the command of a paused script.
func TestShutdownWaitsForCommands(t *testing.T) {
	s := shutdownSession(t, 1, true)
	send, eof := serveUntilEOF(t, s)
	send(toolLine(1, "run_command", `{"command":"sh -c 'trap \"\" TERM; `+pidCommand+`'","timeoutMs":60000}`))
	pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	e := dialMulti(t, listenerAddr(s), "a.php")
	live := func() (n, waiting int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.liveConnsLocked()), len(s.waiting)
	}
	waitFor(t, "the end of the call", func() bool { n, w := live(); return n == 1 && w == 0 })
	// Without a session, no detach hides a missing wait.
	_ = e.conn.Close()
	waitFor(t, "the end of the session", func() bool { n, _ := live(); return n == 0 })
	// The kill comes signalGrace after this, so a server that ends earlier did
	// not wait for the command. The process itself can stay visible for a short
	// time after the kill: it is not a child of xdbg when sh starts it.
	start := time.Now()
	s.stopWaits(signalCause{syscall.SIGTERM})
	eof()
	if elapsed := time.Since(start); elapsed < signalGrace {
		t.Fatalf("the server ended after %s, before the kill of the command", elapsed)
	}
	wantNoProcess(t, pids)
}

// The call that started the command can cancel it before the cause of the end
// reaches the context of the command. The command still gets the signal.
func TestSignalReachesCommandThatItsCallCancels(t *testing.T) {
	s := shutdownSession(t, 1, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _, _ := s.shellCommand(ctx, `trap "echo >got; exit" TERM; `+pidCommand)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	s.stopWaits(signalCause{syscall.SIGTERM})
	cancel()
	_ = c.Wait()
	wantNoProcess(t, pids)
	if _, err := os.Stat(filepath.Join(s.projectDir, "got")); err != nil {
		t.Fatalf("the command did not get the signal: %v", err)
	}
}

// Something that does not end must not keep the server alive.
func TestShutdownHasLimit(t *testing.T) {
	s := shutdownSession(t, 1, false)
	s.shutdownLimit = 100 * time.Millisecond
	s.cmds.Add(1)
	defer s.cmds.Done()
	_, eof := serveUntilEOF(t, s)
	eof()
}

// startXdbg runs the test binary as xdbg. wrap is a command that execs it.
func startXdbg(t *testing.T, dir string, wrap ...string) (xdbg *exec.Cmd, stdin io.WriteCloser, stderr *bytes.Buffer, done chan error) {
	t.Helper()
	args := append(wrap, os.Args[0], "mcp", "--dbg-port", "0", "--listen-addr", "127.0.0.1", "--local-root", dir, "--container-exec", "env")
	xdbg = exec.Command(args[0], args[1:]...)
	xdbg.Env = append(os.Environ(), "XDBG_TEST_MAIN=1")
	stdin, err := xdbg.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr = &bytes.Buffer{}
	xdbg.Stderr = stderr
	if err := xdbg.Start(); err != nil {
		t.Fatal(err)
	}
	done = make(chan error, 1)
	go func() { done <- xdbg.Wait() }()
	t.Cleanup(func() { _ = xdbg.Process.Kill() })
	return xdbg, stdin, stderr, done
}

func wantExit(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("xdbg ended with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("xdbg did not end")
	}
}

// A signal that the parent ignores (nohup) stays ignored.
func TestIgnoredSignalStaysIgnored(t *testing.T) {
	dir := t.TempDir()
	xdbg, stdin, _, done := startXdbg(t, dir, "sh", "-c", `trap "" INT; exec "$@"`, "sh")
	// A command that runs shows that xdbg has set up its signals.
	if _, err := io.WriteString(stdin, toolLine(1, "run_command", `{"command":"sh -c ': >ready; sleep 30'","timeoutMs":60000}`)); err != nil {
		t.Fatal(err)
	}
	if !waitForFile(filepath.Join(dir, "ready")) {
		t.Fatal("the command did not start")
	}
	if err := xdbg.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("xdbg ended after an ignored SIGINT: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_ = stdin.Close()
	wantExit(t, done)
}

func TestSignalEndsServer(t *testing.T) {
	// A shell starts a background job with SIGINT ignored, as check scripts do,
	// and a child inherits that. Notify makes the signal caught here, and a
	// caught signal has its default action in a child.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGINT, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(caught) })
	for name, tc := range map[string]struct {
		sig  syscall.Signal
		trap string
		got  bool // the command records the signal
	}{
		"INT":          {syscall.SIGINT, `trap "echo >got; exit" INT`, true},
		"TERM":         {syscall.SIGTERM, `trap "echo >got; exit" TERM`, true},
		"HUP":          {syscall.SIGHUP, `trap "echo >got; exit" HUP`, true},
		"TERM ignored": {syscall.SIGTERM, `trap "" TERM INT HUP`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "cmd.sh"), []byte(tc.trap+"\n"+pidCommand+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			xdbg, stdin, stderr, done := startXdbg(t, dir)
			if _, err := io.WriteString(stdin, toolLine(1, "run_command", `{"command":"sh cmd.sh","timeoutMs":60000}`)); err != nil {
				t.Fatal(err)
			}
			pids := readPIDs(t, filepath.Join(dir, "pids"))
			if err := xdbg.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			wantExit(t, done)
			wantNoProcess(t, pids)
			if !strings.Contains(stderr.String(), "shutting down") {
				t.Errorf("no log line of the signal: %s", stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "got")); tc.got && err != nil {
				t.Fatalf("the command did not get the signal: %v", err)
			}
		})
	}
}
