//go:build unix

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// sleeper is a --container-exec value that prints its output and pid, creates
// marker and becomes a long sleep, as sh replaces itself with a program. The
// trailing # hides the command that RunCommand appends.
func sleeper(marker string) string {
	return "echo partial; echo pid=$$; : >'" + marker + "'; exec sleep 20 #"
}

func waitForFile(path string) bool {
	for i := 0; i < 600; i++ {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// engineWhenListening runs engine against the DBGp listener once it is open.
// The test fails when the engine returns an error or the listener never opens.
// The test cleanup joins the goroutine; cleanups registered later run first and
// can end the engine.
func engineWhenListening(t *testing.T, s *session, engine func(addr string) error) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			if addr := listenerAddr(s); addr != "" {
				if err := engine(addr); err != nil {
					t.Errorf("engine: %v", err)
				}
				return
			}
			select {
			case <-stop:
				t.Error("engine: the DBGp listener never opened")
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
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

// TestRunCommandCancelsOnFailure checks that a command without a debug session
// is cancelled and that its output is part of the error (#94).
func TestRunCommandCancelsOnFailure(t *testing.T) {
	marker := func(dir string) string { return filepath.Join(dir, "printed") }
	var printed string // the marker of the running subtest
	for _, tc := range []struct {
		name, want string
		engine     func(addr string) error
	}{
		{"no connection", "no Xdebug connection within", nil},
		{"handshake timeout", "handshake", func(addr string) error {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				return err
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			_, err = io.Copy(io.Discard, c) // silent until xdbg drops the connection
			return err
		}},
		{"handshake failure", "handshake", func(addr string) error {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				return err
			}
			defer c.Close()
			// The command must have printed before the handshake fails.
			if !waitForFile(printed) {
				return errors.New("the command did not print")
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession("/l", "/d")
			if tc.name == "handshake timeout" {
				s.handshakeTimeout, s.handshakeGrace = 200*time.Millisecond, 0
			}
			s.dbgAddr = "127.0.0.1:0"
			printed = marker(t.TempDir())
			s.containerExec = sleeper(printed)
			if tc.engine != nil {
				engineWhenListening(t, s, tc.engine)
			}

			start := time.Now()
			_, err := s.RunCommand("x", 400*time.Millisecond)
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("RunCommand took %s; want a prompt reply", elapsed)
			}
			if err == nil {
				t.Fatal("RunCommand = nil error, want a failure")
			}
			for _, want := range []string{tc.want, "partial", "the process inside the container can still be running"} {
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
	engineWhenListening(t, s, func(addr string) error { return dialCommandEngine(addr) })
	t.Cleanup(func() {
		s.mu.Lock()
		s.dropLocked()
		s.mu.Unlock()
	})

	out, err := s.RunCommand("x", 3*time.Second)
	if err != nil || !strings.Contains(out, "paused") {
		t.Fatalf("RunCommand = %q, %v; want a paused session", out, err)
	}
	if !waitForFile(marker) {
		t.Fatal("the command did not finish; want it to stay alive while paused")
	}
}

// TestRunCommandStaysInProcessGroup checks that a signal to the process group
// of xdbg, such as Ctrl-C, still reaches the command.
func TestRunCommandStaysInProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.containerExec = "echo $$ >'" + pidFile + ".new'; mv '" + pidFile + ".new' '" + pidFile + "'; exec sleep 20 #"
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.RunCommand("x", time.Second)
	}()
	defer func() { <-done }()

	if !waitForFile(pidFile) {
		t.Fatal("the command did not start")
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != syscall.Getpgrp() {
		t.Fatalf("command process group = %d, %v; want %d", pgid, err, syscall.Getpgrp())
	}
}

// TestRunCommandReportsExitBeforeConnect checks that a command that fails before
// the engine connects is reported with its status, without waiting for it again.
func TestRunCommandReportsExitBeforeConnect(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.containerExec = "echo quick; exit 7 #"
	engineWhenListening(t, s, func(addr string) error {
		// Connect after the command exited, within commandExitGrace.
		time.Sleep(150 * time.Millisecond)
		return dialCommandEngine(addr)
	})
	t.Cleanup(func() {
		s.mu.Lock()
		s.dropLocked()
		s.mu.Unlock()
	})

	start := time.Now()
	_, err := s.RunCommand("x", 3*time.Second)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("RunCommand took %s; the command had already exited", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "quick") || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("RunCommand error = %v; want the output and the exit status", err)
	}
}

// TestRunCommandHeldPipeDoesNotBlock checks that a child that keeps the output
// pipe open cannot block the reply, both after an exit and after a cancel.
func TestRunCommandHeldPipeDoesNotBlock(t *testing.T) {
	// The child of the shell survives the kill and keeps the pipe.
	const holder = "echo partial; sleep 20 & echo pid=$!; "
	for _, tc := range []struct{ name, script, want string }{
		{"exit", holder + "#", "without an Xdebug connection"},
		{"cancel", holder + "wait #", "no Xdebug connection within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			s.containerExec = tc.script
			s.commandWaitDelay = 200 * time.Millisecond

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

// TestCommandOutputCutsOnRuneBoundary checks that the cap leaves valid UTF-8.
func TestCommandOutputCutsOnRuneBoundary(t *testing.T) {
	var o commandOutput
	_, _ = o.Write([]byte("é" + strings.Repeat("a", maxCommandOutput-1)))
	got := o.String()
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "(truncated: earlier output dropped) a") {
		t.Fatalf("head = %q; want valid UTF-8 without the split rune", got[:40])
	}
}
