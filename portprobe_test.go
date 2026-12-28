package main

import (
	"context"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// stubLsof replaces lsof for one test and returns the number of runs so far.
func stubLsof(t *testing.T, cmd func(ctx context.Context, args ...string) *exec.Cmd) *int {
	t.Helper()
	orig := lsofCommand
	t.Cleanup(func() { lsofCommand = orig })
	calls := new(int)
	lsofCommand = func(ctx context.Context, args ...string) *exec.Cmd {
		*calls++
		return cmd(ctx, args...)
	}
	return calls
}

// listenOrSkip listens on host, skipping when this machine lacks the family.
func listenOrSkip(t *testing.T, network, host string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, net.JoinHostPort(host, "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", host, err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func portOf(t *testing.T, ln net.Listener) string {
	t.Helper()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestAcquireListenerFreePortSkipsLsof(t *testing.T) {
	calls := stubLsof(t, lsofCommand)
	for _, host := range []string{"127.0.0.1", "0.0.0.0", "::1", "::", "localhost", ""} {
		t.Run(host, func(t *testing.T) {
			tmp := listenOrSkip(t, "tcp", host)
			addr := net.JoinHostPort(host, portOf(t, tmp))
			tmp.Close()
			s := newSession("/l", "/d")
			s.dbgAddr = addr
			ln, err := s.acquireListener(0)
			if err != nil {
				t.Fatalf("acquireListener(%q) = %v", addr, err)
			}
			ln.Close()
		})
	}
	if *calls != 0 {
		t.Fatalf("lsof ran %d times on free ports, want 0", *calls)
	}
}

// Connections of the previous session linger in TIME_WAIT on the same port; they
// are not a holder.
func TestAcquireListenerAfterTimeWaitSkipsLsof(t *testing.T) {
	calls := stubLsof(t, lsofCommand)
	old := listenOrSkip(t, "tcp", "127.0.0.1")
	client, err := net.Dial("tcp", old.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err := old.Accept()
	if err != nil {
		t.Fatal(err)
	}
	server.Close() // closing first leaves TIME_WAIT on the listening port
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("want EOF from the closed server side")
	}
	client.Close()
	old.Close()

	s := newSession("/l", "/d")
	s.dbgAddr = old.Addr().String()
	ln, err := s.acquireListener(0)
	if err != nil {
		t.Fatalf("acquireListener = %v", err)
	}
	ln.Close()
	if *calls != 0 {
		t.Fatalf("lsof ran %d times, want 0", *calls)
	}
}

func TestAcquireListenerBusyMessageNamesHolder(t *testing.T) {
	holder := listenOrSkip(t, "tcp", "127.0.0.1")
	addr := holder.Addr().String()
	calls := stubLsof(t, func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "printf", "COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME\nphpstorm 42 dev 3u IPv4 1 0t0 TCP %s (LISTEN)\n", addr)
	})
	s := newSession("/l", "/d")
	s.dbgAddr = addr
	_, err := s.acquireListener(0)
	want := "xdebug port " + addr + " is busy (held by: phpstorm (pid=42 user=dev)) — another debugger is using it; wait for it to finish or stop that session"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if *calls != 1 {
		t.Fatalf("lsof ran %d times, want 1", *calls)
	}
}

// A stalled lsof, even one that cannot be killed, must not hold acquireListener
// much past portWait, and must not turn a held port into a free one.
func TestAcquireListenerStalledLsof(t *testing.T) {
	holder := listenOrSkip(t, "tcp", "127.0.0.1")
	calls := stubLsof(t, func(ctx context.Context, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "sleep", "60")
		cmd.Cancel = func() error { return nil } // ignore the kill; WaitDelay reaps it
		return cmd
	})
	s := newSession("/l", "/d")
	s.dbgAddr = holder.Addr().String()
	portWait := 500 * time.Millisecond
	start := time.Now()
	ln, err := s.acquireListener(portWait)
	elapsed := time.Since(start)
	if err == nil {
		ln.Close()
		t.Fatal("want a busy-port error")
	}
	if !strings.Contains(err.Error(), "is busy — another debugger may be using it") {
		t.Fatalf("err = %v", err)
	}
	if limit := portWait + lsofGrace + 2*time.Second; elapsed > limit {
		t.Fatalf("acquireListener took %s, want under %s", elapsed, limit)
	}
	if *calls != 1 {
		t.Fatalf("lsof ran %d times, want 1", *calls)
	}
}

// The verdict for a holder on a different address than the one xdbg binds.
func TestAcquireListenerDifferingAddresses(t *testing.T) {
	tests := []struct {
		name              string
		network, holder   string
		bind              string
		busy, needsHolder bool
	}{
		{"IPv6 holder, IPv4 bind", "tcp6", "::1", "127.0.0.1", false, false},
		{"IPv4 holder, IPv6 bind", "tcp4", "127.0.0.1", "::1", false, false},
		{"IPv4 wildcard holder, specific bind", "tcp4", "0.0.0.0", "127.0.0.1", true, true},
		{"dual-stack holder, specific bind", "tcp", "", "127.0.0.1", true, true},
		{"IPv6 wildcard holder, IPv4 bind", "tcp6", "::", "127.0.0.1", true, true},
		{"IPv4 wildcard holder, IPv6 bind", "tcp4", "0.0.0.0", "::1", true, true},
		{"specific holder, wildcard bind", "tcp4", "127.0.0.1", "0.0.0.0", true, true},
		{"IPv6 specific holder, wildcard bind", "tcp6", "::1", "0.0.0.0", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			holder := listenOrSkip(t, tt.network, tt.holder)
			addr := net.JoinHostPort(tt.bind, portOf(t, holder))
			if tt.needsHolder {
				// Without lsof, macOS cannot see this conflict at all.
				if _, err := exec.LookPath("lsof"); err != nil {
					t.Skip("lsof not installed")
				}
				if !mayBeHeld(addr) {
					t.Fatalf("mayBeHeld(%q) = false with a conflicting holder", addr)
				}
			}
			s := newSession("/l", "/d")
			s.dbgAddr = addr
			ln, err := s.acquireListener(0)
			if err == nil {
				ln.Close()
			}
			switch {
			case tt.busy && (err == nil || !strings.Contains(err.Error(), "is busy (held by: ")):
				t.Fatalf("acquireListener(%q) = %v, want a busy error naming the holder", addr, err)
			case !tt.busy && err != nil:
				t.Fatalf("acquireListener(%q) = %v, want a listener", addr, err)
			}
		})
	}
}
