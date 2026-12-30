package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseHeadersFile_JSON(t *testing.T) {
	want := map[string]string{"Authorization": "Bearer x", "X-A": "1"}
	for name, data := range map[string]string{
		"one line": `{"Authorization":"Bearer x","X-A":"1"}`,
		"pretty printed": `{
  "Authorization": "Bearer x",
  "X-A": "1"
}`,
		"surrounding whitespace": " \n\t{\"Authorization\":\"Bearer x\",\"X-A\":\"1\"}\r\n ",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseHeadersFile([]byte(data))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("parseHeadersFile = %v, %v; want %v without an error", got, err, want)
			}
		})
	}
	t.Run("empty string", func(t *testing.T) {
		got, err := parseHeadersFile([]byte(`{"X-A":""}`))
		if err != nil || !reflect.DeepEqual(got, map[string]string{"X-A": ""}) {
			t.Fatalf("parseHeadersFile = %v, %v; want a valid empty string", got, err)
		}
	})
	for _, data := range []string{`{"X-A":`, `{"X-A":null}`, `{"X-A":1}`, `{"X-A":true}`, `{"X-A":[]}`, `{"X-A":{}}`, `{"X-A":"1"} trailing`} {
		t.Run(data, func(t *testing.T) {
			got, err := parseHeadersFile([]byte(data))
			if err == nil || got != nil {
				t.Fatalf("parseHeadersFile(%q) = %v, %v; want a JSON error", data, got, err)
			}
		})
	}
}

func TestDoRequestFromFiles_RejectsNull(t *testing.T) {
	s := newSession("", "")
	// Invalid listen address: a parse error must return before a listener opens.
	s.dbgAddr = "invalid"
	received := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "headers.json")
	if err := os.WriteFile(file, []byte(`{"X-A":null}`), 0600); err != nil {
		t.Fatal(err)
	}

	text, err := s.DoRequestFromFiles(server.URL, "GET", file, "", 5*time.Second)
	server.Close()
	if err == nil || !strings.HasPrefix(err.Error(), "headers_file parse:") || !strings.Contains(err.Error(), "null") || text != "" {
		t.Fatalf("DoRequestFromFiles = %q, %v; want a parse error for null", text, err)
	}
	select {
	case <-received:
		t.Fatal("invalid JSON header values must not send an HTTP request")
	default:
	}
}

func TestParseHeadersFile_Lines(t *testing.T) {
	data := "# comment\r\n\r\n   \r\n \t \nAuthorization: Bearer x\r\nX-Url: http://a\r\nX!#$%&'*+-.^_`|~09AZaz: token\r\n"
	want := map[string]string{
		"Authorization":          "Bearer x",
		"X-Url":                  "http://a",
		"X!#$%&'*+-.^_`|~09AZaz": "token",
	}
	got, err := parseHeadersFile([]byte(data))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("parseHeadersFile = %v, %v; want %v without an error", got, err, want)
	}
}

func TestParseHeadersFile_InvalidName(t *testing.T) {
	for _, tc := range []struct {
		name, data, wantErr string
	}{
		{"malformed JSON", `{bad": x`, ""},
		{"empty", " : x", "invalid header name on line 1"},
		{"space", "# comment\n\nBad Name: x", "invalid header name on line 3"},
		{"quote", `Bad"Name: x`, "invalid header name on line 1"},
		{"separator", "Bad(Name): x", "invalid header name on line 1"},
		{"control", "Bad\tName: x", "invalid header name on line 1"},
		{"non-ASCII", "X-ä: x", "invalid header name on line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHeadersFile([]byte(tc.data))
			if err == nil || got != nil {
				t.Fatalf("parseHeadersFile(%q) = %v, %v; want an error", tc.data, got, err)
			}
			if tc.wantErr != "" && err.Error() != tc.wantErr {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func newRequestTestSession(t *testing.T) *session {
	t.Helper()
	s := newSession("", "")
	s.dbgAddr = "127.0.0.1:0"
	t.Cleanup(s.closeLn)
	return s
}

func serveRequestTestEngine(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return fmt.Errorf("engine dial: %w", err)
	}
	defer conn.Close()
	return serveStoppingEngine(conn)
}

// serveStoppingEngine sends <init> and answers every command with
// status="stopping" until it gets stop.
func serveStoppingEngine(conn net.Conn) error {
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///index.php"/>`))); err != nil {
		return fmt.Errorf("engine init: %w", err)
	}
	r := bufio.NewReader(conn)
	for {
		command, err := r.ReadString(0)
		if err != nil {
			return fmt.Errorf("engine read: %w", err)
		}
		fields := strings.Fields(strings.TrimSuffix(command, "\x00"))
		if len(fields) < 3 || fields[1] != "-i" {
			return fmt.Errorf("invalid DBGp command: %q", command)
		}
		response := fmt.Sprintf(`<response command="%s" transaction_id="%s" status="stopping"/>`, fields[0], fields[2])
		if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + response))); err != nil {
			return fmt.Errorf("engine response: %w", err)
		}
		if fields[0] == "stop" {
			return nil
		}
	}
}

type seenRequest struct {
	method string
	body   string
	header http.Header
}

