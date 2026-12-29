package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIsAddrInUse(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"raw errno", syscall.EADDRINUSE, true},
		{"wrapped OpError", &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}, true},
		{"fmt wrapped", fmt.Errorf("x: %w", syscall.EADDRINUSE), true},
		{"text only", errors.New("listen tcp :9003: bind: address already in use"), true},
		{"other errno", syscall.ECONNREFUSED, false},
		{"other text", errors.New("permission denied"), false},
	} {
		if got := isAddrInUse(c.err); got != c.want {
			t.Errorf("%s: isAddrInUse = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPortHolderBadAddr(t *testing.T) {
	for _, addr := range []string{"", "nohostport", "127.0.0.1"} {
		if got := testHolder(t, addr); got != "" {
			t.Errorf("portHolder(%q) = %q, want empty", addr, got)
		}
	}
}

func TestPortHolderFindsListener(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof not installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := testHolder(t, ln.Addr().String())
	if !strings.Contains(got, "pid="+strconv.Itoa(os.Getpid())) {
		t.Fatalf("portHolder = %q, want our pid %d", got, os.Getpid())
	}
}

func TestPortHolderFreePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	if got := testHolder(t, addr); got != "" {
		t.Fatalf("portHolder(free port) = %q, want empty", got)
	}
}

func TestAcquireListenerSessionActive(t *testing.T) {
	_, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.cur = newEngineConn(s, conn)
	// The text must be true for the state of the session.
	for state, advice := range map[string]string{
		"running":  "the script may still run: check status, or call detach or stop first",
		"started":  "the session is paused: call detach or stop first",
		"break":    "the session is paused: call detach or stop first",
		"stopping": "the script has finished: call detach or stop first",
	} {
		s.cur.state = state
		_, err := s.acquireListener(s.ctx, 0)
		if want := "debug session already active — " + advice; err == nil || err.Error() != want {
			t.Errorf("state %s: err = %v; want %q", state, err, want)
		}
	}
}

func TestAcquireListenerListenerActive(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	ln, err := s.acquireListener(s.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s.ln = ln
	if _, err := s.acquireListener(s.ctx, 0); err == nil || !strings.Contains(err.Error(), "debug session already active — another call is waiting for an engine") {
		t.Fatalf("err = %v", err)
	}
}

func TestAcquireListenerBusyPort(t *testing.T) {
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	s := newSession("/l", "/d")
	s.dbgAddr = holder.Addr().String()
	s.lsofGrace = loadedLsofGrace
	start := time.Now()
	ln, err := s.acquireListener(s.ctx, 500*time.Millisecond)
	if err == nil {
		ln.Close()
		t.Fatal("want a busy-port error")
	}
	if !strings.Contains(err.Error(), "is busy") || !strings.Contains(err.Error(), s.dbgAddr) {
		t.Fatalf("err = %v", err)
	}
	if _, lerr := exec.LookPath("lsof"); lerr == nil && !strings.Contains(err.Error(), "held by:") {
		t.Errorf("lsof is installed, the error should name the holder: %v", err)
	}
	if d := time.Since(start); d < 400*time.Millisecond || d > lsofTimeout {
		t.Fatalf("waited %s, want about 500ms", d)
	}
}

func TestAcquireListenerWaitsForFreePort(t *testing.T) {
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newSession("/l", "/d")
	s.dbgAddr = holder.Addr().String()
	time.AfterFunc(400*time.Millisecond, func() { holder.Close() })
	ln, err := s.acquireListener(s.ctx, 5*time.Second)
	if err != nil {
		t.Fatalf("acquireListener: %v", err)
	}
	ln.Close()
}

func TestAcquireListenerBadAddress(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:notaport"
	start := time.Now()
	if _, err := s.acquireListener(s.ctx, 5*time.Second); err == nil || !strings.HasPrefix(err.Error(), "listen 127.0.0.1:notaport") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("a non-busy error must fail at once, took %s", d)
	}
}

func TestOpenOnceAcceptTimeoutClosesListener(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	if _, _, err := s.openOnce(s.ctx, 200*time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
	addr := listenerAddr(s)
	if addr == "" {
		t.Fatal("listener not open")
	}
	deadline := time.Now().Add(3 * time.Second)
	for listenerAddr(s) != "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if listenerAddr(s) != "" {
		t.Fatal("listener still open after the accept timeout")
	}
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("dial succeeded after the listener was closed")
	}
}

func TestCloseLn(t *testing.T) {
	s := newSession("/l", "/d")
	s.closeLn() // no listener: must not panic
	s.dbgAddr = "127.0.0.1:0"
	if _, _, err := s.openOnce(s.ctx, time.Minute, 0); err != nil {
		t.Fatal(err)
	}
	addr := listenerAddr(s)
	s.closeLn()
	if listenerAddr(s) != "" {
		t.Fatal("s.ln must be nil after closeLn")
	}
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("dial succeeded after closeLn")
	}
}

// loadedLsofGrace gives a slow lsof on a loaded machine more time to name the
// holder, in tests that do not check the grace itself. It stays below
// lsofTimeout, which still caps the run, so a machine that is slower than this
// can still fail these tests.
const loadedLsofGrace = lsofTimeout - time.Second

// testHolder is portHolder with a generous time limit.
func testHolder(t *testing.T, addr string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, _, err := newSession("/l", "/d").portHolder(ctx, addr)
	if err != nil {
		t.Fatalf("portHolder(%q): %v", addr, err)
	}
	return got
}
