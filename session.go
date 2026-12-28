package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxPacketLen = 64 << 20 // 64 MiB

// maxLengthLine is the longest DBGp length prefix, in bytes, without the NUL.
// A 64 MiB packet needs 8 digits; 20 leaves room for leading zeros and still
// stops a client that never sends NUL.
const maxLengthLine = 20

// maxInitLen limits how much is read from a rejected connection. An <init>
// packet of Xdebug is a few hundred bytes.
const maxInitLen = 64 << 10

// rejectTimeout is how long a rejected connection gets to send its <init>.
const rejectTimeout = time.Second

// maxSkippedPackets limits how many non-matching packets are dropped while one
// command waits for its reply, before that command fails.
const maxSkippedPackets = 1000

var errSkippedLimit = fmt.Errorf("after %d other packets", maxSkippedPackets)

// defaultMaxDepth is the session-wide Xdebug max_depth that adopt sets.
const defaultMaxDepth = 3

// maxPropertyOutput is the maximum size in bytes of a property_get result
// before xdbg cuts it.
const maxPropertyOutput = 65536

// handshakeTimeout bounds the DBGp handshake (the <init> packet plus the
// feature/breakpoint round trips) after Xdebug has connected. It is a variable
// so tests can shorten it.
var handshakeTimeout = 10 * time.Second

// handshakeGrace is added to the caller-side wait for a connected engine, so
// adopt's own handshakeTimeout deadline always fires first and reports the
// failure instead of the caller racing it.
var handshakeGrace = 2 * time.Second

// commandExitGrace is how long RunCommand and DoRequest keep watching for a
// DBGp connection after the container command or the HTTP request ends. It
// honours an engine that connects just before that end without waiting for the
// full timeout.
const commandExitGrace = 500 * time.Millisecond

// commandWaitDelay is how long RunCommand waits for the output pipe after the
// command exits or is killed, so a child that keeps the pipe open cannot block
// the reply. It is a variable so tests can shorten it.
var commandWaitDelay = time.Second

// maxCommandOutput is the maximum size in bytes of the run_command output.
const maxCommandOutput = maxPropertyOutput

// commandOutput collects the output of a command and keeps only its last
// maxCommandOutput bytes. It is safe to read while the command still writes.
type commandOutput struct {
	mu      sync.Mutex
	buf     []byte
	dropped bool
}

func (o *commandOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf = append(o.buf, p...)
	if n := len(o.buf) - maxCommandOutput; n > 0 {
		o.buf = append(o.buf[:0], o.buf[n:]...)
		o.dropped = true
	}
	return len(p), nil
}

func (o *commandOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := strings.TrimSpace(string(o.buf))
	if o.dropped {
		return "(truncated: earlier output dropped) " + strings.ToValidUTF8(out, "")
	}
	return out
}

// maxStdout is how much unread script output is kept for one connection.
const maxStdout = 64 << 10

// maxCookieLine is how much of one Set-Cookie line is kept to find its
// attributes. The rest of a longer line is hidden.
const maxCookieLine = 4096

const cookieHeader = "set-cookie:"

// cookieAttributes are the attributes that stay visible in a masked line.
var cookieAttributes = []string{"domain", "expires", "httponly", "max-age", "partitioned", "path", "priority", "samesite", "secure"}

// The states of a cookieMask.
const (
	maskText   = iota // in text that is shown, where a cookie line can begin
	maskCookie        // after "Set-Cookie:": the rest of the line is held
	maskHidden        // inside a line that is dropped
	maskFold          // after a cookie line: an indented line continues it
)

// cookieMask hides the cookie values in the output (php-fpm sends the response
// headers as output). It reads the output as a stream, so a line can arrive in
// any number of pieces. "Set-Cookie:" anywhere in a line makes the rest of it,
// up to LF, a cookie line. It protects against accidental exposure, not
// against a hostile script.
type cookieMask struct {
	state   int
	matched int    // bytes of cookieHeader seen, in maskText
	held    []byte // the cookie line after cookieHeader, in maskCookie
	folded  bool   // the current run of continuation lines has its marker
}

// filter returns what may be shown of p.
func (m *cookieMask) filter(p []byte) []byte {
	out := make([]byte, 0, len(p))
	for _, c := range p {
		if m.state == maskFold {
			m.state, m.matched = maskText, 0
			if c == ' ' || c == '\t' {
				m.state = maskHidden
				// One marker for the run, so that no line vanishes silently.
				if !m.folded {
					out = append(out, "<hidden>\n"...)
				}
				m.folded = true
			} else {
				m.folded = false
			}
		}
		switch m.state {
		case maskHidden:
			if c == '\n' {
				m.state = maskFold
			}
		case maskCookie:
			if c == '\n' {
				out = append(append(out, m.release()...), c)
				m.state = maskFold
			} else if len(m.held) < maxCookieLine {
				m.held = append(m.held, c)
			}
		default:
			out = append(out, c)
			// The first byte of cookieHeader occurs in it only once, so after
			// a mismatch a match can start only at this byte.
			if unicode.ToLower(rune(c)) != rune(cookieHeader[m.matched]) {
				m.matched = 0
			}
			if unicode.ToLower(rune(c)) == rune(cookieHeader[m.matched]) {
				if m.matched++; m.matched == len(cookieHeader) {
					m.state = maskCookie
				}
			}
		}
	}
	return out
}

// cut releases an unfinished cookie line and hides the rest of it.
func (m *cookieMask) cut() string {
	if len(m.held) == 0 {
		return ""
	}
	m.state = maskHidden
	return m.release()
}

// release returns the held cookie line with its value hidden. It keeps the
// cookie name and the known attributes. Text after a CR is hidden.
func (m *cookieMask) release() string {
	if len(m.held) == 0 {
		return ""
	}
	line, _, _ := strings.Cut(string(m.held), "\r")
	m.held = nil
	space := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	name, value, ok := strings.Cut(line[len(space):], "=")
	// A second cookie header in the line can follow a cookie without a name.
	if !ok || strings.Contains(name, ";") || hasCookieHeader(name) {
		return space + "<hidden>"
	}
	out := space + name + "=<hidden>"
	// A quoted value can contain ";", so nothing after it is safe to show.
	if strings.HasPrefix(strings.TrimSpace(value), `"`) {
		return out
	}
	for _, attr := range strings.Split(value, ";")[1:] {
		// A second cookie header ends the line: its value must not pass as
		// part of an attribute.
		if hasCookieHeader(attr) {
			break
		}
		key, _, _ := strings.Cut(attr, "=")
		if slices.Contains(cookieAttributes, strings.ToLower(strings.TrimSpace(key))) {
			out += ";" + attr
		}
	}
	return out
}

func hasCookieHeader(s string) bool {
	return strings.Contains(strings.ToLower(s), cookieHeader)
}

// stdoutBuffer holds the script output of one engine connection that no result
// has shown yet, with cookie values already masked. It keeps the text of the
// first maxStdout bytes of output. The reader goroutine writes it, so mu is a leaf that is never
// held while waiting. collect, size and take work on a nil buffer, which means
// that output is not captured.
type stdoutBuffer struct {
	mu      sync.Mutex
	mask    cookieMask
	data    []byte
	total   int // bytes of output received
	dropped int // bytes of output over maxStdout
}

// collect stores the output of packet and reports true when root and the packet
// say that it is a stdout stream.
func (b *stdoutBuffer) collect(root, packet string) bool {
	if b == nil || root != "stream" {
		return false
	}
	var st xStream
	if err := unmarshal(packet, &st); err != nil || st.Type != "stdout" {
		return false
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(st.Value))
	if err != nil {
		log.Printf("stdout packet: %v", err)
		return false
	}
	b.write(data)
	return true
}

func (b *stdoutBuffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// The cap counts the received bytes, so shown plus dropped is the total.
	keep := 0
	if b.dropped == 0 {
		keep = min(len(p), maxStdout-b.total)
	}
	b.data = append(b.data, b.mask.filter(p[:keep])...)
	if keep < len(p) {
		if b.dropped == 0 {
			b.data = append(b.data, b.mask.cut()...)
		}
		b.mask.filter(p[keep:]) // dropped, but the line state goes on
	}
	b.total += len(p)
	b.dropped += len(p) - keep
}

func (b *stdoutBuffer) size() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

// incompleteRune returns where an unfinished UTF-8 sequence at the end of p
// starts, or len(p).
func incompleteRune(p []byte) int {
	for i := len(p) - 1; i >= 0 && i >= len(p)-utf8.UTFMax; i-- {
		if utf8.RuneStart(p[i]) {
			if !utf8.FullRune(p[i:]) {
				return i
			}
			break
		}
	}
	return len(p)
}

// take empties the buffer and returns it as a result block, or "" when there is
// no output. The output is data of the debugged application: each of its lines
// starts with "| ", so it cannot pass for a line of xdbg. The size in the header
// counts the real bytes.
func (b *stdoutBuffer) take() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	// An unfinished cookie line is shown now; the rest of it is hidden.
	// After a drop it belongs to the dropped part.
	if line := b.mask.cut(); b.dropped == 0 {
		b.data = append(b.data, line...)
	}
	data, total, dropped := b.data, b.total, b.dropped
	b.data, b.dropped = nil, 0
	// A character can be split over two writes: its start waits for the next
	// take. At the cap, its start is dropped with the rest.
	end := incompleteRune(data)
	if dropped == 0 {
		b.data = slices.Clone(data[end:])
		total -= len(b.data)
	} else {
		dropped += len(data) - end
	}
	data = data[:end]
	b.total = len(b.data)
	b.mu.Unlock()
	if total == 0 {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- stdout (%d bytes) ---\n", total)
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		fmt.Fprintf(&out, "[%d bytes of binary output]\n", total)
	} else {
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		text = strings.Map(outputRune, strings.ReplaceAll(text, "\r", "\n"))
		if text != "" {
			for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
				out.WriteString("| " + line + "\n")
			}
		}
		if dropped > 0 {
			fmt.Fprintf(&out, "[... %d bytes dropped ...]\n", dropped)
		}
	}
	out.WriteString("--- end of stdout ---")
	return out.String()
}

// withStdout adds the output block to a result, or to its error so that the
// output of a failed command is not lost.
func withStdout(out string, err error, block string) (string, error) {
	switch {
	case block == "":
		return out, err
	case err != nil:
		return out, fmt.Errorf("%w\n%s", err, block)
	}
	return out + "\n" + block, nil
}

// commandExitError marks an error that already reports how the command ended,
// with its output.
type commandExitError struct{ error }

func (e commandExitError) Unwrap() error { return e.error }

// requestResult is how the triggering HTTP request ended: err is the client or
// body read error, or nil after the whole response with status was read.
type requestResult struct {
	status string
	err    error
}

// commandResult is the outcome of the container command started by RunCommand.
type commandResult struct {
	out string
	err error
}

type bp struct {
	file      string // container path
	line      int
	condition string // PHP expression, raw (not base64); "" = none
	kind      string // "" = line or conditional; "exception"; "call" or "return" for function breakpoints
	exception string // exception class or PHP error name, for kind "exception"
	function  string // function or method name, for kind "call" or "return"
	class     string // class name for a method, optional, for kind "call" or "return"
	hitValue  int    // 0 = no hit filter
	hitCond   string // ">=", "==", "%"; set when hitValue > 0
	temporary bool   // one-shot breakpoint (breakpoint_set -r 1)
	id        string // assigned by the engine on apply
	qid       string // stable local handle
	err       string // why the last apply failed
}

// setArgs returns the breakpoint_set arguments (without -i) for b.
func (b bp) setArgs() string {
	if b.kind == "exception" {
		parts := []string{"-t", "exception", "-x", quoteArg(b.exception)}
		if b.hitValue > 0 {
			parts = append(parts, "-h", strconv.Itoa(b.hitValue), "-o", b.hitCond)
		}
		return strings.Join(parts, " ")
	}
	if b.kind == "call" || b.kind == "return" {
		parts := []string{"-t", b.kind}
		if b.class != "" {
			parts = append(parts, "-a", quoteArg(b.class))
		}
		parts = append(parts, "-m", quoteArg(b.function))
		if b.hitValue > 0 {
			parts = append(parts, "-h", strconv.Itoa(b.hitValue), "-o", b.hitCond)
		}
		return strings.Join(parts, " ")
	}
	parts := []string{"-t"}
	if b.condition != "" {
		parts = append(parts, "conditional")
	} else {
		parts = append(parts, "line")
	}
	parts = append(parts, "-f", quoteArg(fileURI(b.file)), "-n", strconv.Itoa(b.line))
	if b.hitValue > 0 {
		parts = append(parts, "-h", strconv.Itoa(b.hitValue), "-o", b.hitCond)
	}
	if b.temporary {
		parts = append(parts, "-r", "1")
	}
	if b.condition != "" {
		parts = append(parts, "--", base64.StdEncoding.EncodeToString([]byte(b.condition)))
	}
	return strings.Join(parts, " ")
}

