package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Size limits of the files of request_from_files, in bytes.
const (
	maxHeadersFile = 1 << 20
	maxBodyFile    = 100 << 20
)

// doAndWait fires a pre-built HTTP request in a goroutine, then waits for the
// Xdebug engine connection on the listener. With several sessions it also
// returns when a session pauses at a breakpoint after that connection (see
// acceptAttempt.ready). When no breakpoints are set, the script runs to
// completion, unless it stops. When breakpoints are set, the session pauses at
// script start with breakpoints applied — call run/step to drive, and
// stop/detach when done so the HTTP request can finish.
//
// When no session is established (no engine connected, or the handshake failed)
// the request and its body read are cancelled. Otherwise the request stays alive
// with no deadline until it finishes by itself.
func (s *session) doAndWait(callCtx context.Context, req *http.Request, timeout time.Duration) (string, error) {
	// Open the ephemeral listener before firing the request so the Xdebug
	// connection arrives at an open port. The port is closed when this call
	// returns, preventing stray browser requests from connecting.
	// If the port is busy (another debugger), acquireListener waits up to 10s.
	attempt, acceptResult, err := s.openOnce(callCtx, timeout, 10*time.Second)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	reqDone := make(chan requestResult, 1)
	go func() {
		defer cancel()
		fail := func(err error) {
			// A cancelled context means that we gave up: that is not news.
			if ctx.Err() == nil {
				log.Printf("request error: %v", err)
			}
			reqDone <- requestResult{err: err}
		}
		// No client timeout: the request legitimately blocks while paused at a breakpoint.
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fail(shownRequestError(err))
			return
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			fail(fmt.Errorf("read response body: %w", err))
			return
		}
		reqDone <- requestResult{status: resp.Status}
		log.Printf("request completed: %s %s -> %s", req.Method, shownURL(req.URL), resp.Status)
	}()

	err = s.waitForSession(callCtx, attempt, attempt.ready, acceptResult, reqDone, timeout, "no Xdebug connection within %s — is Xdebug enabled in the container? (check with container_status, enable with container_enable)")
	if err == nil {
		// A client error may have raced a handshake failure on the interrupt path.
		err = s.attemptError(attempt)
	}
	if err != nil {
		// With a session, the request goes on.
		if !errors.Is(err, errCancelled) || !s.leave(attempt, false) {
			cancel()
		}
		return "", err
	}

	// adopt() already auto-ran when there were no breakpoints; the script
	// ended, still runs, or is paused where it stopped. Otherwise the engine is
	// paused at the start of the script (state="started") with breakpoints
	// applied — return without detaching so the caller can drive: run /
	// step_* / eval / …
	c, state, output := s.outcome(attempt, false)
	if state == "running" {
		return s.waitText("request", c, state), nil
	}
	if state == "stopping" || state == "no session" {
		if note := c.unfinished(); note != "" {
			return withStdout("request fired; "+note, nil, output)
		}
		return withStdout("request fired; script ran to completion", nil, output)
	}
	return withStdout(s.waitText("request", c, state), nil, output)
}

// shownURL formats a URL for logs and errors. It keeps the scheme, host and
// path, and the names of the query parameters, but never the user info, a
// query value or the fragment, which can hold a secret.
func shownURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	shown := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	if u.Opaque != "" {
		// The opaque part is not split into host, path and query, so none of
		// it can be shown safely. The scheme alone still says what was asked.
		return shown.Scheme + ":"
	}
	seen := map[string]bool{}
	var names []string
	for _, pair := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, _, _ := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, url.QueryEscape(name))
	}
	shown.RawQuery = strings.Join(names, "&")
	return shown.String()
}

// shownRawURL is shownURL for a URL that is still text. Text that does not
// parse is not shown at all, because no part of it can be told apart from a
// secret in it.
func shownRawURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return shownURL(u)
}

// shownRequestError returns an error of http.Client.Do with the URL in it
// replaced by its shown form. The client puts the full URL in its errors, query
// values and all, and those errors reach both the log and the caller. The cause
// stays, so errors.Is keeps working.
func shownRequestError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	cause := urlErr.Err
	// The client quotes a Location header that does not parse. It has no error
	// type for this case, only the text.
	if strings.HasPrefix(cause.Error(), "failed to parse Location header") {
		cause = errors.New("the response has an invalid Location header")
	}
	return &url.Error{Op: urlErr.Op, URL: shownRawURL(urlErr.URL), Err: cause}
}

