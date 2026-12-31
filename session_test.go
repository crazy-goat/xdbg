package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func dbgpPacket(xml string) string { return fmt.Sprintf("%d\x00%s\x00", len(xml), xml) }

const xmlProlog = `<?xml version="1.0" encoding="iso-8859-1"?>`

// featureAsyncResponse answers adopt's `feature_get -n supports_async` with an
// engine that supports interrupting a running script.
const featureAsyncResponse = `<response command="feature_get" feature_name="supports_async" supported="1"><![CDATA[1]]></response>`

// noAsyncResponse is the reply of Xdebug 3.3.2 to the same command.
const noAsyncResponse = `<response command="feature_get" feature_name="supports_async" supported="1"><![CDATA[0]]></response>`

// fakeEngine is the Xdebug side of an in-memory connection.
type fakeEngine struct {
	t    *testing.T
	conn net.Conn
}

func newPipe(t *testing.T) (*fakeEngine, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return &fakeEngine{t: t, conn: client}, server
}

func (e *fakeEngine) send(xml string) {
	e.t.Helper()
	_ = e.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := e.conn.Write([]byte(dbgpPacket(xml))); err != nil {
		e.t.Errorf("engine write: %v", err)
	}
}

func newActivePipe(t *testing.T) (*session, *fakeEngine) {
	t.Helper()
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	return s, eng
}

// txOf returns the transaction id of a DBGp command line, for example "1" for
// "run -i 1", or "" when the line carries no -i.
func txOf(line string) string {
	line = strings.TrimSuffix(line, "\x00")
	parts := strings.SplitN(line, " ", 4) // name, "-i", tx, rest
	if len(parts) < 3 || parts[1] != "-i" {
		return ""
	}
	return parts[2]
}

// withTx adds transaction_id to a <response> that does not carry one, so the
// debugger's reply matching accepts it.
func withTx(response, tx string) string {
	if tx == "" || strings.Contains(response, "transaction_id=") {
		return response
	}
	return strings.Replace(response, "<response", `<response transaction_id="`+tx+`"`, 1)
}

func (e *fakeEngine) respond(responses ...string) {
	e.t.Helper()
	r := bufio.NewReader(e.conn)
	for _, response := range responses {
		line, err := r.ReadString(0)
		if err != nil {
			return
		}
		e.send(xmlProlog + withTx(response, txOf(line)))
	}
}

// answerSequence replies to n commands using handler to build each response.
// The returned channel receives each command (without -i tx) before the reply.
func answerSequence(eng *fakeEngine, handler func(cmd string) string, n int) <-chan string {
	ch := make(chan string, n)
	go func() {
		for i := 0; i < n; i++ {
			cmd, tx := eng.readCmd()
			ch <- cmd
			eng.send(xmlProlog + withTx(handler(cmd), tx))
		}
	}()
	return ch
}

// respondTo checks the exact command before it sends the response.
func (e *fakeEngine) respondTo(command, response string) {
	e.t.Helper()
	line, err := bufio.NewReader(e.conn).ReadString(0)
	if err != nil {
		e.t.Errorf("engine read: %v", err)
		return
	}
	if line != command {
		e.t.Errorf("engine command = %q; want %q", line, command)
	}
	e.send(xmlProlog + withTx(response, txOf(line)))
}

// readCmd reads one command that xdbg sent (up to the NUL byte). It returns the
// command without the "-i <tx>" part, for example `property_get -d 0 -n "$a"`,
// and the transaction id, for the reply.
func (e *fakeEngine) readCmd() (cmd, tx string) {
	cmd, tx, err := e.readCmdErr()
	if err != nil && !isConnClosed(err) {
		e.t.Errorf("engine read: %v", err)
	}
	return cmd, tx
}

// readCmdErr is readCmd without the t.Errorf, so callers (and goroutines that
// may outlive the test) can inspect the error themselves.
func (e *fakeEngine) readCmdErr() (cmd, tx string, err error) {
	_ = e.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b []byte
	one := make([]byte, 1)
	for {
		if _, err = e.conn.Read(one); err != nil {
			return "", "", err
		}
		if one[0] == 0 {
			break
		}
		b = append(b, one[0])
	}
	parts := strings.SplitN(string(b), " ", 4) // name, "-i", tx, rest
	if len(parts) < 3 || parts[1] != "-i" {
		return string(b), "", fmt.Errorf("engine got a command without -i: %q", b)
	}
	cmd = parts[0]
	if len(parts) == 4 {
		cmd += " " + parts[3]
	}
	return cmd, parts[2], nil
}

// isConnClosed reports whether err is the expected result of the test (or the
// debugger) closing the engine connection, so a read helper must not call
// t.Errorf after the test has completed (which panics the whole binary).
func isConnClosed(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

// drain reads and discards the commands the debugger sends.
func (e *fakeEngine) drain() {
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := e.conn.Read(buf); err != nil {
				return
			}
		}
	}()
}

func TestReadPacketNegativeLength(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur.r = bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		_, _ = eng.conn.Write([]byte("-1\x00"))
	}()

	got, err := s.cur.readPacket()
	if err == nil || !strings.Contains(err.Error(), "bad length -1") || got != "" {
		t.Fatalf("readPacket = %q, %v; want a negative length error", got, err)
	}
}

func TestReadPacketTooLarge(t *testing.T) {
	for _, length := range []string{"67108865", "9999999999", "999999999999999"} {
		t.Run(length, func(t *testing.T) {
			eng, conn := newPipe(t)
			s := newSession("/l", "/d")
			s.cur.r = bufio.NewReader(conn)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			go func() {
				_, _ = eng.conn.Write([]byte(length + "\x00"))
			}()

			got, err := s.cur.readPacket()
			if err == nil || !strings.Contains(err.Error(), "max 67108864") || got != "" {
				t.Fatalf("readPacket = %q, %v; want an error that names the maximum length", got, err)
			}
		})
	}
}

func TestReadPacketEmptyLength(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur.r = bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		_, _ = eng.conn.Write([]byte("\x00"))
	}()

	got, err := s.cur.readPacket()
	if err == nil || !strings.Contains(err.Error(), "bad length") || got != "" {
		t.Fatalf("readPacket = %q, %v; want an empty length error", got, err)
	}
}

func TestReadPacketMissingTrailingNul(t *testing.T) {
	for _, tc := range []struct {
		name    string
		packet  string
		wantErr string
	}{
		{"non-NUL byte", "3\x00abcX", "expected NUL"},
		{"EOF", "3\x00abc", "read trailing NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, conn := newPipe(t)
			s := newSession("/l", "/d")
			s.cur.r = bufio.NewReader(conn)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			go func() {
				_, _ = eng.conn.Write([]byte(tc.packet))
				_ = eng.conn.Close()
			}()

			got, err := s.cur.readPacket()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != "" {
				t.Fatalf("readPacket = %q, %v; want %q", got, err, tc.wantErr)
			}
			if tc.name == "EOF" && !errors.Is(err, io.EOF) {
				t.Fatalf("error = %v, want a wrapped EOF", err)
			}
		})
	}
}

func TestRawLockedBadLengthClosesConn(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	go func() {
		_, _ = bufio.NewReader(eng.conn).ReadString(0) // wait for eval
		_, _ = eng.conn.Write([]byte("-1\x00"))
	}()

	r, raw, err := s.cmd("eval", "-- x")
	if err == nil || !strings.Contains(err.Error(), "bad length -1") || r != nil || raw != "" {
		t.Fatalf("cmd = %+v, %q, %v; want a negative length error", r, raw, err)
	}
	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, conn nil = %v", s.cur.state, !s.cur.live())
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := eng.conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("engine read = %v, want EOF after the debugger closes the connection", err)
	}
}

func TestRawLockedMalformedResponse(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.startReader()
	go func() {
		_, _ = bufio.NewReader(eng.conn).ReadString(0)                  // wait for eval
		eng.send(xmlProlog + `<response command="eval" status="break"`) // truncated XML
	}()

	r, raw, err := s.cmd("eval", "-- x")
	if err == nil {
		t.Fatalf("want an error for malformed XML, got response %+v", r)
	}
	if !strings.Contains(err.Error(), "parse eval response") {
		t.Fatalf("error should name the command, got %v", err)
	}
	if r != nil || !strings.Contains(raw, "<response") {
		t.Fatalf("want nil response and the raw packet, got %+v / %q", r, raw)
	}
	if s.cur.state != "started" {
		t.Fatalf("a malformed response must not change the state, got %q", s.cur.state)
	}
}

func TestRawLockedWellFormedResponse(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.startReader()
	go func() {
		_, _ = bufio.NewReader(eng.conn).ReadString(0) // wait for run
		eng.send(xmlProlog + `<response command="run" transaction_id="1" status="break"/>`)
	}()

	r, _, err := s.cmd("run", "")
	if err != nil || r == nil || r.Status != "break" || s.cur.state != "break" {
		t.Fatalf("got %+v, %v, state %q", r, err, s.cur.state)
	}
}

func TestRawLockedSkipsStreamPackets(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.file, s.cur.line = "/l/a.php", 3
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	go func() {
		eng.readCmd()
		eng.send(xmlProlog + `<stream type="stdout" encoding="base64">T1VUCg==</stream>`)
		eng.send(xmlProlog + `<stream type="stdout" encoding="base64">T1VUCg==<message filename="file:///d/other.php" lineno="99"/></stream>`)
		eng.send(xmlProlog + `<response command="step_over" transaction_id="1" status="break" reason="ok"/>`)
	}()

	r, _, err := s.cmd("step_over", "")
	if err != nil || r == nil || r.Status != "break" || s.cur.state != "break" {
		t.Fatalf("got %+v, %v, state %q", r, err, s.cur.state)
	}
	// The real reply is a step reply without a location, so it clears the old one
	// (#218); the skipped stream must not set its own location instead.
	if s.cur.file != "" || s.cur.line != 0 {
		t.Fatalf("location = %s:%d; want the break reply to clear it and the skipped stream not to set it", s.cur.file, s.cur.line)
	}
}

func TestRawLockedSkipsNotify(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.file, s.cur.line = "/l/a.php", 3
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	go func() {
		eng.readCmd()
		eng.send(xmlProlog + `<notify name="breakpoint_resolved"><message filename="file:///d/other.php" lineno="99"/></notify>`)
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="1" id="70001"/>`)
	}()

	r, _, err := s.cmd("breakpoint_set", "-t line -f file:///d/a.php -n 3")
	if err != nil || r == nil || r.ID != "70001" {
		t.Fatalf("got %+v, %v", r, err)
	}
	if s.cur.file != "/l/a.php" || s.cur.line != 3 {
		t.Fatalf("location = %s:%d; a skipped notify must not change it", s.cur.file, s.cur.line)
	}
}

func TestRawLockedSkipsUnsolicitedResponse(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.file, s.cur.line = "/l/a.php", 3
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	go func() {
		eng.readCmd()
		eng.send(xmlProlog + `<response command="frobnicate" transaction_id="1"><error code="4"><message>unimplemented command</message></error></response>`)
		eng.readCmd()
		eng.send(xmlProlog + `<response status="stopping" reason="ok"><message filename="file:///d/other.php" lineno="99"/></response>`)
		eng.send(xmlProlog + `<response command="stack_get" transaction_id="2"><stack where="{main}" level="0" filename="file:///d/a.php" lineno="3"/></response>`)
	}()

	if _, _, err := s.cmd("frobnicate", ""); err == nil {
		t.Fatal("frobnicate = nil error, want the engine error")
	}
	r, _, err := s.cmd("stack_get", "")
	if err != nil || r == nil || len(r.Stacks) != 1 {
		t.Fatalf("got %+v, %v; want one stack frame", r, err)
	}
	if s.cur.state == "stopping" {
		t.Fatalf("state = %q; an unsolicited response must not be adopted", s.cur.state)
	}
	if s.cur.file != "/l/a.php" || s.cur.line != 3 {
		t.Fatalf("location = %s:%d; an unsolicited response must not change it", s.cur.file, s.cur.line)
	}
}

func TestRawLockedSkipsWrongTransactionID(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	s.cur.file, s.cur.line = "/l/a.php", 3
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.cur.startReader()
	go func() {
		eng.readCmd()
		eng.send(xmlProlog + `<response command="status" transaction_id="99" status="stopping"><message filename="file:///d/other.php" lineno="99"/></response>`)
		eng.send(xmlProlog + `<response command="run" transaction_id="1" status="break"/>`)
	}()

	r, _, err := s.cmd("run", "")
	if err != nil || r == nil || r.Status != "break" {
		t.Fatalf("got %+v, %v; want the real reply", r, err)
	}
	if s.cur.state == "stopping" {
		t.Fatalf("state = %q; a wrong transaction_id must not be adopted", s.cur.state)
	}
	// The real reply is a step reply without a location, so it clears the old one
	// (#218); the wrong transaction_id must not set its own location instead.
	if s.cur.file != "" || s.cur.line != 0 {
		t.Fatalf("location = %s:%d; want the break reply to clear it and the wrong transaction_id not to set it", s.cur.file, s.cur.line)
	}
}

func TestRawLockedTooManySkippedPackets(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "started"
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	s.cur.startReader()
	go func() {
		eng.readCmd()
		for i := 0; i < maxSkippedPackets; i++ {
			eng.send(xmlProlog + `<stream type="stdout" encoding="base64">T1VUCg==</stream>`)
		}
	}()

	_, _, err := s.cmd("run", "")
	if err == nil || !strings.Contains(err.Error(), "no response with transaction_id 1") {
		t.Fatalf("err = %v; want the skipped-packet limit error", err)
	}
}

func TestRawLockedReturnsDBGpError(t *testing.T) {
	// Exercises the production command path (cmd): an engine <error> is
	// returned with its code and message, the state/location are still applied,
	// and the session stays usable.
	s, eng := newActivePipe(t)
	response := `<response command="run" transaction_id="1" status="break"><message filename="file:///d/a.php" lineno="9"/>` +
		`<error code="5"><message><![CDATA[ command is not available ]]></message></error></response>`
	go eng.respond(response, `<response command="stack_get" status="break"/>`)

	r, raw, err := s.cmd("run", "")
	if err == nil || err.Error() != "run error 5: command is not available" {
		t.Fatalf("cmd error = %v, want the engine code and message", err)
	}
	if r == nil || r.Error == nil || r.Error.Code != "5" || raw != xmlProlog+response {
		t.Fatalf("cmd = %+v, %q; want the parsed response and raw XML", r, raw)
	}
	if s.cur.state != "break" || !s.cur.live() || s.cur.file != "/l/a.php" || s.cur.line != 9 {
		t.Fatalf("state = %q, conn nil = %v, location = %s", s.cur.state, !s.cur.live(), s.cur.location())
	}
	if _, err := s.Stack(); err != nil {
		t.Fatalf("the session must remain usable after an engine error: %v", err)
	}
}

func TestSetBreakpointEncodesPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		file string
		uri  string
	}{
		{"spaces", "my dir/a b.php", "file:///d/my%20dir/a%20b.php"},
		{"reserved characters", `my dir/100%#?"\.php`, "file:///d/my%20dir/100%25%23%3F%22%5C.php"},
		{"non-ASCII", "my dir/żółć.php", "file:///d/my%20dir/%C5%BC%C3%B3%C5%82%C4%87.php"},
	} {
		for _, queued := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/queued=%v", tc.name, queued), func(t *testing.T) {
				eng, conn := newPipe(t)
				s := newSession("/l", "/d")
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				tx := 1
				if queued {
					tx = 7
					if _, err := s.SetBreakpoint(bp{file: tc.file, line: 3}); err != nil {
						t.Fatal(err)
					}
				} else {
					s.cur = newEngineConn(s, conn)
					s.cur.state = "started"
					s.cur.startReader()
				}
				command := fmt.Sprintf("breakpoint_set -i %d -t line -f \"%s\" -n 3\x00", tx, tc.uri)
				go func() {
					if queued {
						eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
						eng.respond(
							`<response command="feature_set" success="1"/>`,
							`<response command="feature_set" success="1"/>`,
							`<response command="feature_set" success="1"/>`,
							`<response command="feature_set" success="1"/>`,
							`<response command="feature_set" success="1"/>`,
							featureAsyncResponse,
						)
					}
					eng.respondTo(command, `<response command="breakpoint_set" id="7"/>`)
				}()

				if queued {
					s.adopt(conn)
				} else if _, err := s.SetBreakpoint(bp{file: tc.file, line: 3}); err != nil {
					t.Fatal(err)
				}
				if len(s.pending) != 1 || engineIDAt(s, 0) != "7" || s.pending[0].file != "/d/"+tc.file {
					t.Fatalf("pending = %+v; want the original path and engine id 7", s.pending)
				}
			})
		}
	}
}

func TestSetBreakpointEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="breakpoint_set"><error code="200"><message>breakpoint could not be set</message></error></response>`)

	text, err := s.SetBreakpoint(bp{file: "a.php", line: 3})
	if err == nil || err.Error() != "breakpoint_set error 200: breakpoint could not be set" || text != "" {
		t.Fatalf("SetBreakpoint = %q, %v; want the engine error", text, err)
	}
	if len(s.pending) != 0 {
		t.Fatalf("a rejected live breakpoint must not be stored, got %+v", s.pending)
	}
}

func TestBreakpointListNoSessionShowsQueued(t *testing.T) {
	s := newSession("/home/dev/app", "/var/www/app")
	for _, p := range []bp{{file: "src/Foo.php", line: 10}, {file: "src/Bar.php", line: 20}} {
		if _, err := s.SetBreakpoint(bp{file: p.file, line: p.line}); err != nil {
			t.Fatal(err)
		}
	}

	text, err := s.BreakpointList()
	want := "queued q1 /home/dev/app/src/Foo.php:10\nqueued q2 /home/dev/app/src/Bar.php:20\n"
	if err != nil || text != want {
		t.Fatalf("BreakpointList = %q, %v; want %q without an error", text, err, want)
	}
}

func TestBreakpointListNoSessionEmpty(t *testing.T) {
	s := newSession("/home/dev/app", "/var/www/app")

	text, err := s.BreakpointList()
	if err != nil || text != "(none)" {
		t.Fatalf("BreakpointList = %q, %v; want (none) without an error", text, err)
	}
}

func TestBreakpointListNoSessionRetainsRejected(t *testing.T) {
	s := newSession("/home/dev/app", "/var/www/app")
	s.pending = []bp{
		applied(s, "1", bp{file: "/var/www/app/a.php", line: 3, qid: "q1"}),
		rejected(s, "breakpoint_set error 200: breakpoint could not be set", bp{file: "/var/www/app/b.php", line: 5, qid: "q2"}),
	}

	text, err := s.BreakpointList()
	want := "queued q1 /home/dev/app/a.php:3\n" +
		"rejected q2 /home/dev/app/b.php:5: breakpoint_set error 200: breakpoint could not be set\n"
	if err != nil || text != want {
		t.Fatalf("BreakpointList = %q, %v; want %q without an error", text, err, want)
	}
}

func TestBreakpointListWithSessionMergesQueued(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/home/dev/app", "/var/www/app")
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///var/www/app/index.php"/>`)
		eng.respond(
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			featureAsyncResponse,
			`<response command="breakpoint_set" id="1"/>`,
			`<response command="breakpoint_list"><breakpoint id="1" state="enabled" filename="file:///var/www/app/a.php" lineno="3"/></response>`,
		)
	}()

	s.adopt(conn)
	if !s.cur.live() || engineIDAt(s, 0) != "1" {
		t.Fatalf("adopt: conn nil = %v, pending = %+v; want an applied breakpoint", !s.cur.live(), s.pending)
	}
	s.pending = append(s.pending,
		bp{file: "/var/www/app/b.php", line: 5, qid: "q2"},
		rejected(s, "breakpoint_set error 200: breakpoint could not be set", bp{file: "/var/www/app/c.php", line: 7, qid: "q3"}),
	)

	text, err := s.BreakpointList()
	want := "id=1 enabled /home/dev/app/a.php:3 hits=0\nqueued q2 /home/dev/app/b.php:5\n" +
		"rejected q3 /home/dev/app/c.php:7: breakpoint_set error 200: breakpoint could not be set\n"
	if err != nil || text != want {
		t.Fatalf("BreakpointList = %q, %v; want %q without an error or duplicate", text, err, want)
	}
}