// describe renders the breakpoint location and filters with host paths.
func (b bp) describe(toHost func(string) string) string {
	var s string
	switch b.kind {
	case "exception":
		s = "exception " + b.exception
	case "call", "return":
		s = b.kind + " " + b.function
		if b.class != "" {
			s = b.kind + " " + b.class + "::" + b.function
		}
	default:
		s = fmt.Sprintf("%s:%d", toHost(b.file), b.line)
		if b.condition != "" {
			s += " if " + b.condition
		}
	}
	if b.hitValue > 0 {
		s += fmt.Sprintf(" hit%s%d", b.hitCond, b.hitValue)
	}
	return s
}

// acceptAttempt identifies one listener goroutine so a late Accept cannot be
// adopted after its caller has already returned an error or started a new
// request. Guarded by session.mu.
type acceptAttempt struct {
	ln        net.Listener // the listener of this attempt
	cancelled bool
	reported  bool
	stdout    *stdoutBuffer // output of the adopted connection
}

// readResult is one packet (or failure) delivered by the reader goroutine to a
// waiting command.
type readResult struct {
	xml string
	err error
}

// waiter is one in-flight DBGp command: the reader delivers its reply (or a
// failure) on ch, and done is closed by the command when it stops waiting so
// the reader never blocks on a channel nobody reads.
type waiter struct {
	ch      chan readResult
	done    chan struct{}
	skipped int // packets for no command, read while this one waited; guarded by rmu
	// continuation marks run and step_*: the script runs until the reply.
	continuation bool
}

func isContinuation(name string) bool {
	return name == "run" || strings.HasPrefix(name, "step_")
}

// The errors of a command that needs a paused engine while a continuation
// command has no reply: it is pending (state=running) or it failed
// (state=unknown).
var (
	errScriptRunning = errors.New("the script is running; wait for the pending call, or use stop or detach")
	errStateUnknown  = errors.New("state=unknown, the script may be running or paused; check status, and if it stays unknown, use stop or detach to end the session")
)

func isRefusal(err error) bool {
	return errors.Is(err, errScriptRunning) || errors.Is(err, errStateUnknown)
}

// seqGate is a writer-preferring read/write lock that can turn its callers
// away: while a refusal is set, LockPaused and RLockPaused return it, also to
// callers that already wait. So no command waits behind a running script.
type seqGate struct {
	mu             sync.Mutex
	changed        sync.Cond
	readers        int
	writer         bool
	writersWaiting int
	refusal        error
}

func (g *seqGate) acquire(write, refusable bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if write {
		g.writersWaiting++
		defer func() {
			g.writersWaiting--
			g.changed.Broadcast() // readers wait for this writer
		}()
	}
	for {
		switch {
		case refusable && g.refusal != nil:
			return g.refusal
		case write && !g.writer && g.readers == 0:
			g.writer = true
			return nil
		case !write && !g.writer && g.writersWaiting == 0:
			g.readers++
			return nil
		}
		g.changed.Wait()
	}
}

// LockPaused takes the write lock for commands that need a paused engine.
func (g *seqGate) LockPaused() error { return g.acquire(true, true) }

// RLockPaused takes a read lock for a command that needs a paused engine.
func (g *seqGate) RLockPaused() error { return g.acquire(false, true) }

func (g *seqGate) Unlock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writer = false
	g.changed.Broadcast()
}

func (g *seqGate) RUnlock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readers--
	g.changed.Broadcast()
}

// refuse sets or clears (nil) the refusal and wakes the waiting callers.
func (g *seqGate) refuse(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refusal = err
	g.changed.Broadcast()
}

type session struct {
	mu          sync.Mutex
	conn        net.Conn
	r           *bufio.Reader
	tx          int
	state       string // "no session" | "started" | "break" | "stopping"; read it with stateLocked
	file        string // current location, host path
	line        int
	excClass    string // exception class or PHP error from the last break, "" otherwise
	excCode     string // DBGp error code of the exception or PHP error, if any
	excMsg      string // exception or PHP error message
	shutdown    bool   // stopped on "Fatal error"; stack and context are unavailable
	pending     []bp
	nextQID     int     // never reset when breakpoints are removed or cleared
	watches     []watch // persists across sessions, like pending
	nextWatchID int     // last id given; the first watch gets 1
	// captureStdout asks the engine for a copy of the script output. stdout is
	// the buffer of the current connection: each adopt makes a new one, and it
	// stays after the connection ends, until the next adopt.
	captureStdout bool
	stdout        *stdoutBuffer
	ready         chan struct{} // closed on each adopt; lets ListenWait/DoRequest await a connection
	adoptErr      error         // why the last adopt failed (nil on success); read by the waiters after ready closes
	asyncBreak    bool          // engine supports `break` while running (supports_async); optimistic by default

	// Concurrency: seqMu is a read lock for single commands and a write lock for
	// a multi-command sequence such as a temporary feature_set, so no other
	// command runs while the depth is changed. It refuses its callers while a
	// continuation command has no reply. wmu serializes the actual conn.Write of every
	// command (and nothing else). Reading is owned by one reader goroutine per
	// connection, which routes each <response> to its waiter by transaction_id.
	// rmu guards the reader bookkeeping below. The command's conn and tx are
	// read/written under mu so adopt (which holds mu for the whole handshake) is
	// race-free. Lock order: mu, then rmu; seqGate.mu is a leaf.
	seqMu      seqGate
	wmu        sync.Mutex
	rmu        sync.Mutex
	readerConn net.Conn        // the connection the current reader serves; nil when no reader runs
	waiters    map[int]*waiter // transaction_id -> waiting command
	// contTx is the continuation command of readerConn that has no reply yet, 0
	// if none. The state is "running" while its waiter is registered, and
	// "unknown" after the command failed without its reply (skipped-packet
	// limit or malformed packet).
	contTx int

	// acceptedConn is the freshly accepted engine connection between Accept and
	// adopt taking it over. A caller cancellation closes it so a late adopt
	// cannot leave an orphan session. Guarded by mu.
	acceptedConn  net.Conn
	acceptAttempt *acceptAttempt

	dbgAddr string       // "host:port" where Xdebug connects (e.g. "0.0.0.0:9003")
	ln      net.Listener // non-nil only while the ephemeral listener is open

	// Configured roots must be absolute (mcpSession resolves or rejects them),
	// or path.Join builds a relative breakpoint file URI (#78).
	localRoot  string
	dockerRoot string // empty: no path translation

	enableCmd  string // shell command to enable Xdebug in the container
	disableCmd string
	statusCmd  string
	projectDir string // working directory for the above commands

	containerExec string // prefix for running commands in the container, e.g. "docker compose exec -T php-sub-api"

	// Rejected extra connections, for the whole process. They have their own
	// lock because adopt holds mu for the whole handshake. Lock order: mu, rejMu.
	rejMu        sync.Mutex
	rejected     int
	lastRejected string // time, fileuri, appid and idekey of the last one
}

func newSession(localRoot, dockerRoot string) *session {
	localRoot = path.Clean(localRoot)
	if dockerRoot != "" {
		dockerRoot = path.Clean(dockerRoot)
	}
	s := &session{
		state:      "no session",
		ready:      make(chan struct{}),
		asyncBreak: true, // assume the engine can break while running until it says otherwise
		localRoot:  localRoot,
		dockerRoot: dockerRoot,
	}
	s.seqMu.changed.L = &s.seqMu.mu
	return s
}

// openOnce opens the DBGp port and adopts exactly one Xdebug connection, the
// first one. The port stays open until that adopt() returns, or until the accept
// deadline expires without a connection. Every further connection in this window is rejected (see
// rejectConn), so it does not hang in the listen backlog and does not stay
// unnoticed. The close also covers the timeout/closeLn cases, so browser/curl
// requests can never accidentally connect to a debug session that is no longer
// active.
//
// It returns the attempt, which identifies this caller's listener, and
// acceptResult, which receives the listener's Accept error: nil once
// a connection was accepted (before the DBGp handshake starts), or a non-nil
// error when the accept deadline expired or the listener was closed. Waiters
// use it to tell "no engine connected" from "engine connected but the handshake
// is still running".
//
// If the port is already in use, acquireListener waits up to portWait for it to
// become free. This lets multiple MCP instances coexist — one debugs while the
// other waits for its turn.
func (s *session) openOnce(timeout, portWait time.Duration) (*acceptAttempt, <-chan error, error) {
	ln, err := s.acquireListener(portWait)
	if err != nil {
		return nil, nil, err
	}
	attempt := &acceptAttempt{ln: ln}
	s.mu.Lock()
	s.ln = ln
	s.acceptAttempt = attempt
	s.mu.Unlock()
	log.Printf("DBGp listener open %s (local=%s docker=%s)", s.dbgAddr, s.localRoot, s.dockerRoot)

	acceptResult := make(chan error, 1)
	recoverAccept := func() {
		if r := recover(); r != nil {
			log.Printf("DBGp accept goroutine panic: %v", r)
			select {
			case acceptResult <- fmt.Errorf("DBGp accept goroutine panic: %v", r):
			default:
			}
		}
	}
	go func() {
		var adopted chan struct{} // closed when the first connection is done
		defer func() {
			ln.Close()
			// The attempt must stay current until adopt has taken the connection.
			if adopted != nil {
				<-adopted
			}
			s.mu.Lock()
			if s.ln == ln {
				s.ln = nil
			}
			if s.acceptAttempt == attempt {
				s.acceptAttempt = nil
			}
			s.mu.Unlock()
			log.Printf("DBGp listener closed")
		}()
		defer recoverAccept()
		ln.(*net.TCPListener).SetDeadline(time.Now().Add(timeout))
		for {
			conn, err := ln.Accept()
			if err != nil {
				if adopted == nil {
					acceptResult <- err // timeout or closeLn() called
				}
				return
			}
			if adopted != nil {
				go s.rejectConn(conn)
				continue
			}
			// The deadline bounds only the wait for a connection. From now on the
			// listener closes when adopt returns or the caller calls closeLn.
			ln.(*net.TCPListener).SetDeadline(time.Time{}) //nolint:errcheck // fails only on a closed listener
			done := make(chan struct{})
			adopted = done
			go func() {
				defer close(done)
				defer recoverAccept()
				s.acceptConnection(attempt, conn, ln, acceptResult)
			}()
		}
	}()
	return attempt, acceptResult, nil
}

// acceptConnection publishes the first connection returned by Accept, reports
// the successful accept, and adopts it unless its caller cancelled in between.
// Then it closes the listener.
func (s *session) acceptConnection(attempt *acceptAttempt, conn net.Conn, ln net.Listener, acceptResult chan<- error) {
	defer ln.Close() //nolint:errcheck // listener is also closed by the accept goroutine
	s.mu.Lock()
	if attempt.cancelled || s.acceptAttempt != attempt {
		conn.Close() //nolint:errcheck // best-effort cleanup of a late connection
		s.mu.Unlock()
		return
	}
	s.acceptedConn = conn
	attempt.reported = true
	// This channel is buffered, so publishing the connection and making the
	// successful accept observable remain one atomic step under mu.
	acceptResult <- nil
	s.mu.Unlock()
	s.adoptAccepted(attempt, conn)
}

// rejectConn turns away an extra engine connection: it reads <init> to say in
// the log and in status who it was, and closes the connection, so that the
// script runs on without a debugger.
func (s *session) rejectConn(c net.Conn) {
	defer c.Close() //nolint:errcheck // nothing to lose on a rejected connection
	defer func() {
		if r := recover(); r != nil {
			log.Printf("DBGp reject goroutine panic: %v", r)
		}
	}()
	c.SetReadDeadline(time.Now().Add(rejectTimeout)) //nolint:errcheck // fails only on a closed connection
	fileuri, appid, idekey := "?", "", ""
	var ir struct {
		XMLName xml.Name
		Fileuri string `xml:"fileuri,attr"`
		Appid   string `xml:"appid,attr"`
		Idekey  string `xml:"idekey,attr"`
	}
	// The LimitReader also bounds a length line without its NUL.
	packet, err := readPacketMax(bufio.NewReader(io.LimitReader(c, maxInitLen)), maxInitLen)
	if err == nil {
		err = unmarshal(packet, &ir)
	}
	if err == nil && ir.XMLName.Local != "init" {
		err = fmt.Errorf("unexpected DBGp packet <%s>", ir.XMLName.Local)
	}
	var unreadable string
	if err != nil {
		unreadable = " init unreadable: " + cleanClientText(err.Error(), 200)
	} else {
		if ir.Fileuri != "" {
			fileuri = cleanClientText(ir.Fileuri, 256)
		}
		appid = cleanClientText(ir.Appid, 64)
		idekey = cleanClientText(ir.Idekey, 64)
	}
	who := fmt.Sprintf("%s appid=%s idekey=%s", fileuri, appid, idekey)
	s.rejMu.Lock()
	s.rejected++
	s.lastRejected = time.Now().Format("15:04:05") + " " + who
	s.rejMu.Unlock()
	// The deferred close comes last: whoever sees it also sees the count.
	log.Printf("DBGp: rejected extra connection from %s (limit 1): fileuri=%s%s", c.RemoteAddr(), who, unreadable)
}