// requestBuildError returns the error for a request that could not be built.
// A URL that does not parse is not shown, and neither is the parse reason,
// which can quote part of the URL. Other build errors, such as a bad method,
// are returned as they are.
func requestBuildError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return errors.New("invalid URL")
	}
	return err
}

// requestErrorUnlessReady preserves a completed DBGp result after a late client
// error. A closed ready means adopt already finished; an accepted connection
// (acceptResult nil) means the handshake is still running and its result must
// win over the client error.
func (s *session) requestErrorUnlessReady(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, err error) error {
	select {
	case <-ready:
		return nil
	case aerr := <-acceptResult:
		if aerr == nil {
			return s.awaitHandshake(ctx, attempt, ready)
		}
	default:
	}
	if s.cancelPendingAccept(attempt, ready) {
		select {
		case <-ready:
			return nil
		default:
		}
		return s.awaitHandshake(ctx, attempt, ready)
	}
	return fmt.Errorf("request failed: %w", err)
}

// DoRequest fires an arbitrary HTTP request (method/headers/body) at the app,
// then waits for the resulting Xdebug engine connection and applies breakpoints
// (done in adopt). With no breakpoints, the script runs to completion, unless it
// stops. With breakpoints, the session pauses at script start until the caller
// drives it.
//
// Because the container has xdebug.start_with_request=yes, any request makes
// php-fpm dial the DBGp port. The request is sent in a goroutine — it blocks at
// the breakpoint and won't return until the session is resumed — while we wait
// on the listener in the foreground.
func (s *session) DoRequest(rawurl, method string, headers map[string]string, body string, timeout time.Duration) (string, error) {
	return s.doRequest(s.ctx, rawurl, method, headers, body, timeout)
}

