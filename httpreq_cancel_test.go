package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newStalledServer serves a request that never finishes on its own. With
// flushHeaders the response headers are sent first, so the client stalls in the
// body read. onRequest, when non-nil, runs before the stall. cancelled is closed
// when the client drops the request.
func newStalledServer(t *testing.T, flushHeaders bool, onRequest func()) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	cancelled := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if flushHeaders {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		if onRequest != nil {
			onRequest()
		}
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs before server.Close
	return server, cancelled
}

func assertCancelled(t *testing.T, cancelled <-chan struct{}) {
	t.Helper()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the HTTP request is still running; want it cancelled")
	}
}

func TestDoRequestTimeoutCancelsRequest(t *testing.T) {
	for name, flushHeaders := range map[string]bool{"slow handler": false, "stalled body": true} {
		t.Run(name, func(t *testing.T) {
			s := newHTTPSession()
			server, cancelled := newStalledServer(t, flushHeaders, nil)
			_, err := s.DoRequest(server.URL, "GET", nil, "", 300*time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), "no Xdebug connection within 300ms") {
				t.Fatalf("err = %v; want the accept timeout", err)
			}
			assertCancelled(t, cancelled)
		})
	}
}

func TestDoRequestHandshakeFailureCancelsRequest(t *testing.T) {
	for name, flushHeaders := range map[string]bool{"slow handler": false, "stalled body": true} {
		t.Run(name, func(t *testing.T) {
			s := newHTTPSession()
			server, cancelled := newStalledServer(t, flushHeaders, func() {
				conn, err := net.DialTimeout("tcp", listenerAddr(s), 2*time.Second)
				if err != nil {
					t.Errorf("engine dial: %v", err)
					return
				}
				defer conn.Close()
				if _, err := conn.Write([]byte(dbgpPacket("not xml"))); err != nil {
					t.Errorf("engine write: %v", err)
				}
			})
			_, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
			if err == nil || !strings.Contains(err.Error(), "handshake failed") {
				t.Fatalf("err = %v; want a handshake failure", err)
			}
			assertCancelled(t, cancelled)
		})
	}
}

// bodyTransport reports how the client finished reading the response body.
type bodyTransport struct{ read chan string }

func (tr bodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &recordedBody{ReadCloser: resp.Body, read: tr.read}
	return resp, nil
}

type recordedBody struct {
	io.ReadCloser
	data []byte
	read chan<- string
}

func (b *recordedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.data = append(b.data, p[:n]...)
	return n, err
}

func (b *recordedBody) Close() error {
	b.read <- string(b.data)
	return b.ReadCloser.Close()
}

func TestDoRequestPausedRequestSurvivesAndFinishes(t *testing.T) {
	s := newRequestTestSession(t)
	if _, err := s.SetBreakpoint(bp{file: "/index.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	engineErr := make(chan error, 1)
	connReady := make(chan net.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		addr := listenerAddr(s)
		go func() { engineErr <- servePausedRequestTestEngine(addr, connReady) }()
		select {
		case <-finish:
			_, _ = io.WriteString(w, "done")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	// Runs before server.Close, which waits for the handler: a failed test
	// must not hang there.
	defer release()

	read := make(chan string, 1)
	// This test replaces the global client, so it must not run in parallel.
	oldClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: bodyTransport{read: read}}
	defer func() { http.DefaultClient = oldClient }()

	// A short timeout: the paused request must outlive it.
	text, err := s.DoRequest(server.URL, "GET", nil, "", time.Second)
	if err != nil || !strings.Contains(text, "paused") {
		t.Fatalf("DoRequest = %q, %v; want a paused session", text, err)
	}
	select {
	case body := <-read:
		t.Fatalf("the paused request ended early with body %q", body)
	case <-time.After(1200 * time.Millisecond):
	}
	if _, err := s.step("run", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-engineErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake DBGp engine did not finish")
	}
	release()
	select {
	case body := <-read:
		if body != "done" {
			t.Fatalf("body = %q; want the request to finish", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the request did not finish")
	}
}

func TestDoRequestFinishedWithoutXdebugFailsFast(t *testing.T) {
	s := newHTTPSession()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	start := time.Now()
	_, err := s.DoRequest(server.URL, "GET", nil, "", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "no Xdebug connection") || !strings.Contains(err.Error(), "200 OK") {
		t.Fatalf("err = %v; want a no-connection error with the HTTP status", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("DoRequest took %s; want it to return when the request finishes", elapsed)
	}
	if listenerAddr(s) != "" {
		t.Fatal("the listener must be closed")
	}
}

// TestDoRequestResponseBeforeAdoptFinishes pins the race between a finished
// response and an engine that is still being adopted: the session wins.
func TestDoRequestResponseBeforeAdoptFinishes(t *testing.T) {
	s := newHTTPSession()
	engineErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		addr := listenerAddr(s)
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			engineErr <- err
			return
		}
		// The connection is accepted at once, but the handshake starts later
		// than commandExitGrace after the response.
		go func() {
			defer conn.Close()
			time.Sleep(commandExitGrace + 200*time.Millisecond)
			engineErr <- serveStoppingEngine(conn)
		}()
	}))
	defer server.Close()

	text, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
	if err != nil || text != "request fired; script ran to completion" {
		t.Fatalf("DoRequest = %q, %v; want the adopted session to win", text, err)
	}
	if err := <-engineErr; err != nil {
		t.Fatal(err)
	}
}

// writeTruncatedBody promises more bytes than it sends, so the client fails in
// the body read after the handler returns.
func writeTruncatedBody(w http.ResponseWriter) {
	w.Header().Set("Content-Length", "100")
	_, _ = io.WriteString(w, "partial")
}

func TestDoRequestTruncatedBodyIsRequestError(t *testing.T) {
	s := newHTTPSession()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTruncatedBody(w)
	}))
	defer server.Close()

	_, err := s.DoRequest(server.URL, "GET", nil, "", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "request failed: read response body") {
		t.Fatalf("err = %v; want a body read error", err)
	}
	if listenerAddr(s) != "" {
		t.Fatal("the listener must be closed")
	}
}