// cleanClientText makes text of an unknown client safe for one log or status
// line: it drops control and other non-printing characters and cuts the rest at
// maxBytes.
func cleanClientText(text string, maxBytes int) string {
	return truncateBytes(strings.Map(printableRune, text), maxBytes)
}

// outputRune is the strings.Map filter of the script output. It keeps the text
// readable: line breaks, tabs, all spaces and the zero width joiners stay.
// Other non-printing characters, such as bidi controls, are dropped.
func outputRune(r rune) rune {
	switch {
	case r == '\n' || r == '\t' || r == '\u200c' || r == '\u200d' || unicode.Is(unicode.Zs, r):
		return r
	case r == '\u2028' || r == '\u2029':
		return '\n'
	}
	return printableRune(r)
}

// printableRune is a strings.Map filter that drops control and other
// non-printing characters.
func printableRune(r rune) rune {
	if !unicode.IsPrint(r) {
		return -1
	}
	return r
}

// acquireListener tries to open the DBGp port. If our own listener is already
// open, it tells the caller to finish/stop the existing session. If another
// process holds the port, it polls every 200ms for up to portWait, then reports
// who is holding it (via lsof when available).
func (s *session) acquireListener(portWait time.Duration) (net.Listener, error) {
	s.mu.Lock()
	if s.ln != nil || s.conn != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("debug session already active — call detach or stop first")
	}
	s.mu.Unlock()

	deadline := time.Now().Add(portWait)
	// A port of 0 asks the OS to pick a free port, so it can never conflict with
	// another process. Skip the conflict check then.
	_, port, portErr := net.SplitHostPort(s.dbgAddr)
	probe := portErr != nil || port != "0"
	for {
		// On macOS Go sets SO_REUSEADDR, so net.Listen succeeds even when
		// another process is listening on an overlapping address (specific vs
		// wildcard) — we'd open a "ghost" listener that never receives
		// connections. Check first so we detect the conflict and wait for the
		// port to actually be free. lsof is slow, so it runs only when the
		// cheap check finds something to confirm and name.
		if probe && mayBeHeld(s.dbgAddr) {
			holder, err := findHolder(s.dbgAddr, deadline)
			// A stalled lsof cannot clear the suspicion, so the port stays busy.
			if holder != "" || err != nil {
				if time.Now().After(deadline) {
					return nil, busyError(s.dbgAddr, holder)
				}
				time.Sleep(200 * time.Millisecond)
				continue
			}
		}
		ln, err := net.Listen("tcp", s.dbgAddr)
		if err == nil {
			return ln, nil
		}
		if !isAddrInUse(err) {
			return nil, fmt.Errorf("listen %s: %w", s.dbgAddr, err)
		}
		if time.Now().After(deadline) {
			holder, _ := findHolder(s.dbgAddr, deadline) //nolint:errcheck // the port is busy with or without a name
			return nil, busyError(s.dbgAddr, holder)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// busyError is the error for a port another process holds; holder may be "".
func busyError(addr, holder string) error {
	if holder != "" {
		return fmt.Errorf("xdebug port %s is busy (held by: %s) — another debugger is using it; wait for it to finish or stop that session", addr, holder)
	}
	return fmt.Errorf("xdebug port %s is busy — another debugger may be using it; wait for it to finish or stop that session", addr)
}

// mayBeHeld is the cheap check in front of lsof. It reports whether a socket may
// already listen on an address that conflicts with addr (see conflicts). It
// briefly listens on each such address: even with SO_REUSEADDR a second listen
// on exactly the same address fails, while connections in TIME_WAIT do not make
// it fail. It never connects, so a debugger holding the port sees nothing.
func mayBeHeld(addr string) bool {
	tcp, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return false // net.Listen reports the bad address
	}
	hosts := []string{"0.0.0.0", "::"}
	switch {
	case tcp.IP != nil && !tcp.IP.IsUnspecified():
		hosts = append(hosts, (&net.IPAddr{IP: tcp.IP, Zone: tcp.Zone}).String())
	default:
		// A wildcard listener conflicts with a holder on any local address.
		local, err := localHosts()
		if err != nil {
			return true
		}
		hosts = append(hosts, local...)
	}
	for _, host := range hosts {
		// tcp4 and tcp6 keep "0.0.0.0" and "::" apart; "tcp" would turn both
		// into one dual-stack socket.
		network := "tcp4"
		if strings.Contains(host, ":") {
			network = "tcp6"
		}
		ln, err := net.Listen(network, net.JoinHostPort(host, strconv.Itoa(tcp.Port)))
		if err == nil {
			ln.Close() //nolint:errcheck // probe listener, nothing to lose
			continue
		}
		// Only a taken address is a conflict. Other errors (permission, no such
		// address or family) are left for the real net.Listen to report.
		if isAddrInUse(err) {
			return true
		}
	}
	return false
}

// localHosts lists the addresses of all network interfaces, with the zone that
// binding a link-local IPv6 address needs.
func localHosts() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var hosts []string
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := net.IPAddr{IP: ipNet.IP}
			if ipNet.IP.To4() == nil && ipNet.IP.IsLinkLocalUnicast() {
				ip.Zone = iface.Name
			}
			hosts = append(hosts, ip.String())
		}
	}
	return hosts, nil
}

// isAddrInUse reports whether err is an "address already in use" listen error.
func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	return strings.Contains(err.Error(), "address already in use")
}

// conflicts reports whether a listener lsof names `name` would take the
// connection a listener on bindHost wants to receive. A holder on the same
// address and a holder on a wildcard address both take it; when xdbg binds a
// wildcard, every holder does. A name it cannot read conflicts, which keeps the
// port-only verdict the default --listen-addr 0.0.0.0 has always had.
func conflicts(bindHost, name string) bool {
	host, ok := lsofHost(name)
	if !ok {
		return true
	}
	if isWildcardHost(bindHost) || isWildcardHost(host) {
		return true
	}
	return canonicalAddr(host) == canonicalAddr(bindHost)
}

// canonicalAddr spells an IP literal one way, so equivalent addresses compare
// equal (`::1` and `0:0:0:0:0:0:0:1`, `::ffff:127.0.0.1` and `127.0.0.1`). A
// value it cannot parse comes back unchanged, and `*` is not an address.
func canonicalAddr(host string) string {
	if a, err := netip.ParseAddr(host); err == nil {
		return a.Unmap().String()
	}
	return host
}

// lsofHost reads the address out of lsof's NAME column, which -nP writes as
// `host:port` with an IPv6 host in brackets and a wildcard as `*`: `*:9003`,
// `127.0.0.1:9003`, `[::1]:9003`.
func lsofHost(name string) (string, bool) {
	if strings.HasPrefix(name, "[") {
		end := strings.Index(name, "]")
		if end < 0 {
			return "", false
		}
		return name[1:end], true
	}
	i := strings.LastIndex(name, ":")
	if i <= 0 {
		return "", false
	}
	return name[:i], true
}

// isWildcardHost reports whether host is the bind-anywhere address of either
// family, in Go's spelling (`0.0.0.0`, `::`) or lsof's (`*`).
func isWildcardHost(host string) bool {
	return host == "*" || host == "0.0.0.0" || host == "::"
}

// lsofTimeout bounds one lsof run.
const lsofTimeout = 5 * time.Second

// lsofGrace is the least time lsof gets to name a holder, even when portWait is
// (almost) used up. Tests shorten it.
var lsofGrace = 2 * time.Second

// lsofCommand builds the lsof process; tests replace it.
var lsofCommand = func(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "lsof", args...)
}

// findHolder runs portHolder with a time limit that keeps acquireListener from
// running more than lsofGrace past deadline.
func findHolder(addr string, deadline time.Time) (string, error) {
	limit := min(lsofTimeout, max(time.Until(deadline), lsofGrace))
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return portHolder(ctx, addr)
}

// portHolder uses lsof to identify the process listening on addr's port that
// would take the connection addr's listener wants, so binding a specific
// --listen-addr does not report a debugger on another address as busy. Returns a
// human-readable string (COMMAND PID USER), or "" when nothing conflicts or lsof
// is unavailable. The error is non-nil only when ctx ended before lsof did.
func portHolder(ctx context.Context, addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", nil
	}
	cmd := lsofCommand(ctx, "-nP", "-iTCP:"+port, "-sTCP:LISTEN")
	cmd.WaitDelay = 100 * time.Millisecond

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	// Wait in the background: an lsof stuck in the kernel (hung mount) cannot be
	// killed, and waiting for it here would block past the time limit.
	go func() {
		out, err := cmd.CombinedOutput()
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return "", ctx.Err()
		}
		return portHolderFromLsof(host, string(r.out)), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// portHolderFromLsof picks the holder in lsof's output that would take the
// connection a listener on bindHost wants, or "" when none does. lsof lists the
// holders of a port in its own order, so every line is read: the first one is not
// necessarily the one that matters. macOS writes the state into the NAME column
// (`127.0.0.1:9003 (LISTEN)`); Linux lsof does not.
func portHolderFromLsof(bindHost, out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, line := range lines[1:] { // skip header
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		name := fields[len(fields)-1]
		if name == "(LISTEN)" && len(fields) > 3 {
			name = fields[len(fields)-2]
		}
		if !conflicts(bindHost, name) {
			continue
		}
		return fmt.Sprintf("%s (pid=%s user=%s)", fields[0], fields[1], fields[2])
	}
	return ""
}

// closeLn closes the active listener immediately (e.g. on caller timeout).
func (s *session) closeLn() {
	s.mu.Lock()
	if s.ln != nil {
		s.ln.Close()
		s.ln = nil
	}
	s.mu.Unlock()
}

// cancelPendingAccept closes the listener and any accepted connection of the
// caller's attempt when a client error wins before Accept has been reported. The
// attempt flag also covers the gap between Accept returning and acceptConnection
// acquiring mu. Tool calls run concurrently, so it leaves the session state of a
// newer attempt alone. cancelPendingAccept returns true when a connection was
// already reported or the session became ready. In that case the caller must
// preserve the handshake result instead of replacing it with the client error.
func (s *session) cancelPendingAccept(attempt *acceptAttempt, ready <-chan struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-ready:
		return true
	default:
	}
	if attempt.reported {
		return true
	}
	attempt.cancelled = true
	if attempt.ln != nil {
		attempt.ln.Close() //nolint:errcheck // best-effort cancellation cleanup
		if s.ln == attempt.ln {
			s.ln = nil
		}
	}
	if s.acceptAttempt == attempt && s.acceptedConn != nil {
		s.acceptedConn.Close() //nolint:errcheck // best-effort cancellation cleanup
		s.acceptedConn = nil
	}
	return false
}

// adopt takes over a freshly accepted engine connection: reads <init>, sets
// features, applies pending breakpoints, and wakes any ListenWait/DoRequest.
func (s *session) adopt(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adoptLocked(conn)
}

// adoptAccepted adopts conn only while the attempt that accepted it remains
// active. Checking under mu makes cancellation and the start of adoption
// mutually exclusive.
func (s *session) adoptAccepted(attempt *acceptAttempt, conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if attempt.cancelled || s.acceptAttempt != attempt {
		if s.acceptedConn == conn {
			s.acceptedConn = nil
		}
		// A canceller may have closed conn already; a second Close is harmless.
		conn.Close() //nolint:errcheck // best-effort cleanup of a late connection
		return
	}
	s.adoptLocked(conn)
	attempt.stdout = s.stdout
}