func TestBreakpointListUndecodableCondition(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="breakpoint_list">` +
		`<breakpoint id="1" state="enabled" filename="file:///d/a.php" lineno="3"><expression>not base64!</expression></breakpoint>` +
		`<breakpoint id="2" state="enabled" filename="file:///d/b.php" lineno="4"><expression>JGkgPT0gNQ==</expression></breakpoint>` +
		`</response>`)

	text, err := s.BreakpointList()
	want := "id=1 enabled /l/a.php:3 if (raw: not base64!) hits=0\nid=2 enabled /l/b.php:4 if $i == 5 hits=0\n"
	if err != nil || text != want {
		t.Fatalf("BreakpointList = %q, %v; want %q", text, err, want)
	}
}

func TestBreakpointListWithSessionEmpty(t *testing.T) {
	for _, pending := range [][]bp{nil, {{file: "/d/a.php", line: 3, qid: "q1"}}} {
		s, eng := newActivePipe(t)
		s.pending = pending
		s.cur.setEngineBP("q1", engineBP{id: "1"})
		go eng.respond(`<response command="breakpoint_list"/>`)

		text, err := s.BreakpointList()
		if err != nil || text != "(none)" {
			t.Fatalf("BreakpointList with pending %+v = %q, %v; want (none) without an error", pending, text, err)
		}
	}
}

func TestBreakpointListEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	s.pending = []bp{{file: "/d/a.php", line: 3}}
	go eng.respond(`<response command="breakpoint_list"><error code="5"><message>command is not available</message></error></response>`)

	text, err := s.BreakpointList()
	if err == nil || err.Error() != "breakpoint_list error 5: command is not available" || text != "" {
		t.Fatalf("BreakpointList = %q, %v; want the engine error, not queued breakpoints", text, err)
	}
}

func TestBreakpointRemoveQueuedNoSession(t *testing.T) {
	s := newSession("/home/dev/app", "/var/www/app")
	first, err := s.SetBreakpoint(bp{file: "src/Foo.php", line: 10})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.SetBreakpoint(bp{file: "src/Bar.php", line: 20})
	if err != nil {
		t.Fatal(err)
	}
	if first != "breakpoint queued q1 /home/dev/app/src/Foo.php:10 (applied on next session)" ||
		second != "breakpoint queued q2 /home/dev/app/src/Bar.php:20 (applied on next session)" {
		t.Errorf("SetBreakpoint replies = %q, %q; want distinct local handles", first, second)
	}

	text, err := s.BreakpointRemove("q1")
	if err != nil || text != "removed q1" {
		t.Fatalf("BreakpointRemove = %q, %v; want removed q1 without a session", text, err)
	}
	if !strings.Contains(s.Status(), "breakpoints=1") || len(s.pending) != 1 ||
		s.pending[0].file != "/var/www/app/src/Bar.php" || s.pending[0].line != 20 {
		t.Fatalf("Status = %q, pending = %+v; want only the second breakpoint", s.Status(), s.pending)
	}
	text, err = s.BreakpointList()
	if err != nil || text != "queued q2 /home/dev/app/src/Bar.php:20\n" {
		t.Fatalf("BreakpointList = %q, %v; want the remaining handle and host path", text, err)
	}
}

func TestBreakpointRemoveEmptyIDNoStateChange(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%v", active), func(t *testing.T) {
			s := newSession("/l", "/d")
			for _, file := range []string{"a.php", "b.php"} {
				if _, err := s.SetBreakpoint(bp{file: file, line: 3}); err != nil {
					t.Fatal(err)
				}
			}
			if active {
				eng, conn := newPipe(t)
				s.cur = newEngineConn(s, conn)
				s.cur.state = "started"
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				go eng.respond(`<response command="breakpoint_remove"/>`)
			}
			before, status, tx := pendingEntries(s), s.Status(), s.cur.tx

			text, err := s.BreakpointRemove("")
			if err == nil || err.Error() != "id required" || text != "" {
				t.Errorf("BreakpointRemove = %q, %v; want an id required error", text, err)
			}
			if !slices.Equal(pendingEntries(s), before) || s.Status() != status || s.cur.tx != tx {
				t.Fatalf("Status = %q, pending = %+v, tx = %d; empty id must not change state", s.Status(), s.pending, s.cur.tx)
			}
		})
	}
}

func TestBreakpointRemoveRejectsInvalidID(t *testing.T) {
	for _, id := range []string{"abc", "q99", "1 -d 2", "1\x00stop", "-1", "+1", "1.0", " 1", "1 ", "١"} {
		for _, active := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/active=%v", id, active), func(t *testing.T) {
				s := newSession("/l", "/d")
				if active {
					s, _ = newActivePipe(t)
				}
				s.pending = []bp{applied(s, "1001", bp{file: "/d/a.php", line: 3, qid: "q1"})}
				before, status := pendingEntries(s), s.Status()

				text, err := s.BreakpointRemove(id)
				if err == nil || !strings.Contains(err.Error(), "numeric") || text != "" {
					t.Fatalf("BreakpointRemove = %q, %v; want a numeric id error", text, err)
				}
				if !slices.Equal(pendingEntries(s), before) || s.Status() != status || s.cur.tx != 0 {
					t.Fatalf("Status = %q, pending = %+v, tx = %d; an invalid id must not change state", s.Status(), s.pending, s.cur.tx)
				}
			})
		}
	}
}

func TestBreakpointRemoveRejectsInvalidEngineID(t *testing.T) {
	s, _ := newActivePipe(t)
	s.pending = []bp{applied(s, "1001 -d 2", bp{file: "/d/a.php", line: 3, qid: "q1"})}
	before := pendingEntries(s)

	text, err := s.BreakpointRemove("q1")
	if err == nil || !strings.Contains(err.Error(), "numeric") || text != "" || !slices.Equal(pendingEntries(s), before) || s.cur.tx != 0 {
		t.Fatalf("BreakpointRemove = %q, %v; pending = %+v, tx = %d; want rejection of the invalid engine id", text, err, s.pending, s.cur.tx)
	}
}

func TestBreakpointRemoveNumericID(t *testing.T) {
	for _, id := range []string{"0", "001", "184467440737095516160"} {
		t.Run(id, func(t *testing.T) {
			s, eng := newActivePipe(t)
			go eng.respondTo("breakpoint_remove -i 1 -d "+id+"\x00", `<response command="breakpoint_remove"/>`)

			text, err := s.BreakpointRemove(id)
			if err != nil || text != "removed "+id {
				t.Fatalf("BreakpointRemove = %q, %v; want removal of the numeric id", text, err)
			}
		})
	}
}

func TestBreakpointRemoveEngineErrorKeepsState(t *testing.T) {
	for _, id := range []string{"1001", "q1", "9001"} {
		t.Run(id, func(t *testing.T) {
			engineID := id
			if id == "q1" {
				engineID = "1001"
			}
			eng, conn := newPipe(t)
			s := newSession("/l", "/d")
			if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			command := make(chan string, 1)
			go func() {
				eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
				eng.respond(
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					featureAsyncResponse,
					`<response command="breakpoint_set" id="1001"/>`,
				)
				line, err := bufio.NewReader(eng.conn).ReadString(0)
				if err != nil {
					t.Errorf("engine read: %v", err)
					return
				}
				command <- line
				eng.send(xmlProlog + withTx(`<response command="breakpoint_remove"><error code="205"><message>no such breakpoint</message></error></response>`, txOf(line)))
				eng.respond(`<response command="breakpoint_list"><breakpoint id="1001" state="enabled" filename="file:///d/a.php" lineno="3"/></response>`)
			}()
			s.adopt(conn)
			if len(s.pending) != 1 || engineIDAt(s, 0) != "1001" || !s.cur.live() {
				t.Fatalf("adopt: conn nil = %v, pending = %+v; want an applied breakpoint", !s.cur.live(), s.pending)
			}
			before, status := pendingEntries(s), s.Status()

			text, err := s.BreakpointRemove(id)
			if err == nil || err.Error() != "breakpoint_remove error 205: no such breakpoint" || text != "" {
				t.Fatalf("BreakpointRemove = %q, %v; want the engine error", text, err)
			}
			if !slices.Equal(pendingEntries(s), before) || s.Status() != status {
				t.Fatalf("Status = %q, pending = %+v; an engine error must retain the local breakpoint", s.Status(), s.pending)
			}
			select {
			case line := <-command:
				if line != "breakpoint_remove -i 8 -d "+engineID+"\x00" {
					t.Fatalf("engine command = %q; want engine id %s", line, engineID)
				}
			default:
				t.Fatal("the engine did not receive breakpoint_remove")
			}
			text, err = s.BreakpointList()
			if err != nil || text != "id=1001 enabled /l/a.php:3 hits=0\n" {
				t.Fatalf("BreakpointList = %q, %v; want the retained engine breakpoint", text, err)
			}
		})
	}
}

func TestBreakpointRemoveWireErrorKeepsState(t *testing.T) {
	for _, failure := range []string{"write", "read", "XML"} {
		t.Run(failure, func(t *testing.T) {
			s, eng := newActivePipe(t)
			s.pending = []bp{applied(s, "1001", bp{file: "/d/a.php", line: 3, qid: "q1"})}
			before := pendingEntries(s)
			switch failure {
			case "write":
				_ = eng.conn.Close()
			case "read":
				go func() {
					if _, err := bufio.NewReader(eng.conn).ReadString(0); err != nil {
						return
					}
					_ = eng.conn.Close()
				}()
			case "XML":
				go eng.respond(`<response command="breakpoint_remove"`)
			}

			text, err := s.BreakpointRemove("q1")
			if err == nil || text != "" || !slices.Equal(pendingEntries(s), before) {
				t.Fatalf("BreakpointRemove = %q, %v; pending = %+v; a wire error must retain the local breakpoint", text, err, s.pending)
			}
		})
	}
}

func TestBreakpointRemoveModes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		id       string
		engineID string
		active   bool
		applied  bool
		rejected bool
		wantErr  string
		wantKept bool
	}{
		{name: "queued with session", id: "q1", active: true},
		{name: "rejected with session", id: "q1", active: true, rejected: true},
		{name: "applied by engine id", id: "1001", engineID: "1001", active: true, applied: true},
		{name: "applied by handle", id: "q1", engineID: "1001", active: true, applied: true},
		{name: "applied without session by engine id", id: "1001", applied: true},
		{name: "applied without session by handle", id: "q1", applied: true},
		{name: "unknown with session", id: "9001", engineID: "9001", active: true, applied: true, wantKept: true},
		{name: "unknown without session", id: "9001", applied: true, wantErr: "no active session", wantKept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession("/l", "/d")
			if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
				t.Fatal(err)
			}
			if tc.applied {
				s.cur.setEngineBP(s.pending[0].qid, engineBP{id: "1001"})
			}
			if tc.rejected {
				s.cur.setEngineBP(s.pending[0].qid, engineBP{err: "breakpoint_set error 200: breakpoint could not be set"})
			}
			command := make(chan string, 1)
			if tc.active {
				eng, conn := newPipe(t)
				bps := s.cur.copyBPs()
				s.cur = newEngineConn(s, conn)
				s.cur.state, s.cur.bps = "started", bps
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				s.cur.startReader()
				go func() {
					line, err := bufio.NewReader(eng.conn).ReadString(0)
					if err != nil {
						return
					}
					command <- line
					eng.send(xmlProlog + withTx(`<response command="breakpoint_remove"/>`, txOf(line)))
				}()
			}
			var wantPending []pendingEntry
			if tc.wantKept {
				wantPending = pendingEntries(s)
			}

			text, err := s.BreakpointRemove(tc.id)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || text != "" {
					t.Fatalf("BreakpointRemove = %q, %v; want %q", text, err, tc.wantErr)
				}
			} else if err != nil || text != "removed "+tc.id {
				t.Fatalf("BreakpointRemove = %q, %v; want removed %s", text, err, tc.id)
			}
			if !slices.Equal(pendingEntries(s), wantPending) {
				t.Fatalf("pending = %+v; want %+v", s.pending, wantPending)
			}
			if tc.engineID == "" {
				if s.cur.tx != 0 {
					t.Fatalf("tx = %d; local removal must not send an engine command", s.cur.tx)
				}
			} else {
				select {
				case line := <-command:
					if line != "breakpoint_remove -i 1 -d "+tc.engineID+"\x00" {
						t.Fatalf("engine command = %q; want engine id %s", line, tc.engineID)
					}
				default:
					t.Fatal("the engine did not receive breakpoint_remove")
				}
			}
		})
	}
}

func TestBreakpointHandlesNotReused(t *testing.T) {
	s := newSession("/l", "/d")
	for _, file := range []string{"a.php", "b.php"} {
		if _, err := s.SetBreakpoint(bp{file: file, line: 3}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.BreakpointRemove("q1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetBreakpoint(bp{file: "c.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	text, err := s.BreakpointList()
	if err != nil || text != "queued q2 /l/b.php:3\nqueued q3 /l/c.php:3\n" {
		t.Fatalf("BreakpointList = %q, %v; handles must stay stable after removal", text, err)
	}
	if _, err := s.BreakpointClearAll(); err != nil {
		t.Fatal(err)
	}
	text, err = s.SetBreakpoint(bp{file: "d.php", line: 3})
	if err != nil || text != "breakpoint queued q4 /l/d.php:3 (applied on next session)" {
		t.Fatalf("SetBreakpoint = %q, %v; a cleared handle must not be reused", text, err)
	}
}

func TestBreakpointHandleAcrossSessions(t *testing.T) {
	s := newSession("/l", "/d")
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"1001", "2001"} {
		eng, conn := newPipe(t)
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		command := make(chan string, 1)
		go func() {
			eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
			eng.respond(
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				featureAsyncResponse,
				`<response command="breakpoint_set" id="`+id+`"/>`,
			)
			if i == 0 {
				eng.respond(`<response command="detach"/>`)
				return
			}
			line, err := bufio.NewReader(eng.conn).ReadString(0)
			if err != nil {
				t.Errorf("engine read: %v", err)
				return
			}
			command <- line
			eng.send(xmlProlog + withTx(`<response command="breakpoint_remove"/>`, txOf(line)))
		}()
		s.adopt(conn)
		if len(s.pending) != 1 || s.pending[0].qid != "q1" || engineIDAt(s, 0) != id {
			t.Fatalf("pending = %+v; want stable handle q1 and current engine id %s", s.pending, id)
		}
		if i == 0 {
			if _, err := s.Detach(); err != nil {
				t.Fatal(err)
			}
			text, err := s.BreakpointList()
			if err != nil || text != "queued q1 /l/a.php:3\n" {
				t.Fatalf("BreakpointList = %q, %v; want the same handle after detach", text, err)
			}
			continue
		}

		text, err := s.BreakpointRemove("q1")
		if err != nil || text != "removed q1" || len(s.pending) != 0 {
			t.Fatalf("BreakpointRemove = %q, %v; pending = %+v; want removal by the original handle", text, err, s.pending)
		}
		select {
		case line := <-command:
			if line != "breakpoint_remove -i 8 -d 2001\x00" {
				t.Fatalf("engine command = %q; want the current engine id 2001", line)
			}
		default:
			t.Fatal("the engine did not receive breakpoint_remove")
		}
	}
}

func TestBreakpointClearAllBestEffort(t *testing.T) {
	s, eng := newActivePipe(t)
	s.pending = []bp{
		{file: "/d/a.php", line: 3, qid: "q1"},
		applied(s, "1001", bp{file: "/d/b.php", line: 4, qid: "q2"}),
		applied(s, "1002", bp{file: "/d/c.php", line: 5, qid: "q3"}),
		rejected(s, "breakpoint_set error 200: breakpoint could not be set", bp{file: "/d/d.php", line: 6, qid: "q4"}),
	}
	go eng.respond(
		`<response command="breakpoint_remove"><error code="205"><message>no such breakpoint</message></error></response>`,
		`<response command="breakpoint_remove"><error code="206"><message>breakpoint could not be removed</message></error></response>`,
	)

	text, err := s.BreakpointClearAll()
	want := "cleared 4 breakpoint(s)" +
		"\nnote: the engine did not remove breakpoint q2 /l/b.php:4: breakpoint_remove error 205: no such breakpoint" +
		"\nnote: the engine did not remove breakpoint q3 /l/c.php:5: breakpoint_remove error 206: breakpoint could not be removed"
	if err != nil || text != want || len(s.pending) != 0 || s.cur.tx != 2 {
		t.Fatalf("BreakpointClearAll = %q, %v; pending = %+v, tx = %d; want %q and best-effort removal of all entries", text, err, s.pending, s.cur.tx, want)
	}
}

func TestBreakpointClearAllRejectsInvalidEngineID(t *testing.T) {
	s, _ := newActivePipe(t)
	s.pending = []bp{
		applied(s, "1001", bp{file: "/d/a.php", line: 3, qid: "q1"}),
		applied(s, "1002\x00stop", bp{file: "/d/b.php", line: 4, qid: "q2"}),
	}
	before := pendingEntries(s)

	text, err := s.BreakpointClearAll()
	if err == nil || !strings.Contains(err.Error(), "numeric") || text != "" || !slices.Equal(pendingEntries(s), before) || s.cur.tx != 0 {
		t.Fatalf("BreakpointClearAll = %q, %v; pending = %+v, tx = %d; want rejection before any state change", text, err, s.pending, s.cur.tx)
	}
}

func TestPropertySetQuotesName(t *testing.T) {
	for _, tc := range []struct{ name, arg string }{
		{"$x", `"$x"`},
		{"$arr['a b']", `"$arr['a b']"`},
		{`$arr["k"]`, `"$arr[\"k\"]"`},
		{`$arr['a\b']`, `"$arr['a\\b']"`},
		{`$arr["a\b"]`, `"$arr[\"a\\b\"]"`},
		{"$arr['żółć']", `"$arr['żółć']"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			go eng.respondTo("property_set -i 1 -n "+tc.arg+" -- OTk=\x00", `<response command="property_set" success="1"/>`)

			text, err := s.PropertySet(tc.name, "99")
			if err != nil || text != tc.name+" = 99" {
				t.Fatalf("PropertySet = %q, %v; want a successful assignment", text, err)
			}
		})
	}
}

