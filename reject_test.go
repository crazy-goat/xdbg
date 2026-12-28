package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a log sink that the DBGp goroutines and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	b := &syncBuffer{}
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return b
}

// heldEngine is a first engine that xdbg is still adopting: it has no
// breakpoints and has not answered `run` yet.
type heldEngine struct {
	s     *session
	addr  string
	ready <-chan struct{}
	conn  net.Conn
	r     *bufio.Reader
	eng   *fakeEngine
	runTx string
}

func holdFirstEngine(t *testing.T) *heldEngine {
	t.Helper()
	return holdEngine(t, 5*time.Second)
}

// holdEngine is holdFirstEngine with the given accept timeout.
func holdEngine(t *testing.T, timeout time.Duration) *heldEngine {
	t.Helper()
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	ready := s.ready
	if _, _, err := s.openOnce(timeout, 0); err != nil {
		t.Fatalf("openOnce = %v", err)
	}
	t.Cleanup(s.closeLn)
	addr := listenerAddr(s)
	conn := dialEngine(t, addr)
	h := &heldEngine{s: s, addr: addr, ready: ready, conn: conn, r: bufio.NewReader(conn), eng: &fakeEngine{t: t, conn: conn}}
	h.eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
	for {
		line, err := h.r.ReadString(0)
		if err != nil {
			t.Fatalf("read command: %v", err)
		}
		if strings.HasPrefix(line, "run ") {
			h.runTx = txOf(line)
			return h
		}
		response := `<response command="feature_set" success="1"/>`
		if strings.HasPrefix(line, "feature_get ") {
			response = featureAsyncResponse
		}
		h.eng.send(xmlProlog + withTx(response, txOf(line)))
	}
}

// finish lets the script of the first engine end, so adopt returns, and waits
// until the listener is gone.
func (h *heldEngine) finish(t *testing.T) {
	t.Helper()
	h.eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, h.runTx))
	line, err := h.r.ReadString(0)
	if err != nil || !strings.HasPrefix(line, "stop ") {
		t.Fatalf("command = %q, %v; want stop", line, err)
	}
	h.eng.send(xmlProlog + withTx(`<response command="stop" status="stopped"/>`, txOf(line)))
	waitListenerGone(t, h.s, h.ready)
}

func waitListenerGone(t *testing.T, s *session, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("adopt did not finish within 2s")
	}
	for deadline := time.Now().Add(2 * time.Second); listenerAddr(s) != ""; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("listener still open after adopt returned")
		}
	}
}

func dialEngine(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("engine dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

// wantClosed checks that xdbg closes c within limit without sending a command.
// A connection that xdbg closes with unread input may report a reset.
func wantClosed(t *testing.T, c net.Conn, limit time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(limit))
	n, err := c.Read(make([]byte, 1))
	var ne net.Error
	if n != 0 || err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("read = %d, %v; want the connection closed within %s", n, err, limit)
	}
}

// rejectExtra connects, sends packet (raw bytes) and waits for the rejection.
func rejectExtra(t *testing.T, addr, packet string) {
	t.Helper()
	c := dialEngine(t, addr)
	if _, err := io.WriteString(c, packet); err != nil {
		t.Fatalf("write: %v", err)
	}
	wantClosed(t, c, 2*time.Second)
}