// adoptLocked takes over conn while s.mu is already held.
func (s *session) adoptLocked(conn net.Conn) {
	s.acceptedConn = nil
	s.endContinuation()
	if s.conn != nil {
		s.conn.Close()
	}
	s.conn = conn
	s.r = bufio.NewReader(conn)
	s.wmu.Lock()
	s.tx = 0
	s.wmu.Unlock()
	s.file, s.line = "", 0
	s.excClass, s.excCode, s.excMsg = "", "", ""
	s.shutdown = false
	s.adoptErr = nil
	s.stdout = nil
	if s.captureStdout {
		s.stdout = &stdoutBuffer{}
	}
	// A stuck or half-connected engine must not hold s.mu forever: the deadline
	// turns it into a read/write error, which failHandshakeLocked reports.
	conn.SetDeadline(time.Now().Add(handshakeTimeout))

	initXML, err := s.readPacket()
	if err != nil {
		s.failHandshakeLocked("read init", err)
		return
	}
	var ir struct {
		XMLName xml.Name
		Fileuri string `xml:"fileuri,attr"`
	}
	if err := unmarshal(initXML, &ir); err != nil {
		s.failHandshakeLocked("parse init", err)
		return
	}
	if ir.XMLName.Local != "init" {
		s.failHandshakeLocked("parse init", fmt.Errorf("unexpected DBGp packet <%s>", ir.XMLName.Local))
		return
	}
	s.state = "started"
	log.Printf("session started: %s", cleanClientText(s.toHost(ir.Fileuri), 256))

	s.rawLocked("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth)) //nolint:errcheck // best-effort feature negotiation
	s.rawLocked("feature_set", "-n max_children -v 100")                         //nolint:errcheck // best-effort feature negotiation
	s.rawLocked("feature_set", "-n max_data -v 4096")                            //nolint:errcheck // best-effort feature negotiation
	s.rawLocked("feature_set", "-n breakpoint_details -v 1")                     //nolint:errcheck // best-effort, Xdebug >= 3.3
	s.rawLocked("feature_set", "-n breakpoint_include_return_value -v 1")        //nolint:errcheck // best-effort, Xdebug >= 3.3
	s.negotiateAsyncBreakLocked()
	s.copyStdoutLocked()
	for i := range s.pending {
		p := &s.pending[i]
		p.id, p.err = "", ""
		r, _, err := s.rawLocked("breakpoint_set", p.setArgs())
		if err != nil {
			p.err = err.Error()
			switch p.kind {
			case "exception":
				log.Printf("breakpoint exception %s rejected: %v", p.exception, err)
			case "call", "return":
				log.Printf("breakpoint %s rejected: %v", p.describe(s.toHost), err)
			default:
				log.Printf("breakpoint %s:%d rejected: %v", p.file, p.line, err)
			}
			continue
		}
		p.id = r.ID
	}

	// No breakpoints: run the script to completion and finalize the session so
	// the request isn't left blocked. After `run` the engine reaches "stopping"
	// (script done) and waits for one more command before it tears down and
	// releases the connection — send `stop` to let the request return. This also
	// unblocks external requests (browser, curl) that no one drives explicitly.
	if len(s.pending) == 0 {
		r, _, _ := s.rawLocked("run", "")
		if r != nil && r.Status == "stopping" {
			s.rawLocked("stop", "") //nolint:errcheck // best-effort stop
		}
		s.dropLocked()
	}
	if s.conn != nil {
		s.conn.SetDeadline(time.Time{})
		s.startReader(s.conn, s.r)
	}

	s.signalReadyLocked()
}

// copyStdoutLocked asks the engine to send a copy of the script output. Mode 1
// (copy) leaves the output of the application unchanged; mode 2 would take it
// away from the HTTP response and the command. Without support the session
// runs on without capture. Caller holds mu; only runs during adopt.
func (s *session) copyStdoutLocked() {
	if s.stdout == nil {
		return
	}
	r, _, err := s.rawLocked("stdout", "-c 1")
	if err == nil && r.Success == "0" {
		err = errors.New(`success="0"`)
	}
	if err != nil {
		log.Printf("stdout capture not available, continuing without it: %v", err)
		s.stdout = nil
	}
}

// negotiateAsyncBreakLocked asks the engine whether it can interrupt a running
// script (DBGp feature supports_async). When the engine answers "0", pause
// cannot work and cmd("break") is rejected early instead of blocking. Any
// failure (old engine, no property, read error) leaves the optimistic default
// in place. Caller holds mu; only runs during adopt, before the reader starts.
func (s *session) negotiateAsyncBreakLocked() {
	r, _, err := s.rawLocked("feature_get", "-n supports_async")
	if err != nil || r == nil || len(r.Props) == 0 {
		return
	}
	s.asyncBreak = strings.TrimSpace(decodeVal(r.Props[0])) != "0"
	if !s.asyncBreak {
		log.Printf("engine reports supports_async=0: pause cannot interrupt a running run")
	}
}

// dropLocked closes the engine connection and resets the session state.
// s.mu must be held.
func (s *session) dropLocked() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	s.state = "no session"
	s.endContinuation()
	s.clearLocationLocked()
	s.excClass, s.excCode, s.excMsg = "", "", ""
	s.shutdown = false
}

// failHandshakeLocked drops the connection after a failed DBGp handshake and
// wakes the waiters with an error. s.mu must be held.
func (s *session) failHandshakeLocked(step string, err error) {
	log.Printf("%s: %v", step, err)
	s.dropLocked()
	s.adoptErr = fmt.Errorf("DBGp handshake failed after Xdebug connected (%s): %w", step, err)
	s.signalReadyLocked()
}

// signalReadyLocked wakes everyone waiting on s.ready and arms a new channel
// for the next connection. s.mu must be held.
func (s *session) signalReadyLocked() {
	close(s.ready)
	s.ready = make(chan struct{})
}

// handshakeError returns the error of the last failed adopt, or nil.
func (s *session) handshakeError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adoptErr
}

// --- wire protocol ----------------------------------------------------------

// readPacket reads one length-prefixed, NUL-terminated DBGp packet: LEN\0XML\0
func (s *session) readPacket() (string, error) { return readPacketFrom(s.r) }

// readPacketFrom reads one DBGp packet from r. It is shared by the synchronous
// handshake (readPacket) and the per-connection reader goroutine.
func readPacketFrom(r *bufio.Reader) (string, error) { return readPacketMax(r, maxPacketLen) }

// readPacketMax reads one DBGp packet with a payload of at most maxLen bytes.
func readPacketMax(r *bufio.Reader, maxLen int) (string, error) {
	lenStr, err := readLengthLine(r)
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimRight(lenStr, "\x00"))
	if err != nil {
		return "", fmt.Errorf("bad length %q: %w", lenStr, err)
	}
	if n < 0 || n > maxLen {
		return "", fmt.Errorf("bad length %d (max %d)", n, maxLen)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	b, err := r.ReadByte()
	if err != nil {
		return "", fmt.Errorf("read trailing NUL: %w", err)
	}
	if b != 0 {
		return "", fmt.Errorf("expected NUL after packet, got %q", b)
	}
	return string(buf), nil
}

// readLengthLine reads the DBGp length prefix up to its NUL. It fails after
// maxLengthLine bytes without a NUL, so a client cannot grow the buffer
// without bound.
func readLengthLine(r *bufio.Reader) (string, error) {
	buf := make([]byte, 0, maxLengthLine+1)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		buf = append(buf, b)
		if b == 0 {
			return string(buf), nil
		}
		if len(buf) > maxLengthLine {
			return "", fmt.Errorf("bad length: length line longer than %d bytes", maxLengthLine)
		}
	}
}

// rawLocked sends one command and reads its reply synchronously. It is used by
// the adopt handshake (before the reader goroutine starts) and by tests; normal
// commands go through cmd, which does not hold s.mu while waiting. Caller holds mu.
func (s *session) rawLocked(name, args string) (*xResp, string, error) {
	if s.conn == nil {
		return nil, "", fmt.Errorf("no active session")
	}
	s.wmu.Lock()
	s.tx++
	tx := s.tx
	line := name + " -i " + strconv.Itoa(tx)
	if args != "" {
		line += " " + args
	}
	_, werr := s.conn.Write([]byte(line + "\x00"))
	s.wmu.Unlock()
	if werr != nil {
		s.dropLocked()
		return nil, "", werr
	}
	want := strconv.Itoa(tx)
	var r xResp
	var xmlStr string
	for skipped := 0; ; {
		if skipped >= maxSkippedPackets {
			return nil, "", fmt.Errorf("%s: no response with transaction_id %s after %d other packets", name, want, maxSkippedPackets)
		}
		var err error
		xmlStr, err = s.readPacket()
		if err != nil {
			s.dropLocked() // keep the #36 behaviour: drop the connection on a read error
			return nil, "", err
		}
		r = xResp{}
		if err = unmarshal(xmlStr, &r); err != nil {
			return nil, xmlStr, fmt.Errorf("parse %s response: %w", name, err)
		}
		if r.XMLName.Local == "response" && r.TransactionID == want {
			break
		}
		if s.stdout.collect(r.XMLName.Local, xmlStr) {
			continue // output does not count toward maxSkippedPackets
		}
		log.Printf("dropping DBGp packet while waiting for %s (tx %s): <%s transaction_id=%q>", name, want, r.XMLName.Local, r.TransactionID)
		skipped++
	}
	s.applyRespLocked(&r)
	return &r, xmlStr, r.err(name)
}

// cmd sends one DBGp command and returns its response. It does not hold s.mu
// while waiting, so another MCP call (e.g. stop) can run at the same time.
func (s *session) cmd(name, args string) (*xResp, string, error) {
	if err := s.seqMu.RLockPaused(); err != nil {
		return nil, "", err
	}
	defer s.seqMu.RUnlock()
	return s.cmdLocked(name, args, 0)
}

// cmdWithin is cmd with an optional deadline. A non-zero timeout bounds both
// the write (via a write deadline) and the wait for the reply, which is what
// Detach/Stop use so they cannot hang behind a pending run. It returns
// "no active session" when the connection is gone, and the reader's error when
// the connection drops while waiting.
//
// cmdWithin does not take seqMu: control commands must not wait behind a hung
// multi-command sequence such as PropertyGet that holds the write lock.
func (s *session) cmdWithin(name, args string, timeout time.Duration) (*xResp, string, error) {
	return s.cmdLocked(name, args, timeout)
}

// cmdLocked sends one DBGp command without taking seqMu. Callers hold seqMu
// (read for cmd, write for PropertyGet) or are control commands (cmdWithin);
// the function itself does not take seqMu.
func (s *session) cmdLocked(name, args string, timeout time.Duration) (*xResp, string, error) {
	// Read conn under mu so adopt (which holds mu for the whole handshake)
	// cannot race with a command issued mid-handshake.
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	return s.cmdOnLocked(conn, name, args, timeout)
}

// cmdOn is cmd bound to conn: it fails without sending anything when the reader
// of conn is no longer running. Use it for arguments that are valid only in one
// engine session, such as breakpoint ids.
func (s *session) cmdOn(conn net.Conn, name, args string) (*xResp, string, error) {
	if err := s.seqMu.RLockPaused(); err != nil {
		return nil, "", err
	}
	defer s.seqMu.RUnlock()
	return s.cmdOnLocked(conn, name, args, 0)
}

// cmdOnLocked is cmdLocked bound to conn. The identity check is atomic with the
// waiter registration, and the command is written to conn only.
func (s *session) cmdOnLocked(conn net.Conn, name, args string, timeout time.Duration) (*xResp, string, error) {
	if conn == nil {
		return nil, "", fmt.Errorf("no active session")
	}

	w := &waiter{ch: make(chan readResult, 1), done: make(chan struct{}), continuation: isContinuation(name)}
	s.wmu.Lock()
	s.rmu.Lock()
	if s.readerConn != conn {
		s.rmu.Unlock()
		s.wmu.Unlock()
		return nil, "", fmt.Errorf("no active session")
	}
	// Assign the transaction id only once we know the command will be sent, so
	// a rejected call does not leave a gap. tx is guarded by wmu here; adopt's
	// handshake writes it under mu but always finishes before a reader starts.
	s.tx++
	tx := s.tx
	s.waiters[tx] = w
	if w.continuation {
		// Set before the write, so the reply cannot come first.
		s.contTx = tx
		s.seqMu.refuse(errScriptRunning)
	}
	s.rmu.Unlock()

	line := name + " -i " + strconv.Itoa(tx)
	if args != "" {
		line += " " + args
	}
	if timeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	}
	_, werr := conn.Write([]byte(line + "\x00"))
	if timeout > 0 {
		_ = conn.SetWriteDeadline(time.Time{})
	}
	s.wmu.Unlock()
	if werr != nil {
		s.removeWaiter(tx, w)
		if w.continuation {
			s.endContinuation() // never sent
		}
		close(w.done)
		s.dropConn(conn)
		return nil, "", werr
	}
	defer close(w.done)
	defer s.removeWaiter(tx, w)

	var timeoutCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timeoutCh = t.C
	}
	select {
	case res := <-w.ch:
		if errors.Is(res.err, errSkippedLimit) {
			hint := ""
			if w.continuation {
				hint = "; the script may still be running: check status, or use stop or detach to end the session"
			}
			res.err = fmt.Errorf("%s: %w%s", name, res.err, hint)
		}
		return s.finishRead(name, strconv.Itoa(tx), res)
	case <-timeoutCh:
		return nil, "", fmt.Errorf("%s: no response within %s", name, timeout)
	}
}

// finishRead parses a reply delivered by the reader and applies it to the
// session. It mirrors the matching rawLocked does during the handshake.
func (s *session) finishRead(name, wantTx string, res readResult) (*xResp, string, error) {
	if res.err != nil {
		if res.xml != "" {
			hint := ""
			if isContinuation(name) {
				hint = "; the state is now unknown: if status stays unknown, use stop or detach to end the session"
			}
			return nil, res.xml, fmt.Errorf("parse %s response: %w%s", name, res.err, hint)
		}
		return nil, "", res.err
	}
	var r xResp
	if err := unmarshal(res.xml, &r); err != nil {
		return nil, res.xml, fmt.Errorf("parse %s response: %w", name, err)
	}
	if r.XMLName.Local != "response" || r.TransactionID != wantTx {
		return nil, res.xml, fmt.Errorf("%s: unexpected DBGp packet <%s transaction_id=%q>", name, r.XMLName.Local, r.TransactionID)
	}
	// The reader has applied the reply of a continuation command already; a
	// newer one may run by now.
	if !isContinuation(name) {
		s.applyResp(&r)
	}
	return &r, res.xml, r.err(name)
}

