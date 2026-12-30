package main

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

const noAnswerNote = "\nthe engine did not answer, so xdbg dropped the connection; the script may still run"

// blockWrite starts an eval that the engine does not read. net.Pipe has no
// buffer, so the write of the eval blocks and holds the write lock.
func blockWrite(t *testing.T) (*session, *fakeEngine, <-chan string) {
	t.Helper()
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	eval := callAsync(func() (string, error) { return s.Eval("1") })
	// One byte shows that the write runs; the rest stays blocked.
	if _, err := eng.conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return s, eng, eval
}

// within returns the value of ch, which must arrive soon after controlTimeout
// and before the 2 s deadline of the pipe.
func within(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(controlTimeout + 700*time.Millisecond):
		t.Fatal("the control command waits for the blocked write")
		return ""
	}
}

// A command that has no limit of its own still ends when the engine stops
// reading: the write has a limit, and the failed write drops the connection
// (#222).
func TestCommandWriteHasALimit(t *testing.T) {
	s, _ := newActivePipe(t)
	s.cur.state = "break"
	old := writeTimeout
	writeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { writeTimeout = old })
	start := time.Now()
	out, err := s.Eval("1")
	if err == nil || !strings.Contains(err.Error(), "the engine did not read it") {
		t.Fatalf("eval = %q, %v; want an error that the engine did not read it", out, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("eval waited %s; want it to end near the write limit", d)
	}
	if s.current().live() {
		t.Error("the connection is still live, so the next command waits again")
	}
}

// TestStopAndDetachShowTheEngineError covers an engine that answers the
// control command with an error: the caller sees the reason on a second line,
// and the first line stays the same (#223).
func TestStopAndDetachShowTheEngineError(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*session) (string, error)
		done string
	}{
		{"stop", (*session).Stop, "stopped"},
		{"detach", (*session).Detach, "detached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			answerSequence(eng, func(cmd string) string {
				return `<response command="` + tc.name + `" status="error"><error code="1"><message>the engine refused</message></error></response>`
			}, 1)
			out, err := tc.call(s)
			if err != nil {
				t.Fatalf("%s() error: %v", tc.name, err)
			}
			want := tc.done + "\n" + tc.name + " error 1: the engine refused"
			if out != want {
				t.Errorf("%s() = %q; want %q", tc.name, out, want)
			}
			if s.cur != nil && s.cur.live() {
				t.Error("the connection is still live")
			}
		})
	}
}

func TestStopAndDetachWithBlockedWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*session) (string, error)
		want string
	}{
		{"stop", (*session).Stop, "stopped" + noAnswerNote},
		{"detach", (*session).Detach, "detached" + noAnswerNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, eval := blockWrite(t)
			c := s.current()
			if got := within(t, callAsync(func() (string, error) { return tc.call(s) })); got != tc.want {
				t.Errorf("%s = %q; want %q", tc.name, got, tc.want)
			}
			if c.live() {
				t.Error("the connection is still live")
			}
			if got := within(t, eval); !strings.HasPrefix(got, "error: ") {
				t.Errorf("eval = %q; want an error", got)
			}
		})
	}
}

// Nothing of the pause was written, so the stream is intact and stays.
func TestPauseWithBlockedWrite(t *testing.T) {
	s, _, _ := blockWrite(t)
	got := within(t, callAsync(func() (string, error) { return s.step("break", false) }))
	want := "error: break: not sent within 500ms: the write of another command is blocked"
	if got != want {
		t.Errorf("pause = %q; want %q", got, want)
	}
	if !s.current().live() {
		t.Error("the connection was dropped")
	}
}

func TestPauseWithoutReply(t *testing.T) {
	s, eng, _, run := startRun(t)
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	eng.readCmd()
	if got, want := within(t, paused), "error: break: no response within 500ms"; got != want {
		t.Errorf("pause = %q; want %q", got, want)
	}
	if !s.current().live() || len(run) != 0 {
		t.Error("the pause ended the connection or the run")
	}
}

// The lock wait and the reply wait share one timeout.
func TestControlCommandHasOneDeadline(t *testing.T) {
	s, eng, _ := blockWrite(t)
	c := s.current()
	const timeout = 400 * time.Millisecond
	start := time.Now()
	sent := callAsync(func() (string, error) {
		_, _, err := c.send("break", "", timeout)
		return "", err
	})
	time.Sleep(timeout * 3 / 4)
	eng.drain()
	await(t, sent)
	if got := time.Since(start); got > timeout*3/2 {
		t.Errorf("the command took %s; want about %s", got, timeout)
	}
}

// The write deadline of a control command must not stay on the connection.
func TestControlCommandClearsWriteDeadline(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	c := s.current()
	const timeout = 100 * time.Millisecond
	answered := eng.answer(`<response command="break" success="1"/>`)
	if _, _, err := c.send("break", "", timeout); err != nil {
		t.Fatal(err)
	}
	<-answered
	// The deadline of the pause is in the past now.
	time.Sleep(2 * timeout)
	answered = eng.answer(`<response command="eval"><property type="int">1</property></response>`)
	if _, err := s.Eval("1"); err != nil {
		t.Fatal(err)
	}
	<-answered
	if !c.live() {
		t.Error("the connection was dropped")
	}
}