func TestPropertyNamesRejectNUL(t *testing.T) {
	for _, method := range []string{"get", "set"} {
		t.Run(method, func(t *testing.T) {
			s, _ := newActivePipe(t)
			var text string
			var err error
			if method == "get" {
				text, err = s.PropertyGet("$x\x00stop", 0, 0, defaultMaxDepth, 4096, 0)
			} else {
				text, err = s.PropertySet("$x\x00stop", "99")
			}
			if err == nil || err.Error() != "name must not contain NUL" || text != "" || s.cur.tx != 0 || s.cur.state != "started" {
				t.Fatalf("Property%s = %q, %v; tx = %d, state = %q; want a NUL error without a command", method, text, err, s.cur.tx, s.cur.state)
			}
		})
	}
}

func TestPropertySetEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="property_set" success="0"><error code="300"><message>can not get property</message></error></response>`)

	text, err := s.PropertySet("$x", "42")
	if err == nil || err.Error() != "property_set error 300: can not get property" || text != "" {
		t.Fatalf("PropertySet = %q, %v; want the engine error", text, err)
	}
}

func TestPropertySetSuccessZero(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="property_set" success="0"/>`)

	text, err := s.PropertySet("$x", "42")
	if err == nil || !strings.Contains(err.Error(), "property_set") || !strings.Contains(err.Error(), `success="0"`) || text != "" {
		t.Fatalf("PropertySet = %q, %v; want an error for success=0", text, err)
	}
}

func TestPropertySetSuccess(t *testing.T) {
	for _, attrs := range []string{` success="1"`, ""} {
		t.Run(attrs, func(t *testing.T) {
			s, eng := newActivePipe(t)
			go eng.respond(`<response command="property_set"` + attrs + `/>`)

			text, err := s.PropertySet("$x", "42")
			if err != nil || text != "$x = 42" {
				t.Fatalf("PropertySet = %q, %v; want a successful assignment", text, err)
			}
		})
	}
}

func TestPropertyGetQuotesName(t *testing.T) {
	for _, tc := range []struct{ name, arg string }{
		{"$x", `"$x"`},
		{"$arr['a b']", `"$arr['a b']"`},
		{`$arr["k"]`, `"$arr[\"k\"]"`},
		{`$arr['a\b']`, `"$arr['a\\b']"`},
		{`$arr["a\b"]`, `"$arr[\"a\\b\"]"`},
		{"$arr['żółć']", `"$arr['żółć']"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			go eng.respondTo("property_get -i 1 -d 2 -p 0 -m 4096 -n "+tc.arg+"\x00", `<response command="property_get"><property name="$x" fullname="$x" type="int">5</property></response>`)

			text, err := s.PropertyGet(tc.name, 2, 0, defaultMaxDepth, 4096, 0)
			if err != nil || text != "$x (int) = 5" {
				t.Fatalf("PropertyGet = %q, %v; want the property value", text, err)
			}
		})
	}
}

func TestPropertyGetQuotesNameAndSendsPage(t *testing.T) {
	s, eng := newActivePipe(t)
	commands := answerSequence(eng, func(cmd string) string {
		if strings.HasPrefix(cmd, "property_get") {
			return `<response command="property_get"><property name="$weird" fullname="$weird[&quot;a b&quot;]" type="array" children="0" numchildren="0"/></response>`
		}
		return `<response command="feature_set" success="1"/>`
	}, 3)

	out, err := s.PropertyGet(`$weird["a b"]`, 1, 2, 1, 4096, 0)
	if err != nil {
		t.Fatalf("PropertyGet: %v", err)
	}
	var got []string
	for i := 0; i < 3; i++ {
		got = append(got, <-commands)
	}
	wantProp := `property_get -d 1 -p 2 -m 4096 -n "$weird[\"a b\"]"`
	found := false
	for _, cmd := range got {
		if cmd == wantProp {
			found = true
		}
	}
	if !found {
		t.Fatalf("engine commands = %q; want one to be %q", got, wantProp)
	}
	if !strings.Contains(out, `$weird["a b"] (array) 0 children`) {
		t.Fatalf("PropertyGet = %q", out)
	}
}

func TestPropertyGetOutputCut(t *testing.T) {
	long := strings.Repeat("x", 70000)
	enc := base64.StdEncoding.EncodeToString([]byte(long))
	s, eng := newActivePipe(t)
	go eng.respondTo("property_get -i 1 -d 0 -p 0 -m 4096 -n \"$big\"\x00", `<response command="property_get"><property name="$big" fullname="$big" type="string" encoding="base64">`+enc+`</property></response>`)

	out, err := s.PropertyGet("$big", 0, 0, defaultMaxDepth, 4096, 0)
	if err != nil {
		t.Fatalf("PropertyGet: %v", err)
	}
	note := "\n… (output cut at 64 KB)"
	if !strings.HasSuffix(out, note) {
		t.Fatalf("output does not end with the cut note: %q", out[len(out)-min(len(out), 80):])
	}
	if len(out) > maxPropertyOutput+len(note) {
		t.Fatalf("output length = %d; want at most %d plus the note", len(out), maxPropertyOutput)
	}
}

func TestPropertyGetDepthRestoresMaxDepth(t *testing.T) {
	for _, tc := range []struct {
		name string
		xml  string
		want bool // expect an error
	}{
		{"success", `<response command="property_get"><property name="$x" fullname="$x" type="int">1</property></response>`, false},
		{"engine error", `<response command="property_get"><error code="300"><message>can not get property</message></error></response>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			commands := answerSequence(eng, func(cmd string) string {
				if strings.HasPrefix(cmd, "property_get") {
					return tc.xml
				}
				return `<response command="feature_set" success="1"/>`
			}, 3)

			_, err := s.PropertyGet("$x", 0, 0, 5, 4096, 0)
			if tc.want && (err == nil || !strings.Contains(err.Error(), "300")) {
				t.Fatalf("PropertyGet error = %v; want an error with code 300", err)
			}
			if !tc.want && err != nil {
				t.Fatalf("PropertyGet error = %v", err)
			}
			want := []string{
				"feature_set -n max_depth -v 5",
				`property_get -d 0 -p 0 -m 4096 -n "$x"`,
				"feature_set -n max_depth -v 3",
			}
			for i, w := range want {
				if got := <-commands; got != w {
					t.Fatalf("command %d = %q; want %q", i, got, w)
				}
			}
		})
	}
}

func TestPropertyGetEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="property_get"><error code="300"><message>can not get property</message></error></response>`)

	text, err := s.PropertyGet("$missing", 0, 0, defaultMaxDepth, 4096, 0)
	if err == nil || err.Error() != "property_get error 300: can not get property" || text != "" {
		t.Fatalf("PropertyGet = %q, %v; want the engine error, not (not found)", text, err)
	}
}

func TestPropertyGetNoProperty(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="property_get"/>`)

	text, err := s.PropertyGet("$missing", 0, 0, defaultMaxDepth, 4096, 0)
	if err != nil || text != "(not found)" {
		t.Fatalf("PropertyGet = %q, %v; want (not found) without an engine error", text, err)
	}
}

func TestContextSendsContextID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		context int
		want    string
	}{
		{"locals", 0, "context_get -d 0"},
		{"superglobals", 1, "context_get -d 0 -c 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			commands := answerSequence(eng, func(string) string {
				return `<response command="context_get"/>`
			}, 1)

			if _, err := s.Context(0, tc.context); err != nil {
				t.Fatalf("Context: %v", err)
			}
			if got := <-commands; got != tc.want {
				t.Fatalf("engine command = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestContextRejectsBadID(t *testing.T) {
	const want = "context must be 0 (locals), 1 (superglobals) or 2 (constants)"
	for _, id := range []int{5, -1} {
		s := newSession("/l", "/d")
		text, err := s.Context(0, id)
		if err == nil || err.Error() != want || text != "" {
			t.Fatalf("Context(0, %d) = %q, %v; want %q", id, text, err, want)
		}
	}
}

func TestPropertyGetRejectsBadID(t *testing.T) {
	const want = "context must be 0 (locals), 1 (superglobals) or 2 (constants)"
	for _, id := range []int{5, -1} {
		s := newSession("/l", "/d")
		text, err := s.PropertyGet("$x", 0, 0, defaultMaxDepth, 4096, id)
		if err == nil || err.Error() != want || text != "" {
			t.Fatalf("PropertyGet(..., %d) = %q, %v; want %q", id, text, err, want)
		}
	}
}

func TestContextConstants(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("context_get -i 1 -d 0 -c 2\x00",
		`<response command="context_get">`+
			`<property name="MY_CONST" fullname="MY_CONST" type="string" size="5" facet="constant" encoding="base64"><![CDATA[aGVsbG8=]]></property>`+
			`<property name="MY_DEF" fullname="MY_DEF" type="int" facet="constant"><![CDATA[42]]></property>`+
			`</response>`)

	out, err := s.Context(0, 2)
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	for _, want := range []string{"MY_CONST (string) = hello", "MY_DEF (int) = 42"} {
		if !strings.Contains(out, want) {
			t.Fatalf("Context output = %q; want it to contain %q", out, want)
		}
	}
}

func TestContextConstantsEmpty(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("context_get -i 1 -d 0 -c 2\x00", `<response command="context_get"/>`)

	out, err := s.Context(0, 2)
	if err != nil || out != "(no user constants)" {
		t.Fatalf("Context(0, 2) = %q, %v; want (no user constants)", out, err)
	}
}

func TestPropertyGetSendsContextID(t *testing.T) {
	s, eng := newActivePipe(t)
	commands := answerSequence(eng, func(cmd string) string {
		if strings.HasPrefix(cmd, "property_get") {
			return `<response command="property_get"><property name="MY_CONST" fullname="MY_CONST" type="string" facet="constant"><![CDATA[hello]]></property></response>`
		}
		return `<response command="feature_set" success="1"/>`
	}, 3)

	out, err := s.PropertyGet("MY_CONST", 0, 0, 1, 4096, 2)
	if err != nil {
		t.Fatalf("PropertyGet: %v", err)
	}
	if !strings.Contains(out, "MY_CONST (string, constant)") || !strings.Contains(out, "hello") {
		t.Fatalf("PropertyGet = %q", out)
	}
	want := []string{
		"feature_set -n max_depth -v 1",
		`property_get -d 0 -c 2 -p 0 -m 4096 -n "MY_CONST"`,
		"feature_set -n max_depth -v 3",
	}
	for i, w := range want {
		if got := <-commands; got != w {
			t.Fatalf("command %d = %q; want %q", i, got, w)
		}
	}
}

func TestEvalEngineError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(`<response command="eval"><error code="206"><message><![CDATA[error evaluating code]]></message></error></response>`)

	text, err := s.Eval("invalid expression")
	if err == nil || err.Error() != "eval error 206: error evaluating code" || text != "" {
		t.Fatalf("Eval = %q, %v; want the existing eval error text", text, err)
	}
}

func TestAdoptRejectedPendingBreakpoint(t *testing.T) {
	for _, tc := range []struct {
		name  string
		inner string
	}{
		{"empty engine list", ""},
		{"accepted and rejected", `<breakpoint id="7" state="enabled" filename="file:///d/b.php" lineno="4"/>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, conn := newPipe(t)
			s := newSession("/l", "/d")
			if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
				t.Fatal(err)
			}
			responses := []string{
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set"><error code="3"><message>invalid arguments</message></error></response>`,
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				`<response command="feature_set" success="1"/>`,
				featureAsyncResponse,
				`<response command="breakpoint_set"><error code="200"><message>breakpoint could not be set</message></error></response>`,
			}
			if tc.inner != "" {
				if _, err := s.SetBreakpoint(bp{file: "b.php", line: 4}); err != nil {
					t.Fatal(err)
				}
				responses = append(responses, `<response command="breakpoint_set" id="7"/>`)
			}
			responses = append(responses, `<response command="breakpoint_list">`+tc.inner+`</response>`)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			go func() {
				eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
				eng.respond(responses...)
			}()
			var logs bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(oldWriter) })
			ready := s.ready

			s.adopt(conn)
			log.SetOutput(oldWriter)

			if s.cur.state != "started" || !s.cur.live() || s.handshakeError() != nil {
				t.Fatalf("state = %q, conn nil = %v, handshake error = %v", s.cur.state, !s.cur.live(), s.handshakeError())
			}
			if engineIDAt(s, 0) != "" {
				t.Fatalf("a rejected breakpoint must have no engine id, got %q", engineIDAt(s, 0))
			}
			select {
			case <-ready:
			default:
				t.Fatal("adopt must wake the waiters after a rejected breakpoint")
			}
			if !strings.Contains(logs.String(), "breakpoint /d/a.php:3 rejected: breakpoint_set error 200: breakpoint could not be set") {
				t.Fatalf("the rejected breakpoint was not logged: %q", logs.String())
			}
			text, err := s.BreakpointList()
			if err != nil || !strings.Contains(text, "rejected q1 /l/a.php:3") || !strings.Contains(text, "200: breakpoint could not be set") || strings.Contains(text, "queued q1 /l/a.php:3") {
				t.Fatalf("BreakpointList = %q, %v; want the rejected breakpoint and its error", text, err)
			}
			if tc.inner != "" && !strings.Contains(text, "id=7 enabled /l/b.php:4") {
				t.Fatalf("BreakpointList must retain accepted breakpoints, got %q", text)
			}
		})
	}
}

func TestAdoptLengthLineTooLong(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		// No NUL: adopt must fail without waiting for the handshake deadline.
		_, _ = eng.conn.Write([]byte(strings.Repeat("1", maxLengthLine+1)))
	}()

	s.adopt(conn)

	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, live = %v", s.cur.state, s.cur.live())
	}
	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "read init") || !strings.Contains(err.Error(), "length line longer than 20 bytes") {
		t.Fatalf("handshakeError = %v, want a read init error for a length line that is too long", err)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := eng.conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("engine read = %v, want EOF after the debugger closes the connection", err)
	}
}

func TestAdoptSessionStartedSanitizesFileuri(t *testing.T) {
	logs := captureLog(t)
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php&#10;state=break"/>`)
		eng.respond(
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			featureAsyncResponse,
			`<response command="breakpoint_set" id="7"/>`,
		)
	}()

	s.adopt(conn)

	if s.cur.state != "started" || !s.cur.live() || s.handshakeError() != nil {
		t.Fatalf("state = %q, live = %v, handshake error = %v", s.cur.state, s.cur.live(), s.handshakeError())
	}
	started := 0
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "session started:") {
			started++
			if !strings.Contains(line, "session started: /l/index.phpstate=break") {
				t.Errorf("session started line = %q; want the newline removed", line)
			}
		}
		if strings.HasPrefix(line, "state=break") {
			t.Errorf("forged log line %q", line)
		}
	}
	if started != 1 {
		t.Fatalf("log = %q; want one session started line", logs.String())
	}
}

func TestAdoptNegativeLengthInit(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	go func() {
		_, _ = eng.conn.Write([]byte("-1\x00"))
	}()

	s.adopt(conn)

	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, conn nil = %v", s.cur.state, !s.cur.live())
	}
	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "read init") || !strings.Contains(err.Error(), "bad length -1") {
		t.Fatalf("handshakeError = %v, want a read init error for a negative length", err)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := eng.conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("engine read = %v, want EOF after the debugger closes the connection", err)
	}
}

func TestAdoptMalformedInit(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	eng.drain()
	go eng.send(xmlProlog + `<init fileuri="file:///d/index.php"`) // truncated XML
	// Without the fix adopt goes on to negotiate features; the deadline makes that fail fast.
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	s.adopt(conn)

	if s.cur.state != "no session" {
		t.Fatalf("state = %q, want %q", s.cur.state, "no session")
	}
	if s.cur.live() {
		t.Fatal("the connection must be dropped after a malformed init packet")
	}
	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "parse init") {
		t.Fatalf("handshakeError = %v, want a parse init error", err)
	}
}

func TestAdoptNonInitFirstPacket(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	eng.drain()
	go eng.send(xmlProlog + `<response command="status" transaction_id="1" status="break"/>`)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	s.adopt(conn)

	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, conn nil = %v", s.cur.state, !s.cur.live())
	}
	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "parse init") {
		t.Fatalf("handshakeError = %v, want a parse init error", err)
	}
}

func TestAdoptTruncatedInitPacket(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	go func() {
		// Announce 100 bytes, deliver 3, then hang up.
		_, _ = eng.conn.Write([]byte("100\x00abc"))
		_ = eng.conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	s.adopt(conn)

	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "read init") {
		t.Fatalf("handshakeError = %v, want a read init error", err)
	}
	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, conn nil = %v", s.cur.state, !s.cur.live())
	}
}

// TestAdoptHandshakeCommandReadError drives #110: the engine answers <init> and
// then closes before answering a feature command. The connection is gone, so the
// handshake must fail instead of waking the waiters as if the session were live.
func TestAdoptHandshakeCommandReadError(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		_, _ = eng.readCmd() // the first feature_set, never answered
		_ = eng.conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	s.adopt(conn)

	select {
	case <-ready:
	default:
		t.Fatal("a failed handshake must wake the waiters")
	}
	if err := s.handshakeError(); err == nil || !strings.Contains(err.Error(), "handshake failed") {
		t.Fatalf("handshakeError = %v, want a handshake error", err)
	}
	if s.cur.state != "no session" || s.cur.live() {
		t.Fatalf("state = %q, live = %v", s.cur.state, s.cur.live())
	}
	if got := s.Status(); !strings.Contains(got, "state=no session") {
		t.Fatalf("Status() = %q, want state=no session", got)
	}
}