// applyResp records the state and location carried by a response.
func (s *session) applyResp(r *xResp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyRespLocked(r)
}

// applyRespLocked records the state, location and exception details carried by
// a response. Caller holds s.mu (or is adopt before the reader starts).
func (s *session) applyRespLocked(r *xResp) {
	if r.Status != "" {
		s.state = r.Status
		if r.Status != "break" {
			s.clearLocationLocked()
		}
		if r.Message != nil {
			s.excClass = r.Message.Exception
			s.excCode = r.Message.Code
			s.excMsg = strings.TrimSpace(r.Message.Text)
		} else {
			s.excClass, s.excCode, s.excMsg = "", "", ""
		}
		s.shutdown = s.excClass == "Fatal error"
	}
	if r.Message != nil && r.Message.Filename != "" {
		s.file, s.line = s.toHost(r.Message.Filename), r.Message.Lineno
	}
}

// removeWaiter drops tx from the waiter table when it is still ours.
func (s *session) removeWaiter(tx int, w *waiter) {
	s.rmu.Lock()
	if s.waiters != nil && s.waiters[tx] == w {
		delete(s.waiters, tx)
	}
	s.rmu.Unlock()
}

// dropConn closes the session when conn is still the active connection.
func (s *session) dropConn(conn net.Conn) {
	s.mu.Lock()
	if s.conn == conn {
		s.dropLocked()
	}
	s.mu.Unlock()
}

// --- reader goroutine -------------------------------------------------------

// startReader launches the goroutine that owns reading for conn. It is called
// at the end of a successful adopt, after the synchronous handshake is done, so
// the reader never steals the <init> or handshake replies. Each connection gets
// a fresh waiter table, so a late reader for an old connection cannot disturb
// the current one.
//
// Replacing the reader also orphans any command still waiting on the previous
// connection: its reader now sees a readerConn mismatch and returns without
// failing them. Fail them here with a connection-closed error so a command such
// as a timeout-less run cannot block forever.
func (s *session) startReader(conn net.Conn, r *bufio.Reader) {
	s.rmu.Lock()
	previous := s.waiters
	s.readerConn = conn
	s.waiters = make(map[int]*waiter)
	s.setContLocked(0, nil)
	s.rmu.Unlock()
	for _, w := range previous {
		deliver(w, readResult{err: fmt.Errorf("connection closed")})
	}
	go s.readLoop(conn, r, s.stdout)
}

// readLoop reads packets and routes each <response> to its waiter by
// transaction_id. stdout streams go to out, the buffer of this connection.
// Other stream, notify and unsolicited packets are logged and dropped, as
// rawLocked did (#33), and counted against each pending command; a malformed
// packet fails every waiter because it cannot be attributed. When the
// connection ends, every pending waiter is failed and the session is dropped.
func (s *session) readLoop(conn net.Conn, r *bufio.Reader, out *stdoutBuffer) {
	for {
		xmlStr, err := readPacketFrom(r)
		if err != nil {
			s.finishReader(conn, err)
			return
		}
		var resp xResp
		if perr := unmarshal(xmlStr, &resp); perr != nil {
			log.Printf("dropping malformed DBGp packet: %v", perr)
			s.failWaiters(conn, perr, xmlStr)
			continue
		}
		// Stored before a later reply is delivered, so the command sees it.
		if out.collect(resp.XMLName.Local, xmlStr) {
			continue
		}
		if resp.XMLName.Local == "response" && resp.TransactionID != "" {
			// Before the delivery: the command must find the new state.
			s.settleContinuation(conn, &resp)
			if s.deliverResponse(conn, resp.TransactionID, xmlStr) {
				continue
			}
		}
		log.Printf("dropping DBGp packet while waiting: <%s transaction_id=%q>", resp.XMLName.Local, resp.TransactionID)
		// A delivered response does not reach this line; every dropped packet counts.
		s.countSkipped(conn)
	}
}

// deliverResponse hands a response to the waiter for tx, if one is registered
// for the current connection. It reports whether a waiter existed. The waiter is
// no longer pending afterwards.
func (s *session) deliverResponse(conn net.Conn, txStr, xmlStr string) bool {
	tx, err := strconv.Atoi(txStr)
	if err != nil {
		return false
	}
	s.rmu.Lock()
	if s.readerConn != conn {
		s.rmu.Unlock()
		return false
	}
	w := s.waiters[tx]
	delete(s.waiters, tx)
	s.rmu.Unlock()
	if w == nil {
		return false
	}
	deliver(w, readResult{xml: xmlStr})
	return true
}

// countSkipped counts one dropped packet against every pending command and
// fails the commands that reached maxSkippedPackets. A later reply for a failed
// command finds no waiter, so it is dropped too. For a continuation command,
// contTx stays set without a waiter, which makes the state "unknown".
func (s *session) countSkipped(conn net.Conn) {
	s.rmu.Lock()
	if s.readerConn != conn {
		s.rmu.Unlock()
		return
	}
	stuck := make(map[int]*waiter)
	for tx, w := range s.waiters {
		w.skipped++
		if w.skipped >= maxSkippedPackets {
			stuck[tx] = w
			delete(s.waiters, tx)
			if w.continuation {
				s.seqMu.refuse(errStateUnknown)
			}
		}
	}
	s.rmu.Unlock()
	for tx, w := range stuck {
		deliver(w, readResult{err: fmt.Errorf("no response with transaction_id %d %w", tx, errSkippedLimit)})
	}
}

// settleContinuation ends the running state when r is the reply to the
// continuation command, also a late reply to one that already failed. The new
// state is visible before other commands are accepted again.
func (s *session) settleContinuation(conn net.Conn, r *xResp) {
	// Other replies must not wait for mu here.
	s.rmu.Lock()
	mine := s.contTx != 0 && r.TransactionID == strconv.Itoa(s.contTx)
	s.rmu.Unlock()
	if !mine {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.conn != conn || s.readerConn != conn || s.contTx == 0 || r.TransactionID != strconv.Itoa(s.contTx) {
		return
	}
	s.applyRespLocked(r)
	s.setContLocked(0, nil)
}

// setContLocked records the continuation command without a reply and what
// seqMu answers meanwhile. Caller holds s.rmu.
func (s *session) setContLocked(tx int, refusal error) {
	s.contTx = tx
	s.seqMu.refuse(refusal)
}

func (s *session) endContinuation() {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	s.setContLocked(0, nil)
}

// stateLocked is the state of the session, including a continuation command
// without a reply. Caller holds s.mu.
func (s *session) stateLocked() string {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	switch {
	case s.contTx == 0:
		return s.state
	case s.waiters[s.contTx] != nil:
		return "running"
	default:
		return "unknown"
	}
}

// failWaiters fails every registered waiter with err and clears the table.
func (s *session) failWaiters(conn net.Conn, err error, xmlStr string) {
	s.rmu.Lock()
	if s.readerConn != conn {
		s.rmu.Unlock()
		return
	}
	ws := s.waiters
	s.waiters = make(map[int]*waiter)
	// A malformed packet cannot be shown to be the reply to the continuation
	// command, so contTx stays: the state becomes "unknown".
	if ws[s.contTx] != nil {
		s.seqMu.refuse(errStateUnknown)
	}
	s.rmu.Unlock()
	for _, w := range ws {
		deliver(w, readResult{xml: xmlStr, err: err})
	}
}

// finishReader drops the session (when conn is still active) and then fails the
// pending waiters, so a caller woken by the failure observes state=no session.
func (s *session) finishReader(conn net.Conn, err error) {
	s.rmu.Lock()
	if s.readerConn != conn {
		s.rmu.Unlock()
		return
	}
	ws := s.waiters
	s.waiters = nil
	s.readerConn = nil
	s.setContLocked(0, nil)
	s.rmu.Unlock()

	s.mu.Lock()
	if s.conn == conn {
		s.dropLocked()
	}
	s.mu.Unlock()

	for _, w := range ws {
		deliver(w, readResult{err: err})
	}
}

// deliver sends res to w without ever blocking: if the command already stopped
// waiting, w.done is closed and the result is dropped.
func deliver(w *waiter, res readResult) {
	select {
	case w.ch <- res:
	case <-w.done:
	}
}

// --- path translation -------------------------------------------------------

// under reports whether p equals root or is inside root at a path boundary.
func under(p, root string) bool {
	if root == "/" {
		return path.IsAbs(p)
	}
	return root != "" && (p == root || strings.HasPrefix(p, root+"/"))
}

// toContainer maps a host (absolute or project-relative) path to the container path.
func (s *session) toContainer(p string) string {
	if s.dockerRoot == "" {
		if path.IsAbs(p) {
			return p
		}
		return path.Join(s.localRoot, p)
	}
	cleanPath := path.Clean(p)
	switch {
	// When both roots match, the more specific root takes precedence.
	case under(cleanPath, s.localRoot) && (!under(cleanPath, s.dockerRoot) || len(s.localRoot) > len(s.dockerRoot)):
		return path.Join(s.dockerRoot, strings.TrimPrefix(cleanPath, s.localRoot))
	case under(cleanPath, s.dockerRoot):
		return p
	case path.IsAbs(p):
		return p // some other absolute path; pass through
	default:
		return path.Join(s.dockerRoot, p)
	}
}

// toHost maps a container fileuri/path back to a host path for display.
func (s *session) toHost(fileuri string) string {
	p := fileuri
	if strings.HasPrefix(fileuri, "file://") {
		if u, err := url.Parse(fileuri); err == nil {
			p = u.Path
		} else {
			p = strings.TrimPrefix(fileuri, "file://")
		}
	}
	cleanPath := path.Clean(p)
	if under(cleanPath, s.dockerRoot) {
		return path.Join(s.localRoot, strings.TrimPrefix(cleanPath, s.dockerRoot))
	}
	return p
}

func fileURI(containerPath string) string {
	return (&url.URL{Scheme: "file", Path: containerPath}).String()
}

// --- public command methods (used by both MCP and HTTP front-ends) ----------

func (s *session) clearLocationLocked() {
	s.file, s.line = "", 0
}

// location is the paused location, "-" if there is none or the last one is
// stale. Caller holds s.mu.
func (s *session) location() string {
	state := s.stateLocked()
	if s.file == "" || state == "running" || state == "unknown" {
		return "-"
	}
	return fmt.Sprintf("%s:%d", s.file, s.line)
}

func (s *session) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := fmt.Sprintf("state=%s\nlocation=%s\nbreakpoints=%d", s.stateLocked(), s.location(), len(s.pending))
	if n := s.stdout.size(); n > 0 {
		out += fmt.Sprintf("\nstdout_buffered=%d bytes", n)
	}
	s.rejMu.Lock()
	defer s.rejMu.Unlock()
	if s.rejected > 0 {
		out += fmt.Sprintf("\nrejected=%d\nlast_rejected=%s", s.rejected, s.lastRejected)
	}
	return out
}

// validateHit checks the hit_value and hit_condition pair shared by line and
// exception breakpoints and returns the final hit_condition.
func validateHit(hitValue int, hitCond string) (string, error) {
	if hitValue < 0 {
		return "", fmt.Errorf("hit_value must be >= 1")
	}
	if hitCond != "" && hitCond != ">=" && hitCond != "==" && hitCond != "%" {
		return "", fmt.Errorf("hit_condition must be one of >=, ==, %%")
	}
	if hitCond != "" && hitValue == 0 {
		return "", fmt.Errorf("hit_condition needs hit_value")
	}
	if hitValue > 0 && hitCond == "" {
		hitCond = ">="
	}
	return hitCond, nil
}

// addBreakpoint appends b to the pending list. In a live session it first sets
// b in the engine, and reports applied=true with the engine id. The id is
// recorded only while the connection that issued it is still current. If that
// connection was replaced or ended, adopt did not see b, so it is set again on
// the new session or stays queued. While the script runs, b is only queued and
// note tells the caller why the current session does not get it.
func (s *session) addBreakpoint(b bp) (_ bp, applied bool, note string, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.conn != nil && (s.stateLocked() == "started" || s.stateLocked() == "break") {
		conn := s.conn
		s.mu.Unlock()
		r, _, err := s.cmdOn(conn, "breakpoint_set", b.setArgs())
		s.mu.Lock()
		if isRefusal(err) {
			continue // a run started meanwhile
		}
		if err != nil && (s.conn == conn || s.conn == nil) {
			return b, false, "", err
		}
		if err == nil && s.conn == conn {
			b.id = r.ID
			s.pending = append(s.pending, b)
			return b, true, "", nil
		}
	}
	if state := s.stateLocked(); state == "running" || state == "unknown" {
		note = fmt.Sprintf("\nnote: not set in the current session because the script is running (state=%s); to use it there, call breakpoint_remove %s and set it again when the script is paused", state, b.qid)
	}
	s.pending = append(s.pending, b)
	return b, false, note, nil
}