// A part of a command breaks the stream, so the connection must not be reused.
func TestPartialWriteDropsConnection(t *testing.T) {
	s, eng := newActivePipe(t)
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	if _, err := io.ReadFull(eng.conn, make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	c := s.current()
	if got := within(t, paused); !strings.HasPrefix(got, "error: ") {
		t.Errorf("pause = %q; want an error", got)
	}
	if c.live() {
		t.Error("the connection is still live")
	}
}

func TestStopAndDetachReplyWithoutAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finished bool
		closed   bool
		reply    string // "" for none
		want     string
	}{
		{"silent", false, false, "", "stopped" + noAnswerNote},
		{"silent after the end of the script", true, false, "", "stopped"},
		{"no live connection", false, true, "", "stopped"},
		{"engine error", false, false, `<response command="stop"><error code="4"><message>the engine refused</message></error></response>`, "stopped\nstop error 4: the engine refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			s.cur.finished = tc.finished
			if tc.closed {
				s.cur.close()
				if got := within(t, callAsync(s.Stop)); got != tc.want {
					t.Errorf("stop = %q; want %q", got, tc.want)
				}
				return
			}
			stopped := callAsync(s.Stop)
			_, tx := eng.readCmd()
			if tc.reply != "" {
				eng.send(xmlProlog + withTx(tc.reply, tx))
			}
			if got := within(t, stopped); got != tc.want {
				t.Errorf("stop = %q; want %q", got, tc.want)
			}
		})
	}
}

// The lock arrives just before the deadline, and the engine does not take a
// byte of the command in the rest of the time.
func TestLateLockKeepsConnection(t *testing.T) {
	s, eng, _ := blockWrite(t)
	c := s.current()
	const timeout = 400 * time.Millisecond
	sent := callAsync(func() (string, error) {
		_, _, err := c.send("break", "", timeout)
		return "", err
	})
	start := time.Now()
	time.Sleep(timeout - 10*time.Millisecond)
	// Read the rest of the eval only.
	for b := []byte{1}; b[0] != 0; {
		if _, err := eng.conn.Read(b); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := within(t, sent), "error: break: not sent within 400ms"; !strings.HasPrefix(got, want) {
		t.Errorf("pause = %q; want the prefix %q", got, want)
	}
	// The wait for the lock and the write share one limit.
	if d := time.Since(start); d > timeout+250*time.Millisecond {
		t.Errorf("pause took %s; want about %s", d, timeout)
	}
	if !c.live() {
		t.Error("the connection was dropped")
	}
}

// The late reply to a pause that timed out does not count as a skipped packet
// of the pending run (#222).
func TestLatePauseReplyIsNotSkipped(t *testing.T) {
	s, eng, runTx, run := startRun(t)
	paused := callAsync(func() (string, error) { return s.step("break", false) })
	_, tx := eng.readCmd()
	if got, want := within(t, paused), "error: break: no response within 500ms"; got != want {
		t.Fatalf("pause = %q; want %q", got, want)
	}
	eng.send(xmlProlog + withTx(`<response command="break" success="1"/>`, tx))
	eng.flood(maxSkippedPackets - 1)
	eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, runTx))
	if got := within(t, run); !strings.HasPrefix(got, "state=stopping") {
		t.Errorf("run = %q; want its own reply", got)
	}
}

// A write that timed out without a byte leaves the stream intact.
func TestUnreadCommandKeepsConnection(t *testing.T) {
	s, eng := newActivePipe(t)
	s.cur.state = "break"
	c := s.current()
	got := within(t, callAsync(func() (string, error) { return s.step("break", false) }))
	if want := "error: break: not sent within 500ms: the engine did not read it"; got != want {
		t.Errorf("pause = %q; want %q", got, want)
	}
	if !c.live() {
		t.Fatal("the connection was dropped")
	}
	answered := eng.answer(`<response command="eval"><property type="int">1</property></response>`)
	if _, err := s.Eval("1"); err != nil {
		t.Errorf("eval after the pause: %v", err)
	}
	<-answered
}

func TestStopWithUnreadCommand(t *testing.T) {
	s, _ := newActivePipe(t)
	c := s.current()
	if got, want := within(t, callAsync(s.Stop)), "stopped"+noAnswerNote; got != want {
		t.Errorf("stop = %q; want %q", got, want)
	}
	if c.live() {
		t.Error("the connection is still live")
	}
}

func TestLockWithinNoTimeLeft(t *testing.T) {
	l := make(writeLock, 1)
	l.Lock()
	for _, d := range []time.Duration{0, -time.Second} {
		got := callAsync(func() (string, error) { return fmt.Sprint(l.LockWithin(d)), nil })
		if v := await(t, got); v != "false" {
			t.Errorf("LockWithin(%s) on a held lock = %s", d, v)
		}
	}
}