// TestAdoptStopDropAfterRunStillSucceeds pins the breakpoint-less success path:
// when `run` answers "stopping" the script has run, so a drop on the best-effort
// `stop` must not turn the adopt into a failed handshake.
func TestAdoptStopDropAfterRunStillSucceeds(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	ready := s.ready
	last := make(chan string, 1)
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		eng.respond(
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			featureAsyncResponse,
			`<response command="run" status="stopping"/>`,
		)
		cmd, _ := eng.readCmd() // the stop, answered by closing instead
		last <- cmd
		_ = eng.conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	s.adopt(conn)

	if cmd := <-last; cmd != "stop" {
		t.Fatalf("last command = %q, want stop", cmd)
	}
	select {
	case <-ready:
	default:
		t.Fatal("adopt must wake the waiters")
	}
	if err := s.handshakeError(); err != nil {
		t.Fatalf("handshakeError = %v, want nil: the script ran, the stop drop is best-effort", err)
	}
	if s.cur.state != "no session" {
		t.Fatalf("state = %q, want no session", s.cur.state)
	}
}

func TestListenWaitFailedHandshake(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	requireConnected := startEngine(t, s, func(conn net.Conn) { // send a truncated init
		if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///d/index.php"`))); err != nil {
			t.Errorf("engine init: %v", err)
		}
	})

	start := time.Now()
	_, err := s.ListenWait(10 * time.Second)
	requireConnected()

	if err == nil || !strings.Contains(err.Error(), "handshake failed") || !strings.Contains(err.Error(), "parse init") {
		t.Fatalf("ListenWait error = %v, want a handshake error from the XML parser", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("ListenWait took %s, it must not wait for the timeout", time.Since(start))
	}
}

// startEngine waits in a goroutine for the DBGp listener of s, dials it and
// passes the connection to play, which may be nil. It does not dial earlier, so
// that it cannot connect to anything else. The test cleanup stops the dialing, closes the connection
// and joins the goroutine. The returned function fails the test when the dial
// did not succeed; call it from the test goroutine, after the caller returned.
func startEngine(t *testing.T, s *session, play func(net.Conn)) (requireConnected func()) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	connected := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if addr := listenerAddr(s); addr != "" {
				if conn, err := net.Dial("tcp", addr); err == nil {
					close(connected)
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					if play != nil {
						play(conn)
					}
					<-stop
					return
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	return func() {
		t.Helper()
		select {
		case <-connected:
		// Accept can return before Dial does.
		case <-time.After(200 * time.Millisecond):
			t.Fatal("engine did not connect")
		}
	}
}

// The slow handshake tests delay the handshake past the caller's timeout. The
// timeout is long, so that a loaded machine does not miss the connection.
const (
	engineWindow   = time.Second
	handshakeDelay = engineWindow + 200*time.Millisecond
)

// assertHandshakeTimeout checks that a stuck engine was reported as such. Either
// the caller's timer or the read deadline of the handshake can fire first.
func assertHandshakeTimeout(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want a handshake timeout, got nil")
	}
	msg := err.Error()
	deadline := strings.Contains(msg, "handshake failed") && strings.Contains(msg, "i/o timeout")
	if !deadline && !strings.Contains(msg, "did not finish within") {
		t.Fatalf("error = %v; want a handshake timeout", err)
	}
}

// slowEngine connects at once, waits delay (past the caller's accept timeout),
// then completes the DBGp handshake, applying the given number of queued
// breakpoints.
func slowEngine(t *testing.T, s *session, delay time.Duration, breakpoints int) (requireConnected func()) {
	t.Helper()
	return startEngine(t, s, func(conn net.Conn) {
		time.Sleep(delay)
		// The caller may have dropped the connection already.
		if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///d/index.php"/>`))); err != nil {
			return
		}
		responses := []string{
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			`<response command="feature_set" success="1"/>`,
			featureAsyncResponse,
		}
		for i := 0; i < breakpoints; i++ {
			responses = append(responses, `<response command="breakpoint_set" id="7"/>`)
		}
		(&fakeEngine{t: t, conn: conn}).respond(responses...)
	})
}

// stuckEngine connects and never sends <init>, holding the connection open
// until the test ends.
func stuckEngine(t *testing.T, s *session) (requireConnected func()) {
	t.Helper()
	return startEngine(t, s, nil)
}

// assertNoOrphan checks that a timeout error did not leave an active session,
// and that a new listen is not rejected with "debug session already active".
func assertNoOrphan(t *testing.T, s *session, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want a timeout error, got nil")
	}
	if got := s.Status(); !strings.Contains(got, "state=no session") {
		t.Fatalf("error %v left session %q; want no session", err, got)
	}
	if _, lerr := s.ListenWait(100 * time.Millisecond); lerr != nil && strings.Contains(lerr.Error(), "already active") {
		t.Fatalf("next ListenWait = %v; want no 'already active' error", lerr)
	}
}

func TestListenWaitSlowHandshakeAfterTimeout(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	// The engine connects at once but finishes the handshake after the caller's
	// accept timeout. The caller must keep waiting for the handshake instead of
	// reporting "no engine connected" and leaving an orphan paused session.
	requireConnected := slowEngine(t, s, handshakeDelay, 1)

	out, err := s.ListenWait(engineWindow)
	requireConnected()
	if err != nil {
		t.Fatalf("ListenWait = %v; want it to wait for the handshake", err)
	}
	if !strings.Contains(out, "state=started") {
		t.Fatalf("ListenWait = %q, want an adopted paused session", out)
	}
}

func TestListenWaitStuckEngine(t *testing.T) {
	s := newSession("/l", "/d")
	s.handshakeTimeout, s.handshakeGrace = 200*time.Millisecond, 0
	s.dbgAddr = "127.0.0.1:0"
	requireConnected := stuckEngine(t, s)

	start := time.Now()
	_, err := s.ListenWait(engineWindow)
	elapsed := time.Since(start)

	requireConnected()
	assertHandshakeTimeout(t, err)
	if elapsed > engineWindow+s.handshakeTimeout+2*time.Second {
		t.Fatalf("ListenWait took %s; a stuck engine must not block forever", elapsed)
	}
	assertNoOrphan(t, s, err)
}

func TestRunCommandSlowHandshakeAfterTimeout(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.containerExec = "exec sleep 1.5 #" // an early exit would shorten the window
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	requireConnected := slowEngine(t, s, handshakeDelay, 1)

	text, err := s.RunCommand("noop", engineWindow)
	requireConnected()
	if err != nil {
		t.Fatalf("RunCommand = %v; want it to wait for the handshake", err)
	}
	if !strings.Contains(text, "paused") || !strings.Contains(s.Status(), "state=started") {
		t.Fatalf("RunCommand = %q, status %q; want an adopted paused session", text, s.Status())
	}
}

func TestRunCommandStuckEngine(t *testing.T) {
	s := newSession("/l", "/d")
	s.handshakeTimeout, s.handshakeGrace = 200*time.Millisecond, 0
	s.dbgAddr = "127.0.0.1:0"
	s.containerExec = "exec sleep 1.5 #" // an early exit would shorten the window
	requireConnected := stuckEngine(t, s)

	start := time.Now()
	_, err := s.RunCommand("noop", engineWindow)
	elapsed := time.Since(start)

	requireConnected()
	assertHandshakeTimeout(t, err)
	if elapsed > engineWindow+s.handshakeTimeout+2*time.Second {
		t.Fatalf("RunCommand took %s; a stuck engine must not block forever", elapsed)
	}
	assertNoOrphan(t, s, err)
}

func TestAdoptWellFormedInit(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.pending = []bp{{file: "/d/a.php", line: 3}}
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		// Answer every command (5x feature_set, feature_get, breakpoint_set) with a generic response.
		for i := 0; i < 7; i++ {
			_, tx := eng.readCmd()
			eng.send(xmlProlog + `<response command="x" transaction_id="` + tx + `" id="7"/>`)
		}
	}()

	s.adopt(conn)

	if s.cur.state != "started" || !s.cur.live() {
		t.Fatalf("state = %q, conn nil = %v", s.cur.state, !s.cur.live())
	}
	if engineIDAt(s, 0) != "7" {
		t.Fatalf("pending breakpoint id = %q, want 7", engineIDAt(s, 0))
	}
}

func TestToContainer(t *testing.T) {
	for name, tc := range map[string]struct{ local, docker, in, want string }{
		"host absolute":                      {"/home/dev/app", "/var/www/app", "/home/dev/app/src/A.php", "/var/www/app/src/A.php"},
		"project relative":                   {"/home/dev/app", "/var/www/app", "src/A.php", "/var/www/app/src/A.php"},
		"other absolute path":                {"/home/dev/app", "/var/www/app", "/src/A.php", "/src/A.php"},
		"exact local root":                   {"/home/dev/app", "/var/www/app", "/home/dev/app", "/var/www/app"},
		"already container path":             {"/home/dev/app", "/var/www/app", "/var/www/app/src/A.php", "/var/www/app/src/A.php"},
		"exact docker root":                  {"/home/dev/app", "/var/www/app", "/var/www/app", "/var/www/app"},
		"other absolute file":                {"/home/dev/app", "/var/www/app", "/etc/php.ini", "/etc/php.ini"},
		"nested relative":                    {"/home/dev/app", "/var/www/app", "src/Foo/Bar.php", "/var/www/app/src/Foo/Bar.php"},
		"sibling of local root":              {"/home/dev/app", "/var/www/app", "/home/dev/application/x.php", "/home/dev/application/x.php"},
		"host dot before root":               {"/home/dev/app", "/var/www/app", "/home/dev/./app/src/A.php", "/var/www/app/src/A.php"},
		"host parent before root":            {"/home/dev/app", "/var/www/app", "/home/dev/work/../app/src/A.php", "/var/www/app/src/A.php"},
		"host parent inside root":            {"/home/dev/app", "/var/www/app", "/home/dev/app/src/../A.php", "/var/www/app/A.php"},
		"host parent leaves root":            {"/home/dev/app", "/var/www/app", "/home/dev/app/../application/x.php", "/home/dev/app/../application/x.php"},
		"host repeated separators":           {"/home/dev/app", "/var/www/app", "/home//dev/app/src//A.php", "/var/www/app/src/A.php"},
		"roots and host repeated separators": {"/home/dev//app", "/var//www/app", "/home/dev//app/src/A.php", "/var/www/app/src/A.php"},
		"normalized exact local root":        {"/home/dev/app", "/var/www/app", "/home/dev/./app/", "/var/www/app"},
		"unclean container path unchanged":   {"/home/dev/app", "/var/www/app", "/var//www/app/src/../A.php", "/var//www/app/src/../A.php"},
		"empty docker root relative":         {"/home/dev/app", "", "src/A.php", "/home/dev/app/src/A.php"},
		"empty docker root absolute":         {"/home/dev/app", "", "/home/dev/app/src/A.php", "/home/dev/app/src/A.php"},
		"empty docker root unclean absolute": {"/home/dev/app", "", "/home//dev/app/../application/x.php", "/home//dev/app/../application/x.php"},
		"empty docker root outside":          {"/home/dev/app", "", "/usr/share/php/lib.php", "/usr/share/php/lib.php"},
		"relative dot segments":              {"/home/dev/app", "/var/www/app", "./src/../src/A.php", "/var/www/app/src/A.php"},
		"local filesystem root":              {"/", "/var/www/app", "/src/A.php", "/var/www/app/src/A.php"},
		"exact local filesystem root":        {"/", "/var/www/app", "/", "/var/www/app"},
		"docker filesystem root":             {"/home/dev/app", "/", "/home/dev/app/src/A.php", "/src/A.php"},
		"empty docker filesystem root":       {"/", "", "src/A.php", "/src/A.php"},
		"nested local root wins":             {"/var/www/app", "/var/www", "/var/www/app/src/A.php", "/var/www/src/A.php"},
		"nested local root container":        {"/var/www/app", "/var/www", "/var/www/src/A.php", "/var/www/src/A.php"},
		"nested docker root wins":            {"/var/www", "/var/www/app", "/var/www/app/src/A.php", "/var/www/app/src/A.php"},
		"nested docker root host":            {"/var/www", "/var/www/app", "/var/www/src/A.php", "/var/www/app/src/A.php"},
		"nested local normalized path":       {"/var/www/app", "/var/www", "/var//www/./app/src/A.php", "/var/www/src/A.php"},
		"nested docker normalized path":      {"/var/www", "/var/www/app", "/var//www/./app/src/A.php", "/var//www/./app/src/A.php"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSession(tc.local, tc.docker)
			if got := s.toContainer(tc.in); got != tc.want {
				t.Fatalf("toContainer(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestToHost(t *testing.T) {
	for name, tc := range map[string]struct{ local, docker, in, want string }{
		"fileuri":                              {"/home/dev/app", "/var/www/app", "file:///var/www/app/src/A.php", "/home/dev/app/src/A.php"},
		"plain container path":                 {"/home/dev/app", "/var/www/app", "/var/www/app/src/A.php", "/home/dev/app/src/A.php"},
		"exact docker root":                    {"/home/dev/app", "/var/www/app", "file:///var/www/app", "/home/dev/app"},
		"sibling of docker root":               {"/home/dev/app", "/var/www/app", "file:///var/www/application/x.php", "/var/www/application/x.php"},
		"engine dot before root":               {"/home/dev/app", "/var/www/app", "file:///var/www/./app/src/A.php", "/home/dev/app/src/A.php"},
		"engine parent before root":            {"/home/dev/app", "/var/www/app", "file:///var/www/work/../app/src/A.php", "/home/dev/app/src/A.php"},
		"engine parent inside root":            {"/home/dev/app", "/var/www/app", "file:///var/www/app/src/../A.php", "/home/dev/app/A.php"},
		"engine parent leaves root":            {"/home/dev/app", "/var/www/app", "file:///var/www/app/../application/x.php", "/var/www/app/../application/x.php"},
		"engine repeated separators":           {"/home/dev/app", "/var/www/app", "file:///var//www/app/src//A.php", "/home/dev/app/src/A.php"},
		"roots and engine repeated separators": {"/home/dev//app", "/var//www/app", "file:///var//www/app/src/A.php", "/home/dev/app/src/A.php"},
		"normalized exact docker root":         {"/home/dev/app", "/var/www/app", "file:///var/www/./app/", "/home/dev/app"},
		"plain engine repeated separators":     {"/home/dev/app", "/var/www/app", "/var//www/app/src/A.php", "/home/dev/app/src/A.php"},
		"outside docker root":                  {"/home/dev/app", "/var/www/app", "file:///other/abs.php", "/other/abs.php"},
		"empty":                                {"/home/dev/app", "/var/www/app", "", ""},
		"empty docker root outside":            {"/home/dev/app", "", "file:///usr/share/php/lib.php", "/usr/share/php/lib.php"},
		"empty docker root local":              {"/home/dev/app", "", "file:///home/dev/app/src/A.php", "/home/dev/app/src/A.php"},
		"empty docker root verbatim":           {"/home/dev/app", "", "file:///home/dev/app/src/../A.php", "/home/dev/app/src/../A.php"},
		"empty docker root unclean outside":    {"/home/dev/app", "", "file:///usr//share/php/../lib.php", "/usr//share/php/../lib.php"},
		"empty docker root empty":              {"/home/dev/app", "", "", ""},
		"local filesystem root":                {"/", "/var/www/app", "file:///var/www/app/src/A.php", "/src/A.php"},
		"docker filesystem root":               {"/home/dev/app", "/", "file:///src/A.php", "/home/dev/app/src/A.php"},
		"exact docker filesystem root":         {"/home/dev/app", "/", "file:///", "/home/dev/app"},
		"empty docker filesystem root":         {"/", "", "file:///usr/share/php/lib.php", "/usr/share/php/lib.php"},
		"nested local root":                    {"/var/www/app", "/var/www", "file:///var/www/src/A.php", "/var/www/app/src/A.php"},
		"nested docker root":                   {"/var/www", "/var/www/app", "file:///var/www/app/src/A.php", "/var/www/src/A.php"},
		"nested local normalized path":         {"/var/www/app", "/var/www", "file:///var//www/./src/A.php", "/var/www/app/src/A.php"},
		"nested docker normalized path":        {"/var/www", "/var/www/app", "file:///var//www/./app/src/A.php", "/var/www/src/A.php"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSession(tc.local, tc.docker)
			if got := s.toHost(tc.in); got != tc.want {
				t.Fatalf("toHost(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestToHostDecodesURI(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"spaces", "file:///d/my%20dir/x.php", "/l/my dir/x.php"},
		{"reserved characters", "file:///d/100%25%23%3F%22%5C.php", "/l/100%#?\"\\.php"},
		{"non-ASCII", "file:///d/%C5%BC%C3%B3%C5%82%C4%87.php", "/l/żółć.php"},
		{"encoded percent", "file:///d/literal%2520.php", "/l/literal%20.php"},
		{"plain percent", "/d/100%.php", "/l/100%.php"},
		{"plain percent escape", "/d/literal%20.php", "/l/literal%20.php"},
		{"plain URI characters", "/d/a#b?c.php", "/l/a#b?c.php"},
		{"malformed escape", "file:///d/100%.php", "/l/100%.php"},
		{"malformed URI stays encoded", "file:///d/my%20dir/100%.php", "/l/my%20dir/100%.php"},
		{"outside root", "file:///other/my%20dir/x.php", "/other/my dir/x.php"},
		{"non-file URI", "https://example.com/a%20b.php", "https://example.com/a%20b.php"},
		{"no file authority delimiter", "file:/d/my%20dir/x.php", "file:/d/my%20dir/x.php"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession("/l", "/d")
			if got := s.toHost(tc.in); got != tc.want {
				t.Fatalf("toHost(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBreakpointListPreservesPlainPercentEscapes(t *testing.T) {
	s := newSession("/l", "/d")
	if _, err := s.SetBreakpoint(bp{file: "literal%20.php", line: 3}); err != nil {
		t.Fatal(err)
	}

	text, err := s.BreakpointList()
	want := "queued q1 /l/literal%20.php:3\n"
	if err != nil || text != want {
		t.Fatalf("BreakpointList = %q, %v; want %q", text, err, want)
	}
}

func TestLocationAndStackDecodeFileURI(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respond(
		`<response command="run" status="break" reason="ok"><message filename="file:///d/my%20dir/a%20b.php" lineno="3"/></response>`,
		`<response command="stack_get"><stack level="0" where="main" filename="file:///d/my%20dir/a%20b.php" lineno="3"/></response>`,
	)

	text, err := s.step("run", false)
	if err != nil || text != "state=break reason=ok\nlocation=/l/my dir/a b.php:3" {
		t.Fatalf("run = %q, %v; want the decoded host path", text, err)
	}
	if status := s.Status(); !strings.Contains(status, "location=/l/my dir/a b.php:3") {
		t.Fatalf("Status = %q; want the decoded host path", status)
	}
	text, err = s.Stack()
	if err != nil || text != "#0 main  /l/my dir/a b.php:3\n" {
		t.Fatalf("Stack = %q, %v; want the decoded host path", text, err)
	}
}

func TestAdoptBreakpointWithEmptyDockerRoot(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/home/dev/app", "")
	if _, err := s.SetBreakpoint(bp{file: "src/Foo.php", line: 10}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	command := make(chan string, 1)
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///home/dev/app/index.php"/>`)
		r := bufio.NewReader(eng.conn)
		for i := 0; i < 7; i++ {
			line, err := r.ReadString(0)
			if err != nil {
				t.Errorf("engine read: %v", err)
				return
			}
			if strings.HasPrefix(line, "breakpoint_set ") {
				command <- line
			}
			eng.send(xmlProlog + withTx(`<response command="x" id="7"/>`, txOf(line)))
		}
	}()

	s.adopt(conn)

	select {
	case line := <-command:
		if line != "breakpoint_set -i 7 -t line -f \"file:///home/dev/app/src/Foo.php\" -n 10\x00" {
			t.Fatalf("breakpoint command = %q, want a quoted absolute file URI", line)
		}
	default:
		t.Fatal("the engine did not receive breakpoint_set")
	}
}

func TestStepStoppingClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	go eng.respondTo("run -i 1\x00", "<response command=\"run\" status=\"stopping\" reason=\"ok\"/>")

	out, err := s.step("run", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "location=-") || !strings.Contains(out, "(script finished)") {
		t.Fatalf("step output = %q, want a cleared location and script-finished marker", out)
	}
}

func TestStepStartingClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	go eng.respondTo("run -i 1\x00", "<response command=\"run\" status=\"starting\" reason=\"ok\"/>")

	out, err := s.step("run", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "location=-") {
		t.Fatalf("step output = %q, want a cleared location", out)
	}
}

func TestStepBreakUpdatesLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("step_over -i 1\x00", "<response command=\"step_over\" status=\"break\" reason=\"ok\"><message filename=\"file:///d/t.php\" lineno=\"7\"/></response>")

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "location=/l/t.php:7") {
		t.Fatalf("step output = %q, want the new break location", out)
	}
}

func TestBreakpointArgsTemporary(t *testing.T) {
	got := bp{file: "/d/a.php", line: 9, temporary: true}.setArgs()
	want := "-t line -f \"file:///d/a.php\" -n 9 -r 1"
	if got != want {
		t.Fatalf("setArgs() = %q; want %q", got, want)
	}
}

func TestRunToLineNeedsPausedSession(t *testing.T) {
	s := newSession("/l", "/d")
	if _, err := s.RunToLine("/l/a.php", 9); err == nil || err.Error() != "run_to_line needs a paused session (state=no session)" {
		t.Fatalf("RunToLine() error = %v; want no-session error", err)
	}
	s, _ = newActivePipe(t)
	s.cur.state = "stopping"
	if _, err := s.RunToLine("/l/a.php", 9); err == nil || err.Error() != "run_to_line needs a paused session (state=stopping)" {
		t.Fatalf("RunToLine() error = %v; want stopping error", err)
	}
}

func TestRunToLineHit(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	s.pending = []bp{applied(s, "1", bp{file: "/d/b.php", line: 2, qid: "q1"})}
	before := append([]bp(nil), s.pending...)
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case strings.HasPrefix(cmd, "breakpoint_set "):
			return `<response command="breakpoint_set" id="10002"/>`
		case cmd == "run":
			return `<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="9"/></response>`
		default:
			return `<response command="breakpoint_remove" id="10002"/>`
		}
	}, 3)

	out, err := s.RunToLine("/l/a.php", 9)
	if err != nil {
		t.Fatalf("RunToLine() error = %v", err)
	}
	got := collectStepCommands(t, cmds, 3)
	want := []string{
		`breakpoint_set -t line -f "file:///d/a.php" -n 9 -r 1`,
		"run",
		"breakpoint_remove -d 10002",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("engine commands = %q; want %q", got, want)
	}
	if !strings.Contains(out, "state=break reason=ok") || !strings.Contains(out, "location=/l/a.php:9") || strings.Contains(out, "note:") {
		t.Fatalf("RunToLine() = %q; want location at line 9 without a note", out)
	}
	if !slices.Equal(s.pending, before) {
		t.Fatalf("pending = %+v; want unchanged %+v", s.pending, before)
	}
}

func TestRunToLineOtherBreakpointFirst(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case strings.HasPrefix(cmd, "breakpoint_set "):
			return `<response command="breakpoint_set" id="10002"/>`
		case cmd == "run":
			return `<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="6"/></response>`
		default:
			return `<response command="breakpoint_remove" id="10002"/>`
		}
	}, 3)

	out, err := s.RunToLine("/l/a.php", 9)
	if err != nil {
		t.Fatalf("RunToLine() error = %v", err)
	}
	got := collectStepCommands(t, cmds, 3)
	want := []string{
		`breakpoint_set -t line -f "file:///d/a.php" -n 9 -r 1`,
		"run",
		"breakpoint_remove -d 10002",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("engine commands = %q; want %q", got, want)
	}
	if !strings.Contains(out, "location=/l/a.php:6") ||
		!strings.Contains(out, "note: stopped at another breakpoint before line 9; the temporary breakpoint was removed") {
		t.Fatalf("RunToLine() = %q; want line 6 and the other-breakpoint note", out)
	}
}

func TestRunToLineScriptFinished(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case strings.HasPrefix(cmd, "breakpoint_set "):
			return `<response command="breakpoint_set" id="10002"/>`
		default:
			return `<response command="run" status="stopping" reason="ok"/>`
		}
	}, 2)

	out, err := s.RunToLine("/l/a.php", 9)
	if err != nil {
		t.Fatalf("RunToLine() error = %v", err)
	}
	got := collectStepCommands(t, cmds, 2)
	want := []string{
		`breakpoint_set -t line -f "file:///d/a.php" -n 9 -r 1`,
		"run",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("engine commands = %q; want %q", got, want)
	}
	if !strings.Contains(out, "state=stopping reason=ok") || !strings.Contains(out, "location=-") ||
		!strings.Contains(out, "(script finished)") ||
		!strings.Contains(out, "note: the script finished before line 9") {
		t.Fatalf("RunToLine() = %q; want the script-finished output and note", out)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got breakpoint_remove after status=stopping")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestRunToLineSetError(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	cmds := answerSequence(eng, func(cmd string) string {
		return `<response command="breakpoint_set"><error code="3"><message><![CDATA[breakpoint not set]]></message></error></response>`
	}, 1)

	_, err := s.RunToLine("/l/a.php", 9)
	if err == nil || err.Error() != "breakpoint_set error 3: breakpoint not set" {
		t.Fatalf("RunToLine() error = %v; want the breakpoint_set error", err)
	}
	collectStepCommands(t, cmds, 1)
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got run after breakpoint_set error")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestStopClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	go eng.respondTo("stop -i 1\x00", "<response command=\"stop\" status=\"stopped\"/>")

	got, err := s.Stop()
	if err != nil || got != "stopped" {
		t.Fatalf("Stop() = %q, %v", got, err)
	}
	if !strings.Contains(s.Status(), "state=no session\nlocation=-") {
		t.Fatalf("Status() = %q, want no session and no location", s.Status())
	}
}

func TestDetachClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	go eng.respondTo("detach -i 1\x00", "<response command=\"detach\" status=\"stopping\"/>")

	got, err := s.Detach()
	if err != nil || got != "detached" {
		t.Fatalf("Detach() = %q, %v", got, err)
	}
	if !strings.Contains(s.Status(), "state=no session\nlocation=-") {
		t.Fatalf("Status() = %q, want no session and no location", s.Status())
	}
}

// assertDropped reads under mu: the reader may still drop the session when the
// command has already returned.
func assertDropped(t *testing.T, s *session) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.state != "no session" || s.cur.live() || s.cur.location() != "-" {
		t.Fatalf("state = %q, conn nil = %v, location = %q", s.cur.state, !s.cur.live(), s.cur.location())
	}
}

func TestRawLockedWriteErrorClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	_ = eng.conn.Close()

	_, _, err := s.cmd("run", "")
	if err == nil {
		t.Fatal("command write error = nil, want a closed-connection error")
	}
	assertDropped(t, s)
}

func TestRawLockedReadErrorClearsLocation(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5
	go func() {
		_, _ = bufio.NewReader(eng.conn).ReadString(0)
		_ = eng.conn.Close()
	}()

	_, _, err := s.cmd("run", "")
	if err == nil {
		t.Fatal("command read error = nil, want an EOF")
	}
	assertDropped(t, s)
}

func TestFailHandshakeClearsLocation(t *testing.T) {
	s, _ := newActivePipe(t)
	s.cur.file, s.cur.line = "/l/t.php", 5

	s.mu.Lock()
	s.failHandshakeLocked("read init", errors.New("closed"))
	s.mu.Unlock()

	if s.cur.live() || s.cur.state != "no session" || s.cur.location() != "-" {
		t.Fatalf("state = %q, conn nil = %v, location = %q", s.cur.state, !s.cur.live(), s.cur.location())
	}
	if s.adoptErr == nil {
		t.Fatal("handshake error = nil, want the original failure")
	}
}

// TestPauseInterruptsRun drives the case from the issue: run blocks (the engine
// does not answer it) while pause must still be able to interrupt. The engine
// answers the break first and then the pending run, both with status=break.
func TestPauseInterruptsRun(t *testing.T) {
	s, eng := newActivePipe(t)
	go func() {
		var runTx, breakTx string
		for runTx == "" || breakTx == "" {
			cmd, tx := eng.readCmd()
			switch cmd {
			case "run":
				runTx = tx
			case "break":
				breakTx = tx
			}
		}
		eng.send(xmlProlog + withTx(`<response command="break" success="1"/>`, breakTx))
		eng.send(xmlProlog + withTx(`<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="7"/></response>`, runTx))
	}()

	runErr := make(chan error, 1)
	go func() {
		_, err := s.step("run", false)
		runErr <- err
	}()

	breakOut := make(chan string, 1)
	breakErr := make(chan error, 1)
	go func() {
		out, err := s.step("break", false)
		breakOut <- out
		breakErr <- err
	}()

	select {
	case err := <-breakErr:
		if err != nil {
			t.Fatalf("pause = %v; want it to interrupt the pending run", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pause did not return within 1s while a run was pending")
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("run = %v; want it to return after the pause", err)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not return within 1s after the pause")
	}
	if out := <-breakOut; out != pauseSent {
		t.Fatalf("pause output = %q; want %q", out, pauseSent)
	}
	if got := s.Status(); !strings.Contains(got, "state=break") {
		t.Fatalf("Status = %q; want state=break after the pause", got)
	}
}

// TestPauseDuringRunWithoutAsyncBreak checks that pause returns at once when
// the engine cannot interrupt a run: nothing is sent and the run stays pending.
func TestPauseDuringRunWithoutAsyncBreak(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	// Without a breakpoint, adopt runs the script instead of pausing it.
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	adopted := make(chan struct{})
	go func() {
		defer close(adopted)
		s.adopt(conn)
	}()
	eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
	for {
		command, tx := eng.readCmd()
		if strings.HasPrefix(command, "feature_get ") {
			eng.send(xmlProlog + withTx(noAsyncResponse, tx))
			break
		}
		eng.send(xmlProlog + withTx(`<response command="feature_set" success="1"/>`, tx))
	}
	_, bpTx := eng.readCmd()
	eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="7"/>`, bpTx))
	await(t, adopted)

	run := callAsync(func() (string, error) { return s.step("run", false) })
	_, runTx := eng.readCmd()
	want := "error: engine does not support async break (supports_async=0)"
	if got := await(t, callAsync(func() (string, error) { return s.step("break", false) })); got != want {
		t.Errorf("pause = %q; want %q", got, want)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=running\n") {
		t.Errorf("status = %q; want the run still pending", got)
	}
	select {
	case got := <-run:
		t.Fatalf("run = %q; want it pending", got)
	default:
	}

	eng.send(xmlProlog + withTx(`<response command="run" status="break" reason="ok"/>`, runTx))
	await(t, run)
	// The next command on the wire is stack, so pause sent nothing.
	stack := callAsync(s.Stack)
	command, tx := eng.readCmd()
	if !strings.HasPrefix(command, "stack_get") {
		t.Errorf("engine got %q; want stack_get", command)
	}
	eng.send(xmlProlog + withTx(`<response command="stack_get"/>`, tx))
	await(t, stack)
}

// TestPendingCommandsFailOnDisconnect checks that a command blocked on the
// engine returns when the connection drops, and that the session is cleared.
func TestPendingCommandsFailOnDisconnect(t *testing.T) {
	s, eng := newActivePipe(t)
	runErr := make(chan error, 1)
	go func() {
		_, err := s.step("run", false)
		runErr <- err
	}()
	eng.readCmd() // wait until run is on the wire
	_ = eng.conn.Close()

	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("run = nil; want an error after the engine disconnects")
		}
	case <-time.After(time.Second):
		t.Fatal("run did not return within 1s after the disconnect")
	}
	if got := s.Status(); !strings.Contains(got, "state=no session") {
		t.Fatalf("Status = %q; want no session after the disconnect", got)
	}
}

// TestDetachWhileRunPending checks that Detach does not hang behind a pending
// run and that the run is released when the connection is dropped.
func TestDetachWhileRunPending(t *testing.T) {
	s, eng := newActivePipe(t)
	runErr := make(chan error, 1)
	go func() {
		_, err := s.step("run", false)
		runErr <- err
	}()
	eng.readCmd() // the run command is pending in the engine

	detached := make(chan struct{})
	go func() {
		_, _ = s.Detach()
		close(detached)
	}()
	select {
	case <-detached:
	case <-time.After(time.Second):
		t.Fatal("Detach did not return within 1s while a run was pending")
	}
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("run = nil; want an error after detach")
		}
		if want := "stop or detach ended the session"; !strings.Contains(err.Error(), want) {
			t.Fatalf("run = %v; want an error saying %q", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not return within 1s after detach")
	}
}

// TestStopWhileRunPending is the Stop counterpart of TestDetachWhileRunPending.
func TestStopWhileRunPending(t *testing.T) {
	s, eng := newActivePipe(t)
	runErr := make(chan error, 1)
	go func() {
		_, err := s.step("run", false)
		runErr <- err
	}()
	eng.readCmd() // the run command is pending in the engine

	stopped := make(chan struct{})
	go func() {
		_, _ = s.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return within 1s while a run was pending")
	}
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("run = nil; want an error after stop")
		}
		if want := "stop or detach ended the session"; !strings.Contains(err.Error(), want) {
			t.Fatalf("run = %v; want an error saying %q", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not return within 1s after stop")
	}
}

// TestEndWhileStepPendingNamesTheEnd is the step_* counterpart of the two tests
// above: a pending step_* that stop or detach releases says that the session
// ended, instead of the raw socket error (#207).
func TestEndWhileStepPendingNamesTheEnd(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(*session) (string, error)
	}{
		{"stop", (*session).Stop},
		{"detach", (*session).Detach},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			stepErr := make(chan error, 1)
			go func() {
				_, err := s.step("step_into", false)
				stepErr <- err
			}()
			eng.readCmd() // the step command is pending in the engine

			ended := make(chan struct{})
			go func() {
				_, _ = c.end(s)
				close(ended)
			}()
			select {
			case <-ended:
			case <-time.After(time.Second):
				t.Fatalf("%s did not return within 1s while a step was pending", c.name)
			}
			select {
			case err := <-stepErr:
				if err == nil {
					t.Fatalf("step_into = nil; want an error after %s", c.name)
				}
				if want := "stop or detach ended the session"; !strings.Contains(err.Error(), want) {
					t.Fatalf("step_into = %v; want an error saying %q", err, want)
				}
				if strings.Contains(err.Error(), "use of closed network connection") {
					t.Fatalf("step_into = %v; want no raw socket error", err)
				}
			case <-time.After(time.Second):
				t.Fatalf("step_into did not return within 1s after %s", c.name)
			}
		})
	}
}

// TestControlCommandsBypassPendingPropertyGet checks that Detach and Stop do
// not wait on seqMu when a PropertyGet holds the write lock with no reply.
func TestControlCommandsBypassPendingPropertyGet(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*session) (string, error)
		want string
	}{
		{"detach", (*session).Detach, "detached" + noAnswerNote},
		{"stop", (*session).Stop, "stopped" + noAnswerNote},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			procErr := make(chan error, 1)
			go func() {
				_, err := s.PropertyGet("$x", 0, 0, defaultMaxDepth, 4096, 0)
				procErr <- err
			}()
			if cmd, _ := eng.readCmd(); !strings.HasPrefix(cmd, "property_get ") {
				t.Fatalf("engine got %q, want a property_get command", cmd)
			}

			done := make(chan string, 1)
			go func() {
				out, _ := c.run(s)
				done <- out
			}()
			select {
			case out := <-done:
				if out != c.want {
					t.Fatalf("out = %q, want %q", out, c.want)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s did not return within 1s while property_get was pending", c.name)
			}
			select {
			case err := <-procErr:
				if err == nil {
					t.Fatal("PropertyGet = nil; want an error after the connection dropped")
				}
			case <-time.After(time.Second):
				t.Fatal("PropertyGet did not return within 1s after the control command")
			}
		})
	}
}

// TestStartReaderFailsPreviousWaiters reproduces the ordering in which a new
// reader replaces the waiter table before the old reader's finishReader runs:
// the old reader then early-returns on the readerConn mismatch, so the old
// command must be failed by startReader itself instead of hanging forever.
func TestStartReaderFailsPreviousWaiters(t *testing.T) {
	s, eng := newActivePipe(t)
	runErr := make(chan error, 1)
	go func() {
		_, err := s.step("run", false)
		runErr <- err
	}()
	eng.readCmd() // run is pending on the old connection; its reader stays alive

	// A new connection's reader replaces the old one. The old connection is not
	// closed, so its reader cannot fail the waiter through finishReader.
	_, conn2 := newPipe(t)
	_ = conn2.SetDeadline(time.Now().Add(2 * time.Second))
	old := s.cur
	s.cur = newEngineConn(s, conn2)
	s.startReader(s.cur, old)

	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("the pending run must fail when a new reader replaces the old one")
		}
	case <-time.After(time.Second):
		t.Fatal("the pending run was orphaned by the new reader")
	}
}

// TestLateReaderDoesNotDisturbNewSession checks the current-connection guard:
// a reader for an old connection that finishes after a new one started must not
// drop the new session or its waiters.
func TestLateReaderDoesNotDisturbNewSession(t *testing.T) {
	s, _ := newActivePipe(t)
	old := s.cur

	_, conn2 := newPipe(t)
	_ = conn2.SetDeadline(time.Now().Add(2 * time.Second))
	s.mu.Lock()
	s.cur = newEngineConn(s, conn2)
	s.cur.state = "started"
	s.mu.Unlock()
	s.startReader(s.cur, old)

	// The old reader observes its connection ending after the new reader started.
	old.finishReader(errors.New("old connection closed"))

	if got := s.Status(); !strings.Contains(got, "state=started") {
		t.Fatalf("Status = %q; a late reader must not drop the new session", got)
	}
	s.mu.Lock()
	conn := s.cur.conn
	s.mu.Unlock()
	if conn != conn2 {
		t.Fatal("a late reader must not clear the new connection")
	}
}

// TestPauseRejectedWhenAsyncBreakUnsupported checks the clear error when the
// engine reported supports_async=0 during the handshake.
func TestPauseRejectedWhenAsyncBreakUnsupported(t *testing.T) {
	s := newSession("/l", "/d")
	s.cur.asyncBreak = false
	if _, err := s.step("break", false); err == nil || !strings.Contains(err.Error(), "supports_async=0") {
		t.Fatalf("pause = %v; want a supports_async=0 error", err)
	}
}

// TestAdoptNegotiatesAsyncBreak checks that adopt reads supports_async and
// disables pause when the engine answers 0.
func TestAdoptNegotiatesAsyncBreak(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		want  bool
	}{
		{"supported", featureAsyncResponse, true},
		{"unsupported", noAsyncResponse, false},
		{"unknown feature", `<response command="feature_get" feature_name="supports_async" supported="0"/>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, conn := newPipe(t)
			s := newSession("/l", "/d")
			if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			go func() {
				eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
				eng.respond(
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					`<response command="feature_set" success="1"/>`,
					tc.reply,
					`<response command="breakpoint_set" id="7"/>`,
				)
			}()

			s.adopt(conn)
			if s.cur.asyncBreak != tc.want {
				t.Fatalf("asyncBreak = %v; want %v for %s", s.cur.asyncBreak, tc.want, tc.reply)
			}
		})
	}
}
func TestPortHolderConflictRules(t *testing.T) {
	// A holder on our own address takes the connection, a holder on another one
	// does not, and binding a wildcard conflicts with every holder — the verdict
	// --listen-addr 0.0.0.0 has always given, whatever the holder's address.
	tests := []struct {
		bindHost string
		name     string
		want     bool
	}{
		{"127.0.0.1", "*:9003", true},
		{"127.0.0.1", "127.0.0.1:9003", true},
		{"127.0.0.1", "192.168.1.5:9003", false},
		{"0.0.0.0", "127.0.0.1:9003", true},
		{"0.0.0.0", "*:9003", true},
		{"::1", "[::1]:9003", true},
		{"::1", "[::]:9003", true},
		{"::1", "[0:0:0:0:0:0:0:1]:9003", true}, // one address, two spellings
		{"127.0.0.1", "[::ffff:127.0.0.1]:9003", true},
		{"::1", "127.0.0.1:9003", false},
		{"::", "127.0.0.1:9003", true},
		{"127.0.0.1", "garbage", false}, // an unreadable name is no holder
		{"0.0.0.0", "garbage", false},
	}
	for _, tt := range tests {
		if got := conflicts(tt.bindHost, tt.name); got != tt.want {
			t.Errorf("conflicts(%q, %q) = %v, want %v", tt.bindHost, tt.name, got, tt.want)
		}
	}
}

