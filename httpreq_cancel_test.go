package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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
	engineErr := make(chan error, 1)
	connReady := make(chan net.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		go func() { engineErr <- servePausedRequestTestEngine(s.dbgAddr, connReady) }()
		select {
		case <-finish:
			_, _ = io.WriteString(w, "done")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	read := make(chan string, 1)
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
	if err := <-engineErr; err != nil {
		t.Fatal(err)
	}
	close(finish)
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
		// The handshake starts only after the response and the exit grace.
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