func (s *session) SetBreakpoint(b bp) (string, error) {
	if b.file == "" || b.line <= 0 {
		return "", fmt.Errorf("file and line>0 required")
	}
	hitCond, err := validateHit(b.hitValue, b.hitCond)
	if err != nil {
		return "", err
	}
	b.hitCond = hitCond
	const condNote = "\nnote: Xdebug does not validate conditions; if it never stops, test the expression with eval during a break"
	note := ""
	if b.condition != "" {
		note = condNote
	}
	s.mu.Lock()
	cpath := s.toContainer(b.file)
	s.nextQID++
	b.file = cpath
	b.qid = "q" + strconv.Itoa(s.nextQID)
	s.mu.Unlock()
	identity := func(p string) string { return p }
	b, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("breakpoint queued %s %s (applied on next session)%s%s", b.qid, b.describe(identity), note, queuedNote), nil
	}
	return fmt.Sprintf("breakpoint set id=%s %s%s", b.id, b.describe(identity), note), nil
}

// SetExceptionBreakpoint sets an exception breakpoint for name, which is an
// exception class (subclasses match), "*", or a PHP error type such as
// "Warning" or "Fatal error". Like SetBreakpoint, it applies live when the
// session is active, otherwise it queues the breakpoint.
func (s *session) SetExceptionBreakpoint(name string, hitValue int, hitCond string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("exception required")
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("exception must not contain NUL")
	}
	finalCond, err := validateHit(hitValue, hitCond)
	if err != nil {
		return "", err
	}
	b := bp{kind: "exception", exception: name, hitValue: hitValue, hitCond: finalCond}
	s.mu.Lock()
	s.nextQID++
	b.qid = "q" + strconv.Itoa(s.nextQID)
	s.mu.Unlock()
	b, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("exception breakpoint queued %q (applied on next session)%s", name, queuedNote), nil
	}
	return fmt.Sprintf("exception breakpoint set id=%s %s (subclasses match; caught and uncaught both stop at the throw point)", b.id, name), nil
}

// SetFunctionBreakpoint sets a breakpoint on a function or method call or
// return. on is "call" (default for "") or "return". Like SetBreakpoint, it
// applies live when the session is active, otherwise it queues the breakpoint.
// When class is empty, "Class::method" in function is split at the last "::".
func (s *session) SetFunctionBreakpoint(function, class, on string, hitValue int, hitCond string) (string, error) {
	function = strings.TrimSpace(function)
	class = strings.TrimSpace(class)
	if function == "" {
		return "", fmt.Errorf("function required")
	}
	if strings.ContainsRune(function, 0) || strings.ContainsRune(class, 0) {
		return "", fmt.Errorf("function and class must not contain NUL")
	}
	switch on {
	case "":
		on = "call"
	case "call", "return":
	default:
		return "", fmt.Errorf("on must be call or return")
	}
	finalCond, err := validateHit(hitValue, hitCond)
	if err != nil {
		return "", err
	}
	if class == "" {
		if i := strings.LastIndex(function, "::"); i >= 0 {
			class, function = strings.TrimSpace(function[:i]), strings.TrimSpace(function[i+2:])
			if function == "" {
				return "", fmt.Errorf("function required")
			}
		}
	}
	b := bp{kind: on, function: function, class: class, hitValue: hitValue, hitCond: finalCond}
	s.mu.Lock()
	s.nextQID++
	b.qid = "q" + strconv.Itoa(s.nextQID)
	s.mu.Unlock()
	identity := func(p string) string { return p }
	b, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("function breakpoint queued %s (applied on next session)%s", b.describe(identity), queuedNote), nil
	}
	return fmt.Sprintf("function breakpoint set id=%s %s", b.id, b.describe(identity)), nil
}

func (s *session) BreakpointList() (string, error) {
	s.mu.Lock()
	hasConn := s.conn != nil
	s.mu.Unlock()
	var b strings.Builder
	note := ""
	if hasConn {
		r, _, err := s.cmd("breakpoint_list", "")
		switch {
		case isRefusal(err):
			note = "note: breakpoints that the engine has are not listed: " + err.Error() + "\n"
			r = &xResp{}
		case err != nil:
			return "", err
		}
		s.mu.Lock()
		for _, e := range r.Breakpoints {
			fmt.Fprintf(&b, "id=%s %s %s hits=%d\n", e.ID, e.State, describeEngineBkpt(e, s.toHost), e.HitCount)
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pending {
		if p.err != "" {
			fmt.Fprintf(&b, "rejected %s %s: %s\n", p.qid, p.describe(s.toHost), p.err)
		} else if s.conn == nil || p.id == "" {
			fmt.Fprintf(&b, "queued %s %s\n", p.qid, p.describe(s.toHost))
		}
	}
	b.WriteString(note)
	if b.Len() == 0 {
		return "(none)", nil
	}
	return b.String(), nil
}

func validateBreakpointID(id string) error {
	if id == "" {
		return fmt.Errorf("breakpoint id must be numeric")
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return fmt.Errorf("breakpoint id must be numeric: %q", id)
		}
	}
	return nil
}

func (s *session) BreakpointRemove(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("id required")
	}
	s.mu.Lock()
	found, qid, engineID := false, "", id
	for _, p := range s.pending {
		if p.qid == id || p.id == id {
			found, qid, engineID = true, p.qid, p.id
			break
		}
	}
	if engineID != "" {
		if err := validateBreakpointID(engineID); err != nil {
			s.mu.Unlock()
			return "", err
		}
	}
	conn := s.conn
	// Without an engine command, update the list in this critical section, so
	// adopt cannot apply the entry in between.
	if found && (conn == nil || engineID == "") {
		s.removePendingLocked(qid)
		s.mu.Unlock()
		return "removed " + id, nil
	}
	s.mu.Unlock()
	if conn == nil {
		return "", fmt.Errorf("no active session")
	}
	_, _, err := s.cmdOn(conn, "breakpoint_remove", "-d "+engineID)
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := s.conn != nil && s.conn != conn
	// adopt applied a still listed entry to the new engine: keep it.
	if replaced && found && slices.ContainsFunc(s.pending, func(p bp) bool { return p.qid == qid }) {
		return "", fmt.Errorf("session was replaced during the removal; breakpoint %s is still set, retry with %s", qid, qid)
	}
	if err != nil {
		if replaced {
			return "", fmt.Errorf("session was replaced during the removal; check breakpoint_list and retry")
		}
		return "", err
	}
	if found {
		s.removePendingLocked(qid)
	}
	return "removed " + id, nil
}

// removePendingLocked drops the pending entry with handle qid, if it is still
// listed: the list can change while s.mu is not held. Caller holds s.mu.
func (s *session) removePendingLocked(qid string) {
	if i := slices.IndexFunc(s.pending, func(p bp) bool { return p.qid == qid }); i >= 0 {
		s.pending = slices.Delete(s.pending, i, i+1)
	}
}

// BreakpointClearAll removes every breakpoint: queued (not yet applied) and
// applied (active in the engine). Safe to call with or without an active session.
func (s *session) BreakpointClearAll() (string, error) {
	// The gate comes first: a session that is replaced during this wait has the
	// entries applied again, and the snapshot below must see that.
	refused := s.seqMu.RLockPaused()
	if refused == nil {
		defer s.seqMu.RUnlock()
	}
	s.mu.Lock()
	for _, p := range s.pending {
		if p.id != "" {
			if err := validateBreakpointID(p.id); err != nil {
				s.mu.Unlock()
				return "", err
			}
		}
	}
	conn := s.conn
	// A running script keeps the applied breakpoints, so a refused clear changes
	// nothing. Queued entries need no engine command.
	if refused != nil && conn != nil && slices.ContainsFunc(s.pending, func(p bp) bool { return p.id != "" }) {
		s.mu.Unlock()
		return "", refused
	}
	// Empty the list in the same critical section, so adopt cannot apply an
	// entry that is about to go.
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	// If a session is active, tell the engine to drop each applied breakpoint.
	// The ids belong to conn: a replacement engine must not receive them.
	for _, p := range pending {
		if conn != nil && p.id != "" {
			s.cmdOnLocked(conn, "breakpoint_remove", "-d "+p.id, 0) //nolint:errcheck // best-effort cleanup
		}
	}
	out := fmt.Sprintf("cleared %d breakpoint(s)", len(pending))
	s.mu.Lock()
	defer s.mu.Unlock()
	if conn != nil && s.conn != nil && s.conn != conn {
		out += "\nnote: the session was replaced during the clear; breakpoints of the new session stay (see breakpoint_list)"
	}
	return out, nil
}

// WatchAdd adds a watch expression that is evaluated after every break step.
func (s *session) WatchAdd(expr string) (string, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return "", fmt.Errorf("expression required")
	}
	if strings.ContainsRune(expr, 0) {
		return "", fmt.Errorf("expression must not contain NUL")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.watches) >= maxWatches {
		return "", fmt.Errorf("too many watches (max %d)", maxWatches)
	}
	s.nextWatchID++
	w := watch{id: s.nextWatchID, expr: expr}
	s.watches = append(s.watches, w)
	return fmt.Sprintf("watch %d added: %s", w.id, w.expr), nil
}

// WatchRemove removes one watch expression by id.
func (s *session) WatchRemove(id int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.watches {
		if w.id == id {
			s.watches = append(s.watches[:i], s.watches[i+1:]...)
			return fmt.Sprintf("watch %d removed", id), nil
		}
	}
	return "", fmt.Errorf("no watch with id %d", id)
}

// WatchClear removes every watch expression.
func (s *session) WatchClear() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.watches)
	s.watches = nil
	return fmt.Sprintf("cleared %d watch(es)", n), nil
}

// WatchList lists the watch expressions. When a session is paused, it also
// evaluates each watch and shows the values.
func (s *session) WatchList() (string, error) {
	// A running script only refuses the values, not the list.
	refused := s.seqMu.RLockPaused()
	if refused == nil {
		defer s.seqMu.RUnlock()
	}
	s.mu.Lock()
	ws := append([]watch(nil), s.watches...)
	paused := refused == nil && s.conn != nil && s.state == "break"
	s.mu.Unlock()
	if len(ws) == 0 {
		return "(no watches)", nil
	}
	if paused {
		return s.watchesLocked(ws), nil
	}
	var b strings.Builder
	for _, w := range ws {
		fmt.Fprintf(&b, "[%d] %s\n", w.id, escapeWatchLine(w.expr))
	}
	b.WriteString("(not paused; values are shown after the next run/step)")
	return b.String(), nil
}

// escapeWatchLine replaces CR and LF with literal \r and \n sequences so
// every watch stays on one line.
func escapeWatchLine(sv string) string {
	if !strings.ContainsAny(sv, "\r\n") {
		return sv
	}
	r := strings.NewReplacer("\r", "\\r", "\n", "\\n")
	return r.Replace(sv)
}

// watchesLocked evaluates a snapshot of the watches and renders the watches
// block. It returns "" when the snapshot is empty. The caller holds seqMu for
// reading or writing. An error in one watch is shown in its line and does not
// stop the other watches.
func (s *session) watchesLocked(ws []watch) string {
	if len(ws) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("watches:")
	for _, w := range ws {
		fmt.Fprintf(&b, "\n  [%d] %s = ", w.id, escapeWatchLine(w.expr))
		p, err := s.evalPropLocked(w.expr)
		switch {
		case err != nil:
			b.WriteString(escapeWatchLine(err.Error()))
		case p == nil:
			b.WriteString("(no result)")
		default:
			b.WriteString(truncateBytes(escapeWatchLine(summarize(*p)), maxWatchValueBytes))
		}
	}
	return b.String()
}

// maxLocalsLines caps the number of local variable lines a step with locals
// prints.
const maxLocalsLines = 30

// maxLocalsValueBytes caps the summarized value of one local variable line.
const maxLocalsValueBytes = 120

// maxWatches caps the number of watch expressions.
const maxWatches = 20

// maxWatchValueBytes caps the summarized value of one watch line.
const maxWatchValueBytes = 200

// watch is one watch expression with its stable id.
type watch struct {
	id   int
	expr string
}

