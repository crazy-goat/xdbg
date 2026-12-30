//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mcpClient talks to a running server. Ids are JSON text, so that a test can
// tell the number 1 from the string "1".
type mcpClient struct {
	t         *testing.T
	m         *mcpServer
	in        *io.PipeWriter
	responses chan rpcResp // closed when the server has ended
}

func newClient(t *testing.T, s *session) *mcpClient {
	t.Helper()
	s.eofGrace = 50 * time.Millisecond
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &mcpClient{t: t, m: newMCP(s), in: inW, responses: make(chan rpcResp, 100)}
	go func() {
		defer outW.Close() //nolint:errcheck // the close of a pipe does not fail
		c.m.serveIO(inR, outW)
	}()
	go func() {
		defer close(c.responses)
		lines := bufio.NewScanner(outR)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var r rpcResp
			if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
				t.Errorf("response %q: %v", lines.Text(), err)
			}
			c.responses <- r
		}
	}()
	t.Cleanup(func() { c.end() })
	return c
}

func (c *mcpClient) send(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func callLine(id, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
}

func cancelLine(params string) string {
	return `{"jsonrpc":"2.0","method":"notifications/cancelled","params":` + params + `}`
}

func (c *mcpClient) call(id, name, args string) {
	c.t.Helper()
	c.send(callLine(id, name, args))
}

func (c *mcpClient) cancel(id string) {
	c.t.Helper()
	c.send(cancelLine(`{"requestId":` + id + `,"reason":"test"}`))
}

// live is the number of calls that a cancel can find.
func (c *mcpClient) live() int {
	c.m.callMu.Lock()
	defer c.m.callMu.Unlock()
	return len(c.m.calls)
}

func (c *mcpClient) waitDone(live int) {
	c.t.Helper()
	waitFor(c.t, "the end of the call", func() bool { return c.live() == live })
}

// want reads the next response, which must have id, and returns its text. A
// response of a cancelled call would come first and fail here.
func (c *mcpClient) want(id string) string {
	c.t.Helper()
	r := await(c.t, c.responses)
	if string(r.ID) != id {
		c.t.Fatalf("got the response of %s (%v); want %s", r.ID, r.Result, id)
	}
	return resultText(r)
}

func resultText(r rpcResp) string {
	b, _ := json.Marshal(r.Result) //nolint:errcheck // the result came from JSON
	var res struct {
		Content []struct{ Text string }
	}
	if json.Unmarshal(b, &res) != nil || len(res.Content) == 0 {
		return string(b)
	}
	return res.Content[0].Text
}

// end closes the input, waits for every call and fails on a response that no
// want has read.
func (c *mcpClient) end() {
	c.t.Helper()
	_ = c.in.Close()
	for {
		select {
		case r, ok := <-c.responses:
			if !ok {
				return
			}
			c.t.Errorf("unexpected response of %s: %s", r.ID, resultText(r))
		case <-time.After(5 * time.Second):
			c.t.Fatal("the server did not end")
		}
	}
}

func waitListener(t *testing.T, s *session) string {
	t.Helper()
	waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
	return listenerAddr(s)
}

// wantPortFree checks that the call that has ended released the port.
func wantPortFree(t *testing.T, s *session, addr string) {
	t.Helper()
	if got := listenerAddr(s); got != "" {
		t.Fatalf("the listener %s is still open", got)
	}
	if addr == "" {
		return
	}
	waitFor(t, "the free port", func() bool {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
		}
		return err == nil
	})
}

// runScript lets a script without breakpoints run for the listen call id.
func runScript(t *testing.T, s *session, c *mcpClient, id string) {
	t.Helper()
	e := dialMulti(t, waitListener(t, s), "a.php")
	e.finishScript(e.next("run"))
	if got := c.want(id); !strings.HasPrefix(got, "state=no session") {
		t.Fatalf("listen = %q", got)
	}
}

func TestCancelListen(t *testing.T) {
	s := newMultiSession(t, 1, false)
	c := newClient(t, s)
	c.call("1", "listen", `{"timeoutMs":60000}`)
	addr := waitListener(t, s)
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, addr)
	c.call("2", "listen", `{"timeoutMs":60000}`)
	runScript(t, s, c, "2")
}

