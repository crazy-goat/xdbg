package main

import (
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
		reply    string // "" for none
		want     string
	}{
		{"silent", false, "", "stopped" + noAnswerNote},
		{"silent after the end of the script", true, "", "stopped"},
		{"engine error", false, `<response command="stop"><error code="4"/></response>`, "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, eng := newActivePipe(t)
			s.cur.finished = tc.finished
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