// step runs run/step_into/step_over/step_out/break and reports the new location.
// When withLocals is true and the session pauses at a break, it also lists the
// top-level local variables of frame 0.
func (s *session) step(cmd string, withLocals bool) (out string, err error) {
	if cmd == "break" {
		s.mu.Lock()
		async := s.asyncBreak
		s.mu.Unlock()
		if !async {
			return "", fmt.Errorf("engine does not support async break (supports_async=0)")
		}
	}
	// Hold the write lock across the step and the optional locals lookup, so
	// another command cannot run between them. Pause (break) is a control
	// command that bypasses seqMu, so it is sent also while a run is pending.
	var r *xResp
	if cmd == "break" {
		r, _, err = s.cmdWithin("break", "", 0)
	} else {
		// Refused while a continuation has no reply: the engine would queue cmd
		// and resume the script past its next stop.
		if err := s.seqMu.LockPaused(); err != nil {
			return "", fmt.Errorf("%s: %w", cmd, err)
		}
		defer s.seqMu.Unlock()
		// pause takes no output: it would steal it from the pending run.
		conn, output := s.current()
		defer func() { out, err = withStdout(out, err, output.take()) }()
		r, _, err = s.cmdOnLocked(conn, cmd, "", 0)
	}
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	out = s.stepOutputLocked(r)
	s.mu.Unlock()
	if withLocals && r.Status == "break" {
		out += "\n" + s.stepLocalsLocked()
	}
	// Watches are evaluated only after a run/step that stops at a break, not
	// after pause or any other status. The non-break branch holds seqMu here.
	if cmd != "break" && r.Status == "break" {
		s.mu.Lock()
		ws := append([]watch(nil), s.watches...)
		s.mu.Unlock()
		if block := s.watchesLocked(ws); block != "" {
			out += "\n" + block
		}
	}
	return out, nil
}

// describeEngineBkpt renders one engine breakpoint without id, state and hit
// count. It is used by breakpoint_list and by stepOutputLocked when exactly one
// breakpoint fired.
func describeEngineBkpt(e xBkpt, toHost func(string) string) string {
	var s string
	switch e.Type {
	case "exception":
		s = "exception " + e.Exception
	case "call", "return":
		s = e.Type + " " + e.Function
		if e.Class != "" {
			s = e.Type + " " + e.Class + "::" + e.Function
		}
	default:
		s = fmt.Sprintf("%s:%d", toHost(e.Filename), e.Lineno)
		if e.Expression != "" {
			expr := strings.TrimSpace(e.Expression)
			if dec, err := base64.StdEncoding.DecodeString(expr); err == nil {
				s += " if " + string(dec)
			} else {
				log.Printf("breakpoint %s: condition is not valid base64: %v", e.ID, err)
				s += " if (raw: " + expr + ")"
			}
		}
	}
	if e.Type != "exception" && e.HitValue > 0 {
		s += fmt.Sprintf(" hit%s%d", e.HitCond, e.HitValue)
	}
	return s
}

// stepOutputLocked renders the state, reason, location, exception details,
// fired breakpoint, return value and script-finished marker of a step/run
// response. The caller holds s.mu.
func (s *session) stepOutputLocked(r *xResp) string {
	out := fmt.Sprintf("state=%s reason=%s\nlocation=%s", r.Status, r.Reason, s.location())
	if s.excClass != "" {
		out += "\nexception=" + s.excClass
		if s.excCode != "" {
			out += " (code " + s.excCode + ")"
		}
		if s.excMsg != "" {
			out += ": " + truncateBytes(s.excMsg, 500)
		}
	}
	if len(r.Breakpoints) == 1 {
		out += "\nbreakpoint=id=" + r.Breakpoints[0].ID + " " + describeEngineBkpt(r.Breakpoints[0], s.toHost)
	}
	if r.ReturnValue != nil && len(r.ReturnValue.Props) > 0 {
		p := r.ReturnValue.Props[0]
		out += "\nreturn_value=(" + p.Type + ") " + summarize(p)
	}
	if s.shutdown {
		out += "\nnote: script is in shutdown; stack and context are not available, eval still works"
	}
	if r.Status == "stopping" {
		out += "\n(script finished)"
	}
	return out
}

// RunToLine continues a paused session until line in file or another
// breakpoint, using a temporary DBGp breakpoint that is always removed.
func (s *session) RunToLine(file string, line int) (out string, err error) {
	if file == "" || line <= 0 {
		return "", fmt.Errorf("file and line>0 required")
	}
	// Hold the write lock across breakpoint_set, run and breakpoint_remove so
	// no other command runs between them. Pause (break) bypasses seqMu and is
	// sent also while the run is pending.
	if err := s.seqMu.LockPaused(); err != nil {
		return "", fmt.Errorf("run_to_line: %w", err)
	}
	defer s.seqMu.Unlock()
	s.mu.Lock()
	if s.conn == nil || (s.state != "started" && s.state != "break") {
		state := s.state
		s.mu.Unlock()
		return "", fmt.Errorf("run_to_line needs a paused session (state=%s)", state)
	}
	cpath := s.toContainer(file)
	conn := s.conn // the temporary breakpoint id is valid only on this connection
	output := s.stdout
	s.mu.Unlock()
	defer func() { out, err = withStdout(out, err, output.take()) }()
	b := bp{file: cpath, line: line, temporary: true}
	r, _, err := s.cmdOnLocked(conn, "breakpoint_set", b.setArgs(), 0)
	if err != nil {
		return "", err
	}
	id := r.ID
	r, _, err = s.cmdOnLocked(conn, "run", "", 0)
	// Remove the temporary breakpoint whenever the session is still paused,
	// also when run returned an error: Xdebug leaves it disabled after a hit
	// and still armed when another breakpoint stopped first.
	unknown := false
	if id != "" {
		s.mu.Lock()
		state := s.stateLocked()
		paused := s.conn == conn && (state == "break" || state == "started")
		unknown = state == "unknown"
		s.mu.Unlock()
		if paused {
			_, _, _ = s.cmdOnLocked(conn, "breakpoint_remove", "-d "+id, 0)
		}
	}
	if err != nil && unknown {
		return "", fmt.Errorf("%w; the temporary breakpoint %s may still be set", err, id)
	}
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	out = s.stepOutputLocked(r)
	state, curFile, curLine := s.state, s.file, s.line
	s.mu.Unlock()
	if r.Status == "stopping" {
		out += fmt.Sprintf("\nnote: the script finished before line %d", line)
	}
	if state == "break" && (curFile != s.toHost(b.file) || curLine != line) {
		out += fmt.Sprintf("\nnote: stopped at another breakpoint before line %d; the temporary breakpoint was removed", line)
	}
	return out, nil
}

// fatalContextErr is returned by Context and PropertyGet, and reported for
// step locals, after a Fatal error break. Xdebug 3.5 crashes on context_get in
// this state, so no command is sent.
const fatalContextErr = "context not available: script is in shutdown after a fatal error (Xdebug 3.5 crashes on context_get here); use eval"

// stepLocalsLocked lists frame-0 locals with max_depth 0 and always restores
// the session default depth. The caller holds seqMu for writing. It does not
// return an error: the step itself succeeded, so a locals failure becomes an
// output line.
func (s *session) stepLocalsLocked() string {
	s.mu.Lock()
	shutdown := s.shutdown
	s.mu.Unlock()
	if shutdown {
		return "locals: (error: " + fatalContextErr + ")"
	}
	restore := func() {
		_, _, _ = s.cmdLocked("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth), 0)
	}
	if _, _, err := s.cmdLocked("feature_set", "-n max_depth -v 0", 0); err != nil {
		restore()
		return "locals: (error: " + err.Error() + ")"
	}
	defer restore()
	r, _, err := s.cmdLocked("context_get", "-d 0 -c 0", 0)
	if err != nil {
		return "locals: (error: " + err.Error() + ")"
	}
	return formatLocals(r.Props)
}

// formatLocals renders the short locals list for a step response.
func formatLocals(props []xProp) string {
	var b strings.Builder
	b.WriteString("locals:")
	for i, p := range props {
		if i == maxLocalsLines {
			break
		}
		fmt.Fprintf(&b, "\n  %s (%s) = %s", propName(p), typeLabel(p), truncateLocals(summarize(p)))
	}
	if len(props) > maxLocalsLines {
		fmt.Fprintf(&b, "\n  (%d more; call context for all)", len(props)-maxLocalsLines)
	}
	return b.String()
}

// truncateLocals cuts a summarized value at maxLocalsValueBytes without
// splitting a UTF-8 rune and adds an ellipsis.
func truncateLocals(s string) string {
	return truncateBytes(s, maxLocalsValueBytes)
}

// truncateBytes cuts s at maxBytes without splitting a UTF-8 rune and adds an
// ellipsis when it cuts.
func truncateBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

func (s *session) Stack() (string, error) {
	r, _, err := s.cmd("stack_get", "")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, st := range r.Stacks {
		fmt.Fprintf(&b, "#%d %s  %s:%d\n", st.Level, st.Where, s.toHost(st.Filename), st.Lineno)
	}
	if b.Len() == 0 {
		if s.shutdown {
			return "(no stack: script is in shutdown after a fatal error)", nil
		}
		return "(no stack — not paused?)", nil
	}
	return b.String(), nil
}

// validateContext rejects DBGp context ids other than locals, superglobals and
// user constants before any command reaches the engine.
func validateContext(context int) error {
	if context < 0 || context > 2 {
		return fmt.Errorf("context must be 0 (locals), 1 (superglobals) or 2 (constants)")
	}
	return nil
}

func (s *session) Context(stackDepth, context int) (string, error) {
	if err := validateContext(context); err != nil {
		return "", err
	}
	// Hold the read lock across the shutdown check and context_get, so a
	// concurrent step cannot reach a Fatal error break in between.
	if err := s.seqMu.RLockPaused(); err != nil {
		return "", err
	}
	defer s.seqMu.RUnlock()
	s.mu.Lock()
	shutdown := s.shutdown
	s.mu.Unlock()
	if shutdown {
		return "", errors.New(fatalContextErr)
	}
	args := "-d " + strconv.Itoa(stackDepth)
	if context != 0 {
		args += " -c " + strconv.Itoa(context)
	}
	r, _, err := s.cmdLocked("context_get", args, 0)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, p := range r.Props {
		fmt.Fprintf(&b, "%s (%s) = %s\n", propName(p), typeLabel(p), summarize(p))
	}
	if b.Len() == 0 {
		if context == 2 {
			return "(no user constants)", nil
		}
		return "(no variables)", nil
	}
	return b.String(), nil
}

// evalPropLocked sends one DBGp eval command. The caller holds seqMu.
func (s *session) evalPropLocked(expr string) (*xProp, error) {
	enc := base64.StdEncoding.EncodeToString([]byte(expr))
	r, _, err := s.cmdLocked("eval", "-- "+enc, 0)
	if err != nil {
		return nil, err
	}
	if r.Error != nil {
		return nil, r.err("eval")
	}
	if len(r.Props) == 0 {
		return nil, nil
	}
	return &r.Props[0], nil
}

// current returns the connection and its output buffer, both nil without a
// session.
func (s *session) current() (net.Conn, *stdoutBuffer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil, nil
	}
	return s.conn, s.stdout
}

func (s *session) Eval(expr string) (out string, err error) {
	if err := s.seqMu.RLockPaused(); err != nil {
		return "", err
	}
	defer s.seqMu.RUnlock()
	_, output := s.current()
	defer func() { out, err = withStdout(out, err, output.take()) }()
	p, err := s.evalPropLocked(expr)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "(no result)", nil
	}
	return summarize(*p), nil
}

func (s *session) PropertyGet(name string, stackDepth, page, depth, maxData, context int) (string, error) {
	if err := validateContext(context); err != nil {
		return "", err
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("name must not contain NUL")
	}
	if err := s.seqMu.LockPaused(); err != nil {
		return "", err
	}
	defer s.seqMu.Unlock()
	s.mu.Lock()
	shutdown := s.shutdown
	s.mu.Unlock()
	if shutdown {
		return "", errors.New(fatalContextErr)
	}
	if depth != defaultMaxDepth {
		if _, _, err := s.cmdLocked("feature_set", "-n max_depth -v "+strconv.Itoa(depth), 0); err != nil {
			return "", err
		}
		defer func() {
			// best-effort restore: the session keeps the temporary depth otherwise
			_, _, _ = s.cmdLocked("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth), 0)
		}()
	}
	args := fmt.Sprintf("-d %d", stackDepth)
	if context != 0 {
		args += " -c " + strconv.Itoa(context)
	}
	args += fmt.Sprintf(" -p %d -m %d -n %s", page, maxData, quoteArg(name))
	r, _, err := s.cmdLocked("property_get", args, 0)
	if err != nil {
		return "", err
	}
	if len(r.Props) == 0 {
		return "(not found)", nil
	}
	out := formatTree(r.Props[0], depth)
	if len(out) > maxPropertyOutput {
		out = strings.ToValidUTF8(out[:maxPropertyOutput], "")
		out += "\n… (output cut at 64 KB)"
	}
	return out, nil
}

func (s *session) PropertySet(name, value string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("name must not contain NUL")
	}
	enc := base64.StdEncoding.EncodeToString([]byte(value))
	r, _, err := s.cmd("property_set", fmt.Sprintf("-n %s -- %s", quoteArg(name), enc))
	if err != nil {
		return "", err
	}
	if r.Success == "0" {
		return "", fmt.Errorf("property_set failed: success=\"0\"")
	}
	return fmt.Sprintf("%s = %s", name, value), nil
}

// controlTimeout bounds the best-effort detach/stop command so Detach/Stop
// return even when a run is pending and the engine is not reading commands.
const controlTimeout = 500 * time.Millisecond