func TestCancelRightAfterTheCall(t *testing.T) {
	s := newMultiSession(t, 1, false)
	s.containerExec = "exec sleep 20 #"
	c := newClient(t, s)
	for i, name := range []string{"listen", "run_command"} {
		id := fmt.Sprint(i)
		args := `{"timeoutMs":60000}`
		if name == "run_command" {
			args = `{"command":"x","timeoutMs":60000}`
		}
		// One write: the read loop has both lines at once.
		c.send(callLine(id, name, args) + "\n" + cancelLine(`{"requestId":`+id+`}`))
		c.waitDone(0)
		wantPortFree(t, s, "")
	}
	c.call("9", "status", "{}")
	if got := c.want("9"); got != idleStatus {
		t.Fatalf("status = %q; want %q", got, idleStatus)
	}
}

func TestCancelDuringHandshake(t *testing.T) {
	s := newMultiSession(t, 1, false)
	// The setup must not end by itself and close the connection.
	s.handshakeTimeout, s.setupStepTimeout = time.Minute, time.Minute
	c := newClient(t, s)
	c.call("1", "listen", `{"timeoutMs":60000}`)
	engine := initOnly(t, waitListener(t, s))
	// The first command of the setup: xdbg has accepted the connection.
	r := bufio.NewReader(engine)
	if _, err := r.ReadString(0); err != nil {
		t.Fatal(err)
	}
	c.cancel("1")
	c.waitDone(0)
	if _, err := io.Copy(io.Discard, r); err != nil && !isConnClosed(err) {
		t.Fatalf("the connection stays open: %v", err)
	}
	c.call("2", "status", "{}")
	if got := c.want("2"); got != idleStatus {
		t.Fatalf("status = %q; want %q", got, idleStatus)
	}
}

// pausedClient is a client whose engine is paused at the script start.
func pausedClient(t *testing.T) (*session, *mcpClient, *multiEngine) {
	t.Helper()
	s := newMultiSession(t, 1, true)
	s.captureStdout = true
	c := newClient(t, s)
	c.call("1", "listen", `{"timeoutMs":60000}`)
	e := dialMulti(t, waitListener(t, s), "a.php")
	if got := c.want("1"); !strings.HasPrefix(got, "state=started\n") {
		t.Fatalf("listen = %q", got)
	}
	return s, c, e
}

func TestCancelRun(t *testing.T) {
	for _, tool := range []string{"run", "step_over"} {
		t.Run(tool, func(t *testing.T) {
			s, c, e := pausedClient(t)
			c.call("2", tool, "{}")
			cmd := e.next(tool)
			c.cancel("2")
			c.waitDone(0)
			e.output("later words\n")
			waitFor(t, "the output", func() bool { return strings.Contains(s.Status(), "stdout_buffered=") })
			if got := s.Status(); !strings.HasPrefix(got, "state=running\n") {
				t.Fatalf("status = %q", got)
			}
			e.breakAt(cmd, "b.php", "4")
			got := statusWith(t, s, "last_run:")
			if !strings.Contains(got, "last_run: state=break location=/l/b.php:4") {
				t.Fatalf("status = %q", got)
			}
			if got := s.Status(); strings.Contains(got, "last_run:") {
				t.Fatalf("second status = %q; want last_run only once", got)
			}
			// The session can be driven, and the output is not lost.
			c.call("3", "step_into", "{}")
			e.reply(e.next("step_into"), `<response command="step_into" status="break" reason="ok"/>`)
			if got := c.want("3"); !strings.Contains(got, "| later words") {
				t.Fatalf("step_into = %q; want the output", got)
			}
		})
	}
}

// A cancel before xdbg has sent run: the script does not move.
func TestCancelBeforeRunIsSent(t *testing.T) {
	s, c, e := pausedClient(t)
	conn := s.current()
	conn.seqMu.Lock()
	c.call("2", "run", "{}")
	c.call("3", "run_to_line", `{"file":"c.php","line":9}`)
	c.cancel("2")
	c.cancel("3")
	// The ping answer comes after the read loop has handled both cancels.
	c.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	c.want("4")
	conn.seqMu.Unlock()
	c.waitDone(0)
	c.call("5", "stack", "{}")
	e.reply(e.next("stack_get"), `<response command="stack_get"/>`)
	c.want("5")
}

func TestCancelRunToLine(t *testing.T) {
	s, c, e := pausedClient(t)
	c.call("2", "run_to_line", `{"file":"c.php","line":9}`)
	cmd := e.next("run")
	c.cancel("2")
	c.waitDone(0)
	e.breakAt(cmd, "c.php", "9")
	remove := e.next("breakpoint_remove")
	if !strings.Contains(remove, "-d 70001") {
		t.Fatalf("engine got %q; want the temporary breakpoint removed", remove)
	}
	e.reply(remove, `<response command="breakpoint_remove"/>`)
	statusWith(t, s, "last_run: state=break location=/l/c.php:9")
}