// newAppServer records the HTTP request and connects a fake Xdebug engine to the
// session's DBGp listener, as a PHP app would.
func newAppServer(t *testing.T, s *session) (*httptest.Server, <-chan seenRequest) {
	t.Helper()
	seen := make(chan seenRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		seen <- seenRequest{method: r.Method, body: string(body), header: r.Header.Clone()}

		addr := listenerAddr(s)
		if addr == "" {
			t.Errorf("DBGp listener is not open")
			return
		}
		if err := dialCommandEngine(addr); err != nil {
			t.Errorf("engine: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server, seen
}

func newHTTPSession() *session {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	return s
}

func TestDoRequestSendsMethodHeadersBody(t *testing.T) {
	s := newHTTPSession()
	server, seen := newAppServer(t, s)
	out, err := s.DoRequest(server.URL+"/api", "post", map[string]string{
		"X-Token":      "abc",
		"Content-Type": "application/json",
	}, `{"a":1}`, 5*time.Second)
	if err != nil || out != "request fired; script ran to completion" {
		t.Fatalf("DoRequest() = %q, %v", out, err)
	}
	request := <-seen
	if request.method != "POST" || request.body != `{"a":1}` || request.header.Get("X-Token") != "abc" || request.header.Get("Content-Type") != "application/json" {
		t.Fatalf("app got %+v", request)
	}
}

func TestDoRequestDefaultsToGET(t *testing.T) {
	s := newHTTPSession()
	server, seen := newAppServer(t, s)
	if _, err := s.DoRequest(server.URL, "", nil, "", 0); err != nil {
		t.Fatal(err)
	}
	if request := <-seen; request.method != "GET" || request.body != "" {
		t.Fatalf("app got %+v", request)
	}
}

func TestDoRequestPausedWithBreakpoints(t *testing.T) {
	s := newHTTPSession()
	s.pending = []bp{{file: "/d/index.php", line: 3}}
	server, _ := newAppServer(t, s)
	t.Cleanup(func() {
		if _, err := s.Detach(); err != nil {
			t.Errorf("cleanup detach: %v", err)
		}
	})
	out, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
	if err != nil || out != "request fired; session paused at script start — call run/step to drive" {
		t.Fatalf("DoRequest() = %q, %v", out, err)
	}
	if engineIDAt(s, 0) != "1" {
		t.Fatalf("pending breakpoint not applied: %+v", s.pending)
	}
	if _, err := s.Detach(); err != nil {
		t.Fatal(err)
	}
}

func TestDoRequestValidation(t *testing.T) {
	s := newHTTPSession()
	if _, err := s.DoRequest("", "GET", nil, "", time.Second); err == nil || err.Error() != "url required" {
		t.Errorf("empty URL: err = %v", err)
	}
	if _, err := s.DoRequest("http://127.0.0.1/", "BAD METHOD", nil, "", time.Second); err == nil || !strings.Contains(err.Error(), "request build") {
		t.Errorf("bad method: err = %v", err)
	}
	if _, err := s.DoRequest("http://[::1", "GET", nil, "", time.Second); err == nil || !strings.Contains(err.Error(), "request build") {
		t.Errorf("bad URL: err = %v", err)
	}
	if listenerAddr(s) != "" {
		t.Fatal("validation errors must not open the DBGp listener")
	}
}

func TestShownURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"http://127.0.0.1:8090/api/foo", "http://127.0.0.1:8090/api/foo"},
		{"http://user:secret@127.0.0.1/api?token=secret&next=%2Fhome#part", "http://127.0.0.1/api?token&next"},
		{"http://127.0.0.1/api?token=one&token=two&flag", "http://127.0.0.1/api?token&flag"},
		{"http://127.0.0.1/api?=secret&x=1", "http://127.0.0.1/api?x"},
		{"mailto:secret?token=secret", "mailto:"},
		{"http://[::1?token=secret", ""},
	} {
		if got := shownRawURL(tc.raw); got != tc.want {
			t.Errorf("shownRawURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestDoRequestErrorsHideURLSecrets(t *testing.T) {
	logs := captureLog(t)
	s := newRequestTestSession(t)
	_, err := s.DoRequest("ftp://user:secret@127.0.0.1:1/api?token=secret#part", "GET", nil, "", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "request failed:") || !strings.Contains(err.Error(), "token") {
		t.Fatalf("DoRequest error = %v, want the client error with the query name", err)
	}
	for _, secret := range []string{"user", "secret", "part"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("DoRequest error = %v, want no %q in it", err, secret)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "request error:") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := logs.String(); !strings.Contains(got, "request error:") || strings.Contains(got, "secret") || strings.Contains(got, "user") {
		t.Fatalf("log = %q, want the request error without the user info or query value", got)
	}
}

// The HTTP client quotes a redirect target that does not parse.
func TestDoRequestRedirectErrorHidesLocation(t *testing.T) {
	logs := captureLog(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[::1/next?token=REDIRECTSECRET")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	s := newRequestTestSession(t)
	_, err := s.DoRequest(server.URL+"/api?token=QUERYSECRET", "GET", nil, "", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "the response has an invalid Location header") {
		t.Fatalf("DoRequest error = %v, want the invalid Location header", err)
	}
	if all := err.Error() + logs.String(); !strings.Contains(all, "request error:") || strings.Contains(all, "SECRET") {
		t.Fatalf("error and log = %q, want the request error without a secret", all)
	}
}

func TestShownRequestErrorKeepsCause(t *testing.T) {
	err := shownRequestError(&url.Error{Op: "Get", URL: "http://h/?t=SECRET", Err: context.DeadlineExceeded})
	var urlErr *url.Error
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &urlErr) || !urlErr.Timeout() || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("shownRequestError() = %v, want the same cause without the query value", err)
	}
}

func TestDoRequestBuildErrorHidesURL(t *testing.T) {
	s := newHTTPSession()
	for _, call := range []func(string) (string, error){
		func(raw string) (string, error) { return s.DoRequest(raw, "GET", nil, "", time.Second) },
		func(raw string) (string, error) { return s.DoRequestFromFiles(raw, "GET", "", "", time.Second) },
	} {
		_, err := call("http://user:secret@[::1/api?token=secret")
		if err == nil || !strings.Contains(err.Error(), "request build: invalid URL") {
			t.Fatalf("error = %v, want a request build error that does not show the URL", err)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user") {
			t.Fatalf("error = %v, want no part of the URL in it", err)
		}
	}
}

func TestDoRequestCompletedLogHidesURLSecrets(t *testing.T) {
	logs := captureLog(t)
	s := newHTTPSession()
	server, _ := newAppServer(t, s)
	raw := strings.Replace(server.URL, "http://", "http://user:secret@", 1) + "/api?token=secret#part"
	if _, err := s.DoRequest(raw, "GET", nil, "", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "request completed:") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := logs.String()
	if !strings.Contains(got, "request completed: GET "+server.URL+"/api?token -> 200 OK") {
		t.Fatalf("log = %q, want the completed request with the query name only", got)
	}
	if strings.Contains(got, "secret") || strings.Contains(got, "user") || strings.Contains(got, "part") {
		t.Fatalf("log = %q, want no user info, query value or fragment in it", got)
	}
}

func TestDoRequestNoXdebugTimeout(t *testing.T) {
	s := newHTTPSession()
	server, _ := newStalledServer(t, false, nil)

	start := time.Now()
	_, err := s.DoRequest(server.URL, "GET", nil, "", 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no Xdebug connection within 300ms") {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("DoRequest took %s", elapsed)
	}
	if listenerAddr(s) != "" {
		t.Fatal("the listener must be closed after the timeout")
	}
}

func TestDoRequestFromFilesSendsBodyAndHeaders(t *testing.T) {
	dir := t.TempDir()
	headersFile := filepath.Join(dir, "headers.txt")
	bodyFile := filepath.Join(dir, "body.bin")
	if err := os.WriteFile(headersFile, []byte("# secret\nAuthorization: Bearer t0k\n\nX-A: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bodyFile, []byte("raw\x00body"), 0600); err != nil {
		t.Fatal(err)
	}

	s := newHTTPSession()
	server, seen := newAppServer(t, s)
	out, err := s.DoRequestFromFiles(server.URL, "put", headersFile, bodyFile, 5*time.Second)
	if err != nil || out != "request fired; script ran to completion" {
		t.Fatalf("DoRequestFromFiles() = %q, %v", out, err)
	}
	request := <-seen
	if request.method != "PUT" || request.body != "raw\x00body" || request.header.Get("Authorization") != "Bearer t0k" || request.header.Get("X-A") != "1" {
		t.Fatalf("app got %+v", request)
	}
}

// fromFiles calls DoRequestFromFiles, and fails the test when it blocks.
func fromFiles(t *testing.T, s *session, url, headersFile, bodyFile string) (string, error) {
	t.Helper()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := s.DoRequestFromFiles(url, "", headersFile, bodyFile, 5*time.Second)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return r.out, r.err
	case <-time.After(20 * time.Second):
		t.Fatal("DoRequestFromFiles blocks")
		return "", nil
	}
}

// sparseFile makes a file of size bytes that starts with "#", so that it is one
// comment line when it is a headers file.
func sparseFile(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sparse")
	if err := os.WriteFile(path, []byte("#"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDoRequestFromFilesRefusesFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, headersFile, bodyFile, want string
	}{
		{"FIFO body", "", fifo, "body_file: not a regular file"},
		{"FIFO headers", fifo, "", "headers_file: not a regular file"},
		{"symlink to a FIFO", "", link, "body_file: not a regular file"},
		{"directory body", "", dir, "body_file: not a regular file"},
		{"directory headers", dir, "", "headers_file: not a regular file"},
		{"body above the limit", "", sparseFile(t, 100<<20+1), "body_file: larger than the limit of 104857600 bytes"},
		{"headers above the limit", sparseFile(t, 1<<20+1), "", "headers_file: larger than the limit of 1048576 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHTTPSession()
			// openOnce is the only writer of s.ready.
			ready := s.ready
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("the request must not be sent")
			}))
			defer server.Close()

			if _, err := fromFiles(t, s, server.URL, tc.headersFile, tc.bodyFile); err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if listenerAddr(s) != "" || s.ready != ready {
				t.Fatal("the DBGp listener must not be opened")
			}
		})
	}
}