func TestOpenOnceRejectsExtraConnection(t *testing.T) {
	logs := captureLog(t)
	h := holdFirstEngine(t)

	rejectExtra(t, h.addr, dbgpPacket(xmlProlog+`<init fileuri="file:///x.php" appid="42" idekey="K"/>`))
	// Counted and logged while the first adopt still runs.
	want := "(limit 1): fileuri=file:///x.php appid=42 idekey=K\n"
	if got := logs.String(); !strings.Contains(got, "DBGp: rejected extra connection from 127.0.0.1:") || !strings.Contains(got, want) {
		t.Errorf("log = %q; want the rejection %q", got, want)
	}
	rejectExtra(t, h.addr, dbgpPacket(xmlProlog+`<init fileuri="file:///y.php" appid="43" idekey="L"/>`))
	h.finish(t)

	lines := strings.Split(h.s.Status(), "\n")
	if len(lines) != 5 || lines[0] != "state=no session" || lines[3] != "rejected=2" ||
		!strings.HasPrefix(lines[4], "last_rejected=") || !strings.HasSuffix(lines[4], " file:///y.php appid=43 idekey=L") {
		t.Errorf("Status = %q; want two rejections, the last from y.php", lines)
	}
	if c, err := net.DialTimeout("tcp", h.addr, time.Second); err == nil {
		c.Close()
		t.Error("dial succeeded after the first adopt returned")
	}
}

func TestStatusNoRejectedLine(t *testing.T) {
	h := holdFirstEngine(t)
	h.finish(t)
	if got, want := h.s.Status(), "state=no session\nlocation=-\nbreakpoints=0"; got != want {
		t.Fatalf("Status = %q; want %q", got, want)
	}
}

// A failed first handshake closes the listener too, and keeps the count.
func TestOpenOnceFailedHandshakeClosesListener(t *testing.T) {
	h := holdFirstEngine(t)
	rejectExtra(t, h.addr, dbgpPacket(xmlProlog+`<init fileuri="file:///x.php"/>`))
	h.conn.Close()
	waitListenerGone(t, h.s, h.ready)
	if got := h.s.Status(); !strings.Contains(got, "rejected=1") {
		t.Fatalf("Status = %q; want rejected=1", got)
	}
}

// Text from an unknown client must not forge log or status lines.
func TestRejectConnSanitizesInit(t *testing.T) {
	logs := captureLog(t)
	h := holdFirstEngine(t)
	long := strings.Repeat("a", 5000)
	rejectExtra(t, h.addr, dbgpPacket(xmlProlog+`<init fileuri="file:///`+long+`" appid="1&#10;state=break&#13;&#9;&#x2028;x" idekey="`+long+`"/>`))
	h.finish(t)

	status := h.s.Status()
	if lines := strings.Split(status, "\n"); len(lines) != 5 || len(lines[4]) > 500 {
		t.Errorf("Status = %q; want 5 lines with a short last line", status)
	}
	if !strings.Contains(status, " appid=1state=breakx idekey=aaa") {
		t.Errorf("Status = %q; want the control characters removed", status)
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.HasPrefix(line, "state=") || len(line) > 1000 {
			t.Errorf("forged or unbounded log line %q", line)
		}
	}
}

func TestRejectConnUnreadableInit(t *testing.T) {
	for name, packet := range map[string]string{
		"too long":         "1000000\x00",
		"endless length":   strings.Repeat("1", maxInitLen),
		"bad length":       "x\ny\x00",
		"not XML":          dbgpPacket("nonsense"),
		"not an init":      dbgpPacket(xmlProlog + `<response fileuri="file:///x.php"/>`),
		"control in error": dbgpPacket("<a></b\nstate=break>"),
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			client, server := net.Pipe()
			defer client.Close()
			s := newSession("/l", "/d")
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.rejectConn(server)
			}()
			_ = client.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(client, packet) // fails when xdbg closes early
			<-done
			if got := s.Status(); !strings.Contains(got, "rejected=1") || !strings.Contains(got, " ? appid=") {
				t.Errorf("Status = %q; want one unreadable rejection", got)
			}
			// Other goroutines share the log, so look at the rejection line only.
			// An "i/o timeout" would mean that it waited for the read deadline.
			_, line, _ := strings.Cut(logs.String(), "rejected extra connection")
			line, rest, _ := strings.Cut(line, "\n")
			if !strings.Contains(line, "init unreadable: ") || strings.Contains(line, "i/o timeout") || strings.HasPrefix(rest, "state=") {
				t.Errorf("log = %q; want one line with the read error", logs.String())
			}
		})
	}
}

