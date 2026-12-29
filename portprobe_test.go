package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stubLsof replaces lsof for s and returns the number of runs so far.
func stubLsof(s *session, cmd func(ctx context.Context, args ...string) *exec.Cmd) *int {
	calls := new(int)
	s.lsofCommand = func(ctx context.Context, args ...string) *exec.Cmd {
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
	for _, host := range []string{"127.0.0.1", "0.0.0.0", "::1", "::", "localhost", ""} {
		t.Run(host, func(t *testing.T) {
			tmp := listenOrSkip(t, "tcp", host)
			addr := net.JoinHostPort(host, portOf(t, tmp))
			tmp.Close()
			s := newSession("/l", "/d")
			s.dbgAddr = addr
			calls := stubLsof(s, lsofCommand)
			ln, err := s.acquireListener(s.ctx, 0)
			if err != nil {
				t.Fatalf("acquireListener(%q) = %v", addr, err)
			}
			ln.Close()
			if *calls != 0 {
				t.Fatalf("lsof ran %d times on a free port, want 0", *calls)
			}
		})
	}
}

// Connections of the previous session linger in TIME_WAIT on the same port; they
// are not a holder.
func TestAcquireListenerAfterTimeWaitSkipsLsof(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "0.0.0.0"} {
		t.Run(host, func(t *testing.T) {
			old := listenOrSkip(t, "tcp", host)
			addr := net.JoinHostPort(host, portOf(t, old))
			client, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", portOf(t, old)))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			// The dial can reach another process that listens on 127.0.0.1 with
			// the same port, so old may never get a connection.
			if err := old.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			server, err := old.Accept()
			if err != nil {
				t.Fatalf("no connection on %s; did the dial reach another listener on this port? %v", old.Addr(), err)
			}
			server.Close() // closing first leaves TIME_WAIT on the listening port
			if _, err := client.Read(make([]byte, 1)); err == nil {
				t.Fatal("want EOF from the closed server side")
			}
			client.Close()
			old.Close()

			s := newSession("/l", "/d")
			s.dbgAddr = addr
			calls := stubLsof(s, lsofCommand)
			ln, err := s.acquireListener(s.ctx, 0)
			if err != nil {
				t.Fatalf("acquireListener = %v", err)
			}
			ln.Close()
			if *calls != 0 {
				t.Fatalf("lsof ran %d times, want 0", *calls)
			}
		})
	}
}

// A bind error that is not "address in use" is not a conflict: it must come back
// as it is, not as a busy port.
func TestAcquireListenerPermissionErrorIsNotBusy(t *testing.T) {
	const addr = "127.0.0.1:1"
	if ln, err := net.Listen("tcp", addr); err == nil {
		ln.Close()
		t.Skip("this user can bind a privileged port")
	} else if !errors.Is(err, syscall.EACCES) {
		t.Skipf("want a permission error, got %v", err)
	}
	s := newSession("/l", "/d")
	calls := stubLsof(s, func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "false")
	})
	s.dbgAddr = addr
	ln, err := s.acquireListener(s.ctx, 0)
	if err == nil {
		ln.Close()
		t.Fatal("want a permission error")
	}
	if !errors.Is(err, syscall.EACCES) || !strings.HasPrefix(err.Error(), "listen "+addr+": ") {
		t.Fatalf("err = %v, want the listen permission error", err)
	}
	if *calls != 0 {
		t.Fatalf("lsof ran %d times, want 0", *calls)
	}
}

func TestMayBeHeldNonLocalAddress(t *testing.T) {
	// 192.0.2.0/24 is reserved for documentation, so no interface has it. The
	// port is below the range that the system gives to outgoing connections.
	if mayBeHeld("192.0.2.1:19108") {
		t.Fatal("mayBeHeld = true for an address this machine does not have")
	}
}

// A link-local IPv6 address can only be probed with its zone.
func TestMayBeHeldLinkLocalZone(t *testing.T) {
	hosts, err := localHosts()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range hosts {
		if !strings.Contains(host, "%") {
			continue
		}
		holder, err := net.Listen("tcp6", net.JoinHostPort(host, "0"))
		if err != nil {
			continue // a down or tentative interface
		}
		defer holder.Close()
		port := portOf(t, holder)
		for _, bind := range []string{host, "0.0.0.0"} {
			if addr := net.JoinHostPort(bind, port); !mayBeHeld(addr) {
				t.Errorf("mayBeHeld(%q) = false with a holder on %s", addr, host)
			}
		}
		return
	}
	t.Skip("no usable link-local IPv6 address")
}

func TestAcquireListenerBusyMessageNamesHolder(t *testing.T) {
	holder := listenOrSkip(t, "tcp", "127.0.0.1")
	addr := holder.Addr().String()
	s := newSession("/l", "/d")
	s.dbgAddr = addr
	calls := stubLsof(s, func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "printf", "COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME\nphpstorm 42 dev 3u IPv4 1 0t0 TCP %s (LISTEN)\n", addr)
	})
	_, err := s.acquireListener(s.ctx, 0)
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
	s := newSession("/l", "/d")
	s.dbgAddr = holder.Addr().String()
	s.lsofGrace = 200 * time.Millisecond
	stalled := make(chan *os.Process, 1)
	calls := stubLsof(s, func(ctx context.Context, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "sleep", "60")
		// Model an lsof that cannot be killed: acquireListener must not wait for
		// it. WaitDelay would kill it 100ms later, but the test binary may exit
		// first, so the cleanup kills it.
		cmd.Cancel = func() error {
			stalled <- cmd.Process
			return nil
		}
		return cmd
	})
	t.Cleanup(func() {
		select {
		case p := <-stalled:
			p.Kill() //nolint:errcheck // it may be gone already
		case <-time.After(5 * time.Second):
			t.Error("the stalled lsof was never cancelled")
		}
	})
	portWait := 100 * time.Millisecond
	start := time.Now()
	ln, err := s.acquireListener(s.ctx, portWait)
	elapsed := time.Since(start)
	if err == nil {
		ln.Close()
		t.Fatal("want a busy-port error")
	}
	if !strings.Contains(err.Error(), "is busy — another debugger may be using it") {
		t.Fatalf("err = %v", err)
	}
	if limit := portWait + s.lsofGrace + time.Second; elapsed > limit {
		t.Fatalf("acquireListener took %s, want under %s", elapsed, limit)
	}
	if *calls != 1 {
		t.Fatalf("lsof ran %d times, want 1", *calls)
	}
}