func (s *session) Detach() (string, error) {
	if _, _, err := s.cmdWithin("detach", "", controlTimeout); err != nil {
		log.Printf("detach: %v", err) // best-effort: the engine may be mid-run
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked()
	return "detached", nil
}

func (s *session) Stop() (string, error) {
	if _, _, err := s.cmdWithin("stop", "", controlTimeout); err != nil {
		log.Printf("stop: %v", err) // best-effort: the engine may be mid-run
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked()
	return "stopped", nil
}

// XdebugEnable/Disable/ContainerStatus run the user-supplied shell commands.

func (s *session) XdebugEnable() (string, error)          { return s.runShell(s.enableCmd) }
func (s *session) XdebugDisable() (string, error)         { return s.runShell(s.disableCmd) }
func (s *session) XdebugContainerStatus() (string, error) { return s.runShell(s.statusCmd) }

func (s *session) runShell(cmd string) (string, error) {
	if cmd == "" {
		return "", fmt.Errorf("command not configured (pass the relevant --xdebug-*-cmd flag)")
	}
	fullCmd := s.containerExec + " " + cmd
	c := exec.Command("sh", "-c", fullCmd)
	c.Dir = s.projectDir
	out, err := c.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("%s: %w", text, err)
	}
	return text, nil
}

// --- waiting for a connection ----------------------------------------------

// waitForSession blocks until adopt finishes (ready) or the engine fails to
// connect. acceptResult carries the listener's Accept error (nil once a
// connection was accepted, before the handshake). reqDone, when non-nil,
// reports the end of the triggering HTTP request. On success it returns
// nil; otherwise it returns the handshake, request or no-connection error. It
// always closes the listener before returning, so a later listen never sees a
// stale listener, and it never leaves an orphan paused session behind.
func (s *session) waitForSession(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, reqDone <-chan requestResult, timeout time.Duration, noEngineFmt string) error {
	err := s.awaitOutcome(attempt, ready, acceptResult, reqDone, timeout, noEngineFmt)
	s.closeLn()
	return err
}

func (s *session) awaitOutcome(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, reqDone <-chan requestResult, timeout time.Duration, noEngineFmt string) error {
	select {
	case <-ready:
		return s.handshakeError()
	case err := <-acceptResult:
		if err != nil {
			return fmt.Errorf(noEngineFmt, timeout)
		}
		return s.awaitHandshake(attempt, ready)
	case res := <-reqDone:
		if res.err != nil {
			return s.requestErrorUnlessReady(attempt, ready, acceptResult, res.err)
		}
		return s.awaitExit(attempt, ready, acceptResult, fmt.Errorf("no Xdebug connection: the request finished (%s) without one — is Xdebug enabled in the container? (check with container_status, enable with container_enable)", res.status))
	}
}

// waitForCommand waits for a debug session like waitForSession but also watches
// the container command. When the command exits before Xdebug connects, it
// returns promptly with the command output and exit status instead of waiting
// for the whole timeout, and it always closes the listener before returning.
func (s *session) waitForCommand(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, resultCh <-chan commandResult, timeout time.Duration, noEngineFmt string) error {
	err := s.awaitCommand(attempt, ready, acceptResult, resultCh, timeout, noEngineFmt)
	s.closeLn()
	return err
}

func (s *session) awaitCommand(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, resultCh <-chan commandResult, timeout time.Duration, noEngineFmt string) error {
	select {
	case <-ready:
		return s.handshakeError()
	case err := <-acceptResult:
		if err != nil {
			return fmt.Errorf(noEngineFmt, timeout)
		}
		return s.awaitHandshake(attempt, ready)
	case res := <-resultCh:
		return s.awaitCommandExit(attempt, ready, acceptResult, res)
	}
}

// awaitCommandExit is called when the container command exits before an engine
// connected. It reports the command's own outcome: a command failure with its
// output and exit status, or a success without Xdebug with the output.
func (s *session) awaitCommandExit(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, res commandResult) error {
	return s.awaitExit(attempt, ready, acceptResult, commandOutcomeError(res))
}

// awaitExit is called when the triggering command or request ends before the
// session is ready. It grants commandExitGrace for an engine that connected just
// before the end, then returns noEngine.
func (s *session) awaitExit(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, noEngine error) error {
	select {
	case <-ready:
		return s.handshakeError()
	case err := <-acceptResult:
		if err == nil {
			return s.awaitHandshake(attempt, ready)
		}
		// Accept failed (deadline or listener close): no engine connected.
		return noEngine
	case <-time.After(commandExitGrace):
	}
	// The grace expired, but a connection accepted right at the boundary may
	// still be adopted after this returns — the orphan-session failure #27
	// fixed for the other paths. Settle the accept goroutine first so no path
	// reports noEngine while a live session remains.
	connected, err := s.settleAccepted(attempt, ready, acceptResult)
	if err != nil {
		return err
	}
	if connected {
		// A session was adopted: let the caller's post-wait state handling
		// report it.
		return nil
	}
	return noEngine
}

// settleAccepted closes the listener and waits for the accept goroutine to
// report its final verdict, so a connection accepted at the commandExitGrace
// boundary cannot be adopted after the caller has given up. It reports whether
// a session was established: connected is true when adopt succeeded (a live or
// already-completed session the caller must report instead of the command
// error), err is the handshake error when adopt failed, and both false/nil mean
// no engine connected.
func (s *session) settleAccepted(attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error) (connected bool, err error) {
	// Close the listener if no handshake is in progress, so a pending Accept
	// reports instead of returning a connection after we have decided. Do not
	// block on s.mu: adopt may hold it for the whole handshake, and a stuck
	// boundary engine must not delay the result. When adopt holds s.mu a
	// connection was already accepted, so acceptResult reports it below.
	s.closeLnIfIdle()
	select {
	case <-ready:
		return s.adoptedSession()
	case err := <-acceptResult:
		if err == nil {
			if herr := s.awaitHandshake(attempt, ready); herr != nil {
				return false, herr
			}
			return true, nil
		}
		return false, nil
	case <-time.After(commandExitGrace):
		// The accept goroutine did not report in time; drop anything it
		// accepted, then keep a session that finished adopting meanwhile.
		s.dropOrphan(attempt, ready)
		select {
		case <-ready:
			return s.adoptedSession()
		default:
		}
		return false, nil
	}
}

// closeLnIfIdle closes the active listener when no handshake is in progress,
// without blocking on s.mu. It is a best-effort close: when adopt holds s.mu a
// connection was already accepted and there is nothing to unblock.
func (s *session) closeLnIfIdle() {
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	if s.ln != nil {
		s.ln.Close()
		s.ln = nil
	}
}

// adoptedSession reports the outcome of an adopt that has finished (ready
// closed). connected is true when the handshake succeeded — a session was
// established, even if a breakpoint-less script already ran to completion —
// and err is the handshake error when it failed.
func (s *session) adoptedSession() (connected bool, err error) {
	if herr := s.handshakeError(); herr != nil {
		return false, herr
	}
	return true, nil
}

// commandOutcomeError turns the command's own result into the error RunCommand
// returns when no Xdebug connection arrived.
func commandOutcomeError(res commandResult) error {
	if res.err != nil {
		return commandExitError{fmt.Errorf("command exited before Xdebug connected: %s: %w", res.out, res.err)}
	}
	return commandExitError{fmt.Errorf("command finished without an Xdebug connection — is Xdebug enabled in the container? output: %s", res.out)}
}

// awaitHandshake waits for adopt to finish after Xdebug connected. adopt bounds
// the handshake with handshakeTimeout, so this wait is bounded too; the grace
// only covers scheduler delay. If adopt still has not finished, the accepted
// connection is dropped so no orphan paused session remains.
func (s *session) awaitHandshake(attempt *acceptAttempt, ready <-chan struct{}) error {
	select {
	case <-ready:
		return s.handshakeError()
	case <-time.After(handshakeTimeout + handshakeGrace):
		s.dropOrphan(attempt, ready)
		return fmt.Errorf("xdebug connected but the DBGp handshake did not finish within %s", handshakeTimeout)
	}
}

// dropOrphan drops a connection adopt is still handshaking so a caller timeout
// cannot leave a paused session the client does not know about. It keeps the
// session when adopt finished in the meantime. The ready check runs under mu,
// which adopt holds for the whole handshake, so adopt cannot finish between the
// check and the drop. It also cancels the attempt, so a connection that Accept
// returned but acceptConnection has not published yet is not adopted later.
// It acts only for the caller's attempt: tool calls run concurrently, so a newer
// attempt may own the session state by now.
func (s *session) dropOrphan(attempt *acceptAttempt, ready <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-ready:
		return
	default:
	}
	attempt.cancelled = true
	if s.acceptAttempt != attempt {
		return
	}
	if s.acceptedConn != nil {
		s.acceptedConn.Close()
		s.acceptedConn = nil
	}
	if s.conn != nil {
		s.dropLocked()
	}
}

// ListenWait opens the DBGp port, blocks until the next engine connection is
// adopted, then closes the port. Use for CLI/Symfony commands launched separately.
func (s *session) ListenWait(timeout time.Duration) (string, error) {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()

	attempt, acceptResult, err := s.openOnce(timeout, 10*time.Second)
	if err != nil {
		return "", err
	}
	if err := s.waitForSession(attempt, ready, acceptResult, nil, timeout, "no engine connected within %s"); err != nil {
		return "", err
	}
	s.mu.Lock()
	output := attempt.stdout
	s.mu.Unlock()
	// Taken first, so that the status does not report it as buffered.
	block := output.take()
	return withStdout(s.Status(), nil, block)
}

// RunCommand executes a command inside the container (e.g. a Symfony console
// command) and waits for the resulting Xdebug connection. Like doAndWait but
// for CLI commands instead of HTTP requests. When no breakpoints are set, the
// script runs to completion and the command output is returned. When
// breakpoints are set, the session pauses and the caller drives it with
// run/step — the command output is not available until the script finishes.
//
// When no session is established (no engine connected, or the handshake failed)
// the local command process is killed and the error carries its output so far.
// Otherwise the command stays alive until it finishes by itself. A kill of the
// local docker client stops neither every child process nor the process inside
// the container.
//
// The command stays in the process group of xdbg, so that a group signal such
// as Ctrl-C reaches it. The kill therefore stops only the direct child: sh, or
// the program that sh replaced itself with.
func (s *session) RunCommand(command string, timeout time.Duration) (string, error) {
	if command == "" {
		return "", fmt.Errorf("command required")
	}
	if s.containerExec == "" {
		return "", fmt.Errorf("container-exec not configured (pass --container-exec flag)")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()

	attempt, acceptResult, err := s.openOnce(timeout, 10*time.Second)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := exec.CommandContext(ctx, "sh", "-c", s.containerExec+" "+command)
	c.Dir = s.projectDir
	out := &commandOutput{}
	c.Stdout, c.Stderr = out, out
	c.WaitDelay = commandWaitDelay
	var killed atomic.Bool
	c.Cancel = func() error {
		err := c.Process.Kill()
		if err == nil {
			killed.Store(true)
		}
		return err
	}

	resultCh := make(chan commandResult, 1)
	done := make(chan struct{})
	var result commandResult // read it only after done is closed
	go func() {
		defer close(done)
		defer cancel()
		err := c.Run()
		// The command succeeded; only a child still holds the output pipe.
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		result = commandResult{out.String(), err}
		resultCh <- result
		switch {
		case killed.Load():
			// We gave up: that is not news.
		case err != nil:
			log.Printf("command error: %v", err)
		default:
			log.Printf("command completed: %s", command)
		}
	}()

	if err := s.waitForCommand(attempt, ready, acceptResult, resultCh, timeout, "no Xdebug connection within %s — is Xdebug enabled in the container? (check with container_status, enable with container_enable)"); err != nil {
		cancel()
		<-done
		var exited commandExitError
		switch {
		case errors.As(err, &exited):
			return "", err
		case killed.Load():
			return "", fmt.Errorf("%w\nthe command was cancelled: xdbg killed the local command process, but its child processes and the process inside the container can still be running\noutput so far: %s", err, out)
		default:
			return "", fmt.Errorf("%w\ncommand output: %s", err, out)
		}
	}
	s.mu.Lock()
	state := s.stateLocked()
	output := attempt.stdout
	s.mu.Unlock()
	if state == "stopping" || state == "no session" {
		output.take() // the command output has it already
		// Script ran to completion — collect command output. waitForCommand
		// may have received from resultCh already, so wait for done.
		select {
		case <-done:
			r := result
			if r.err != nil {
				return r.out, fmt.Errorf("%s: %w", r.out, r.err)
			}
			if r.out != "" {
				return r.out, nil
			}
			return "command completed", nil
		case <-time.After(5 * time.Second):
			return fmt.Sprintf("script ran to completion, but the command still runs; output so far: %s", out), nil
		}
	}
	return withStdout("command fired; session paused at script start — call run/step to drive", nil, output.take())
}