func TestDoRequestTruncatedBodyKeepsAdoptedSession(t *testing.T) {
	s := newHTTPSession()
	engineErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		addr := listenerAddr(s)
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			engineErr <- err
			return
		}
		// The port refuses connections once the first one is accepted and
		// reported. listenerAddr cannot tell: adopt holds s.mu from here on.
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			extra, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				break
			}
			extra.Close()
			time.Sleep(10 * time.Millisecond)
		}
		go func() {
			defer conn.Close()
			time.Sleep(200 * time.Millisecond) // the body error arrives during adopt
			engineErr <- serveStoppingEngine(conn)
		}()
		writeTruncatedBody(w)
	}))
	defer server.Close()

	text, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
	if err != nil || text != "request fired; script ran to completion" {
		t.Fatalf("DoRequest = %q, %v; a body error must not override the session", text, err)
	}
	if err := <-engineErr; err != nil {
		t.Fatal(err)
	}
}

func TestDoRequestEngineAfterGraceIsRefused(t *testing.T) {
	s := newHTTPSession()
	dbgAddr := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dbgAddr <- listenerAddr(s)
	}))
	defer server.Close()

	start := time.Now()
	_, err := s.DoRequest(server.URL, "GET", nil, "", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "the request finished (200 OK)") {
		t.Fatalf("err = %v; want the no-connection error", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("DoRequest took %s; want it to return after the grace", elapsed)
	}
	if listenerAddr(s) != "" {
		t.Fatal("the listener must be closed")
	}
	if conn, err := net.DialTimeout("tcp", <-dbgAddr, time.Second); err == nil {
		conn.Close()
		t.Fatal("a late engine connected; want it refused")
	}
}

// TestDropOrphanCancelsLateAccept covers a connection that Accept returned but
// acceptConnection has not published yet when the caller gives up.
func TestDropOrphanCancelsLateAccept(t *testing.T) {
	s := newSession("/l", "/d")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	attempt := &acceptAttempt{}
	s.acceptAttempt = attempt

	s.dropOrphan(attempt, s.ready)

	conn, engine := net.Pipe()
	defer engine.Close()
	_ = engine.SetDeadline(time.Now().Add(time.Second))
	acceptResult := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.acceptConnection(attempt, conn, ln, acceptResult)
	}()
	// A dropped connection reads EOF at once; an adopted one waits for <init>.
	if _, err := engine.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("engine read = %v; want the late connection closed", err)
		engine.Close()
	}
	<-done
	if len(acceptResult) != 0 || s.cur.live() {
		t.Fatal("the late connection was adopted")
	}
}

// assertNewerAttemptKept runs giveUp for an old attempt after a second tool
// call opened its own one, and checks that the second call is not touched.
func assertNewerAttemptKept(t *testing.T, giveUp func(s *session, first *acceptAttempt, ready <-chan struct{})) {
	t.Helper()
	s := newHTTPSession()
	first := &acceptAttempt{}
	ready := s.ready
	second, acceptResult, err := s.openOnce(s.ctx, 5*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeLn)
	accepted, peer := net.Pipe() // accepted for the second call, not adopted yet
	defer accepted.Close()
	defer peer.Close()
	s.mu.Lock()
	s.acceptedConn = accepted
	s.mu.Unlock()

	giveUp(s, first, ready)

	s.mu.Lock()
	cancelled, kept := second.cancelled, s.acceptedConn == accepted
	s.acceptedConn = nil
	s.mu.Unlock()
	if !first.cancelled || cancelled || !kept {
		t.Fatalf("first cancelled = %t, second cancelled = %t, second connection kept = %t; want true, false, true", first.cancelled, cancelled, kept)
	}
	if err := dialCommandEngine(listenerAddr(s)); err != nil {
		t.Fatal(err)
	}
	if err := <-acceptResult; err != nil {
		t.Fatalf("accept = %v", err)
	}
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("the second attempt did not adopt")
	}
	if err := s.handshakeError(); err != nil {
		t.Fatal(err)
	}
}

// TestDropOrphanKeepsNewerAttempt covers a second tool call that opened its own
// attempt before the first one gave up.
func TestDropOrphanKeepsNewerAttempt(t *testing.T) {
	assertNewerAttemptKept(t, func(s *session, first *acceptAttempt, ready <-chan struct{}) {
		s.dropOrphan(first, ready)
	})
}

// TestRequestErrorKeepsNewerAttempt is the same case for a late HTTP client error.
func TestRequestErrorKeepsNewerAttempt(t *testing.T) {
	assertNewerAttemptKept(t, func(s *session, first *acceptAttempt, ready <-chan struct{}) {
		err := s.requestErrorUnlessReady(s.ctx, first, ready, nil, io.EOF)
		if !errors.Is(err, io.EOF) {
			t.Errorf("requestErrorUnlessReady = %v; want the client error", err)
		}
	})
}