// pidSleeper is a --container-exec value that writes its pid to the file it
// returns and becomes a long sleep.
func pidSleeper(t *testing.T, s *session) (pidFile string) {
	t.Helper()
	s.projectDir = t.TempDir()
	s.containerExec = "echo $$ >pids.tmp; mv pids.tmp pids; exec sleep 20 #"
	return filepath.Join(s.projectDir, "pids")
}

func TestCancelRunCommandBeforeConnection(t *testing.T) {
	s := newMultiSession(t, 1, false)
	file := pidSleeper(t, s)
	c := newClient(t, s)
	c.call("1", "run_command", `{"command":"x","timeoutMs":60000}`)
	addr := waitListener(t, s)
	pids := readPIDs(t, file)
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, addr)
	wantNoProcess(t, pids)
	waitCommand(s)
	if got := s.Status(); got != idleStatus {
		t.Fatalf("status = %q; want %q", got, idleStatus)
	}
}

func TestCancelRunCommandAfterConnection(t *testing.T) {
	for _, scriptEnds := range []bool{false, true} {
		t.Run(fmt.Sprintf("script ended=%v", scriptEnds), func(t *testing.T) {
			s := newMultiSession(t, 1, false)
			s.captureStdout = true
			s.commandDoneWait = time.Minute
			release, started := gatedCommand(t, s, 0)
			c := newClient(t, s)
			c.call("1", "run_command", `{"command":"job","timeoutMs":60000}`)
			addr := waitListener(t, s)
			waitFor(t, "the command", started)
			e := dialMulti(t, addr, "a.php")
			run := e.next("run")
			e.output("script words\n")
			waitFor(t, "the output", func() bool { return s.current().stdout.size() > 0 })
			if scriptEnds {
				// The call now waits for the end of the command.
				e.finishScript(run)
			}
			c.cancel("1")
			c.waitDone(0)
			wantPortFree(t, s, addr)
			if !scriptEnds {
				if got := s.Status(); !strings.HasPrefix(got, "state=running\n") || !strings.Contains(got, "\ncommand_running: job") {
					t.Fatalf("status = %q", got)
				}
				e.finishScript(run)
			}
			release()
			waitCommand(s)
			got := s.Status()
			if strings.Contains(got, "--- stdout") {
				t.Errorf("status = %q; want the output of the command only", got)
			}
			for _, want := range []string{"command_ended: job: completed", "| before", "| after"} {
				if !strings.Contains(got, want) {
					t.Errorf("status = %q; want %q", got, want)
				}
			}
			// The end of the script is reported once, here or before.
			if !scriptEnds && !strings.Contains(got, completedReport) {
				t.Errorf("status = %q; want %q", got, completedReport)
			}
		})
	}
}

func TestCancelRequestBeforeConnection(t *testing.T) {
	for _, tool := range []string{"request", "request_from_files"} {
		t.Run(tool, func(t *testing.T) {
			s := newMultiSession(t, 1, false)
			arrived := make(chan struct{})
			server, cancelled := newStalledServer(t, false, func() { close(arrived) })
			c := newClient(t, s)
			c.call("1", tool, `{"url":"`+server.URL+`","timeoutMs":60000}`)
			addr := waitListener(t, s)
			await(t, arrived)
			c.cancel("1")
			c.waitDone(0)
			assertCancelled(t, cancelled)
			wantPortFree(t, s, addr)
		})
	}
}

func TestCancelRequestAfterConnection(t *testing.T) {
	s := newMultiSession(t, 1, false)
	s.captureStdout = true
	release, gone := make(chan struct{}), make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		gone <- r.Context().Err()
	}))
	t.Cleanup(server.Close)
	c := newClient(t, s)
	c.call("1", "request", `{"url":"`+server.URL+`","timeoutMs":60000}`)
	e := dialMulti(t, waitListener(t, s), "a.php")
	run := e.next("run")
	c.cancel("1")
	c.waitDone(0)
	e.output("late words\n")
	e.finishScript(run)
	close(release)
	if err := await(t, gone); err != nil {
		t.Fatalf("the HTTP request: %v; want it to go on", err)
	}
	got := statusWith(t, s, "ended:")
	if !strings.Contains(got, completedReport) || !strings.Contains(got, "| late words") {
		t.Fatalf("status = %q", got)
	}
}