func TestDoRequestFromFilesAcceptsFilesAtTheLimit(t *testing.T) {
	// The body is read before the request is built, so a bad URL shows that
	// the body passed, and 100 MiB are not sent.
	_, err := fromFiles(t, newHTTPSession(), "http://[::1", "", sparseFile(t, 100<<20))
	if err == nil || !strings.HasPrefix(err.Error(), "request build") {
		t.Fatalf("body at the limit: err = %v", err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(sparseFile(t, 1<<20), link); err != nil {
		t.Fatal(err)
	}
	s := newHTTPSession()
	server, _ := newAppServer(t, s)
	out, err := fromFiles(t, s, server.URL, link, "")
	if err != nil || out != "request fired; script ran to completion" {
		t.Fatalf("symlink to headers at the limit: %q, %v", out, err)
	}
}

// The files of /proc are regular files with a size of 0.
func TestReadRegularFile_WrongSize(t *testing.T) {
	const path = "/proc/self/status"
	if _, err := os.Stat(path); err != nil {
		t.Skip("no /proc")
	}
	if _, err := readRegularFile(path, 1); err == nil || err.Error() != "larger than the limit of 1 bytes" {
		t.Fatalf("err = %v", err)
	}
}

func TestDoRequestFromFilesErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	badHeaders := filepath.Join(dir, "bad-headers.txt")
	if err := os.WriteFile(badHeaders, []byte("no colon here\n"), 0600); err != nil {
		t.Fatal(err)
	}

	s := newHTTPSession()
	for _, tc := range []struct {
		name, url, headersFile, bodyFile, want string
	}{
		{"empty URL", "", "", "", "url required"},
		{"missing body file", "http://127.0.0.1/", "", missing, "body_file:"},
		{"missing headers file", "http://127.0.0.1/", missing, "", "headers_file:"},
		{"invalid headers file", "http://127.0.0.1/", badHeaders, "", "headers_file parse:"},
		{"bad URL", "http://[::1", "", "", "request build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.DoRequestFromFiles(tc.url, "", tc.headersFile, tc.bodyFile, time.Second); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DoRequestFromFiles error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if listenerAddr(s) != "" {
		t.Fatal("validation errors must not open the DBGp listener")
	}
}

func TestDoRequest_HostHeader(t *testing.T) {
	for _, tc := range []struct {
		name, headerName, fileData string
	}{
		{"inline", "Host", ""},
		{"inline lowercase", "host", ""},
		{"lines", "", "hOsT: api.example.test\nAuthorization: Bearer x\nX-A: 1\n"},
		{"JSON", "", `{"Host":"api.example.test","Authorization":"Bearer x","X-A":"1"}`},
		{"pretty JSON", "", `{
  "host": "api.example.test",
  "Authorization": "Bearer x",
  "X-A": "1"
}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRequestTestSession(t)
			host := make(chan string, 1)
			engineErr := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host <- r.Host
				for name, want := range map[string]string{"Authorization": "Bearer x", "X-A": "1"} {
					if got := r.Header.Get(name); got != want {
						t.Errorf("received %s = %q, want %q", name, got, want)
					}
				}
				addr := listenerAddr(s) // listener is open before the request is sent
				go func() { engineErr <- serveRequestTestEngine(addr) }()
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			var text string
			var err error
			if tc.fileData == "" {
				text, err = s.DoRequest(server.URL, "GET", map[string]string{
					tc.headerName:   "api.example.test",
					"Authorization": "Bearer x",
					"X-A":           "1",
				}, "", 5*time.Second)
			} else {
				file := filepath.Join(t.TempDir(), "headers")
				if err := os.WriteFile(file, []byte(tc.fileData), 0600); err != nil {
					t.Fatal(err)
				}
				text, err = s.DoRequestFromFiles(server.URL, "GET", file, "", 5*time.Second)
			}
			if err != nil || text != "request fired; script ran to completion" {
				t.Fatalf("request = %q, %v; want successful completion", text, err)
			}
			select {
			case got := <-host:
				if got != "api.example.test" {
					t.Errorf("received Host = %q, want api.example.test", got)
				}
			default:
				t.Fatal("the HTTP server received no request")
			}
			select {
			case err := <-engineErr:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the fake DBGp engine did not finish")
			}
		})
	}
}

func TestDoRequest_ClientErrorFailsFast(t *testing.T) {
	t.Run("unsupported scheme", func(t *testing.T) {
		s := newRequestTestSession(t)
		start := time.Now()
		text, err := s.DoRequest("ftp://127.0.0.1:1/", "GET", nil, "", 10*time.Second)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "request failed:") || !strings.Contains(err.Error(), "unsupported protocol scheme") || text != "" {
			t.Fatalf("DoRequest = %q, %v; want the HTTP client error", text, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("DoRequest took %s; it must return well before the 10s timeout", elapsed)
		}
		s.mu.Lock()
		listenerClosed := s.ln == nil
		s.mu.Unlock()
		if !listenerClosed {
			t.Fatal("the DBGp listener must close after an HTTP client error")
		}
	})

	t.Run("error after ready", func(t *testing.T) {
		s := newRequestTestSession(t)
		ready := s.ready
		handlerErr := make(chan error, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if err := serveRequestTestEngine(listenerAddr(s)); err != nil {
				handlerErr <- err
				return
			}
			select {
			case <-ready:
			case <-time.After(2 * time.Second):
				handlerErr <- fmt.Errorf("the DBGp session did not become ready")
				return
			}
			// Close without HTTP headers after DBGp succeeds to produce a late client error.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				handlerErr <- err
				return
			}
			conn.Close()
			handlerErr <- nil
		}))
		defer server.Close()

		text, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
		if err != nil || text != "request fired; script ran to completion" {
			t.Fatalf("DoRequest = %q, %v; a late HTTP client error must not override success", text, err)
		}
		select {
		case err := <-handlerErr:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the HTTP handler did not finish")
		}
	})
}

func TestDoAndWaitSlowHandshakeAfterTimeout(t *testing.T) {
	s := newRequestTestSession(t)
	if _, err := s.SetBreakpoint(bp{file: "/index.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	// The engine connects at once but finishes the handshake after the accept
	// timeout. The caller must keep waiting instead of reporting no connection.
	requireConnected := slowEngine(t, s, handshakeDelay, 1)
	// The response stays open: its end would shorten the window.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	text, err := s.DoRequest(server.URL, "GET", nil, "", engineWindow)
	requireConnected()
	if err != nil {
		t.Fatalf("DoRequest = %v; want it to wait for the handshake", err)
	}
	if !strings.Contains(text, "paused") || !strings.Contains(s.Status(), "state=started") {
		t.Fatalf("DoRequest = %q, status %q; want an adopted paused session", text, s.Status())
	}
}

func TestDoAndWaitStuckEngine(t *testing.T) {
	s := newRequestTestSession(t)
	s.handshakeTimeout, s.handshakeGrace = 200*time.Millisecond, 0
	requireConnected := stuckEngine(t, s)
	// The response stays open: its end would shorten the window.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	start := time.Now()
	_, err := s.DoRequest(server.URL, "GET", nil, "", engineWindow)
	elapsed := time.Since(start)

	requireConnected()
	assertHandshakeTimeout(t, err)
	if elapsed > engineWindow+s.handshakeTimeout+2*time.Second {
		t.Fatalf("DoRequest took %s; a stuck engine must not block forever", elapsed)
	}
	assertNoOrphan(t, s, err)
}

func TestRequestErrorUnlessReady(t *testing.T) {
	for _, isReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%t", isReady), func(t *testing.T) {
			s := newSession("", "")
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			s.ln = ln
			t.Cleanup(s.closeLn)
			ready := make(chan struct{})
			if isReady {
				close(ready)
			}
			reqErr := make(chan error, 1)
			reqErr <- io.EOF
			// Both results exist before this error-selected path runs.
			attempt := &acceptAttempt{ln: ln}
			s.acceptAttempt = attempt
			err = s.requestErrorUnlessReady(s.ctx, attempt, ready, nil, <-reqErr)
			if isReady {
				if err != nil {
					t.Fatalf("a ready DBGp result must win over the client error: %v", err)
				}
				if s.ln != ln {
					t.Fatal("a late error must not close the listener")
				}
			} else {
				if err == nil || !strings.HasPrefix(err.Error(), "request failed:") || !errors.Is(err, io.EOF) {
					t.Fatalf("error = %v; want the wrapped HTTP client error", err)
				}
				if s.ln != nil {
					t.Fatal("an early client error must close the listener")
				}
			}
		})
	}
}

func TestRequestErrorClosesAcceptedConnectionBeforeItIsReported(t *testing.T) {
	s := newSession("", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		s.closeLn()
	})
	s.mu.Lock()
	s.ln = ln
	s.acceptedConn = server
	attempt := &acceptAttempt{ln: ln}
	s.acceptAttempt = attempt
	s.mu.Unlock()

	acceptResult := make(chan error, 1)
	err = s.requestErrorUnlessReady(s.ctx, attempt, make(chan struct{}), acceptResult, io.EOF)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("requestErrorUnlessReady = %v; want wrapped client error", err)
	}

	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("accepted connection is still open after the request error")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("accepted connection is still open after the request error: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acceptedConn != nil {
		t.Fatal("accepted connection reference was not cleared")
	}
}

func TestRequestErrorBeforeAcceptPublicationDropsLateConnection(t *testing.T) {
	s := newSession("", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	attempt := &acceptAttempt{ln: ln}
	s.mu.Lock()
	s.ln = ln
	s.acceptAttempt = attempt
	s.mu.Unlock()
	t.Cleanup(s.closeLn)

	acceptResult := make(chan error, 1)
	err = s.requestErrorUnlessReady(s.ctx, attempt, make(chan struct{}), acceptResult, io.EOF)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("requestErrorUnlessReady = %v; want wrapped client error", err)
	}

	accepted, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s.acceptConnection(attempt, accepted, ln, acceptResult)

	if got := s.Status(); !strings.Contains(got, "state=no session") {
		t.Fatalf("late accepted connection left session %q; want no session", got)
	}
	select {
	case err := <-acceptResult:
		t.Fatalf("cancelled accept reported a connection: %v", err)
	default:
	}
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("late accepted connection remains open")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("late accepted connection remains open: %v", err)
	}
}

func TestCancelPendingAcceptPreservesReportedConnection(t *testing.T) {
	s := newSession("", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted, client := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		s.closeLn()
	})
	attempt := &acceptAttempt{reported: true}
	s.mu.Lock()
	s.ln = ln
	s.acceptAttempt = attempt
	s.acceptedConn = accepted
	s.mu.Unlock()

	if !s.cancelPendingAccept(attempt, make(chan struct{})) {
		t.Fatal("reported accept was cancelled; want handshake result to win")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != ln || s.acceptedConn != accepted || attempt.cancelled {
		t.Fatal("reported accept was changed while preserving the handshake result")
	}
}

func TestCancelPendingAcceptPreservesReadySession(t *testing.T) {
	s := newSession("", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted, client := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		s.closeLn()
	})
	ready := make(chan struct{})
	close(ready)
	attempt := &acceptAttempt{}
	s.mu.Lock()
	s.ln = ln
	s.acceptAttempt = attempt
	s.acceptedConn = accepted
	s.mu.Unlock()

	if !s.cancelPendingAccept(attempt, ready) {
		t.Fatal("ready session was cancelled; want completed result to win")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != ln || s.acceptedConn != accepted || attempt.cancelled {
		t.Fatal("ready session was changed while preserving its result")
	}
}

func servePausedRequestTestEngine(addr string, connReady chan<- net.Conn) error {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return fmt.Errorf("engine dial: %w", err)
	}
	defer conn.Close()
	connReady <- conn
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + `<init fileuri="file:///index.php"/>`))); err != nil {
		return fmt.Errorf("engine init: %w", err)
	}
	r := bufio.NewReader(conn)
	for _, want := range []string{"feature_set", "feature_set", "feature_set", "feature_set", "feature_set", "feature_get", "breakpoint_set", "run", "stop"} {
		command, err := r.ReadString(0)
		if err != nil {
			return fmt.Errorf("engine read %s: %w", want, err)
		}
		fields := strings.Fields(strings.TrimSuffix(command, "\x00"))
		if len(fields) < 3 || fields[0] != want || fields[1] != "-i" {
			return fmt.Errorf("engine command = %q, want %s", command, want)
		}
		attrs := ` success="1"`
		switch want {
		case "breakpoint_set":
			attrs = ` id="7"`
		case "run":
			attrs = ` status="break" reason="ok"`
		case "stop":
			attrs = ` status="stopped" reason="ok"`
		}
		response := fmt.Sprintf(`<response command="%s" transaction_id="%s"%s/>`, want, fields[2], attrs)
		if _, err := conn.Write([]byte(dbgpPacket(xmlProlog + response))); err != nil {
			return fmt.Errorf("engine response: %w", err)
		}
	}
	return nil
}

type requestTestTransport struct {
	clientErr chan<- error
}

func (tr requestTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	tr.clientErr <- err
	return resp, err
}

func TestDoRequest_PausedSessionSurvivesClientError(t *testing.T) {
	s := newRequestTestSession(t)
	if _, err := s.SetBreakpoint(bp{file: "/index.php", line: 3}); err != nil {
		t.Fatal(err)
	}
	ready := s.ready
	engineErr := make(chan error, 1)
	connReady := make(chan net.Conn, 1)
	httpConnReady := make(chan net.Conn, 1)
	failHTTP := make(chan struct{})
	handlerErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			handlerErr <- err
			return
		}
		defer conn.Close()
		httpConnReady <- conn
		addr := listenerAddr(s)
		go func() { engineErr <- servePausedRequestTestEngine(addr, connReady) }()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			handlerErr <- fmt.Errorf("the paused DBGp session did not become ready")
			return
		}
		select {
		case <-failHTTP:
		case <-time.After(5 * time.Second):
			handlerErr <- fmt.Errorf("the test did not release the HTTP failure")
			return
		}
		handlerErr <- nil
	}))
	defer server.Close()

	clientErr := make(chan error, 1)
	oldClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: requestTestTransport{clientErr: clientErr}}
	defer func() { http.DefaultClient = oldClient }()

	text, err := s.DoRequest(server.URL, "GET", nil, "", 5*time.Second)
	// Close engine and hijacked HTTP connections even if an assertion fails.
	select {
	case conn := <-connReady:
		defer conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("the fake DBGp engine did not connect")
	}
	select {
	case conn := <-httpConnReady:
		defer conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("the HTTP handler did not accept the request")
	}
	if err != nil || text != "request fired; session paused at script start — call run/step to drive" {
		t.Fatalf("DoRequest = %q, %v; want a paused session", text, err)
	}
	if status := s.Status(); !strings.Contains(status, "state=started") {
		t.Fatalf("status = %q; want an active paused session", status)
	}
	close(failHTTP)
	select {
	case err := <-handlerErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the HTTP handler did not fail the request")
	}
	select {
	case err := <-clientErr:
		if err == nil || !errors.Is(err, io.EOF) {
			t.Fatalf("HTTP client error = %v; want EOF after the paused result", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the HTTP client did not report the late error")
	}

	text, err = s.step("run", false)
	if err != nil || !strings.Contains(text, "state=break") {
		t.Fatalf("run after client error = %q, %v; want a usable paused session", text, err)
	}
	if _, err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-engineErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the fake DBGp engine did not finish")
	}
}

func TestDoRequest_CaseVariantDuplicateHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, fileData, first, second string
		inline                        map[string]string
	}{
		{name: "inline", inline: map[string]string{"x-a": "secret1", "X-A": "secret2"}, first: "X-A", second: "x-a"},
		{name: "inline Host", inline: map[string]string{"host": "secret1", "Host": "secret2"}, first: "Host", second: "host"},
		{name: "JSON", fileData: `{"authorization":"secret1","Authorization":"secret2"}`, first: "Authorization", second: "authorization"},
		{name: "JSON Host", fileData: `{"host":"secret1","HOST":"secret2"}`, first: "HOST", second: "host"},
		{name: "lines", fileData: "x-a: secret1\nX-A: secret2\n", first: "X-A", second: "x-a"},
		{name: "lines Host", fileData: "Host: secret1\nhOsT: secret2\n", first: "Host", second: "hOsT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHTTPSession()
			// An open listener would log this; openOnce is the only writer of s.ready.
			ready := s.ready
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("a request with duplicate headers must not be sent")
			}))
			defer server.Close()

			var err error
			if tc.inline != nil {
				_, err = s.DoRequest(server.URL, "GET", tc.inline, "", time.Second)
			} else {
				file := filepath.Join(t.TempDir(), "headers")
				if werr := os.WriteFile(file, []byte(tc.fileData), 0600); werr != nil {
					t.Fatal(werr)
				}
				_, err = s.DoRequestFromFiles(server.URL, "GET", file, "", time.Second)
			}
			want := fmt.Sprintf("duplicate header names %q and %q", tc.first, tc.second)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want it to contain %q", err, want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("the error must not contain header values: %v", err)
			}
			if listenerAddr(s) != "" || s.ready != ready {
				t.Fatal("the DBGp listener must not be opened")
			}
		})
	}
}

// An exact repeat of one spelling is not a case variant: the last value wins.
func TestParseHeadersFile_ExactDuplicateLastWins(t *testing.T) {
	want := map[string]string{"X-A": "2"}
	for name, data := range map[string]string{"lines": "X-A: 1\nX-A: 2\n", "JSON": `{"X-A":"1","X-A":"2"}`} {
		t.Run(name, func(t *testing.T) {
			got, err := parseHeadersFile([]byte(data))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("parseHeadersFile = %v, %v; want %v without an error", got, err, want)
			}
		})
	}
}

func TestApplyHeaders_SeveralConflictsSameError(t *testing.T) {
	headers := map[string]string{"x-a": "1", "X-A": "2", "x-A": "3", "host": "4", "Host": "5", "HOST": "6"}
	for range 50 {
		req, err := http.NewRequest("GET", "http://127.0.0.1/", nil)
		if err != nil {
			t.Fatal(err)
		}
		err = applyHeaders(req, headers)
		if want := `duplicate header names "HOST" and "Host" differ only in case`; err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
}

func TestParseHeadersFile_ErrorsHideLineText(t *testing.T) {
	for name, tc := range map[string]struct{ data, want string }{
		"no colon":            {"X-A: 1\nAuthorization Bearer s3cret\n", `invalid header line 2: want "Name: Value"`},
		"colon inside token":  {"Authorization Bearer s3cret:more\n", "invalid header name on line 1"},
		"wrapped token alone": {"s3cret\n", `invalid header line 1: want "Name: Value"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseHeadersFile([]byte(tc.data))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseHeadersFile_JSONErrorsHideValues(t *testing.T) {
	for name, tc := range map[string]struct{ data, want string }{
		"bad escape":     {`{"X-A": "s3cret\u00zz"}`, `^invalid JSON at byte \d+$`},
		"unquoted token": {`{"X-A": s3cret}`, `^invalid JSON at byte \d+$`},
		"number":         {`{"X-A": 987654}`, `^header "X-A" must have a string value$`},
		"truncated":      {`{"X-A": "s3cret`, `^invalid JSON at byte \d+$`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseHeadersFile([]byte(tc.data))
			if got != nil || err == nil || !regexp.MustCompile(tc.want).MatchString(err.Error()) {
				t.Fatalf("parseHeadersFile = %v, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A headers argument that is not an object and a header name that is not a token
// fail before the request. The error shows no value.
func TestRequest_BadHeadersSendNothing(t *testing.T) {
	long := strings.Repeat("a", 70)
	const notObject = "headers: must be an object with string values"
	for _, tc := range []struct {
		name     string
		headers  any    // the inline argument of request
		fileData string // else the headers_file of request_from_files
		want     string
	}{
		{name: "string", headers: "Authorization: Bearer secret", want: notObject},
		{name: "array", headers: []any{"secret"}, want: notObject},
		{name: "number", headers: 1.0, want: notObject},
		{name: "boolean", headers: false, want: notObject},
		{name: "inline space", headers: map[string]any{"x a": "secret"}, want: `headers: invalid header name "x"...`},
		{name: "inline empty", headers: map[string]any{"": "secret"}, want: `headers: invalid header name ""`},
		{name: "inline newline", headers: map[string]any{"x\na": "secret"}, want: `headers: invalid header name "x"...`},
		{name: "inline line as name", headers: map[string]any{"Authorization: Bearer secret": ""}, want: `headers: invalid header name "Authorization"...`},
		{name: "inline name, space", headers: map[string]any{"Authorization Bearer secret": "v"}, want: `headers: invalid header name "Authorization"...`},
		{name: "inline long name", headers: map[string]any{long + " secret": "v"}, want: `headers: invalid header name "` + long[:64] + `"...`},
		{name: "inline long name, not a string", headers: map[string]any{long + "secret": 1.0}, want: `headers: header "` + long[:64] + `"... must have a string value`},
		{name: "inline line as name, not a string", headers: map[string]any{"Authorization: Bearer secret": 1.0}, want: `headers: header "Authorization"... must have a string value`},
		{name: "JSON line as name", fileData: `{"Cookie: secret":"v"}`, want: `headers_file: invalid header name "Cookie"...`},
		{name: "JSON line as name, null", fileData: `{"Cookie: secret":null}`, want: `headers_file parse: header "Cookie"... must have a string value, not null`},
		{name: "JSON line as name, not a string", fileData: `{"Cookie: secret":["secret"]}`, want: `headers_file parse: header "Cookie"... must have a string value`},
		{name: "inline value LF", headers: map[string]any{"X-A": "secret\nsecret"}, want: `headers: invalid header value for "X-A"`},
		{name: "inline value CR at the end", headers: map[string]any{"X-A": "secret\r"}, want: `headers: invalid header value for "X-A"`},
		{name: "inline value NUL", headers: map[string]any{"X-A": "secret\x00"}, want: `headers: invalid header value for "X-A"`},
		{name: "inline value DEL", headers: map[string]any{"X-A": "secret\x7f"}, want: `headers: invalid header value for "X-A"`},
		{name: "inline Host value", headers: map[string]any{"Host": "secret\n"}, want: `headers: invalid header value for "Host"`},
		{name: "Host with a space", headers: map[string]any{"Host": "a secret"}, want: `headers: invalid header value for "Host"`},
		{name: "Host with a slash", headers: map[string]any{"host": "a/secret"}, want: `headers: invalid header value for "host"`},
		{name: "Host that fails punycode", headers: map[string]any{"Host": "xn--secret-ż.com"}, want: `headers: invalid header value for "Host"`},
		{name: "JSON value", fileData: `{"X-A":"secret\u0001"}`, want: `headers_file: invalid header value for "X-A"`},
		{name: "line value", fileData: "X-A: secret\rsecret\n", want: `headers_file: invalid header value for "X-A"`},
		{name: "JSON", fileData: `{" x-a":"secret"}`, want: `headers_file: invalid header name ""...`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHTTPSession()
			// openOnce is the only writer of s.ready.
			ready := s.ready
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("the request must not be sent")
			}))
			defer server.Close()

			tool, args := "request", map[string]any{"url": server.URL, "headers": tc.headers, "timeoutMs": 1000.0}
			if tc.fileData != "" {
				file := filepath.Join(t.TempDir(), "headers")
				if err := os.WriteFile(file, []byte(tc.fileData), 0600); err != nil {
					t.Fatal(err)
				}
				tool, args = "request_from_files", map[string]any{"url": server.URL, "headers_file": file, "timeoutMs": 1000.0}
			}
			if _, err := newMCP(s).call(context.Background(), tool, args); err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if listenerAddr(s) != "" || s.ready != ready {
				t.Fatal("the DBGp listener must not be opened")
			}
		})
	}
}

func TestGetStrMap_AbsentOrNullIsNoHeaders(t *testing.T) {
	for _, args := range []map[string]any{nil, {"headers": nil}} {
		if got, err := getStrMap(args, "headers"); err != nil || len(got) != 0 {
			t.Errorf("getStrMap(%v) = %v, %v; want no headers", args, got, err)
		}
	}
}

// A tab and non-ASCII bytes are valid in a header value.
func TestApplyHeaders_ValidValues(t *testing.T) {
	req, err := http.NewRequest("GET", "http://127.0.0.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyHeaders(req, map[string]string{"X-A": "a\tb ż", "X-B": ""}); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"ż.example", "example.com:8080", "[::1]:80", "bad_host", ""} {
		if err := applyHeaders(req, map[string]string{"Host": host}); err != nil {
			t.Errorf("Host %q: %v", host, err)
		}
	}
}

func TestParseHeadersFile_BOM(t *testing.T) {
	for _, data := range []string{"\ufeffX-A: v", "\ufeff{\"X-A\":\"v\"}"} {
		if got, err := parseHeadersFile([]byte(data)); err != nil || got["X-A"] != "v" {
			t.Errorf("parseHeadersFile(%q) = %v, %v", data, got, err)
		}
	}
}