func TestPortHolderFromLsof(t *testing.T) {
	// Verbatim lsof output: macOS writes the state into the NAME column and Linux
	// lsof does not, and a port's holders come in lsof's own order.
	const header = "COMMAND   PID          USER   FD   TYPE             DEVICE SIZE/OFF NODE NAME\n"
	const macOS = header +
		"Python  6653 paolovalletta    5u  IPv4 0x1111111111111111      0t0  TCP 192.168.1.5:9003 (LISTEN)\n" +
		"Python  6672 paolovalletta    3u  IPv4 0x2222222222222222      0t0  TCP 127.0.0.1:9003 (LISTEN)\n"
	const linux = "COMMAND PID USER   FD   TYPE  DEVICE SIZE/OFF NODE NAME\n" +
		"python 1234 dev    3u  IPv4 1234567      0t0  TCP 127.0.0.1:9003\n"

	tests := []struct {
		name     string
		bindHost string
		out      string
		want     string
		wantSeen bool
	}{
		{"the conflicting holder is not the one lsof printed first", "127.0.0.1", macOS, "Python (pid=6672 user=paolovalletta)", true},
		{"the other address's holder is still reachable", "192.168.1.5", macOS, "Python (pid=6653 user=paolovalletta)", true},
		{"no holder conflicts", "10.0.0.1", macOS, "", true},
		{"linux output carries no state in NAME", "127.0.0.1", linux, "python (pid=1234 user=dev)", true},
		{"a wildcard holder conflicts with a specific address", "127.0.0.1", header + "python 1 dev 3u IPv4 1 0t0 TCP *:9003 (LISTEN)\n", "python (pid=1 user=dev)", true},
		{"a holder on another address does not", "127.0.0.1", header + "python 1 dev 3u IPv4 1 0t0 TCP 10.1.1.1:9003 (LISTEN)\n", "", true},
		{"output without a header", "127.0.0.1", "python 1 dev 3u IPv4 1 0t0 TCP 127.0.0.1:9003\n", "python (pid=1 user=dev)", true},
		{"a line about another port", "0.0.0.0", header + "python 1 dev 3u IPv4 1 0t0 TCP 127.0.0.1:19003 (LISTEN)\n", "", false},
		{"header only", "127.0.0.1", header, "", false},
		{"header only, wildcard", "0.0.0.0", header, "", false},
		{"empty output", "127.0.0.1", "", "", false},
	}
	for _, tt := range tests {
		if got, seen := portHolderFromLsof(tt.bindHost, "9003", tt.out); got != tt.want || seen != tt.wantSeen {
			t.Errorf("%s: portHolderFromLsof(%q) = %q, %v, want %q, %v", tt.name, tt.bindHost, got, seen, tt.want, tt.wantSeen)
		}
	}
}

func TestLsofHost(t *testing.T) {
	tests := []struct {
		name string
		want string
		ok   bool
	}{
		{"*:9003", "*", true},
		{"127.0.0.1:9003", "127.0.0.1", true},
		{"[::1]:9003", "::1", true},
		{"[::]:9003", "::", true},
	}
	for _, tt := range tests {
		got, ok := lsofHost(tt.name)
		if got != tt.want || ok != tt.ok {
			t.Errorf("lsofHost(%q) = %q, %v, want %q, %v", tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

func TestBreakpointArgsLine(t *testing.T) {
	got := bp{file: "/d/a.php", line: 3}.setArgs()
	want := `-t line -f "file:///d/a.php" -n 3`
	if got != want {
		t.Fatalf("setArgs() = %q; want %q", got, want)
	}
}

func TestBreakpointArgsConditional(t *testing.T) {
	got := bp{file: "/d/a.php", line: 3, condition: "$i == 5"}.setArgs()
	want := `-t conditional -f "file:///d/a.php" -n 3 -- JGkgPT0gNQ==`
	if got != want {
		t.Fatalf("setArgs() = %q; want %q", got, want)
	}
}

func TestBreakpointArgsHitCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    bp
		want string
	}{
		{"hit only", bp{file: "/d/a.php", line: 3, hitValue: 3, hitCond: "=="}, `-t line -f "file:///d/a.php" -n 3 -h 3 -o ==`},
		{"condition and hit", bp{file: "/d/a.php", line: 3, condition: "$i > 5", hitValue: 3, hitCond: "=="}, `-t conditional -f "file:///d/a.php" -n 3 -h 3 -o == -- JGkgPiA1`},
	} {
		if got := tc.b.setArgs(); got != tc.want {
			t.Errorf("%s: setArgs() = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestSetBreakpointConditionalLive(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	wantCmd := `breakpoint_set -t conditional -f "file:///d/a.php" -n 3 -- JGkgPT0gNQ==`
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != wantCmd {
			t.Errorf("engine got %q; want %q", cmd, wantCmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `" id="10001"/>`)
	}()

	out, err := s.SetBreakpoint(bp{file: "a.php", line: 3, condition: "$i == 5"})
	if err != nil {
		t.Fatalf("SetBreakpoint() error = %v", err)
	}
	if !strings.Contains(out, "id=10001") || !strings.Contains(out, "if $i == 5") ||
		!strings.Contains(out, "note: Xdebug does not validate conditions") {
		t.Fatalf("SetBreakpoint() = %q; want id, condition and warning", out)
	}
}

func TestAdoptReplaysConditionalBreakpoint(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.pending = []bp{{file: "/d/a.php", line: 3, condition: "$i > 5", hitValue: 2, hitCond: "==", qid: "q1"}}
	wantCmd := `breakpoint_set -t conditional -f "file:///d/a.php" -n 3 -h 2 -o == -- JGkgPiA1`
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		for i := 0; i < 7; i++ {
			cmd, tx := eng.readCmd()
			switch {
			case strings.HasPrefix(cmd, "breakpoint_set"):
				if cmd != wantCmd {
					t.Errorf("replayed command = %q; want %q", cmd, wantCmd)
				}
				eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `" id="7"/>`)
				return
			case strings.HasPrefix(cmd, "feature_get"):
				eng.send(xmlProlog + withTx(featureAsyncResponse, tx))
			default:
				eng.send(xmlProlog + withTx(`<response command="feature_set" success="1"/>`, tx))
			}
		}
	}()

	s.adopt(conn)
	if len(s.pending) != 1 || engineIDAt(s, 0) != "7" {
		t.Fatalf("pending = %+v; want replayed breakpoint applied with id 7", s.pending)
	}
}

func TestBreakpointListShowsCondition(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != "breakpoint_list" {
			t.Errorf("engine got %q; want breakpoint_list", cmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_list" transaction_id="` + tx + `">` +
			`<breakpoint type="line" filename="file:///d/a.php" lineno="6" state="enabled" hit_count="4" hit_condition="&gt;=" hit_value="3" id="10001"></breakpoint>` +
			`<breakpoint type="conditional" filename="file:///d/a.php" lineno="6" state="enabled" hit_count="0" hit_value="0" id="10002"><expression encoding="base64"><![CDATA[JGkgPT0gNQ==]]></expression></breakpoint>` +
			`</response>`)
	}()

	text, err := s.BreakpointList()
	if err != nil {
		t.Fatalf("BreakpointList() error = %v", err)
	}
	if !strings.Contains(text, "id=10001 enabled /l/a.php:6 hit>=3 hits=4") ||
		!strings.Contains(text, "id=10002 enabled /l/a.php:6 if $i == 5 hits=0") {
		t.Fatalf("BreakpointList() = %q; want decoded condition and hit details", text)
	}
}

func collectStepCommands(t *testing.T, ch <-chan string, n int) []string {
	t.Helper()
	got := make([]string, 0, n)
	for len(got) < n {
		select {
		case cmd := <-ch:
			got = append(got, cmd)
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d commands %q, want %d", len(got), got, n)
		}
	}
	return got
}

func TestStepWithLocals(t *testing.T) {
	s, eng := newActivePipe(t)
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response xmlns:xdebug="https://xdebug.org/dbgp/xdebug" command="step_over" status="break" reason="ok">` +
				`<xdebug:message filename="file:///d/a.php" lineno="5"/></response>`
		case "context_get -d 0 -c 0":
			return `<response command="context_get" status="break">` +
				`<property name="$x" fullname="$x" type="int">1</property>` +
				`<property name="$big" fullname="$big" type="array" numchildren="5"></property></response>`
		default:
			return `<response command="feature_set" status="break"/>`
		}
	}, 4)

	out, err := s.step("step_over", true)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	got := collectStepCommands(t, cmds, 4)
	want := []string{
		"step_over",
		"feature_set -n max_depth -v 0",
		"context_get -d 0 -c 0",
		"feature_set -n max_depth -v 3",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("engine commands = %q; want %q", got, want)
	}
	if !strings.Contains(out, "location=/l/a.php:5") ||
		!strings.Contains(out, "$x (int) = 1") ||
		!strings.Contains(out, "$big (array) = array {5 children}") {
		t.Fatalf("step output = %q; want the location and both locals", out)
	}
}

func TestStepWithoutLocals(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("step_over -i 1\x00", `<response command="step_over" status="break" reason="ok"/>`)

	if _, err := s.step("step_over", false); err != nil {
		t.Fatalf("step() error = %v", err)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got another command after a step without locals")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestStepStoppingSkipsLocals(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("step_over -i 1\x00", `<response command="step_over" status="stopping" reason="ok"/>`)

	out, err := s.step("step_over", true)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	if !strings.Contains(out, "(script finished)") || !strings.Contains(out, "location=-") {
		t.Fatalf("step output = %q; want a finished script without a location", out)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got a command after status=stopping")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestStepLocalsCapped(t *testing.T) {
	s, eng := newActivePipe(t)
	var props strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&props, `<property name="$v%d" fullname="$v%d" type="int">%d</property>`, i, i, i)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case strings.HasPrefix(cmd, "step_over"):
			return `<response command="step_over" status="break" reason="ok">` +
				`<message filename="file:///d/a.php" lineno="1"/></response>`
		case strings.HasPrefix(cmd, "context_get"):
			return `<response command="context_get" status="break">` + props.String() + `</response>`
		default:
			return `<response command="feature_set" status="break"/>`
		}
	}, 4)

	out, err := s.step("step_over", true)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	collectStepCommands(t, cmds, 4)
	if n := strings.Count(out, "\n  $v"); n != maxLocalsLines {
		t.Fatalf("locals lines = %d; want %d", n, maxLocalsLines)
	}
	if !strings.Contains(out, "(10 more; call context for all)") {
		t.Fatalf("step output = %q; want the more-vars note", out)
	}
	if strings.Contains(out, "$v30") {
		t.Fatalf("step output = %q; want no variable after the cap", out)
	}
}

func TestStepLocalsErrorDoesNotFailStep(t *testing.T) {
	s, eng := newActivePipe(t)
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case strings.HasPrefix(cmd, "step_over"):
			return `<response command="step_over" status="break" reason="ok">` +
				`<message filename="file:///d/a.php" lineno="7"/></response>`
		case strings.HasPrefix(cmd, "context_get"):
			return `<response command="context_get" status="break"><error code="301"><message>could not get context</message></error></response>`
		default:
			return `<response command="feature_set" status="break"/>`
		}
	}, 4)

	out, err := s.step("step_over", true)
	if err != nil {
		t.Fatalf("step() error = %v; want the step to succeed", err)
	}
	got := collectStepCommands(t, cmds, 4)
	if got[3] != "feature_set -n max_depth -v 3" {
		t.Fatalf("last command = %q; want the max_depth restore", got[3])
	}
	if !strings.Contains(out, "state=break") || !strings.Contains(out, "locals: (error") {
		t.Fatalf("step output = %q; want the step output and a locals error line", out)
	}
}

func TestWatchAddListRemove(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.WatchAdd("$i")
	if err != nil || out != "watch 1 added: $i" {
		t.Fatalf("WatchAdd = %q, %v; want watch 1 added: $i", out, err)
	}
	out, err = s.WatchAdd("count($items)")
	if err != nil || out != "watch 2 added: count($items)" {
		t.Fatalf("WatchAdd = %q, %v; want watch 2 added: count($items)", out, err)
	}
	out, err = s.WatchList()
	want := "[1] $i\n[2] count($items)\n(not paused; values are shown after the next run/step)"
	if err != nil || out != want {
		t.Fatalf("WatchList = %q, %v; want %q", out, err, want)
	}
	out, err = s.WatchRemove(1)
	if err != nil || out != "watch 1 removed" {
		t.Fatalf("WatchRemove(1) = %q, %v; want watch 1 removed", out, err)
	}
	out, err = s.WatchList()
	want = "[2] count($items)\n(not paused; values are shown after the next run/step)"
	if err != nil || out != want {
		t.Fatalf("WatchList after remove = %q, %v; want %q", out, err, want)
	}
	if _, err := s.WatchRemove(99); err == nil || !strings.Contains(err.Error(), "no watch with id 99") {
		t.Fatalf("WatchRemove(99) = %v; want no watch with id 99", err)
	}
	out, err = s.WatchClear()
	if err != nil || out != "cleared 1 watch(es)" {
		t.Fatalf("WatchClear = %q, %v; want cleared 1 watch(es)", out, err)
	}
	if out, err := s.WatchList(); err != nil || out != "(no watches)" {
		t.Fatalf("WatchList after clear = %q, %v; want (no watches)", out, err)
	}
}

func TestWatchAddRejectsEmpty(t *testing.T) {
	s := newSession("/l", "/d")
	for _, expr := range []string{"", "  "} {
		if _, err := s.WatchAdd(expr); err == nil || err.Error() != "expression required" {
			t.Fatalf("WatchAdd(%q) = %v; want expression required", expr, err)
		}
	}
	if _, err := s.WatchAdd("$a\x00b"); err == nil || err.Error() != "expression must not contain NUL" {
		t.Fatalf("WatchAdd with NUL = %v; want expression must not contain NUL", err)
	}
}

func TestWatchAddLimit(t *testing.T) {
	s := newSession("/l", "/d")
	for i := 1; i <= maxWatches; i++ {
		if _, err := s.WatchAdd(fmt.Sprintf("$v%d", i)); err != nil {
			t.Fatalf("WatchAdd %d: %v", i, err)
		}
	}
	if _, err := s.WatchAdd("$one_too_many"); err == nil || err.Error() != "too many watches (max 20)" {
		t.Fatalf("21st WatchAdd = %v; want too many watches (max 20)", err)
	}
}

func TestStepEvaluatesWatches(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$i"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WatchAdd("count($items)"); err != nil {
		t.Fatal(err)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response command="step_over" status="break" reason="ok">` +
				`<message filename="file:///d/a.php" lineno="5"/></response>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte("$i")):
			return `<response command="eval" status="break"><property type="int">3</property></response>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte("count($items)")):
			return `<response command="eval" status="break"><property type="int">10</property></response>`
		default:
			t.Errorf("unexpected engine command %q", cmd)
			return `<response status="break"/>`
		}
	}, 3)

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	got := collectStepCommands(t, cmds, 3)
	want := []string{
		"step_over",
		"eval -- " + base64.StdEncoding.EncodeToString([]byte("$i")),
		"eval -- " + base64.StdEncoding.EncodeToString([]byte("count($items)")),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("engine commands = %q; want %q", got, want)
	}
	for _, line := range []string{"state=break reason=ok", "location=/l/a.php:5", "watches:", "  [1] $i = (int) 3", "  [2] count($items) = (int) 10"} {
		if !strings.Contains(out, line) {
			t.Errorf("step output = %q; missing %q", out, line)
		}
	}
}