func TestCancelContainerCommand(t *testing.T) {
	s := shutdownSession(t, 1, false)
	s.statusCmd = `sh -c '` + pidCommand + `'`
	c := newClient(t, s)
	c.call("1", "container_status", "{}")
	pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	c.cancel("1")
	c.waitDone(0)
	wantNoProcess(t, pids)
}

// The other tools run to their end, and only the response is dropped.
func TestCancelFastToolDropsResponse(t *testing.T) {
	_, c, e := pausedClient(t)
	c.call("2", "eval", `{"expression":"1"}`)
	cmd := e.next("eval")
	c.cancel("2")
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	c.want("3")
	e.reply(cmd, `<response command="eval"/>`)
	c.waitDone(0)
	c.call("4", "eval", `{"expression":"2"}`)
	e.reply(e.next("eval"), `<response command="eval"/>`)
	c.want("4")
}

func TestIgnoredCancels(t *testing.T) {
	s := newMultiSession(t, 1, false)
	c := newClient(t, s)
	c.call("1", "listen", `{"timeoutMs":60000}`)
	waitListener(t, s)
	for _, params := range []string{
		`{"requestId":"1"}`, `{"requestId":2}`, `{"requestId":null}`, `{"requestId":true}`,
		`{"requestId":{}}`, `{}`, `"1"`, `null`, `{"requestId":1,"reason":7}`,
	} {
		c.send(cancelLine(params))
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled"}`)
	// No reply to any of them, and the call goes on.
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	c.want("3")
	if c.live() != 1 {
		t.Fatal("the call was cancelled")
	}
	runScript(t, s, c, "1")
	c.cancel("1") // late
	c.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	c.want("4")
}

// The string "7" and the number 7 are two calls.
func TestCancelTellsStringFromNumber(t *testing.T) {
	s := shutdownSession(t, 1, false)
	s.statusCmd = `sh -c '` + pidCommand + `'`
	c := newClient(t, s)
	c.call(`"7"`, "listen", `{"timeoutMs":60000}`)
	waitListener(t, s)
	c.call("7", "container_status", "{}")
	pids := readPIDs(t, filepath.Join(s.projectDir, "pids"))
	c.cancel("7")
	c.waitDone(1)
	wantNoProcess(t, pids)
	runScript(t, s, c, `"7"`)
}

// A client that uses the id of a live call again cancels the first call only.
func TestCancelWithReusedID(t *testing.T) {
	s := shutdownSession(t, 1, false)
	command := func(file string) string {
		return `sh -c 'echo $$ >` + file + `.tmp; mv ` + file + `.tmp ` + file + `; exec sleep 20'`
	}
	s.enableCmd, s.disableCmd = command("first"), command("second")
	c := newClient(t, s)
	c.call("5", "container_enable", "{}")
	first := readPIDs(t, filepath.Join(s.projectDir, "first"))
	c.call("5", "container_disable", "{}")
	second := readPIDs(t, filepath.Join(s.projectDir, "second"))
	c.cancel("5")
	c.waitDone(0)
	wantNoProcess(t, first)
	c.cancel("5")
	c.send(`{"jsonrpc":"2.0","id":6,"method":"ping"}`)
	c.want("6")
	if err := syscall.Kill(second[0], 0); err != nil {
		t.Fatalf("the second call was cancelled: %v", err)
	}
	// The second call ends by itself, and its response comes.
	if err := syscall.Kill(second[0], syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	c.want("5")
}

// An early return is no cancel: the run of run_to_line must still go out.
func TestEarlyReturnStillSendsRun(t *testing.T) {
	s, a, b := twoSessions(t)
	c := newClient(t, s)
	c.call("1", "run", `{"session":2}`)
	runB := b.next("run")
	a.hold.Store(true)
	c.call("2", "run_to_line", `{"session":1,"file":"c.php","line":9}`)
	set := a.next("breakpoint_set")
	b.breakAt(runB, "b.php", "4")
	// Session 2 has paused: both calls return, in any order.
	await(t, c.responses)
	await(t, c.responses)
	c.waitDone(0)
	a.reply(set, `<response command="breakpoint_set" id="70002"/>`)
	a.next("run")
}

// A cancel while the call waits for a late connection of an ended command.
func TestCancelAfterCommandEnd(t *testing.T) {
	s := newMultiSession(t, 1, false)
	s.containerExec = "true #"
	c := newClient(t, s)
	c.call("1", "run_command", `{"command":"x","timeoutMs":60000}`)
	waitBlocked(t, "select", "awaitExit")
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, "")
}

// The same after the end of an HTTP request.
func TestCancelAfterRequestEnd(t *testing.T) {
	s := newMultiSession(t, 1, false)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	c := newClient(t, s)
	c.call("1", "request", `{"url":"`+server.URL+`","timeoutMs":60000}`)
	waitBlocked(t, "select", "awaitExit")
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, "")
}