// The verdict for a holder on a different address than the one xdbg binds. lsof
// is stubbed with the line it prints for the holder, except in the real case.
func TestAcquireListenerDifferingAddresses(t *testing.T) {
	tests := []struct {
		name            string
		network, holder string
		lsofName        string // the holder's address in lsof's NAME column
		bind            string
		busy, realLsof  bool
	}{
		{"IPv6 holder, IPv4 bind", "tcp6", "::1", "[::1]", "127.0.0.1", false, false},
		{"IPv4 holder, IPv6 bind", "tcp4", "127.0.0.1", "127.0.0.1", "::1", false, false},
		// The ghost listener case on macOS, checked against the real lsof.
		{"IPv4 wildcard holder, specific bind", "tcp4", "0.0.0.0", "*", "127.0.0.1", true, true},
		{"dual-stack holder, specific bind", "tcp", "", "*", "127.0.0.1", true, false},
		{"IPv6 wildcard holder, IPv4 bind", "tcp6", "::", "*", "127.0.0.1", true, false},
		{"IPv4 wildcard holder, IPv6 bind", "tcp4", "0.0.0.0", "*", "::1", true, false},
		{"specific holder, wildcard bind", "tcp4", "127.0.0.1", "127.0.0.1", "0.0.0.0", true, false},
		{"IPv6 specific holder, wildcard bind", "tcp6", "::1", "[::1]", "0.0.0.0", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			holder := listenOrSkip(t, tt.network, tt.holder)
			port := portOf(t, holder)
			addr := net.JoinHostPort(tt.bind, port)
			s := newSession("/l", "/d")
			s.dbgAddr = addr
			s.lsofGrace = loadedLsofGrace
			if tt.realLsof {
				if _, err := exec.LookPath("lsof"); err != nil {
					t.Skip("lsof not installed")
				}
			} else {
				stubLsof(s, func(ctx context.Context, _ ...string) *exec.Cmd {
					return exec.CommandContext(ctx, "printf", "COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME\nholder 42 dev 3u IPv4 1 0t0 TCP %s (LISTEN)\n", tt.lsofName+":"+port)
				})
			}
			if tt.busy && !mayBeHeld(addr) {
				t.Fatalf("mayBeHeld(%q) = false with a conflicting holder", addr)
			}
			ln, err := s.acquireListener(s.ctx, 0)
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

// The busy message names the process on the port or nobody, whatever else the
// lsof of this machine prints.
func TestAcquireListenerNamesOnlyAPortHolder(t *testing.T) {
	const header = "COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME\n"
	tests := []struct {
		name           string
		bind           string
		stdout, stderr string // PORT stands for the port under test
		held           string // "" when the message must not name a holder
	}{
		// BusyBox lsof ignores the options and lists every open file, without a header.
		{"BusyBox", "0.0.0.0", "1\t/bin/busybox\t0\t/dev/pts/0\n1\t/bin/busybox\t1\t/dev/pts/0\n7\t/usr/bin/php\t3\tsocket:[12345]\n", "", ""},
		{"warning and a holder", "127.0.0.1", header + "phpstorm 42 dev 3u IPv4 1 0t0 TCP 127.0.0.1:PORT (LISTEN)\n", "lsof: WARNING: can't stat() fuse file system /run/user/1000/doc\n      Output information may be incomplete.\n", "phpstorm (pid=42 user=dev)"},
		{"warning only", "0.0.0.0", "", "lsof: WARNING: can't stat() fuse file system /run/user/1000/doc\n      Output information may be incomplete.\n", ""},
		{"localhost", "localhost", header + "phpstorm 42 dev 3u IPv4 1 0t0 TCP 127.0.0.1:PORT (LISTEN)\n", "", "phpstorm (pid=42 user=dev)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := portOf(t, listenOrSkip(t, "tcp4", "127.0.0.1"))
			s := newSession("/l", "/d")
			s.dbgAddr = net.JoinHostPort(tt.bind, port)
			s.lsofGrace = loadedLsofGrace
			stubLsof(s, func(ctx context.Context, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "sh", "-c", `printf %s "$2" >&2; printf %s "$1"`, "lsof",
					strings.ReplaceAll(tt.stdout, "PORT", port), tt.stderr)
			})
			ln, err := s.acquireListener(s.ctx, 0)
			if err == nil {
				ln.Close()
				t.Fatal("want a busy-port error")
			}
			if want := busyError(s.dbgAddr, tt.held); err.Error() != want.Error() {
				t.Fatalf("err = %v, want %v", err, want)
			}
		})
	}
}
