//go:build unix

package main

import (
	"strings"
	"testing"
)

const noReply = `<response command="eval"/>`

// cancelled cancels call id while it runs: run makes it go on after the read
// loop has handled the cancel.
func (c *mcpClient) cancelled(id string, run func()) {
	c.t.Helper()
	c.cancel(id)
	c.send(`{"jsonrpc":"2.0","id":"ping","method":"ping"}`)
	c.want(`"ping"`)
	run()
	c.waitDone(0)
}

// cancelledStatus cancels a status or session_select call before it reads.
func (c *mcpClient) cancelledStatus(s *session, tool, args string) {
	c.t.Helper()
	s.mu.Lock()
	c.call("90", tool, args)
	c.cancelled("90", s.mu.Unlock)
}

func (c *mcpClient) status() string {
	c.t.Helper()
	c.call("91", "status", "{}")
	return c.want("91")
}

func unreadOutput(t *testing.T, s *session, e *multiEngine) {
	t.Helper()
	e.output("own words\n")
	conn := s.current()
	waitFor(t, "the output", func() bool { return conn.stdout.size() > 0 })
}

const keptOutput = "\n> --- stdout (10 bytes) ---\n> | own words\n> --- end of stdout ---"

// wantOnce checks that the next status has part one time and the one after it
// does not have it.
func wantOnce(t *testing.T, c *mcpClient, part string) {
	t.Helper()
	if got := c.status(); strings.Count(got, part) != 1 || strings.Count(got, "cancelled_call:") != strings.Count(part, "cancelled_call:") {
		t.Fatalf("status = %q; want one %q", got, part)
	}
	if got := c.status(); strings.Contains(got, "cancelled_call:") || strings.Contains(got, "own words") {
		t.Fatalf("second status = %q", got)
	}
}

func TestCancelledEvalKeepsItsResult(t *testing.T) {
	for name, tc := range map[string]struct{ reply, result string }{
		"value": {noReply, "(no result)"},
		"error": {`<response command="eval"><error code="206"><message>bad</message></error></response>`, "eval error 206: bad"},
	} {
		t.Run(name, func(t *testing.T) {
			s, c, e := pausedClient(t)
			unreadOutput(t, s, e)
			c.call("2", "eval", `{"expression":"1"}`)
			cmd := e.next("eval")
			c.cancelled("2", func() { e.reply(cmd, tc.reply) })
			wantOnce(t, c, "\ncancelled_call: eval (session 1)\n> "+tc.result+keptOutput)
		})
	}
}

func TestCancelledEndKeepsItsResult(t *testing.T) {
	for tool, done := range map[string]string{"stop": "stopped", "detach": "detached"} {
		for _, newSession := range []bool{false, true} {
			t.Run(tool+map[bool]string{false: " no session", true: " new session"}[newSession], func(t *testing.T) {
				s, c, e := pausedClient(t)
				unreadOutput(t, s, e)
				c.call("2", tool, "{}")
				cmd := e.next(tool)
				c.cancelled("2", func() { e.reply(cmd, `<response command="`+tool+`" status="stopped"/>`) })
				state := "state=no session\n"
				if newSession {
					c.call("3", "listen", `{"timeoutMs":60000}`)
					dialMulti(t, waitListener(t, s), "a.php")
					c.want("3")
					state = "state=started\n"
				}
				want := "\ncancelled_call: " + tool + " (session 1)\n> " + done + keptOutput
				got := c.status()
				if !strings.HasPrefix(got, state) || !strings.HasSuffix(got, want) {
					t.Fatalf("status = %q; want %q ... %q", got, state, want)
				}
				if got := c.status(); strings.Contains(got, "cancelled_call:") {
					t.Fatalf("second status = %q", got)
				}
			})
		}
	}
}

// Only last_run is kept of the lines of a status, and a later cancelled status
// does not nest it.
func TestCancelledStatusKeepsLastRun(t *testing.T) {
	for tool, args := range map[string]string{"status": "{}", "session_select": `{"session":1}`} {
		t.Run(tool, func(t *testing.T) {
			s, c, _ := pausedClient(t)
			conn := s.current()
			conn.mu.Lock()
			conn.lastRun = "unread\nnote: x"
			conn.mu.Unlock()
			c.cancelledStatus(s, tool, args)
			c.cancelledStatus(s, "status", "{}")
			c.cancelledStatus(s, "status", "{}")
			wantOnce(t, c, "breakpoints=1\ncancelled_call: "+tool+" (session 1)\n> last_run: unread\n> note: x")
		})
	}
}

// A late report that a cancelled status took comes back unchanged.
func TestCancelledStatusKeepsLateReports(t *testing.T) {
	s, e, run := outlasted(t)
	c := newClient(t, s)
	e.output("own words\n")
	e.finishScript(run)
	waitFor(t, "the report", func() bool {
		s.repMu.Lock()
		defer s.repMu.Unlock()
		return len(s.reports) == 1
	})
	c.cancelledStatus(s, "status", "{}")
	c.cancelledStatus(s, "status", "{}")
	wantOnce(t, c, idleStatus+"\n"+completedReport+"\n--- stdout (10 bytes) ---\n| own words\n--- end of stdout ---")
}

func TestCancelledStatusAfterCancelledEval(t *testing.T) {
	s, c, e := pausedClient(t)
	unreadOutput(t, s, e)
	c.call("2", "eval", `{"expression":"1"}`)
	cmd := e.next("eval")
	c.cancelled("2", func() { e.reply(cmd, noReply) })
	c.cancelledStatus(s, "status", "{}")
	wantOnce(t, c, "breakpoints=1\ncancelled_call: eval (session 1)\n> (no result)"+keptOutput)
}

func TestCancelledCallWithoutOneTimeDataLeavesNothing(t *testing.T) {
	s, c, e := pausedClient(t)
	want := c.status()
	c.call("2", "eval", `{"expression":"1"}`)
	cmd := e.next("eval")
	c.cancelled("2", func() { e.reply(cmd, noReply) })
	c.cancelledStatus(s, "status", "{}")
	c.cancelledStatus(s, "session_select", `{"session":1}`)
	if got := c.status(); got != want {
		t.Fatalf("status = %q; want %q", got, want)
	}
	c.call("3", "stop", "{}")
	cmd = e.next("stop")
	c.cancelled("3", func() { e.reply(cmd, `<response command="stop" status="stopped"/>`) })
	if got := c.status(); got != "state=no session\nlocation=-\nbreakpoints=1" {
		t.Fatalf("status = %q", got)
	}
}

// The reports that go back are older than a report that came in the meantime,
// and a command report stays the last one to drop.
func TestCancelledStatusPutsReportsBackInOrder(t *testing.T) {
	s := newSession("/l", "/d")
	out := &commandOutput{}
	_, _ = out.Write([]byte("own words\n"))
	s.addReport(lateReport{cmd: &lateCommand{name: "job", out: out}})
	var data taken
	before, err := s.status(0, true, &data)
	if err != nil {
		t.Fatal(err)
	}
	for id := range maxReports {
		s.addReport(lateReport{conn: &engineConn{id: id + 1}, awaited: true})
	}
	s.reports[0].awaited = false
	s.keepCancelled("status", before, nil, &data)
	want := "\ncommand_ended: job: completed\n--- command output (10 bytes) ---\n| own words\n--- end of command output ---"
	if len(s.reports) != maxReports || s.reportsDropped != 1 || s.reports[0].text() != want || s.reports[1].conn.id != 2 {
		t.Fatalf("reports = %+v, dropped %d", s.reports, s.reportsDropped)
	}
}