// Another session ended the wait of run_command, so outcome has arranged the
// report of the first one already. The cancel must not add a second report.
func TestCancelReportsAScriptEndOnce(t *testing.T) {
	s := newMultiSession(t, 1, false)
	release, started := gatedCommand(t, s, 0)
	c := newClient(t, s)
	c.call("1", "run_command", `{"command":"job","timeoutMs":60000}`)
	addr := waitListener(t, s)
	waitFor(t, "the command", started)
	e := dialMulti(t, addr, "a.php")
	e.next("run")
	s.mu.Lock()
	attempt := s.acceptAttempt
	first := attempt.first
	s.dropConnLocked(first)
	s.settleLocked(attempt, newEngineConn(s, nil), nil) // as another session
	s.mu.Unlock()
	waitFor(t, "the outcome", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return first.claims == 0
	})
	c.cancel("1")
	c.waitDone(0)
	release()
	waitCommand(s)
	if got := s.Status(); strings.Count(got, "ended: session 1") != 1 {
		t.Fatalf("status = %q; want one report of session 1", got)
	}
}

func TestCancelRunWithSeveralSessions(t *testing.T) {
	s, a := pausedA(t, 3)
	c := newClient(t, s)
	c.call("1", "run", "{}")
	run := a.next("run")
	addr := waitListener(t, s)
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, addr)
	// A listen call opens the port again for a sub-request.
	c.call("2", "listen", `{"timeoutMs":60000}`)
	b := dialMulti(t, waitListener(t, s), "b.php")
	b.breakAt(b.next("run"), "b.php", "4")
	if got := c.want("2"); !strings.Contains(got, "session 2 paused at /l/b.php:4") {
		t.Fatalf("listen = %q", got)
	}
	a.breakAt(run, "a.php", "7")
	// Session 2 is the active one now.
	waitFor(t, "last_run of session 1", func() bool {
		got, err := s.statusOf(1)
		return err == nil && strings.Contains(got, "last_run: state=break location=/l/a.php:7")
	})
}

// A cancel ends a call that waits for a busy port, and one that waits for that
// call.
func TestCancelAtBusyPort(t *testing.T) {
	for _, limit := range []int{1, 3} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			holder, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = holder.Close() })
			s := newMultiSession(t, limit, false)
			s.dbgAddr = holder.Addr().String()
			c := newClient(t, s)
			c.call("1", "listen", `{"timeoutMs":60000}`)
			waitFor(t, "the first call", func() bool { return len(s.openMu) == 1 })
			c.call("2", "listen", `{"timeoutMs":60000}`)
			waitBlocked(t, "select", "attach")
			c.cancel("2")
			c.waitDone(1)
			c.cancel("1")
			c.waitDone(0)
			_ = holder.Close()
			c.call("3", "listen", `{"timeoutMs":60000}`)
			runScript(t, s, c, "3")
		})
	}
}

// A cancel before the command is sent keeps the unread last_run.
func TestCancelKeepsLastRun(t *testing.T) {
	s, c, _ := pausedClient(t)
	conn := s.current()
	conn.mu.Lock()
	conn.lastRun = "unread"
	conn.mu.Unlock()
	conn.seqMu.Lock()
	c.call("2", "run", "{}")
	c.cancel("2")
	c.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	c.want("4")
	conn.seqMu.Unlock()
	c.waitDone(0)
	statusWith(t, s, "last_run: unread")
}

// listen with a session: a later status reports the end of the script.
func TestCancelListenAfterConnection(t *testing.T) {
	s := newMultiSession(t, 1, false)
	c := newClient(t, s)
	c.call("1", "listen", `{"timeoutMs":60000}`)
	addr := waitListener(t, s)
	e := dialMulti(t, addr, "a.php")
	run := e.next("run")
	c.cancel("1")
	c.waitDone(0)
	wantPortFree(t, s, addr)
	e.finishScript(run)
	statusWith(t, s, completedReport)
}