// doRequest is DoRequest for the call of ctx.
func (s *session) doRequest(ctx context.Context, rawurl, method string, headers map[string]string, body string, timeout time.Duration) (string, error) {
	if rawurl == "" {
		return "", fmt.Errorf("url required")
	}
	if method == "" {
		method = "GET"
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	req, err := http.NewRequest(strings.ToUpper(method), rawurl, strings.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("request build: %w", requestBuildError(err))
	}
	if err := applyHeaders(req, headers); err != nil {
		return "", fmt.Errorf("headers: %w", err)
	}

	return s.doAndWait(ctx, req, timeout)
}

// applyHeaders sets h on req. A name that is not a token is an error, and so is
// a value with a control byte other than a tab: net/http refuses it only after
// the listener has opened. Two names that differ only in case target the same
// header, so they are an error too. The errors name the headers but never their
// values, which can be secrets.
func applyHeaders(req *http.Request, h map[string]string) error {
	// Sorted, so that the error is the same on every run.
	seen := make(map[string]string, len(h))
	for _, k := range slices.Sorted(maps.Keys(h)) {
		if !validHeaderName(k) {
			return fmt.Errorf("invalid header name %s", shownHeaderName(k))
		}
		key := strings.ToLower(k)
		if other, ok := seen[key]; ok {
			return fmt.Errorf("duplicate header names %s and %s differ only in case", shownHeaderName(other), shownHeaderName(k))
		}
		seen[key] = k
		if !validHeaderValue(h[k]) || key == "host" && !validHost(h[k]) {
			return fmt.Errorf("invalid header value for %s", shownHeaderName(k))
		}
		if key == "host" {
			req.Host = h[k]
		} else {
			req.Header.Set(k, h[k])
		}
	}
	return nil
}

// DoRequestFromFiles is like DoRequest but reads headers and body from files on
// disk. Use files to keep sensitive header values (tokens, cookies) out of tool arguments.
//
// headers_file accepts a JSON object with string values (one line or multiple
// lines), or HTTP-style "Name: Value" lines. The line format ignores blank lines
// and lines that start with #. Header names must use RFC 7230 token characters.
// Host sets the request Host, regardless of case. Names that differ only in case
// are an error; for a repeat of the same spelling, the last value wins.
// body_file contains raw request body bytes.
// Each file must be a regular file, and no larger than its limit.
func (s *session) DoRequestFromFiles(rawurl, method, headersFile, bodyFile string, timeout time.Duration) (string, error) {
	return s.doRequestFromFiles(s.ctx, rawurl, method, headersFile, bodyFile, timeout)
}

// doRequestFromFiles is DoRequestFromFiles for the call of ctx.
func (s *session) doRequestFromFiles(ctx context.Context, rawurl, method, headersFile, bodyFile string, timeout time.Duration) (string, error) {
	if rawurl == "" {
		return "", fmt.Errorf("url required")
	}
	if method == "" {
		method = "GET"
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	var bodyReader io.Reader = strings.NewReader("")
	if bodyFile != "" {
		data, err := readRegularFile(bodyFile, maxBodyFile)
		if err != nil {
			return "", fmt.Errorf("body_file: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(strings.ToUpper(method), rawurl, bodyReader)
	if err != nil {
		return "", fmt.Errorf("request build: %w", requestBuildError(err))
	}

	if headersFile != "" {
		data, err := readRegularFile(headersFile, maxHeadersFile)
		if err != nil {
			return "", fmt.Errorf("headers_file: %w", err)
		}
		headers, err := parseHeadersFile(data)
		if err != nil {
			return "", fmt.Errorf("headers_file parse: %w", err)
		}
		if err := applyHeaders(req, headers); err != nil {
			return "", fmt.Errorf("headers_file: %w", err)
		}
	}

	return s.doAndWait(ctx, req, timeout)
}

// readRegularFile reads a regular file, or a symlink to one, of at most limit
// bytes. O_NONBLOCK keeps the open of a FIFO without a writer from blocking. The
// type check is on the open file, so the path cannot change in between.
func readRegularFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // the file is only read
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	tooLarge := fmt.Errorf("larger than the limit of %d bytes", limit)
	if info.Size() > limit {
		return nil, tooLarge
	}
	// The file can grow, and some file systems report a wrong size.
	buf := bytes.NewBuffer(make([]byte, 0, info.Size()+bytes.MinRead))
	if _, err := buf.ReadFrom(io.LimitReader(f, limit+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > limit {
		return nil, tooLarge
	}
	return buf.Bytes(), nil
}

// parseHeadersFile parses a JSON object with string values or HTTP-style
// "Name: Value" lines. The line format ignores blank lines and lines that start with #.
// Its errors never quote the file text, which can hold a secret.
func parseHeadersFile(data []byte) (map[string]string, error) {
	m := map[string]string{}
	data = bytes.TrimPrefix(data, []byte("\ufeff")) // some editors write a BOM
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		var values map[string]json.RawMessage
		if err := json.Unmarshal(data, &values); err != nil {
			// The message of a json error can quote the file.
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) {
				return nil, fmt.Errorf("invalid JSON at byte %d", syntax.Offset)
			}
			return nil, errors.New("invalid JSON")
		}
		for _, name := range slices.Sorted(maps.Keys(values)) {
			// JSON null silently becomes an empty string, so inspect the raw value.
			if bytes.Equal(bytes.TrimSpace(values[name]), []byte("null")) {
				return nil, fmt.Errorf("header %s must have a string value, not null", shownHeaderName(name))
			}
			var value string
			if json.Unmarshal(values[name], &value) != nil {
				return nil, fmt.Errorf("header %s must have a string value", shownHeaderName(name))
			}
			m[name] = value
		}
		return m, nil
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.Index(line, ":")
		if idx < 0 {
			return nil, fmt.Errorf("invalid header line %d: want \"Name: Value\"", i+1)
		}
		name := strings.TrimSpace(line[:idx])
		if !validHeaderName(name) {
			return nil, fmt.Errorf("invalid header name on line %d", i+1)
		}
		m[name] = strings.TrimSpace(line[idx+1:])
	}
	return m, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isTokenByte(name[i]) {
			return false
		}
	}
	return true
}

func isTokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// validHeaderValue reports whether net/http accepts v as a header value.
func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

// validHost reports whether net/http sends v as the Host. It sends an empty Host
// for some invalid values and fails for others, so ask it: Write uses no network.
func validHost(v string) bool {
	var b bytes.Buffer
	r := &http.Request{URL: &url.URL{Scheme: "http", Host: "h"}, Host: v}
	return r.Write(&b) == nil && !strings.Contains(b.String(), "\r\nHost: \r\n")
}

// shownHeaderName quotes a header name for an error text. The name can hold a
// secret, for example a whole "Name: Value" line, so it is cut at the first
// byte that no header name has, and after 64 bytes. "..." marks a cut.
func shownHeaderName(name string) string {
	const maxBytes = 64
	n := 0
	for n < len(name) && n < maxBytes && isTokenByte(name[n]) {
		n++
	}
	if n < len(name) {
		return strconv.Quote(name[:n]) + "..."
	}
	return strconv.Quote(name)
}