func TestRejectConnSilentEngine(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	s := newSession("/l", "/d")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.rejectConn(server)
	}()
	wantClosed(t, client, 3*time.Second)
	<-done
	if got := s.Status(); !strings.Contains(got, "rejected=1") {
		t.Fatalf("Status = %q; want rejected=1", got)
	}
}

// The accept timeout bounds only the wait for the first connection.
func TestOpenOnceRejectsAfterAcceptDeadline(t *testing.T) {
	logs := captureLog(t)
	const timeout = 500 * time.Millisecond
	h := holdEngine(t, timeout)
	// The first connection is accepted, so the deadline was set before now.
	time.Sleep(timeout + 100*time.Millisecond)

	rejectExtra(t, h.addr, dbgpPacket(xmlProlog+`<init fileuri="file:///late.php"/>`))
	if got := logs.String(); !strings.Contains(got, "fileuri=file:///late.php") {
		t.Errorf("log = %q; want the rejection", got)
	}
	h.finish(t)
	if got := h.s.Status(); !strings.Contains(got, "rejected=1") {
		t.Errorf("Status = %q; want rejected=1", got)
	}
}

// A tool call whose timeout passes while the first adopt still runs must not
// leave the port open when it returns. The first engine never ends its auto-run,
// so only the handshake deadline ends the adopt.
func TestPortClosedAfterCallerGaveUp(t *testing.T) {
	const timeout = time.Second // wide enough for the engine to connect on a loaded machine
	for name, call := range map[string]func(s *session, url string) error{
		"listen": func(s *session, _ string) error {
			_, err := s.ListenWait(timeout)
			return err
		},
		"run_command": func(s *session, _ string) error {
			s.containerExec = "exec sleep 20 #"
			_, err := s.RunCommand("x", timeout)
			return err
		},
		"request": func(s *session, url string) error {
			_, err := s.DoRequest(url, "GET", nil, "", timeout)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			oldTimeout, oldGrace := handshakeTimeout, handshakeGrace
			handshakeTimeout, handshakeGrace = timeout+500*time.Millisecond, 0
			t.Cleanup(func() { handshakeTimeout, handshakeGrace = oldTimeout, oldGrace })

			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			s := newSession("/l", "/d")
			s.dbgAddr = "127.0.0.1:0"
			var addr string
			engineDone := make(chan struct{})
			go func() {
				defer close(engineDone)
				for deadline := time.Now().Add(2 * time.Second); addr == "" && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
					addr = listenerAddr(s)
				}
				c, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Errorf("engine dial: %v", err)
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.WriteString(c, dbgpPacket(xmlProlog+`<init fileuri="file:///d/index.php"/>`)); err != nil {
					t.Errorf("engine write: %v", err)
					return
				}
				// Answer everything except run, until xdbg gives up.
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString(0)
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "run ") {
						_, _ = io.WriteString(c, dbgpPacket(xmlProlog+withTx(`<response command="feature_set" success="1"/>`, txOf(line))))
					}
				}
			}()

			// The auto-run failed, so the result itself is not of interest here.
			_ = call(s, server.URL)
			open := listenerAddr(s)
			<-engineDone
			if open != "" {
				t.Errorf("listener %s still open after the call returned", open)
			}
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				c.Close()
				t.Error("dial succeeded after the call returned")
			}
		})
	}
}

func TestCleanClientText(t *testing.T) {
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"a\u202eb\u2066c", 64, "abc"},          // bidi controls
		{"a\x00\x1b[31m\r\nb", 64, "a[31mb"},    // control characters
		{"a\xffb", 64, "a\ufffdb"},              // invalid UTF-8
		{"ab\u017c\u017c", 5, "ab\u017c\u2026"}, // no cut inside a rune
	} {
		if got := cleanClientText(tc.in, tc.max); got != tc.want {
			t.Errorf("cleanClientText(%q, %d) = %q; want %q", tc.in, tc.max, got, tc.want)
		}
	}
}