// A session that no call waited for: the cancelled run must still arrange the
// report of its end.
func TestCancelRunOfUnownedSessionReportsTheEnd(t *testing.T) {
	s := newMultiSession(t, 1, true)
	engine, server := net.Pipe()
	e := playMulti(t, engine, "a.php")
	s.adopt(server)
	c := newClient(t, s)
	c.call("1", "run", "{}")
	e.next("run")
	c.cancel("1")
	c.waitDone(0)
	_ = engine.Close()
	statusWith(t, s, lostReport)
}

// The engine has answered run: the stop is in the result of this call only, so
// the call ends as usual and sends it.
func TestCancelAfterTheReplyOfRun(t *testing.T) {
	s, c, e := pausedClient(t)
	if _, err := s.WatchAdd("$a"); err != nil {
		t.Fatal(err)
	}
	c.call("2", "run", "{}")
	e.breakAt(e.next("run"), "b.php", "4")
	eval := e.next("eval")
	c.cancel("2")
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	c.want("3")
	e.reply(eval, `<response command="eval"/>`)
	if got := c.want("2"); !strings.Contains(got, "location=/l/b.php:4") || !strings.Contains(got, "watches:") {
		t.Fatalf("run = %q", got)
	}
}

// A cancel while the call prepares its command: the command is not sent, and
// there is no last_run.
func TestCancelWhileTheRunIsPrepared(t *testing.T) {
	for name, args := range map[string]string{"run": "{}", "run_to_line": `{"file":"c.php","line":9}`} {
		t.Run(name, func(t *testing.T) {
			s, c, e := pausedClient(t)
			conn := s.current()
			conn.mu.Lock()
			conn.removeIDs = []string{"5"} // sent before the run
			conn.mu.Unlock()
			c.call("2", name, args)
			remove := e.next("breakpoint_remove")
			c.cancel("2")
			c.waitDone(0)
			conn.mu.Lock()
			settled := conn.settled
			conn.mu.Unlock()
			e.reply(remove, `<response command="breakpoint_remove"/>`)
			if name == "run_to_line" {
				temporary := e.next("breakpoint_remove")
				e.reply(temporary, `<response command="breakpoint_remove"/>`)
			}
			await(t, settled)
			if got := s.Status(); !strings.HasPrefix(got, "state=started\n") || strings.Contains(got, "last_run") {
				t.Fatalf("status = %q", got)
			}
			c.call("3", "stack", "{}")
			e.reply(e.next("stack_get"), `<response command="stack_get"/>`)
			c.want("3")
		})
	}
}

// A connection that was accepted before the cancel and is adopted after it gets
// no session.
func TestCancelledAttemptAdoptsNothing(t *testing.T) {
	s := newMultiSession(t, 1, true)
	attempt, _, err := s.openOnce(s.ctx, time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.leave(attempt, false) {
		t.Fatal("leave = true without a session")
	}
	engine, server := net.Pipe()
	e := playMulti(t, engine, "a.php")
	s.adoptAccepted(attempt, server)
	e.wantGone()
	if s.current().live() {
		t.Fatal("the connection became a session")
	}
}

// The end of a call releases its context. That is no cancel of the client.
func TestEndOfCallIsNoCancel(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	for _, id := range []string{"1", "null"} {
		ctx, end := m.register(json.RawMessage(id))
		end()
		if ctx.Err() == nil || m.sess.callCancelled(ctx) {
			t.Fatalf("id %s: err = %v, cancelled = %v", id, ctx.Err(), m.sess.callCancelled(ctx))
		}
	}
}

// A cancel that comes after "still running" and before the end of the call: the
// result promises the run, so it goes out.
func TestCancelAfterEarlyReturnStillSendsRun(t *testing.T) {
	s, a, b := twoSessions(t)
	runB := callAsync(func() (string, error) { return s.stepOf(s.ctx, 2, "run", false) })
	cmdB := b.next("run")
	a.hold.Store(true)
	ctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)
	runA := callAsync(func() (string, error) { return s.runToLineOf(ctx, 1, "c.php", 9) })
	set := a.next("breakpoint_set")
	b.breakAt(cmdB, "b.php", "4")
	if got := await(t, runA); !strings.Contains(got, "session 1 still running") {
		t.Fatalf("run_to_line = %q", got)
	}
	await(t, runB)
	cancel(errCancelled)
	a.reply(set, `<response command="breakpoint_set" id="70002"/>`)
	a.next("run")
}