func TestStepWithLocalsAndWatches(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$i"); err != nil {
		t.Fatal(err)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		switch {
		case cmd == "step_over":
			return `<response command="step_over" status="break" reason="ok">` +
				`<message filename="file:///d/a.php" lineno="5"/></response>`
		case cmd == "context_get -d 0 -c 0":
			return `<response command="context_get" status="break"><property name="$x" fullname="$x" type="int">1</property></response>`
		case strings.HasPrefix(cmd, "eval -- "):
			return `<response command="eval" status="break"><property type="int">3</property></response>`
		default:
			return `<response command="feature_set" status="break"/>`
		}
	}, 5)

	out, err := s.step("step_over", true)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	collectStepCommands(t, cmds, 5)
	localsAt := strings.Index(out, "locals:")
	watchesAt := strings.Index(out, "watches:")
	if localsAt < 0 || watchesAt < 0 || watchesAt < localsAt {
		t.Fatalf("step output = %q; want the watches block after the locals block", out)
	}
	if !strings.Contains(out, "  [1] $i = (int) 3") {
		t.Fatalf("step output = %q; want the watch value", out)
	}
}

func TestStepWatchErrorContinues(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WatchAdd("$b"); err != nil {
		t.Fatal(err)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response command="step_over" status="break" reason="ok"/>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte("$a")):
			return `<response command="eval"><error code="206"><message><![CDATA[Call to undefined function]]></message></error></response>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte("$b")):
			return `<response command="eval" status="break"><property type="int">2</property></response>`
		default:
			t.Errorf("unexpected engine command %q", cmd)
			return `<response status="break"/>`
		}
	}, 3)

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v; want the step to succeed", err)
	}
	collectStepCommands(t, cmds, 3)
	if !strings.Contains(out, "  [1] $a = eval error 206: Call to undefined function") ||
		!strings.Contains(out, "  [2] $b = (int) 2") {
		t.Fatalf("step output = %q; want the error for [1] and the value for [2]", out)
	}
}

func TestStepWatchMultiline(t *testing.T) {
	s, eng := newActivePipe(t)
	expr := "$a\n$b"
	if _, err := s.WatchAdd(expr); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WatchAdd("$s"); err != nil {
		t.Fatal(err)
	}
	val := "line1\nline2\rline3"
	b64Val := base64.StdEncoding.EncodeToString([]byte(val))
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response command="step_over" status="break" reason="ok"/>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte(expr)):
			return `<response command="eval" status="break"><property type="int">2</property></response>`
		case "eval -- " + base64.StdEncoding.EncodeToString([]byte("$s")):
			return `<response command="eval" status="break"><property type="string" encoding="base64">` + b64Val + `</property></response>`
		default:
			t.Errorf("unexpected engine command %q", cmd)
			return `<response status="break"/>`
		}
	}, 3)

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	collectStepCommands(t, cmds, 3)
	idx := strings.Index(out, "watches:")
	if idx < 0 {
		t.Fatalf("step output = %q; want a watches block", out)
	}
	lines := strings.Split(out[idx:], "\n")
	want := []string{
		"watches:",
		`  [1] $a\n$b = (int) 2`,
		`  [2] $s = (string) "line1\nline2\rline3"`,
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("watches lines = %q; want %q", lines, want)
	}
}

func TestStepWatchNull(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$nope"); err != nil {
		t.Fatal(err)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response command="step_over" status="break" reason="ok"/>`
		default:
			return `<response command="eval" status="break"><property type="null"/></response>`
		}
	}, 2)

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	collectStepCommands(t, cmds, 2)
	if !strings.Contains(out, "  [1] $nope = (null) null") {
		t.Fatalf("step output = %q; want the null watch line", out)
	}
}

func TestStepStoppingSkipsWatches(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$i"); err != nil {
		t.Fatal(err)
	}
	go eng.respondTo("step_over -i 1\x00", `<response command="step_over" status="stopping" reason="ok"/>`)

	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	if strings.Contains(out, "watches:") {
		t.Fatalf("step output = %q; want no watches block for status=stopping", out)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got an eval command after status=stopping")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestPauseSkipsWatches(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$i"); err != nil {
		t.Fatal(err)
	}
	go eng.respondTo("break -i 1\x00", `<response command="break" status="break" reason="ok"/>`)

	out, err := s.step("break", false)
	if err != nil {
		t.Fatalf("pause error = %v", err)
	}
	if strings.Contains(out, "watches:") {
		t.Fatalf("pause output = %q; want no watches block", out)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got an eval command after pause")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestWatchesPersistAcrossSessions(t *testing.T) {
	s, _ := newActivePipe(t)
	if _, err := s.WatchAdd("$i"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.dropLocked()
	s.mu.Unlock()
	out, err := s.WatchList()
	want := "[1] $i\n(not paused; values are shown after the next run/step)"
	if err != nil || out != want {
		t.Fatalf("WatchList after session drop = %q, %v; want %q", out, err, want)
	}
}

func TestWatchListPausedEvaluates(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	if _, err := s.WatchAdd("$a"); err != nil {
		t.Fatal(err)
	}
	cmds := answerSequence(eng, func(cmd string) string {
		if cmd != "eval -- "+base64.StdEncoding.EncodeToString([]byte("$a")) {
			t.Errorf("engine command = %q; want eval of $a", cmd)
		}
		return `<response command="eval" status="break"><property type="int">7</property></response>`
	}, 1)
	out, err := s.WatchList()
	if err != nil {
		t.Fatalf("WatchList() error = %v", err)
	}
	collectStepCommands(t, cmds, 1)
	if !strings.Contains(out, "watches:") || !strings.Contains(out, "  [1] $a = (int) 7") {
		t.Fatalf("WatchList = %q; want evaluated watch", out)
	}
}

func TestWatchValueTruncated(t *testing.T) {
	s, eng := newActivePipe(t)
	if _, err := s.WatchAdd("$s"); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", maxWatchValueBytes+50)
	b64 := base64.StdEncoding.EncodeToString([]byte(long))
	cmds := answerSequence(eng, func(cmd string) string {
		switch cmd {
		case "step_over":
			return `<response command="step_over" status="break" reason="ok"/>`
		default:
			return `<response command="eval" status="break"><property type="string" encoding="base64">` + b64 + `</property></response>`
		}
	}, 2)
	out, err := s.step("step_over", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	collectStepCommands(t, cmds, 2)
	want := "  [1] $s = (string) " + strings.Repeat("x", maxWatchValueBytes) + "…"
	if !strings.Contains(out, want) {
		t.Fatalf("step output = %q; want the watch value cut at %d bytes with an ellipsis", out, maxWatchValueBytes)
	}
}

func TestTruncateLocalsKeepsUTF8(t *testing.T) {
	long := strings.Repeat("é", maxLocalsValueBytes)
	got := truncateLocals(long)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncateLocals = %q; want valid UTF-8 with an ellipsis", got)
	}
	if len(got) > maxLocalsValueBytes+len("…") {
		t.Fatalf("truncateLocals length = %d; want at most %d bytes plus the ellipsis", len(got), maxLocalsValueBytes)
	}
}
func TestOpenOnceBindsListenAddr(t *testing.T) {
	s := newSession(t.TempDir(), "")
	s.dbgAddr = "127.0.0.1:0" // port 0: the OS picks one, and lsof is skipped
	if _, _, err := s.openOnce(s.ctx, 2*time.Second, 0); err != nil {
		t.Fatalf("openOnce: %v", err)
	}
	t.Cleanup(s.closeLn)

	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		t.Fatal("no listener published")
	}
	if got := ln.Addr().(*net.TCPAddr).IP.String(); got != "127.0.0.1" {
		t.Errorf("listener bound %s, want 127.0.0.1", got)
	}
}
func TestBreakpointArgsException(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    bp
		want string
	}{
		{"class", bp{kind: "exception", exception: "MyEx"}, `-t exception -x "MyEx"`},
		{"fatal error", bp{kind: "exception", exception: "Fatal error"}, `-t exception -x "Fatal error"`},
		{"hit count", bp{kind: "exception", exception: "MyEx", hitValue: 2, hitCond: "=="}, `-t exception -x "MyEx" -h 2 -o ==`},
		{"namespaced", bp{kind: "exception", exception: `App\Svc\MyEx`}, `-t exception -x "App\\Svc\\MyEx"`},
	} {
		if got := tc.b.setArgs(); got != tc.want {
			t.Errorf("%s: setArgs() = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestDescribeExceptionBreakpoint(t *testing.T) {
	b := bp{kind: "exception", exception: "RuntimeException", hitValue: 2, hitCond: ">="}
	identity := func(p string) string { return p }
	if got, want := b.describe(identity), "exception RuntimeException hit>=2"; got != want {
		t.Fatalf("describe() = %q; want %q", got, want)
	}
	b = bp{kind: "exception", exception: "Fatal error"}
	if got, want := b.describe(identity), "exception Fatal error"; got != want {
		t.Fatalf("describe() = %q; want %q", got, want)
	}
}

func TestSetExceptionBreakpointQueued(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.SetExceptionBreakpoint("Fatal error", 0, "")
	if err != nil {
		t.Fatalf("SetExceptionBreakpoint() error = %v", err)
	}
	want := `exception breakpoint queued "Fatal error" (applied on next session)`
	if out != want {
		t.Fatalf("SetExceptionBreakpoint() = %q; want %q", out, want)
	}
	if len(s.pending) != 1 || s.pending[0].kind != "exception" || s.pending[0].exception != "Fatal error" ||
		s.pending[0].qid != "q1" {
		t.Fatalf("pending = %+v; want one queued exception breakpoint", s.pending)
	}
}

func TestSetExceptionBreakpointValidation(t *testing.T) {
	s := newSession("/l", "/d")
	if out, err := s.SetExceptionBreakpoint("  ", 0, ""); err == nil || err.Error() != "exception required" || out != "" {
		t.Fatalf("empty exception = %q, %v; want exception required", out, err)
	}
	if _, err := s.SetExceptionBreakpoint("MyEx", -1, ""); err == nil || err.Error() != "hit_value must be >= 0" {
		t.Fatalf("negative hit_value error = %v", err)
	}
	if _, err := s.SetExceptionBreakpoint("MyEx", 0, "=="); err == nil || err.Error() != "hit_condition needs hit_value" {
		t.Fatalf("hit_condition without hit_value error = %v", err)
	}
	if _, err := s.SetExceptionBreakpoint("MyEx", 1, "!="); err == nil || err.Error() != "hit_condition must be one of >=, ==, %" {
		t.Fatalf("bad hit_condition error = %v", err)
	}
}

func TestSetExceptionBreakpointLive(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	wantCmd := `breakpoint_set -t exception -x "RuntimeException" -h 2 -o >=`
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != wantCmd {
			t.Errorf("engine got %q; want %q", cmd, wantCmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `" id="10003"/>`)
	}()
	out, err := s.SetExceptionBreakpoint("RuntimeException", 2, "")
	if err != nil {
		t.Fatalf("SetExceptionBreakpoint() error = %v", err)
	}
	want := "exception breakpoint set id=10003 RuntimeException (subclasses match; caught and uncaught both stop at the throw point)"
	if out != want {
		t.Fatalf("SetExceptionBreakpoint() = %q; want %q", out, want)
	}
	if len(s.pending) != 1 || engineIDAt(s, 0) != "10003" || s.pending[0].kind != "exception" {
		t.Fatalf("pending = %+v; want applied exception breakpoint", s.pending)
	}
}

func TestSetExceptionBreakpointEngineError(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	go func() {
		_, tx := eng.readCmd()
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `"><error code="1"><message>parse error in command</message></error></response>`)
	}()
	out, err := s.SetExceptionBreakpoint("Fatal error", 0, "")
	if err == nil || err.Error() != "breakpoint_set error 1: parse error in command" || out != "" {
		t.Fatalf("SetExceptionBreakpoint() = %q, %v; want the engine error", out, err)
	}
	if len(s.pending) != 0 {
		t.Fatalf("a rejected live exception breakpoint must not be stored, got %+v", s.pending)
	}
}

func TestAdoptReplaysExceptionBreakpoint(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	s.pending = []bp{{kind: "exception", exception: "Fatal error", qid: "q1"}}
	wantCmd := `breakpoint_set -t exception -x "Fatal error"`
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		for i := 0; i < 7; i++ {
			cmd, tx := eng.readCmd()
			switch {
			case strings.HasPrefix(cmd, "breakpoint_set"):
				if cmd != wantCmd {
					t.Errorf("replayed command = %q; want %q", cmd, wantCmd)
				}
				eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `" id="7"/>`)
				return
			case strings.HasPrefix(cmd, "feature_get"):
				eng.send(xmlProlog + withTx(featureAsyncResponse, tx))
			default:
				eng.send(xmlProlog + withTx(`<response command="feature_set" success="1"/>`, tx))
			}
		}
	}()

	s.adopt(conn)
	if len(s.pending) != 1 || engineIDAt(s, 0) != "7" {
		t.Fatalf("pending = %+v; want replayed exception breakpoint applied with id 7", s.pending)
	}
}

