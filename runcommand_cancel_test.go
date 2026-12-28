package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sleeper prints its output and the pid of a long sleeping child, then waits.
// The trailing # hides the command that RunCommand appends.
const sleeper = "echo partial; sleep 20 & echo pid=$!; wait #"

// engineWhenListening runs engine against the DBGp listener once it is open.
func engineWhenListening(s *session, engine func(addr string)) {
	go func() {
		for i := 0; i < 200; i++ {
			if addr := listenerAddr(s); addr != "" {
				engine(addr)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func pidIn(t *testing.T, text string) int {
	t.Helper()
	m := regexp.MustCompile(`pid=(\d+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no pid in %q", text)
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d still runs; want the command cancelled", pid)
}

func shortHandshake(t *testing.T) {
	t.Helper()
	oldTimeout, oldGrace := handshakeTimeout, handshakeGrace
	handshakeTimeout, handshakeGrace = 200*time.Millisecond, 0
	t.Cleanup(func() { handshakeTimeout, handshakeGrace = oldTimeout, oldGrace })
}

// TestRunCommandCancelsOnFailure checks that a command without a debug session
// is cancelled and that its output is part of the error (#94).
func TestRunCommandCancelsOnFailure(t *testing.T) {
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	for _, tc := range []struct {
		name, want string
		engine     func(addr string)
	}{
		{"no connection", "no Xdebug connection within", nil},
		{"handshake timeout", "handshake", func(addr string) {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				return
			}
			defer c.Close()
			<-hold
		}},
		{"handshake failure", "handshake", func(addr string) {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				return
			}
			// Give the command time to print before the handshake fails.
			time.Sleep(200 * time.Millisecond)
			c.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "handshake timeout" {
				shortHandshake(t)
			}
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			s.containerExec = sleeper
			if tc.engine != nil {
				engineWhenListening(s, tc.engine)
			}

			start := time.Now()
			_, err := s.RunCommand("x", 400*time.Millisecond)
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("RunCommand took %s; want a prompt reply", elapsed)
			}
			if err == nil {
				t.Fatal("RunCommand = nil error, want a failure")
			}
			for _, want := range []string{tc.want, "partial", "inside the container can still be running"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q; want %q in it", err, want)
				}
			}
			assertProcessGone(t, pidIn(t, err.Error()))
		})
	}
}

// TestRunCommandKeepsPausedCommand checks that a command with a paused session
// is not cancelled.
func TestRunCommandKeepsPausedCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "alive")
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.containerExec = "sleep 0.5; echo >'" + marker + "' #"
	if _, err := s.SetBreakpoint(bp{file: "a.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	engineDone := make(chan struct{})
	engineWhenListening(s, func(addr string) {
		defer close(engineDone)
		_ = dialCommandEngine(addr)
	})
	t.Cleanup(func() {
		s.mu.Lock()
		s.dropLocked()
		s.mu.Unlock()
		<-engineDone
	})

	out, err := s.RunCommand("x", 3*time.Second)
	if err != nil || !strings.Contains(out, "paused") {
		t.Fatalf("RunCommand = %q, %v; want a paused session", out, err)
	}
	for i := 0; i < 300; i++ {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the command did not finish; want it to stay alive while paused")
}

// TestRunCommandHeldPipeDoesNotBlock checks that a child that keeps the output
// pipe open cannot block the reply, both after an exit and after a cancel.
func TestRunCommandHeldPipeDoesNotBlock(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl is needed to move a child out of the process group")
	}
	old := commandWaitDelay
	commandWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { commandWaitDelay = old })

	// The child leaves the process group, so the group kill does not reach it.
	const holder = `echo partial; perl -e 'setpgrp; exec "sleep", "20"' & echo pid=$!; `
	for _, tc := range []struct{ name, script, want string }{
		{"exit", holder + "#", "without an Xdebug connection"},
		{"cancel", holder + "wait #", "no Xdebug connection within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			s.containerExec = tc.script

			start := time.Now()
			_, err := s.RunCommand("x", time.Second)
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("RunCommand = nil error, want a failure")
			}
			defer func() { _ = syscall.Kill(pidIn(t, err.Error()), syscall.SIGKILL) }()
			if elapsed > 4*time.Second {
				t.Fatalf("RunCommand took %s; a held pipe must not block", elapsed)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "partial") {
				t.Fatalf("error = %q; want %q and the output", err, tc.want)
			}
		})
	}
}

// TestCommandOutputKeepsTail checks the output cap.
func TestCommandOutputKeepsTail(t *testing.T) {
	var o commandOutput
	for i := 0; i < 5; i++ {
		_, _ = o.Write([]byte(strings.Repeat("a", maxCommandOutput)))
	}
	_, _ = o.Write([]byte("the end\n"))
	got := o.String()
	if !strings.HasSuffix(got, "the end") || !strings.HasPrefix(got, "(truncated") || len(got) > maxCommandOutput+100 {
		t.Fatalf("len = %d, head %q; want a capped tail with a note", len(got), got[:40])
	}
}