func TestStepReportsException(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><xdebug:message filename="file:///d/a.php" lineno="11" exception="MyEx"><![CDATA[caught one]]></xdebug:message></response>`)

	out, err := s.step("run", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	for _, want := range []string{"state=break reason=ok", "location=/l/a.php:11", "exception=MyEx: caught one"} {
		if !strings.Contains(out, want) {
			t.Errorf("step output = %q; missing %q", out, want)
		}
	}
	if strings.Contains(out, "note: script is in shutdown") {
		t.Errorf("step output = %q; want no shutdown note for a normal exception", out)
	}
}

func TestStepReportsFatalErrorShutdown(t *testing.T) {
	s, eng := newActivePipe(t)
	fatalXML := `<response command="run" status="break" reason="ok"><xdebug:message filename="file:///d/a.php" lineno="14" exception="Fatal error" code="1"><![CDATA[Uncaught MyEx: uncaught boom in /app/t.php:14` + "\n" +
		`Stack trace:` + "\n" + `#0 {main}` + "\n" + `  thrown]]></xdebug:message></response>`
	go eng.respondTo("run -i 1\x00", fatalXML)

	out, err := s.step("run", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	for _, want := range []string{
		"location=/l/a.php:14",
		"exception=Fatal error (code 1): Uncaught MyEx: uncaught boom in /app/t.php:14",
		"note: script is in shutdown; stack and context are not available, eval still works",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("step output = %q; missing %q", out, want)
		}
	}
	go eng.respondTo("stack_get -i 2\x00", `<response command="stack_get"/>`)
	stack, err := s.Stack()
	if err != nil || stack != "(no stack: script is in shutdown after a fatal error)" {
		t.Fatalf("Stack() = %q, %v; want the shutdown no-stack text", stack, err)
	}
	go eng.respondTo("eval -i 3 -- "+base64.StdEncoding.EncodeToString([]byte("10"))+"\x00",
		`<response command="eval"><property type="int">10</property></response>`)
	if got, err := s.Eval("10"); err != nil || got != "(int) 10" {
		t.Fatalf("Eval() = %q, %v; want 10 during shutdown", got, err)
	}
}

func TestStepReportsLongExceptionMessageTruncated(t *testing.T) {
	s, eng := newActivePipe(t)
	long := strings.Repeat("x", 600)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="2" exception="Warning" code="2"><![CDATA[`+long+`]]></message></response>`)
	out, err := s.step("run", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	wantLine := "exception=Warning (code 2): " + strings.Repeat("x", 500) + "…"
	if !strings.Contains(out, wantLine) {
		t.Fatalf("step output = %q; want exception message cut at 500 bytes plus ellipsis", out)
	}
}

func TestContextGuardAfterFatalError(t *testing.T) {
	s, eng := newActivePipe(t)
	s.mu.Lock()
	s.cur.shutdown = true
	s.mu.Unlock()
	got := make(chan string, 1)
	go func() {
		_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 1024)
		n, err := eng.conn.Read(buf)
		if err != nil {
			got <- ""
			return
		}
		got <- string(buf[:n])
		eng.send(xmlProlog + `<response command="context_get" transaction_id="1"/>`)
	}()
	text, err := s.Context(0, 0)
	if err == nil || err.Error() != fatalContextErr || text != "" {
		t.Fatalf("Context() = %q, %v; want guard error %q", text, err, fatalContextErr)
	}
	if sent := <-got; sent != "" {
		t.Fatalf("Context sent %q during shutdown; want no command", sent)
	}
}

func TestPropertyGetGuardAfterFatalError(t *testing.T) {
	s, eng := newActivePipe(t)
	s.mu.Lock()
	s.cur.shutdown = true
	s.mu.Unlock()
	got := make(chan string, 1)
	go func() {
		_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 1024)
		n, err := eng.conn.Read(buf)
		if err != nil {
			got <- ""
			return
		}
		got <- string(buf[:n])
		eng.send(xmlProlog + `<response command="property_get" transaction_id="1"/>`)
	}()
	text, err := s.PropertyGet("$x", 0, 0, defaultMaxDepth, 4096, 0)
	if err == nil || err.Error() != fatalContextErr || text != "" {
		t.Fatalf("PropertyGet() = %q, %v; want guard error %q", text, err, fatalContextErr)
	}
	if sent := <-got; sent != "" {
		t.Fatalf("PropertyGet sent %q during shutdown; want no command", sent)
	}
}

func TestStepLocalsGuardAfterFatalError(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="14" exception="Fatal error" code="1"><![CDATA[Uncaught MyEx]]></message></response>`)
	out, err := s.step("run", true)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	if !strings.Contains(out, "locals: (error: "+fatalContextErr+")") {
		t.Fatalf("step output = %q; want a guarded locals error", out)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("engine got a command after a fatal error step with locals")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestExceptionStateResetOnNextStep(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="11" exception="MyEx"><![CDATA[caught one]]></message></response>`)
	out, err := s.step("run", false)
	if err != nil || !strings.Contains(out, "exception=MyEx: caught one") {
		t.Fatalf("first step = %q, %v; want exception line", out, err)
	}
	go eng.respondTo("step_over -i 2\x00",
		`<response command="step_over" status="break" reason="ok"><message filename="file:///d/a.php" lineno="12"/></response>`)
	out, err = s.step("step_over", false)
	if err != nil {
		t.Fatalf("second step error = %v", err)
	}
	if strings.Contains(out, "exception=") || strings.Contains(out, "note: script is in shutdown") {
		t.Fatalf("second step = %q; want no exception line or shutdown note", out)
	}
	go eng.respondTo("context_get -i 3 -d 0\x00",
		`<response command="context_get"><property name="$z" fullname="$z" type="int">1</property></response>`)
	if got, err := s.Context(0, 0); err != nil || !strings.Contains(got, "$z (int) = 1") {
		t.Fatalf("Context after reset = %q, %v; want it to work again", got, err)
	}
}

func TestFatalShutdownStateResetOnNextStep(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><message filename="file:///d/a.php" lineno="14" exception="Fatal error" code="1"><![CDATA[Uncaught MyEx]]></message></response>`)
	out, err := s.step("run", false)
	if err != nil || !strings.Contains(out, "note: script is in shutdown") {
		t.Fatalf("first step = %q, %v; want shutdown note", out, err)
	}
	go eng.respondTo("step_over -i 2\x00",
		`<response command="step_over" status="break" reason="ok"><message filename="file:///d/a.php" lineno="15"/></response>`)
	out, err = s.step("step_over", false)
	if err != nil {
		t.Fatalf("second step error = %v", err)
	}
	if strings.Contains(out, "exception=") || strings.Contains(out, "note: script is in shutdown") {
		t.Fatalf("second step = %q; want exception and shutdown state cleared", out)
	}
	go eng.respondTo("context_get -i 3 -d 0\x00",
		`<response command="context_get"><property name="$z" fullname="$z" type="int">2</property></response>`)
	if got, err := s.Context(0, 0); err != nil || !strings.Contains(got, "$z (int) = 2") {
		t.Fatalf("Context after fatal reset = %q, %v; want it to work again", got, err)
	}
}

func TestBreakpointListExceptionBreakpoints(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.mu.Lock()
	s.pending = append(s.pending, bp{kind: "exception", exception: "Fatal error", qid: "q1"})
	s.mu.Unlock()
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != "breakpoint_list" {
			t.Errorf("engine got %q; want breakpoint_list", cmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_list" transaction_id="` + tx + `">` +
			`<breakpoint type="exception" exception="RuntimeException" state="enabled" hit_count="0" hit_value="0" id="10003"></breakpoint>` +
			`</response>`)
	}()
	text, err := s.BreakpointList()
	if err != nil {
		t.Fatalf("BreakpointList() error = %v", err)
	}
	if !strings.Contains(text, "id=10003 enabled exception RuntimeException hits=0\n") ||
		!strings.Contains(text, "queued q1 exception Fatal error\n") {
		t.Fatalf("BreakpointList() = %q; want engine and queued exception lines", text)
	}
}

func TestBreakpointListNoSessionExceptionQueued(t *testing.T) {
	s := newSession("/l", "/d")
	if _, err := s.SetExceptionBreakpoint("RuntimeException", 2, "=="); err != nil {
		t.Fatal(err)
	}
	text, err := s.BreakpointList()
	if err != nil || text != "queued q1 exception RuntimeException hit==2\n" {
		t.Fatalf("BreakpointList() = %q, %v; want queued exception describe line", text, err)
	}
}

func TestContextGuardWaitsForRunningStep(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.seqMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := s.Context(0, 0)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	s.cur.shutdown = true
	s.mu.Unlock()
	s.cur.seqMu.Unlock()
	select {
	case err := <-done:
		if err == nil || err.Error() != fatalContextErr {
			t.Fatalf("Context error = %v; want guard error %q", err, fatalContextErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Context did not return")
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := eng.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("Context sent a command after shutdown flipped while it waited")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("engine read error = %v; want a read timeout", err)
	}
}

func TestBreakpointArgsCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    bp
		want string
	}{
		{"method", bp{kind: "call", function: "bar", class: "Foo"}, `-t call -a "Foo" -m "bar"`},
		{"function", bp{kind: "call", function: "strlen"}, `-t call -m "strlen"`},
		{"namespaced class", bp{kind: "call", function: "bar", class: `App\\Svc\\Foo`}, `-t call -a "App\\\\Svc\\\\Foo" -m "bar"`},
	} {
		if got := tc.b.setArgs(); got != tc.want {
			t.Errorf("%s: setArgs() = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestBreakpointArgsReturnWithHit(t *testing.T) {
	got := bp{kind: "return", function: "f", hitValue: 3, hitCond: "=="}.setArgs()
	want := `-t return -m "f" -h 3 -o ==`
	if got != want {
		t.Fatalf("setArgs() = %q; want %q", got, want)
	}
}

func TestSetFunctionBreakpointSplitsClass(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.SetFunctionBreakpoint("Foo::bar", "", "", 0, "")
	if err != nil {
		t.Fatalf("SetFunctionBreakpoint() error = %v", err)
	}
	if out != "function breakpoint queued call Foo::bar (applied on next session)" {
		t.Fatalf("SetFunctionBreakpoint() = %q; want queued call Foo::bar", out)
	}
	if len(s.pending) != 1 || s.pending[0].class != "Foo" || s.pending[0].function != "bar" || s.pending[0].kind != "call" {
		t.Fatalf("pending = %+v; want class Foo, function bar, kind call", s.pending)
	}
}

func TestSetFunctionBreakpointValidation(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	if out, err := s.SetFunctionBreakpoint("  ", "", "", 0, ""); err == nil || err.Error() != "function required" || out != "" {
		t.Fatalf("empty function = %q, %v; want function required", out, err)
	}
	if _, err := s.SetFunctionBreakpoint("f", "", "exit", 0, ""); err == nil || err.Error() != "on must be call or return" {
		t.Fatalf("bad on error = %v", err)
	}
	if _, err := s.SetFunctionBreakpoint("f", "", "call", -1, ""); err == nil || err.Error() != "hit_value must be >= 0" {
		t.Fatalf("negative hit_value error = %v", err)
	}
	_ = eng.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if buf := make([]byte, 1); func() bool {
		_, err := eng.conn.Read(buf)
		return err == nil
	}() {
		t.Fatal("validation failure must not send a command")
	}
}

func TestSetFunctionBreakpointLive(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	wantCmd := `breakpoint_set -t return -a "Foo" -m "bar" -h 3 -o ==`
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != wantCmd {
			t.Errorf("engine got %q; want %q", cmd, wantCmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `" id="10004"/>`)
	}()
	out, err := s.SetFunctionBreakpoint("bar", "Foo", "return", 3, "==")
	if err != nil {
		t.Fatalf("SetFunctionBreakpoint() error = %v", err)
	}
	if out != "function breakpoint set id=10004 return Foo::bar hit==3" {
		t.Fatalf("SetFunctionBreakpoint() = %q; want function breakpoint set id=10004 return Foo::bar hit==3", out)
	}
	if len(s.pending) != 1 || engineIDAt(s, 0) != "10004" {
		t.Fatalf("pending = %+v; want applied function breakpoint", s.pending)
	}
}

func TestSetFunctionBreakpointEngineError(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	go func() {
		_, tx := eng.readCmd()
		eng.send(xmlProlog + `<response command="breakpoint_set" transaction_id="` + tx + `"><error code="3"><message>invalid or missing options</message></error></response>`)
	}()
	out, err := s.SetFunctionBreakpoint("f", "", "call", 0, "")
	if err == nil || err.Error() != "breakpoint_set error 3: invalid or missing options" || out != "" {
		t.Fatalf("SetFunctionBreakpoint() = %q, %v; want the engine error", out, err)
	}
	if len(s.pending) != 0 {
		t.Fatalf("a rejected live function breakpoint must not be stored, got %+v", s.pending)
	}
}

func TestAdoptEnablesBreakpointFeatures(t *testing.T) {
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	if _, err := s.SetFunctionBreakpoint("bar", "Foo", "call", 0, ""); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	got := make(chan []string, 1)
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		var cmds []string
		for i := 0; i < 7; i++ {
			cmd, tx := eng.readCmd()
			cmds = append(cmds, cmd)
			resp := `<response command="feature_set" success="1"/>`
			switch {
			case strings.HasPrefix(cmd, "feature_get"):
				resp = featureAsyncResponse
			case strings.HasPrefix(cmd, "breakpoint_set"):
				resp = `<response command="breakpoint_set" id="7"/>`
			}
			eng.send(xmlProlog + withTx(resp, tx))
		}
		got <- cmds
	}()
	s.adopt(conn)
	cmds := <-got
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"feature_set -n breakpoint_details -v 1",
		"feature_set -n breakpoint_include_return_value -v 1",
		`breakpoint_set -t call -a "Foo" -m "bar"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("adopt commands = %q; missing %q", cmds, want)
		}
	}
	if len(s.pending) != 1 || engineIDAt(s, 0) != "7" {
		t.Fatalf("pending = %+v; want replayed call breakpoint applied with id 7", s.pending)
	}
}

func TestStepShowsReturnValue(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><xdebug:message filename="file:///d/t.php" lineno="6"></xdebug:message><xdebug:return_value><property type="int"><![CDATA[3]]></property></xdebug:return_value><breakpoint type="return" function="f" state="enabled" hit_count="3" hit_condition="==" hit_value="3" id="10004"></breakpoint></response>`)
	out, err := s.step("run", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	if !strings.Contains(out, "return_value=(int) 3") || !strings.Contains(out, "breakpoint=id=10004 return f") {
		t.Fatalf("step output = %q; want return value and fired breakpoint", out)
	}
}

func TestStepNoReturnValue(t *testing.T) {
	s, eng := newActivePipe(t)
	go eng.respondTo("run -i 1\x00",
		`<response command="run" status="break" reason="ok"><xdebug:message filename="file:///d/t.php" lineno="6"></xdebug:message><breakpoint type="return" function="f" state="enabled" hit_count="1" hit_value="0" id="10004"></breakpoint></response>`)
	out, err := s.step("run", false)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	if strings.Contains(out, "return_value=") {
		t.Fatalf("step output = %q; want no return_value line", out)
	}
	if !strings.Contains(out, "breakpoint=id=10004 return f") {
		t.Fatalf("step output = %q; want fired breakpoint line", out)
	}
}

func TestBreakpointListFunctionBreakpoints(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.mu.Lock()
	s.pending = append(s.pending,
		applied(s, "10001", bp{kind: "call", function: "bar", class: "Foo", qid: "q1"}),
		applied(s, "10002", bp{kind: "return", function: "f", qid: "q2"}),
	)
	s.mu.Unlock()
	go func() {
		cmd, tx := eng.readCmd()
		if cmd != "breakpoint_list" {
			t.Errorf("engine got %q; want breakpoint_list", cmd)
		}
		eng.send(xmlProlog + `<response command="breakpoint_list" transaction_id="` + tx + `">` +
			`<breakpoint type="call" function="bar" class="Foo" state="enabled" hit_count="1" hit_value="0" id="10001"></breakpoint>` +
			`<breakpoint type="return" function="f" state="enabled" hit_count="0" hit_value="0" id="10002"></breakpoint>` +
			`</response>`)
	}()
	text, err := s.BreakpointList()
	if err != nil {
		t.Fatalf("BreakpointList() error = %v", err)
	}
	if !strings.Contains(text, "id=10001 enabled call Foo::bar hits=1") ||
		!strings.Contains(text, "id=10002 enabled return f hits=0") {
		t.Fatalf("BreakpointList() = %q; want call and return engine breakpoints", text)
	}
	if strings.Contains(text, ":0") {
		t.Fatalf("BreakpointList() = %q; must not print :0 for function breakpoints", text)
	}
	text, err = func() (string, error) {
		s2 := newSession("/l", "/d")
		if _, err := s2.SetFunctionBreakpoint("bar", "Foo", "call", 0, ""); err != nil {
			t.Fatal(err)
		}
		return s2.BreakpointList()
	}()
	if err != nil || text != "queued q1 call Foo::bar\n" {
		t.Fatalf("BreakpointList queued = %q, %v; want queued call Foo::bar", text, err)
	}
}

// flood sends n stream packets, which belong to no command.
func (e *fakeEngine) flood(n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		e.send(xmlProlog + `<stream type="stdout" encoding="base64">T1VUCg==</stream>`)
	}
}

// cmdAsync runs s.cmd in a goroutine; the channel receives its error.
func cmdAsync(s *session, name string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, _, err := s.cmd(name, "")
		done <- err
	}()
	return done
}

// controlAsync is cmdAsync for a command that does not take seqMu.
func controlAsync(s *session, name string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, _, err := s.cmdWithin(name, "", 0)
		done <- err
	}()
	return done
}

func TestSkippedPacketLimitIsPerCommand(t *testing.T) {
	s, eng := newActivePipe(t)
	stuck := cmdAsync(s, "run")
	_, stuckTx := eng.readCmd()

	// Replies to other commands must not reset the count of the stuck one.
	for _, n := range []int{300, 300} {
		other := controlAsync(s, "stack_get")
		_, tx := eng.readCmd()
		eng.flood(n)
		eng.send(xmlProlog + withTx(`<response command="stack_get"/>`, tx))
		if err := <-other; err != nil {
			t.Fatalf("other command = %v; want its reply", err)
		}
	}

	// other is pending together with stuck, but has seen fewer packets.
	other := controlAsync(s, "stack_get")
	_, otherTx := eng.readCmd()
	eng.flood(maxSkippedPackets - 600)

	want := fmt.Sprintf("run: no response with transaction_id %s after %d other packets; "+
		"the script may still be running: check status, or use stop or detach to end the session",
		stuckTx, maxSkippedPackets)
	select {
	case err := <-stuck:
		if err == nil || err.Error() != want {
			t.Fatalf("stuck command = %v; want %q", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck command did not fail at the skipped-packet limit")
	}

	// The late reply of the failed command only updates the state; other does
	// not get it.
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, stuckTx))
	eng.send(xmlProlog + withTx(`<response command="stack_get"/>`, otherTx))
	if err := <-other; err != nil {
		t.Fatalf("other command = %v; want its reply", err)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=stopping\n") {
		t.Fatalf("status = %q; want the state of the late run reply", got)
	}
}

func TestSkippedPacketLimitAllowsOneLess(t *testing.T) {
	s, eng := newActivePipe(t)
	done := cmdAsync(s, "run")
	_, tx := eng.readCmd()
	eng.flood(maxSkippedPackets - 1)
	eng.send(xmlProlog + withTx(`<response command="run" status="break"/>`, tx))
	if err := <-done; err != nil {
		t.Fatalf("run = %v; want the reply after %d packets", err, maxSkippedPackets-1)
	}
}

func TestStepAtSkippedLimitReportsUnknownState(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	s.cur.file, s.cur.line = "/l/a.php", 3

	done := make(chan error, 1)
	go func() {
		_, err := s.step("step_over", false)
		done <- err
	}()
	_, stepTx := eng.readCmd()
	eng.flood(maxSkippedPackets)
	if err := <-done; err == nil || !strings.HasPrefix(err.Error(), "step_over: no response") {
		t.Fatalf("step_over = %v; want the skipped-packet limit error", err)
	}
	if got := s.Status(); got != "state=unknown\nlocation=-\nbreakpoints=0" {
		t.Fatalf("status = %q; want an unknown state", got)
	}
	// The script may run, so nothing is sent to the engine here.
	if _, err := s.RunToLine("/l/a.php", 9); err == nil || !strings.Contains(err.Error(), "state=unknown") {
		t.Fatalf("run_to_line = %v; want it rejected", err)
	}
	if out, err := s.SetBreakpoint(bp{file: "/l/a.php", line: 9}); err != nil || !strings.Contains(out, "queued") {
		t.Fatalf("set_breakpoint = %q, %v; want a queued breakpoint", out, err)
	}

	if _, err := s.Eval("1"); err != errStateUnknown {
		t.Fatalf("eval = %v; want %v", err, errStateUnknown)
	}

	for _, cmd := range []string{"run", "step_into", "step_over", "step_out"} {
		want := cmd + ": state=unknown, the script may be running or paused; check status, and if it stays unknown, use stop or detach to end the session"
		if _, err := s.step(cmd, false); err == nil || err.Error() != want {
			t.Fatalf("%s = %v; want %q", cmd, err, want)
		}
	}

	// pause is still sent, and it is the first command since the limit. The
	// late reply then restores the state.
	step := func(name string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := s.step(name, false)
			done <- err
		}()
		return done
	}
	paused := step("break")
	cmd, tx := eng.readCmd()
	if cmd != "break" {
		t.Fatalf("engine got %q; want break, the refused commands must not be sent", cmd)
	}
	eng.send(xmlProlog + withTx(`<response command="break" success="1"/>`, tx))
	eng.send(xmlProlog + withTx(`<response command="step_over" status="break"><message filename="file:///d/a.php" lineno="4"/></response>`, stepTx))
	if err := <-paused; err != nil {
		t.Fatalf("pause = %v", err)
	}
	eng.flood(1) // the reader reads this only after it applied the late reply
	if got := s.Status(); got != "state=break\nlocation=/l/a.php:4\nbreakpoints=1" {
		t.Fatalf("status = %q; want the state of the late reply", got)
	}

	// run works again. It first sets the breakpoint that the engine does not
	// have yet.
	resumed := step("run")
	eng.expect(`breakpoint_set -t line -f "file:///d/a.php" -n 9`, bpReply7)
	cmd, tx = eng.readCmd()
	if cmd != "run" {
		t.Fatalf("engine got %q; want run", cmd)
	}
	if got := s.Status(); got != "state=running\nlocation=-\nbreakpoints=1" {
		t.Fatalf("status = %q; want the new run", got)
	}
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, tx))
	if err := <-resumed; err != nil {
		t.Fatalf("run = %v; want it to work after the late reply", err)
	}
}

func TestSkippedPacketLimitOfInspectionKeepsState(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	done := cmdAsync(s, "stack_get")
	_, tx := eng.readCmd()
	eng.flood(maxSkippedPackets)
	want := fmt.Sprintf("stack_get: no response with transaction_id %s after %d other packets", tx, maxSkippedPackets)
	if err := <-done; err == nil || err.Error() != want {
		t.Fatalf("stack_get = %v; want %q", err, want)
	}
	if got := s.Status(); !strings.HasPrefix(got, "state=break\n") {
		t.Fatalf("status = %q; only run and step_* make the state unknown", got)
	}
}

func TestRunToLineAtSkippedLimitSendsNoRemoval(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	done := make(chan error, 1)
	go func() {
		_, err := s.RunToLine("/l/a.php", 9)
		done <- err
	}()
	_, tx := eng.readCmd()
	eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="7"/>`, tx))
	eng.readCmd()
	eng.flood(maxSkippedPackets)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "temporary breakpoint 7 may still be set") {
			t.Fatalf("run_to_line = %v; want the limit error with the breakpoint id", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run_to_line blocked on a command to a running script")
	}
}
