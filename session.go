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

// maxInitLen limits the <init> packet of a connection. One of Xdebug is a few
// hundred bytes.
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

// defaultHandshakeTimeout bounds the DBGp handshake (the <init> packet plus the
// feature/breakpoint round trips) after Xdebug has connected.
const defaultHandshakeTimeout = 10 * time.Second

// defaultHandshakeGrace is added to the caller-side wait for a connected engine,
// so adopt's own handshake deadline always fires first and reports the failure
// instead of the caller racing it.
const defaultHandshakeGrace = 2 * time.Second

// commandExitGrace is how long RunCommand and DoRequest keep watching for a
// DBGp connection after the container command or the HTTP request ends. It
// honours an engine that connects just before that end without waiting for the
// full timeout.
const commandExitGrace = 500 * time.Millisecond

// defaultCommandWaitDelay is how long run_command and the container_* tools wait
// for the output pipe after the command exits or is killed, so a child that keeps
// the pipe open cannot block the reply.
const defaultCommandWaitDelay = time.Second

// commandOutputWait is how long run_command waits at a stop for script output
// that the engine has sent, but that is not in the command output yet.
const commandOutputWait = 500 * time.Millisecond

// defaultContainerTimeout limits a container_enable, container_disable or
// container_status command.
const defaultContainerTimeout = 30 * time.Second

// maxCommandOutput is the maximum size in bytes of the output of run_command
// and of the container_* tools.
const maxCommandOutput = maxPropertyOutput

// commandOutput collects the output of a command and keeps only its last
// maxCommandOutput bytes. It is safe to read while the command still writes.
type commandOutput struct {
	mu      sync.Mutex
	buf     []byte
	dropped bool
	total   int // bytes written
	seen    int // bytes of total that a result has shown
}

func (o *commandOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf = append(o.buf, p...)
	o.total += len(p)
	if n := len(o.buf) - maxCommandOutput; n > 0 {
		o.buf = append(o.buf[:0], o.buf[n:]...)
		o.dropped = true
	}
	return len(p), nil
}

func (o *commandOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.textLocked(o.buf)
}

// show is String for the result of a call that returns while the command still
// runs: a later report starts after this output. An incomplete UTF-8 character
// at the end waits for that report.
func (o *commandOutput) show() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	end := incompleteRune(o.buf)
	o.seen = o.total - (len(o.buf) - end)
	return o.textLocked(o.buf[:end])
}

// has reports whether the output contains each word of text, in this order.
// Other output, for example stderr, can be between the words. Empty text has
// no words to find, so it never matches: binary script output has no text.
func (o *commandOutput) has(text string) bool {
	o.mu.Lock()
	rest := cleanOutput(strings.ToValidUTF8(string(o.buf), ""))
	o.mu.Unlock()
	words := 0
	for word := range strings.FieldsSeq(text) {
		words++
		_, after, found := strings.Cut(rest, word)
		if !found {
			return false
		}
		rest = after
	}
	return words > 0
}

// hasOutput reports whether the output has any bytes.
func (o *commandOutput) hasOutput() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.buf) > 0
}

// takeUnseen returns the output that no result has shown as a result block, or
// "". Each line starts with "| ", so it cannot pass for a line of xdbg.
func (o *commandOutput) takeUnseen() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	total := o.total - o.seen
	o.seen = o.total
	if total == 0 {
		return ""
	}
	kept := min(total, len(o.buf))
	text := cleanOutput(strings.ToValidUTF8(string(o.buf[len(o.buf)-kept:]), ""))
	var out strings.Builder
	fmt.Fprintf(&out, "--- command output (%d bytes) ---\n", total)
	if total > kept {
		fmt.Fprintf(&out, "[... %d bytes dropped ...]\n", total-kept)
	}
	if text != "" {
		markLines(&out, strings.TrimSuffix(text, "\n"))
	}
	out.WriteString("--- end of command output ---")
	return out.String()
}

// textLocked is buf, a part of o.buf, as the text of a result.
func (o *commandOutput) textLocked(buf []byte) string {
	out := string(buf)
	if o.dropped {
		out = strings.ToValidUTF8(out, "")
	}
	out = strings.TrimSpace(cleanOutput(out))
	if o.dropped {
		return "(truncated: earlier output dropped) " + out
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

// text is the unread output without the marks of a result block. It leaves the
// output unread.
func (b *stdoutBuffer) text() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return cleanOutput(strings.ToValidUTF8(string(b.data), ""))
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
		if text := cleanOutput(string(data)); text != "" {
			markLines(&out, strings.TrimSuffix(text, "\n"))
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
	qid       string // stable local handle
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

// describe renders the breakpoint location and filters with host paths, on one
// line.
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
	return escapeLine(s)
}

type session struct {
	mu sync.Mutex // see the lock order at engineConn
	// cur is the active engine connection, never nil: empty before the first
	// one, and kept after the last one ends, until the next adopt. others are the
	// other live ones, ordered by id. Guarded by mu.
	cur         *engineConn
	others      []*engineConn
	nextID      int // last session id given; the first session gets 1
	maxSessions int // --max-sessions
	pauseSeq    int // counts the breakpoint stops
	pending     []bp
	nextQID     int     // never reset when breakpoints are removed or cleared
	watches     []watch // persists across sessions, like pending
	nextWatchID int     // last id given; the first watch gets 1
	// captureStdout asks each engine for a copy of the script output.
	captureStdout bool
	// ready is closed when an adopt ends, and adoptErr says why it failed. The
	// tool calls wait for their own acceptAttempt.
	ready    chan struct{}
	adoptErr error

	// acceptedConn is the engine connection of acceptAttempt between Accept and
	// adopt taking it over. A caller cancellation closes it so a late adopt
	// cannot leave an orphan session. Guarded by mu, like the three below.
	acceptedConn  net.Conn
	acceptAttempt *acceptAttempt              // the last call that waited for an engine of its own
	waiting       map[*acceptAttempt]struct{} // every waiting call
	joining       map[net.Conn]struct{}       // accepted, not yet published
	openMu        writeLock                   // serializes opening the listener
	portBusy      bool                        // run or step could not open it last time; guarded by openMu
	rejecting     atomic.Int64                // rejections that wait for <init>
	// setupMu keeps pending as it is while a connection is set up: the setup
	// holds it for reading from its copy of the list until it is published,
	// and every change of the list holds it for writing (see lockList).
	setupMu sync.RWMutex
	// setupStepTimeout limits each feature and breakpoint command of a setup.
	// Guarded by mu.
	setupStepTimeout time.Duration

	// Time limits and the lsof process. newSession sets them; only tests change
	// them, before they use the session.
	handshakeTimeout time.Duration // see defaultHandshakeTimeout
	handshakeGrace   time.Duration // see defaultHandshakeGrace
	// ctx ends when the server ends, see shutdown.go. cmds counts the shell
	// commands that run; cmdMu orders its Add before the cancel.
	ctx           context.Context
	cancel        context.CancelCauseFunc
	cmdMu         sync.Mutex
	cmds          sync.WaitGroup
	eofGrace      time.Duration // see defaultEOFGrace
	shutdownLimit time.Duration // see defaultShutdownLimit

	// commandDoneWait is how long RunCommand waits for the exit of a command
	// whose script has ended.
	commandDoneWait  time.Duration
	commandWaitDelay time.Duration // see defaultCommandWaitDelay
	containerTimeout time.Duration // see defaultContainerTimeout
	lsofGrace        time.Duration // see defaultLsofGrace
	lsofCommand      func(ctx context.Context, args ...string) *exec.Cmd

	dbgAddr string       // "host:port" where Xdebug connects (e.g. "0.0.0.0:9003")
	ln      net.Listener // non-nil only while the ephemeral listener is open; guarded by mu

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
	// lock because adopt holds mu for the whole handshake.
	rejMu        sync.Mutex
	rejected     int
	lastRejected string // time, fileuri, appid and idekey of the last one

	// Ends that wait for status, see takeReports. Guarded by repMu.
	repMu          sync.Mutex
	reports        []lateReport
	reportsDropped int
	running        []*lateCommand // outlasted their calls
}

func newSession(localRoot, dockerRoot string) *session {
	localRoot = path.Clean(localRoot)
	if dockerRoot != "" {
		dockerRoot = path.Clean(dockerRoot)
	}
	s := &session{
		openMu:      make(writeLock, 1),
		ready:       make(chan struct{}),
		localRoot:   localRoot,
		dockerRoot:  dockerRoot,
		maxSessions: 1, // the mcp command sets --max-sessions

		setupStepTimeout: setupStepTimeout,
		handshakeTimeout: defaultHandshakeTimeout,
		handshakeGrace:   defaultHandshakeGrace,
		eofGrace:         defaultEOFGrace,
		shutdownLimit:    defaultShutdownLimit,
		commandDoneWait:  5 * time.Second,
		commandWaitDelay: defaultCommandWaitDelay,
		containerTimeout: defaultContainerTimeout,
		lsofGrace:        defaultLsofGrace,
		lsofCommand:      lsofCommand,
	}
	s.cur = newEngineConn(s, nil)
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	return s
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
	s.countRejected(who)
	// The deferred close comes last: whoever sees it also sees the count.
	log.Printf("DBGp: rejected extra connection from %s (limit %d): fileuri=%s%s", c.RemoteAddr(), max(1, s.maxSessions), who, unreadable)
}

func (s *session) countRejected(who string) {
	s.rejMu.Lock()
	defer s.rejMu.Unlock()
	s.rejected++
	s.lastRejected = time.Now().Format("15:04:05") + " " + who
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

// cleanOutput removes terminal control characters from the output of a script
// or a command. CR and CRLF become line breaks; tabs stay.
func cleanOutput(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(outputRune, strings.ReplaceAll(s, "\r", "\n"))
}

// printableRune is a strings.Map filter that drops control and other
// non-printing characters.
func printableRune(r rune) rune {
	if !unicode.IsPrint(r) {
		return -1
	}
	return r
}

// busyReasonLocked says what blocks a new session and what to do. A script
// that runs counts first. s.mu must be held.
func (s *session) busyReasonLocked() string {
	reason := "another call is waiting for an engine"
	for _, c := range s.liveConnsLocked() {
		switch c.currentState() {
		case "running", "unknown":
			return "the script may still run: check status, or call detach or stop first"
		case "stopping":
			reason = "the script has finished: call detach or stop first"
		default: // started, break
			reason = "the session is paused: call detach or stop first"
		}
	}
	return reason
}

// acquireListener tries to open the DBGp port. With one session, when our own
// listener is already open or the session is live, it tells the caller to
// finish or stop the existing session. If another
// process holds the port, it polls every 200ms for up to portWait, then reports
// who is holding it (via lsof when available).
func (s *session) acquireListener(ctx context.Context, portWait time.Duration) (net.Listener, error) {
	s.mu.Lock()
	if s.maxSessions <= 1 && (s.ln != nil || s.cur.live()) {
		reason := s.busyReasonLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("debug session already active — %s", reason)
	}
	s.mu.Unlock()

	deadline := time.Now().Add(portWait)
	// A port of 0 asks the OS to pick a free port, so it can never conflict with
	// another process. Skip the conflict check then.
	_, port, portErr := net.SplitHostPort(s.dbgAddr)
	probe := portErr != nil || port != "0"
	for {
		if ctx.Err() != nil {
			return nil, s.waitError()
		}
		// On macOS Go sets SO_REUSEADDR, so net.Listen succeeds even when
		// another process is listening on an overlapping address (specific vs
		// wildcard) — we'd open a "ghost" listener that never receives
		// connections. Check first so we detect the conflict and wait for the
		// port to actually be free. lsof is slow, so it runs only when the
		// cheap check finds something to confirm and name.
		if probe && mayBeHeld(s.dbgAddr) {
			holder, namedPort, err := s.findHolder(ctx, s.dbgAddr, deadline)
			// A stalled lsof, or an lsof with no line for the port, cannot clear
			// the suspicion, so the port stays busy. A line for the port that
			// does not conflict clears it: the holder is on another address.
			if holder != "" || err != nil || !namedPort {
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
			holder, _, _ := s.findHolder(ctx, s.dbgAddr, deadline) //nolint:errcheck // the port is busy with or without a name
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
// wildcard, every holder does. A name it cannot read is no holder.
func conflicts(bindHost, name string) bool {
	host, ok := lsofHost(name)
	if !ok {
		return false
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

// defaultLsofGrace is the least time lsof gets to name a holder, even when
// portWait is (almost) used up.
const defaultLsofGrace = 2 * time.Second

// lsofCommand builds the lsof process.
func lsofCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "lsof", args...)
}

// findHolder runs portHolder with a time limit that keeps acquireListener from
// running more than s.lsofGrace past deadline.
func (s *session) findHolder(ctx context.Context, addr string, deadline time.Time) (string, bool, error) {
	limit := min(lsofTimeout, max(time.Until(deadline), s.lsofGrace))
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return s.portHolder(ctx, addr)
}

// portHolder uses lsof to identify the process listening on addr's port that
// would take the connection addr's listener wants, so binding a specific
// --listen-addr does not report a debugger on another address as busy. Returns a
// human-readable string (COMMAND PID USER), or "" when nothing conflicts or lsof
// is unavailable, and whether lsof had any line for the port. The error is
// non-nil only when ctx ended before lsof did.
func (s *session) portHolder(ctx context.Context, addr string) (string, bool, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false, nil
	}
	// lsof -n prints numeric addresses, so compare the one net.Listen binds.
	if tcp, err := net.ResolveTCPAddr("tcp", addr); err == nil && tcp.IP != nil {
		host = (&net.IPAddr{IP: tcp.IP, Zone: tcp.Zone}).String()
	}
	cmd := s.lsofCommand(ctx, "-nP", "-iTCP:"+port, "-sTCP:LISTEN")
	cmd.WaitDelay = 100 * time.Millisecond

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	// Wait in the background: an lsof stuck in the kernel (hung mount) cannot be
	// killed, and waiting for it here would block past the time limit.
	go func() {
		out, err := cmd.Output() // warnings on stderr are not holders
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return "", false, ctx.Err()
		}
		holder, seen := portHolderFromLsof(host, port, string(r.out))
		return holder, seen, nil
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
}

// portHolderFromLsof picks the holder in lsof's output that would take the
// connection a listener on bindHost and port wants, or "" when none does. It
// also reports whether lsof had any line for the port, conflicting or not. Only
// a line whose address ends in the port counts: BusyBox lsof ignores the options
// and lists every open file, without a header. lsof lists the holders of a port
// in its own order, so every line is read: the first one is not necessarily the
// one that matters. macOS writes the state into the NAME column
// (`127.0.0.1:9003 (LISTEN)`); Linux lsof does not.
func portHolderFromLsof(bindHost, port, out string) (string, bool) {
	seen := false
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		name := fields[len(fields)-1]
		if name == "(LISTEN)" && len(fields) > 3 {
			name = fields[len(fields)-2]
		}
		if !strings.HasSuffix(name, ":"+port) {
			continue
		}
		seen = true
		if !conflicts(bindHost, name) {
			continue
		}
		return fmt.Sprintf("%s (pid=%s user=%s)", fields[0], fields[1], fields[2]), true
	}
	return "", seen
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
	s.releaseLocked(attempt)
	if s.acceptAttempt == attempt && s.acceptedConn != nil {
		s.acceptedConn.Close() //nolint:errcheck // best-effort cancellation cleanup
		s.acceptedConn = nil
	}
	return false
}

// dropLocked closes the active connection and resets its state. s.mu must be
// held.
func (s *session) dropLocked() {
	if s.cur.live() {
		s.dropConnLocked(s.cur)
		return
	}
	s.cur.mu.Lock()
	defer s.cur.mu.Unlock()
	s.cur.dropLocked()
}

// liveLocked returns the active connection, or nil when there is none. s.mu
// must be held.
func (s *session) liveLocked() *engineConn {
	if !s.cur.live() {
		return nil
	}
	return s.cur
}

// current returns s.cur.
func (s *session) current() *engineConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// failHandshakeLocked drops the connection after a failed DBGp handshake and
// wakes the waiters with an error. s.mu must be held.
func (s *session) failHandshakeLocked(step string, err error) {
	log.Printf("%s: %v", step, err)
	s.dropLocked()
	s.adoptErr = handshakeFailure(step, err)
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

// cmd sends one DBGp command to the active session and returns its response. It
// does not hold s.mu while waiting, so another MCP call (e.g. stop) can run at
// the same time.
func (s *session) cmd(name, args string) (*xResp, string, error) {
	return s.cmdID(0, name, args)
}

// cmdID is cmd for session id.
func (s *session) cmdID(id int, name, args string) (*xResp, string, error) {
	c, unlock, err := s.lockConn(id, false)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	return c.send(name, args, 0)
}

// cmdWithin is cmd with an optional deadline, without seqMu. A non-zero timeout
// bounds both the write and the wait for the reply.
func (s *session) cmdWithin(name, args string, timeout time.Duration) (*xResp, string, error) {
	return s.cmdLocked(name, args, timeout)
}

// cmdLocked sends one DBGp command to the active session without taking seqMu;
// the caller sends a control command.
func (s *session) cmdLocked(name, args string, timeout time.Duration) (*xResp, string, error) {
	// current waits for a running adopt, which holds mu.
	return s.current().send(name, args, timeout)
}

// cmdOn is cmd bound to c: it fails without sending anything when c no longer
// reads. Use it for arguments that are valid only in one engine session, such
// as breakpoint ids.
func (s *session) cmdOn(c *engineConn, name, args string) (*xResp, string, error) {
	if err := c.seqMu.RLockPaused(); err != nil {
		return nil, "", err
	}
	defer c.seqMu.RUnlock()
	return c.send(name, args, 0)
}

// dropConn drops c when it is still registered.
func (s *session) dropConn(c *engineConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.live() {
		s.dropConnLocked(c)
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

// The methods of the session tools act on the active session. Their ...Of
// forms take a session id; 0 is the active one.

func (s *session) Status() string {
	out, _ := s.statusOf(0) //nolint:errcheck // the active session always exists
	return out
}

func (s *session) statusOf(id int) (string, error) { return s.status(id, true, &taken{}) }

// status is statusOf. With reports it also shows, and drops, the unread reports
// of ended scripts and commands. t gets what no later status shows.
func (s *session) status(id int, reports bool, t *taken) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.pickLocked(id)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	out := fmt.Sprintf("state=%s\nlocation=%s\nbreakpoints=%d", c.stateLocked(), c.location(), len(s.pending))
	// The reply of stop and detach shows the output of the session that it ends.
	if n := c.stdout.size(); n > 0 && !c.ended && (!reports || !s.hasReport(c)) {
		out += fmt.Sprintf("\nstdout_buffered=%d bytes", n)
	}
	if c.lastRun != "" {
		out += "\nlast_run: " + c.lastRun
		t.session, t.lastRun = c.id, c.lastRun
		c.lastRun = ""
	}
	c.mu.Unlock()
	if s.multiLocked() {
		if id != 0 {
			out = fmt.Sprintf("session=%d\n%s", c.id, out)
		}
		lines := s.sessionLinesLocked()
		out += fmt.Sprintf("\nsessions=%d\n%s", len(lines), strings.Join(lines, "\n"))
	}
	s.rejMu.Lock()
	defer s.rejMu.Unlock()
	if s.rejected > 0 {
		out += fmt.Sprintf("\nrejected=%d\nlast_rejected=%s", s.rejected, s.lastRejected)
	}
	if reports {
		out += s.takeReports(t)
	}
	return out, nil
}

// validateHit checks the hit_value and hit_condition pair shared by line and
// exception breakpoints and returns the final hit_condition.
func validateHit(hitValue int, hitCond string) (string, error) {
	if hitValue < 0 {
		return "", fmt.Errorf("hit_value must be >= 0")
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

// lockList takes s.mu for a change of the pending list. It first waits for the
// setups that run. A setup ends at its handshake deadline, so in the worst case
// the wait is s.handshakeTimeout.
func (s *session) lockList() {
	s.setupMu.Lock()
	s.mu.Lock()
}

func (s *session) unlockList() {
	s.mu.Unlock()
	s.setupMu.Unlock()
}

// addBreakpoint appends b to the pending list. It first sets b in the engine of
// every session that is paused, the active one first, and returns the id; the id
// is "" when b is only queued. It is the engine id with one session, the handle
// with several. An id is recorded only while the connection that issued it is
// still registered. A connection that joins meanwhile gets b here too, and one
// that is replaced gets it again or leaves it queued. While a script runs, b is
// only queued for it, until applyQueued at its next stop, and note says so. A
// connection that ends during the attempt leaves b queued as well, as when
// there is no session at all (#239).
func (s *session) addBreakpoint(b bp) (id string, applied bool, note string, _ error) {
	s.lockList()
	defer s.unlockList()
	tried := map[*engineConn]bool{}
	var engineID string
	var engineErr error
	for {
		conns := s.liveConnsLocked()
		if i := slices.Index(conns, s.cur); i > 0 {
			conns = slices.Insert(slices.Delete(conns, i, i+1), 0, s.cur)
		}
		i := slices.IndexFunc(conns, func(c *engineConn) bool {
			state := c.currentState()
			return !tried[c] && (state == "started" || state == "break")
		})
		if i < 0 {
			break
		}
		c := conns[i]
		s.unlockList()
		r, _, err := s.cmdOn(c, "breakpoint_set", b.setArgs())
		s.lockList()
		if isRefusal(err) {
			continue // a run started meanwhile
		}
		tried[c] = true
		registered := c.live() && slices.Contains(s.liveConnsLocked(), c)
		switch {
		case errors.Is(err, errNoSession):
			// The connection ended during the attempt, for example while
			// this set waited for the gate. Nothing was sent, so
			// b stays queued for the next session (#239).
		case err != nil && (registered || s.liveLocked() == nil):
			engineErr = err
			if registered {
				c.setEngineBP(b.qid, engineBP{err: err.Error()})
			}
		case err == nil && registered:
			c.setEngineBP(b.qid, engineBP{id: r.ID})
			if engineID == "" {
				engineID, applied = escapeLine(r.ID), true
			}
		}
	}
	// An engine error without any success changes nothing.
	if !applied && engineErr != nil {
		for c := range tried {
			c.forgetBP(b.qid)
		}
		return "", false, "", engineErr
	}
	several := s.multiLocked()
	conns := s.liveConnsLocked()
	if len(conns) == 0 {
		conns = []*engineConn{s.cur}
	}
	for _, c := range conns {
		state := c.currentState()
		if state != "running" && state != "unknown" {
			continue
		}
		switch {
		case several:
			note += fmt.Sprintf("\nnote: session %d gets the breakpoint at its next stop, if its script stops again (state=%s)", c.id, state)
		default:
			note += fmt.Sprintf("\nnote: the script is running (state=%s); the current session gets the breakpoint at its next stop, if the script stops again", state)
		}
	}
	s.pending = append(s.pending, b)
	switch {
	case !applied:
		return "", false, note, nil
	case several:
		return b.qid, true, note, nil
	}
	return engineID, true, note, nil
}

// applyQueued brings c up to date with the list. It removes the breakpoints of
// removeIDs, then sets every one that c has no answer for, such as one that was
// set while its script ran. It sends nothing unless c is paused. The
// caller holds c.seqMu for writing and no other lock. It returns the note lines
// for the result, each after a line break.
func (s *session) applyQueued(c *engineConn) string {
	if state := c.currentState(); !c.live() || state != "break" && state != "started" {
		return ""
	}
	c.mu.Lock()
	removed := c.removeIDs
	c.removeIDs = nil
	c.mu.Unlock()
	var kept strings.Builder
	for _, id := range removed {
		if _, _, err := c.send("breakpoint_remove", "-d "+id, 0); err != nil {
			fmt.Fprintf(&kept, "\nnote: removed breakpoint %s is still set in the engine: %s",
				escapeLine(id), truncateBytes(escapeLine(err.Error()), 200))
		}
	}
	s.mu.Lock()
	var queued []bp
	for _, p := range s.pending {
		if c.engineBP(p.qid) == (engineBP{}) {
			queued = append(queued, p)
		}
	}
	s.mu.Unlock()
	var active []string
	var rejected strings.Builder
	for _, p := range queued {
		r, _, err := c.send("breakpoint_set", p.setArgs(), 0)
		if r == nil {
			log.Printf("session %d: breakpoint %s stays queued: %v", c.id, p.qid, err)
			fmt.Fprintf(&kept, "\nnote: the connection ended before breakpoint %s %s was set: %s",
				p.qid, p.describe(s.toHost), truncateBytes(escapeLine(err.Error()), 200))
			break
		}
		answer := engineBP{id: r.ID}
		if err != nil {
			answer = engineBP{err: err.Error()}
		}
		// breakpoint_remove and breakpoint_clear take a queued entry without
		// the gate. They hold s.mu, so the check and the record are one step.
		s.mu.Lock()
		listed := slices.ContainsFunc(s.pending, func(q bp) bool { return q.qid == p.qid })
		if listed {
			c.setEngineBP(p.qid, answer)
		}
		s.mu.Unlock()
		switch {
		case !listed && err == nil:
			if _, _, err := c.send("breakpoint_remove", "-d "+r.ID, 0); err != nil {
				log.Printf("session %d: removed breakpoint %s is still set: %v", c.id, p.qid, err)
			}
		case listed && err != nil:
			fmt.Fprintf(&rejected, "\nnote: the engine rejected breakpoint %s %s: %s",
				p.qid, p.describe(s.toHost), truncateBytes(escapeLine(err.Error()), 200))
		case listed:
			active = append(active, p.qid)
		}
	}
	if len(active) == 0 {
		return kept.String() + rejected.String()
	}
	return kept.String() + "\nnote: queued breakpoints are active now: " + strings.Join(active, ", ") + rejected.String()
}

// withNotes adds the notes of applyQueued to err, so that the caller of a
// command that could not be sent sees why the connection ended.
func withNotes(err error, notes string) error {
	if notes == "" {
		return err
	}
	return fmt.Errorf("%w%s", err, notes)
}

// whenApplied tells when a queued breakpoint takes effect. The note of a running
// script says it itself.
func whenApplied(runningNote string) string {
	if runningNote != "" {
		return ""
	}
	return " (applied on next session)"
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
	id, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("breakpoint queued %s %s%s%s%s", b.qid, b.describe(s.toHost), whenApplied(queuedNote), note, queuedNote), nil
	}
	return fmt.Sprintf("breakpoint set id=%s %s%s%s", id, b.describe(s.toHost), note, queuedNote), nil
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
	id, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("exception breakpoint queued %q%s%s", name, whenApplied(queuedNote), queuedNote), nil
	}
	return fmt.Sprintf("exception breakpoint set id=%s %s (subclasses match; caught and uncaught both stop at the throw point)%s", id, name, queuedNote), nil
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
	id, applied, queuedNote, err := s.addBreakpoint(b)
	if err != nil {
		return "", err
	}
	if !applied {
		return fmt.Sprintf("function breakpoint queued %s%s%s", b.describe(identity), whenApplied(queuedNote), queuedNote), nil
	}
	return fmt.Sprintf("function breakpoint set id=%s %s%s", id, b.describe(identity), queuedNote), nil
}

func (s *session) BreakpointList() (string, error) { return s.breakpointListOf(0) }

func (s *session) breakpointListOf(id int) (string, error) {
	s.mu.Lock()
	c, err := s.pickLocked(id)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	// With several sessions only the local list has one id per breakpoint.
	if id == 0 && s.multiLocked() {
		defer s.mu.Unlock()
		return s.handleListLocked(), nil
	}
	hasConn, several := c.live(), s.multiLocked()
	s.mu.Unlock()
	var b strings.Builder
	if several {
		fmt.Fprintf(&b, "session=%d\n", c.id)
	}
	header := b.Len()
	note := ""
	if hasConn {
		r, _, err := s.cmdID(id, "breakpoint_list", "")
		switch {
		case isRefusal(err):
			note = "note: breakpoints that the engine has are not listed: " + err.Error() + "\n"
			r = &xResp{}
		case err != nil:
			return "", err
		}
		s.mu.Lock()
		for _, e := range r.Breakpoints {
			id := e.ID
			// With several sessions only the handle is a public id.
			if several {
				c.mu.Lock()
				id = c.handleOfLocked(id)
				c.mu.Unlock()
			}
			fmt.Fprintf(&b, "id=%s %s %s hits=%d\n", escapeLine(id), escapeLine(e.State), describeEngineBkpt(e, s.toHost), e.HitCount)
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, err = s.pickLocked(id); err != nil {
		return "", err
	}
	for _, p := range s.pending {
		if e := c.engineBP(p.qid); e.err != "" {
			fmt.Fprintf(&b, "rejected %s %s: %s\n", p.qid, p.describe(s.toHost), e.err)
		} else if !c.live() || e.id == "" {
			fmt.Fprintf(&b, "queued %s %s\n", p.qid, p.describe(s.toHost))
		}
	}
	b.WriteString(note)
	if b.Len() == header {
		b.WriteString("(none)")
	}
	return b.String(), nil
}

// handleListLocked lists the breakpoints of all sessions by handle. s.mu must be
// held.
func (s *session) handleListLocked() string {
	var b strings.Builder
	conns := s.liveConnsLocked()
	for _, p := range s.pending {
		applied := false
		var rejected strings.Builder
		for _, c := range conns {
			e := c.engineBP(p.qid)
			applied = applied || e.id != ""
			if e.err != "" {
				fmt.Fprintf(&rejected, "rejected %s %s (session %d): %s\n", p.qid, p.describe(s.toHost), c.id, e.err)
			}
		}
		if applied {
			fmt.Fprintf(&b, "id=%s %s\n", p.qid, p.describe(s.toHost))
		} else if rejected.Len() == 0 {
			fmt.Fprintf(&b, "queued %s %s\n", p.qid, p.describe(s.toHost))
		}
		b.WriteString(rejected.String())
	}
	if b.Len() == 0 {
		return "(none)"
	}
	b.WriteString("(all sessions; for the hit counts of one, pass session)\n")
	return b.String()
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

func (s *session) BreakpointRemove(id string) (string, error) { return s.breakpointRemoveOf(0, id) }

func (s *session) breakpointRemoveOf(sessionID int, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("id required")
	}
	s.lockList()
	target, err := s.pickLocked(sessionID)
	if err != nil {
		s.unlockList()
		return "", err
	}
	if s.multiLocked() {
		if sessionID != 0 {
			s.unlockList()
			return "", fmt.Errorf("breakpoints are global: breakpoint_remove removes from every session; call it again without session")
		}
		return s.removeFromAllUnlock(id)
	}
	found, qid, engineID := false, "", id
	for _, p := range s.pending {
		if e := target.engineBP(p.qid); p.qid == id || e.id == id {
			found, qid, engineID = true, p.qid, e.id
			break
		}
	}
	if engineID != "" {
		if err := validateBreakpointID(engineID); err != nil {
			s.unlockList()
			return "", err
		}
	}
	c := s.liveLocked()
	// Without an engine command, update the list in this critical section, so
	// adopt cannot apply the entry in between.
	if found && (c == nil || engineID == "") {
		s.removePendingLocked(qid)
		s.unlockList()
		return "removed " + id, nil
	}
	s.unlockList()
	if c == nil {
		return "", fmt.Errorf("no active session")
	}
	_, _, err = s.cmdOn(c, "breakpoint_remove", "-d "+engineID)
	s.lockList()
	defer s.unlockList()
	now := s.liveLocked()
	replaced := now != nil && now != c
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
	if !found {
		return "removed " + id, nil
	}
	// A session that joined during the removal has the entry too.
	if s.multiLocked() {
		c.forgetBP(qid)
		removals := s.takeBPsLocked(qid)
		s.removePendingLocked(qid)
		s.unlockList()
		defer s.lockList()
		return "removed " + id + s.removeFromEngines(removals), nil
	}
	s.removePendingLocked(qid)
	return "removed " + id, nil
}

// removeFromAllUnlock removes the breakpoint with handle qid from every session.
// The caller holds the list lock (lockList); it is released.
func (s *session) removeFromAllUnlock(qid string) (string, error) {
	if !slices.ContainsFunc(s.pending, func(p bp) bool { return p.qid == qid }) {
		defer s.unlockList()
		for _, p := range s.pending {
			for _, c := range s.liveConnsLocked() {
				if c.engineBP(p.qid).id == qid {
					return "", fmt.Errorf("%s is an engine id; with several sessions use the handle (%s for %s)", qid, p.qid, p.describe(s.toHost))
				}
			}
		}
		return "", fmt.Errorf("no breakpoint %q; see breakpoint_list", qid)
	}
	removals := s.takeBPsLocked(qid)
	s.removePendingLocked(qid)
	s.unlockList()
	return "removed " + qid + s.removeFromEngines(removals), nil
}

// engineRemoval is a breakpoint that one engine still has.
type engineRemoval struct {
	c  *engineConn
	id string
}

// takeBPsLocked forgets the answers for qid in every session and returns what
// the engines have. s.mu must be held.
func (s *session) takeBPsLocked(qid string) []engineRemoval {
	var out []engineRemoval
	for _, c := range s.liveConnsLocked() {
		if id := c.engineBP(qid).id; validateBreakpointID(id) == nil {
			out = append(out, engineRemoval{c, id})
		}
		c.forgetBP(qid)
	}
	return out
}

// removeFromEngines sends the removals and returns a note for every session that
// has not removed them. A running one removes them at its next stop.
func (s *session) removeFromEngines(removals []engineRemoval) string {
	var notes strings.Builder
	failed := map[*engineConn]bool{}
	for _, r := range removals {
		_, _, err := s.cmdOn(r.c, "breakpoint_remove", "-d "+r.id)
		if err == nil {
			continue
		}
		var note string
		switch {
		case !r.c.live():
			note = fmt.Sprintf("\nnote: session %d lost the connection during the removal; its breakpoints may stay in the engine", r.c.id)
		case isRefusal(err):
			r.c.mu.Lock()
			r.c.removeIDs = append(r.c.removeIDs, r.id)
			r.c.mu.Unlock()
			note = fmt.Sprintf("\nnote: session %d can still stop at a removed breakpoint one time; xdbg removes it at the next stop of the session", r.c.id)
		default:
			note = fmt.Sprintf("\nnote: session %d keeps the breakpoint: %s", r.c.id, truncateBytes(escapeLine(err.Error()), 200))
		}
		if !failed[r.c] {
			failed[r.c] = true
			notes.WriteString(note)
		}
	}
	return notes.String()
}

// removePendingLocked drops the pending entry with handle qid, if it is still
// listed: the list can change while s.mu is not held. Caller holds s.mu.
func (s *session) removePendingLocked(qid string) {
	if i := slices.IndexFunc(s.pending, func(p bp) bool { return p.qid == qid }); i >= 0 {
		s.pending = slices.Delete(s.pending, i, i+1)
		s.cur.forgetBP(qid)
		for _, c := range s.others {
			c.forgetBP(qid)
		}
	}
}

// BreakpointClearAll removes every breakpoint: queued (not yet applied) and
// applied (active in the engine). Safe to call with or without an active session.
func (s *session) BreakpointClearAll() (string, error) {
	// The gate comes first: a session that is replaced during this wait has the
	// entries applied again, and the snapshot below must see that.
	var refused error
	for {
		s.lockList()
		if s.multiLocked() {
			return s.clearAllSessionsUnlock()
		}
		s.unlockList()
		gated, unlock, err := s.lockConn(0, false)
		refused = err
		s.lockList()
		if !s.multiLocked() {
			if err != nil {
				break
			}
			// The removals go through the gate of the connection that gets them.
			if s.cur == gated {
				defer unlock()
				break
			}
		}
		s.unlockList()
		if err == nil {
			unlock()
		}
	}
	type appliedBP struct {
		bp bp
		id string // engine id
	}
	var applied []appliedBP
	for _, p := range s.pending {
		if id := s.cur.engineBP(p.qid).id; id != "" {
			if err := validateBreakpointID(id); err != nil {
				s.unlockList()
				return "", err
			}
			applied = append(applied, appliedBP{p, id})
		}
	}
	c := s.liveLocked()
	// A running script keeps the applied breakpoints, so a refused clear changes
	// nothing. Queued entries need no engine command.
	if refused != nil && c != nil && len(applied) > 0 {
		s.unlockList()
		return "", refused
	}
	// Empty the list in the same critical section, so adopt cannot apply an
	// entry that is about to go.
	pending := s.pending
	s.pending = nil
	for _, p := range pending {
		s.cur.forgetBP(p.qid)
	}
	s.unlockList()
	// If a session is active, tell the engine to drop each applied breakpoint.
	// The ids belong to c: a replacement engine must not receive them. A
	// breakpoint that the engine does not remove stays in the engine, so the
	// reply names it.
	out := fmt.Sprintf("cleared %d breakpoint(s)", len(pending))
	lost := false
	for _, a := range applied {
		if c == nil {
			break
		}
		_, _, err := c.send("breakpoint_remove", "-d "+a.id, 0)
		if err == nil {
			continue
		}
		if c.live() {
			out += fmt.Sprintf("\nnote: the engine did not remove breakpoint %s %s: %s",
				a.bp.qid, a.bp.describe(s.toHost), truncateBytes(escapeLine(err.Error()), 200))
			continue
		}
		lost = true
		break
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := c != nil && s.liveLocked() != nil && s.liveLocked() != c
	if lost && !replaced {
		out += fmt.Sprintf("\nnote: session %d lost the connection during the clear; its breakpoints may stay in the engine", c.id)
	}
	if replaced {
		out += "\nnote: the session was replaced during the clear; breakpoints of the new session stay (see breakpoint_list)"
	}
	return out, nil
}

// clearAllSessionsUnlock removes every breakpoint from several sessions. The
// caller holds the list lock (lockList); it is released.
func (s *session) clearAllSessionsUnlock() (string, error) {
	pending := s.pending
	var removals []engineRemoval
	for _, p := range pending {
		removals = append(removals, s.takeBPsLocked(p.qid)...)
	}
	s.pending = nil
	s.unlockList()
	return fmt.Sprintf("cleared %d breakpoint(s)%s", len(pending), s.removeFromEngines(removals)), nil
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
func (s *session) WatchList() (string, error) { return s.watchListOf(0) }

func (s *session) watchListOf(id int) (string, error) {
	if _, err := s.pick(id); err != nil {
		return "", err
	}
	// A running script only refuses the values, not the list.
	c, unlock, refused := s.lockConn(id, false)
	if refused == nil {
		defer unlock()
	}
	s.mu.Lock()
	ws := append([]watch(nil), s.watches...)
	s.mu.Unlock()
	paused := false
	if refused == nil {
		c.mu.Lock()
		paused = c.live() && c.state == "break"
		c.mu.Unlock()
	}
	if len(ws) == 0 {
		return "(no watches)", nil
	}
	if paused {
		return c.watchesLocked(ws), nil
	}
	var b strings.Builder
	for _, w := range ws {
		fmt.Fprintf(&b, "[%d] %s\n", w.id, escapeLine(w.expr))
	}
	b.WriteString("(not paused; values are shown after the next run/step)")
	return b.String(), nil
}

// watchesLocked evaluates a snapshot of the watches and renders the watches
// block. It returns "" when the snapshot is empty. The caller holds c.seqMu for
// reading or writing. An error in one watch is shown in its line and does not
// stop the other watches.
func (c *engineConn) watchesLocked(ws []watch) string {
	if len(ws) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("watches:")
	for _, w := range ws {
		fmt.Fprintf(&b, "\n  [%d] %s = ", w.id, escapeLine(w.expr))
		p, err := c.evalPropLocked(w.expr)
		switch {
		case err != nil:
			// An engine error is escaped already; other errors of send are not.
			// A second call changes nothing.
			b.WriteString(escapeLine(err.Error()))
		case p == nil:
			b.WriteString("(no result)")
		default:
			fmt.Fprintf(&b, "(%s) %s", typeLabel(*p), truncateBytes(summarize(*p), maxWatchValueBytes))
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
func (s *session) step(cmd string, withLocals bool) (string, error) {
	return s.stepOf(s.ctx, 0, cmd, withLocals)
}

func (s *session) stepOf(ctx context.Context, id int, cmd string, withLocals bool) (out string, err error) {
	if cmd == "break" {
		c, err := s.pick(id)
		if err != nil {
			return "", err
		}
		c.mu.Lock()
		async := c.asyncBreak
		c.mu.Unlock()
		if !async {
			return "", fmt.Errorf("engine does not support async break (supports_async=0)")
		}
		// Pause is a control command that bypasses seqMu, so it is sent also
		// while a run is pending. It takes no output: it would steal it from
		// that run.
		r, _, err := c.send("break", "", controlTimeout)
		if err != nil {
			return "", err
		}
		multi := s.multi()
		// The DBGp reply to break has only success, no status: the pending
		// call reports the stop.
		if r.Status == "" {
			if r.Success == "0" {
				return "", errors.New(`the engine did not accept break (success="0")`)
			}
			out = "pause sent; if a run or step is pending, that call reports where the script stops"
			if multi {
				out += fmt.Sprintf("\nsession=%d", c.id)
			}
			return out, nil
		}
		c.mu.Lock()
		out = c.stepOutputLocked(r, multi)
		c.mu.Unlock()
		if withLocals && r.Status == "break" {
			out += "\n" + c.stepLocalsLocked()
		}
		return out, nil
	}
	since := s.pauses()
	// Hold the write lock across the step and the optional locals lookup, so
	// another command cannot run between them. Refused while a continuation has
	// no reply: the engine would queue cmd and resume the script past its next
	// stop.
	c, unlock, err := s.lockConn(id, true)
	if err != nil {
		return "", fmt.Errorf("%s: %w", cmd, err)
	}
	// Before continuation, which drops an unread last_run.
	if s.callCancelled(ctx) {
		unlock()
		return "", errCancelled
	}
	output := c.output()
	early := false
	defer func() {
		if !early && !errors.Is(err, errCancelled) {
			out, err = withStdout(out, err, output.take())
		}
	}()
	out, early, err = s.continuation(ctx, c, unlock, since, func(cancelled func() bool) (string, error) {
		// A stop that no run or step reported, such as a late reply, can have
		// left a breakpoint queued.
		notes := s.applyQueued(c)
		// After the send, the command cannot be taken back.
		if cancelled() {
			return "", errCancelled
		}
		r, _, err := c.send(cmd, "", 0)
		if err != nil {
			return "", withNotes(err, notes)
		}
		multi := s.multi()
		c.mu.Lock()
		out := c.stepOutputLocked(r, multi)
		c.mu.Unlock()
		if r.Status == "break" {
			notes += s.applyQueued(c)
		}
		c.setNotes(notes)
		out += notes
		if withLocals && r.Status == "break" {
			out += "\n" + c.stepLocalsLocked()
		}
		// Watches are evaluated only after a run/step that stops at a break,
		// not after pause or any other status.
		if r.Status == "break" {
			s.mu.Lock()
			ws := append([]watch(nil), s.watches...)
			s.mu.Unlock()
			if block := c.watchesLocked(ws); block != "" {
				out += "\n" + block
			}
		}
		return out, nil
	})
	return out, err
}

// pauses is the number of breakpoint stops so far.
func (s *session) pauses() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pauseSeq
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
		s = fmt.Sprintf("%s:%s", toHost(e.Filename), e.Lineno)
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
	return escapeLine(s)
}

// exceptionLocked is the exception= line of the current stop, or "". The
// message is cut at maxMsg bytes. The caller holds c.mu.
func (c *engineConn) exceptionLocked(maxMsg int) string {
	if c.excClass == "" {
		return ""
	}
	out := "exception=" + escapeLine(c.excClass)
	if c.excCode != "" {
		out += " (code " + escapeLine(c.excCode) + ")"
	}
	if c.excMsg != "" {
		out += ": " + truncateBytes(escapeLine(c.excMsg), maxMsg)
	}
	return out
}

// finishedHint adds the next step to the engine error of a finished script, when
// there are several sessions.
func (s *session) finishedHint(c *engineConn, err error) error {
	if s.multi() && c.currentState() == "stopping" {
		return fmt.Errorf("%w; the script of session %d has finished: call stop with session=%d", err, c.id, c.id)
	}
	return err
}

// stepOutputLocked renders the state, reason, location, exception details,
// fired breakpoint, return value and script-finished marker of a step/run
// response. With several sessions the fired breakpoint shows its handle. The
// caller holds c.mu.
func (c *engineConn) stepOutputLocked(r *xResp, several ...bool) string {
	out := fmt.Sprintf("state=%s reason=%s\nlocation=%s", escapeLine(r.Status), escapeLine(r.Reason), c.location())
	multi := slices.Contains(several, true)
	if multi {
		out += fmt.Sprintf("\nsession=%d", c.id)
	}
	if exception := c.exceptionLocked(500); exception != "" {
		out += "\n" + exception
	}
	if len(r.Breakpoints) == 1 {
		id := r.Breakpoints[0].ID
		if multi {
			id = c.handleOfLocked(id)
		}
		out += "\nbreakpoint=id=" + escapeLine(id) + " " + describeEngineBkpt(r.Breakpoints[0], c.s.toHost)
	}
	if r.ReturnValue != nil && len(r.ReturnValue.Props) > 0 {
		p := r.ReturnValue.Props[0]
		out += "\nreturn_value=(" + typeLabel(p) + ") " + summarize(p)
	}
	if c.shutdown {
		out += "\nnote: script is in shutdown; stack and context are not available, eval still works"
	}
	if r.Status == "stopping" {
		out += "\n(script finished)"
		if multi {
			// Xdebug holds the request of a finished script open until stop.
			out += fmt.Sprintf("\nnote: the request of session %d stays open until you call stop with session=%d; a session that waits for it cannot continue before that", c.id, c.id)
		}
	}
	return out
}

// RunToLine continues a paused session until line in file or another
// breakpoint, using a temporary DBGp breakpoint that is always removed.
func (s *session) RunToLine(file string, line int) (string, error) {
	return s.runToLineOf(s.ctx, 0, file, line)
}

func (s *session) runToLineOf(ctx context.Context, sessionID int, file string, line int) (out string, err error) {
	if file == "" || line <= 0 {
		return "", fmt.Errorf("file and line>0 required")
	}
	// Hold the write lock across breakpoint_set, run and breakpoint_remove so
	// no other command runs between them. Pause (break) bypasses seqMu and is
	// sent also while the run is pending.
	// The temporary breakpoint id is valid only on this connection.
	since := s.pauses()
	c, unlock, err := s.lockConn(sessionID, true)
	if err != nil {
		return "", fmt.Errorf("run_to_line: %w", err)
	}
	c.mu.Lock()
	if !c.live() || (c.state != "started" && c.state != "break") {
		state := c.state
		c.mu.Unlock()
		unlock()
		return "", fmt.Errorf("run_to_line needs a paused session (state=%s)", state)
	}
	cpath := s.toContainer(file)
	output := c.stdout
	c.mu.Unlock()
	// Before continuation, which drops an unread last_run.
	if s.callCancelled(ctx) {
		unlock()
		return "", errCancelled
	}
	early := false
	defer func() {
		if !early && !errors.Is(err, errCancelled) {
			out, err = withStdout(out, err, output.take())
		}
	}()
	out, early, err = s.continuation(ctx, c, unlock, since, func(cancelled func() bool) (string, error) {
		return s.runToLineBody(cancelled, c, cpath, line)
	})
	return out, err
}

// runToLineBody sends the commands of run_to_line. The caller holds c.seqMu for
// writing.
func (s *session) runToLineBody(cancelled func() bool, c *engineConn, cpath string, line int) (string, error) {
	notes := s.applyQueued(c)
	b := bp{file: cpath, line: line, temporary: true}
	r, _, err := c.send("breakpoint_set", b.setArgs(), 0)
	if err != nil {
		return "", withNotes(err, notes)
	}
	id := r.ID
	// A cancelled call does not resume the script, but it removes the breakpoint.
	if cancelled() {
		err = errCancelled
	} else {
		r, _, err = c.send("run", "", 0)
	}
	// Remove the temporary breakpoint whenever the session is still paused,
	// also when run returned an error: Xdebug leaves it disabled after a hit
	// and still armed when another breakpoint stopped first.
	unknown := false
	if id != "" {
		state := c.currentState()
		paused := c.live() && (state == "break" || state == "started")
		unknown = state == "unknown"
		if paused {
			_, _, _ = c.send("breakpoint_remove", "-d "+id, 0)
		}
	}
	if err != nil && unknown {
		return "", withNotes(fmt.Errorf("%w; the temporary breakpoint %s may still be set", err, escapeLine(id)), notes)
	}
	if err != nil {
		return "", withNotes(err, notes)
	}
	multi := s.multi()
	c.mu.Lock()
	out := c.stepOutputLocked(r, multi)
	state, curFile, curLine := c.state, c.file, c.line
	c.mu.Unlock()
	if r.Status == "stopping" {
		out += fmt.Sprintf("\nnote: the script finished before line %d", line)
	}
	if state == "break" && (curFile != s.toHost(b.file) || curLine != unknownPos && curLine != posInt(line)) {
		out += fmt.Sprintf("\nnote: stopped at another breakpoint before line %d; the temporary breakpoint was removed", line)
	}
	// After the temporary breakpoint is gone.
	if r.Status == "break" {
		notes += s.applyQueued(c)
	}
	c.setNotes(notes)
	return out + notes, nil
}

// fatalContextErr is returned by Context and PropertyGet, and reported for
// step locals, after a Fatal error break. Xdebug 3.5 crashes on context_get in
// this state, so no command is sent.
const fatalContextErr = "context not available: script is in shutdown after a fatal error (Xdebug 3.5 crashes on context_get here); use eval"

// stepLocalsLocked lists frame-0 locals with max_depth 0 and always restores
// the session default depth. The caller holds c.seqMu for writing. It does not
// return an error: the step itself succeeded, so a locals failure becomes an
// output line.
func (c *engineConn) stepLocalsLocked() string {
	c.mu.Lock()
	shutdown := c.shutdown
	c.mu.Unlock()
	if shutdown {
		return "locals: (error: " + fatalContextErr + ")"
	}
	restore := func() {
		_, _, _ = c.send("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth), 0)
	}
	if _, _, err := c.send("feature_set", "-n max_depth -v 0", 0); err != nil {
		restore()
		return "locals: (error: " + err.Error() + ")"
	}
	defer restore()
	r, _, err := c.send("context_get", "-d 0 -c 0", 0)
	if err != nil {
		return "locals: (error: " + err.Error() + ")"
	}
	return formatLocals(r.Props)
}

// formatLocals renders the short locals list for a step response.
func formatLocals(props []xProp) string {
	var b strings.Builder
	b.WriteString("locals:")
	if len(props) == 0 {
		b.WriteString(" (no variables)")
	}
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

func (s *session) Stack() (string, error) { return s.stackOf(0) }

func (s *session) stackOf(id int) (string, error) {
	c, unlock, err := s.lockConn(id, false)
	if err != nil {
		return "", err
	}
	defer unlock()
	r, _, err := c.send("stack_get", "", 0)
	if err != nil {
		return "", s.finishedHint(c, err)
	}
	several := s.multi()
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	if several {
		fmt.Fprintf(&b, "session=%d\n", c.id)
	}
	header := b.Len()
	for _, st := range r.Stacks {
		fmt.Fprintf(&b, "#%s %s  %s:%s\n", st.Level, escapeLine(st.Where), escapeLine(s.toHost(st.Filename)), st.Lineno)
	}
	if b.Len() == header {
		if c.shutdown {
			b.WriteString("(no stack: script is in shutdown after a fatal error)")
		} else {
			b.WriteString("(no stack — not paused?)")
		}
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
	return s.contextOf(0, stackDepth, context)
}

func (s *session) contextOf(id, stackDepth, context int) (string, error) {
	if err := validateContext(context); err != nil {
		return "", err
	}
	if stackDepth < 0 {
		return "", fmt.Errorf("stackDepth must be 0 or more")
	}
	// Hold the read lock across the shutdown check and context_get, so a
	// concurrent step cannot reach a Fatal error break in between.
	c, unlock, err := s.lockConn(id, false)
	if err != nil {
		return "", err
	}
	defer unlock()
	c.mu.Lock()
	shutdown := c.shutdown
	c.mu.Unlock()
	if shutdown {
		return "", errors.New(fatalContextErr)
	}
	args := "-d " + strconv.Itoa(stackDepth)
	if context != 0 {
		args += " -c " + strconv.Itoa(context)
	}
	r, _, err := c.send("context_get", args, 0)
	if err != nil {
		return "", s.finishedHint(c, err)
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

// evalPropLocked sends one DBGp eval command. The caller holds c.seqMu.
func (c *engineConn) evalPropLocked(expr string) (*xProp, error) {
	enc := base64.StdEncoding.EncodeToString([]byte(expr))
	r, _, err := c.send("eval", "-- "+enc, 0)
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

func (s *session) Eval(expr string) (string, error) { return s.evalOf(0, expr, &taken{}) }

func (s *session) evalOf(id int, expr string, t *taken) (out string, err error) {
	c, unlock, err := s.lockConn(id, false)
	if err != nil {
		return "", err
	}
	defer unlock()
	output := c.output()
	defer func() {
		block := output.take()
		t.session, t.whole = c.id, block != ""
		out, err = withStdout(out, err, block)
	}()
	p, err := c.evalPropLocked(expr)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "(no result)", nil
	}
	if p.Type == "string" && !isContainer(*p) {
		// The whole value that the engine sent: a block, or one line.
		v := decodeVal(*p)
		// The header of a block names the type; a line needs the label.
		text, sep := "("+typeLabel(*p)+") "+renderString(v), " "
		if block, ok := stringBlock(v); ok {
			text, sep = block, "\n"
		}
		if int(p.Size) > len(v) {
			text += fmt.Sprintf("%s(%d bytes, showing %d)", sep, p.Size, len(v))
		}
		return text, nil
	}
	return "(" + typeLabel(*p) + ") " + summarize(*p), nil
}

func (s *session) PropertyGet(name string, stackDepth, page, depth, maxData, context int) (string, error) {
	return s.propertyGetOf(0, name, stackDepth, page, depth, maxData, context)
}

func (s *session) propertyGetOf(id int, name string, stackDepth, page, depth, maxData, context int) (string, error) {
	if err := validateContext(context); err != nil {
		return "", err
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("name must not contain NUL")
	}
	if stackDepth < 0 {
		return "", fmt.Errorf("stackDepth must be 0 or more")
	}
	c, unlock, err := s.lockConn(id, true)
	if err != nil {
		return "", err
	}
	defer unlock()
	c.mu.Lock()
	shutdown := c.shutdown
	c.mu.Unlock()
	if shutdown {
		return "", errors.New(fatalContextErr)
	}
	if depth != defaultMaxDepth {
		if _, _, err := c.send("feature_set", "-n max_depth -v "+strconv.Itoa(depth), 0); err != nil {
			return "", err
		}
		defer func() {
			// best-effort restore: the session keeps the temporary depth otherwise
			_, _, _ = c.send("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth), 0)
		}()
	}
	args := fmt.Sprintf("-d %d", stackDepth)
	if context != 0 {
		args += " -c " + strconv.Itoa(context)
	}
	args += fmt.Sprintf(" -p %d -m %d -n %s", page, maxData, quoteArg(name))
	r, _, err := c.send("property_get", args, 0)
	if err != nil {
		return "", err
	}
	if len(r.Props) == 0 {
		return "(not found)", nil
	}
	out := formatTree(r.Props[0], depth)
	if len(out) > maxPropertyOutput {
		// A cut string block keeps its end line.
		_, rest, _ := strings.Cut(out, "\n")
		isBlock := strings.HasPrefix(rest, "--- string (")
		out = strings.ToValidUTF8(out[:maxPropertyOutput], "")
		note := "output cut at 64 KB"
		if isBlock && !strings.Contains(out, "\n--- end of string ---") {
			out = strings.TrimSuffix(out, "\n") + "\n--- end of string ---"
			note = "string and output cut at 64 KB"
		}
		out += "\n… (" + note + ")"
	}
	return out, nil
}

func (s *session) PropertySet(name, value string) (string, error) {
	return s.propertySetOf(0, name, value)
}

func (s *session) propertySetOf(id int, name, value string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("name must not contain NUL")
	}
	enc := base64.StdEncoding.EncodeToString([]byte(value))
	r, _, err := s.cmdID(id, "property_set", fmt.Sprintf("-n %s -- %s", quoteArg(name), enc))
	if err != nil {
		return "", err
	}
	if r.Success == "0" {
		return "", fmt.Errorf("property_set failed: success=\"0\"")
	}
	return escapeLine(name) + " = " + escapeLine(value), nil
}

// controlTimeout bounds the control commands (stop, detach and break), so they
// return even when a run is pending and the engine is not reading commands.
const controlTimeout = 500 * time.Millisecond

func (s *session) Detach() (string, error) { return s.end(0, "detach", "detached", &taken{}) }

func (s *session) Stop() (string, error) { return s.end(0, "stop", "stopped", &taken{}) }

// end sends the control command name to session id and drops that connection.
func (s *session) end(id int, name, done string, t *taken) (string, error) {
	c, err := s.pick(id)
	if err != nil {
		return "", err
	}
	// Read before the command: the engine closes after it, so the reader can
	// drop c before the command returns.
	s.mu.Lock()
	wasActive := c == s.cur
	several := s.multiLocked()
	s.mu.Unlock()
	// Set before the command: its EOF can end a pending run, whose result must
	// not come back as last_run. A failed command changes nothing here, because
	// the connection is dropped in every case.
	c.mu.Lock()
	lastRun := c.lastRun
	if c.finished {
		lastRun = "" // the script is at its end, which this command ends too
	}
	c.ended, c.lastRun = true, ""
	output := c.stdout
	c.mu.Unlock()
	// It does not take seqMu: control commands must not wait behind a hung
	// multi-command sequence or a pending run.
	if lastRun != "" {
		done += "\nlast_run: " + lastRun // no later result shows it
	}
	wasLive := c.live() // without a connection, there is none to drop
	r, _, err := c.send(name, "", controlTimeout)
	if err != nil {
		log.Printf("%s: %v", name, err) // best-effort: the engine may be mid-run
		// The session ends all the same, but the caller sees that the engine
		// refused the command. Without an answer, the note below says so.
		if r != nil {
			done += "\n" + truncateBytes(escapeLine(err.Error()), 200)
			t.whole = true
		}
	}
	// Without a response, nothing confirms what the script does now.
	c.mu.Lock()
	if wasLive && r == nil && !c.finished {
		done += "\nthe engine did not answer, so xdbg dropped the connection; the script may still run"
		t.whole = true
	}
	c.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.live() {
		s.dropConnLocked(c)
	} else if c == s.cur {
		s.dropLocked()
	}
	if several && wasActive && s.cur != c && s.cur.live() {
		s.cur.mu.Lock()
		state, lastRun := s.cur.stateLocked(), s.cur.lastRun
		s.cur.mu.Unlock()
		done += fmt.Sprintf("\nactive session is now %d (state=%s)", s.cur.id, state)
		// Nobody waits for this session: its run returned early.
		if state == "running" || lastRun != "" {
			done += fmt.Sprintf("\ncall status for its result; while it shows state=running, call status again. "+
				"If it stays running, the script still runs or waits: stop or detach with session=%d ends the session", s.cur.id)
		}
	}
	// Taken after the drop, so it has the output that came during the wait. A
	// pending run takes from the same buffer, so only one result shows it.
	block := output.take()
	// The end hides a late report of the session, so then this result alone
	// tells the end.
	t.session = c.id
	t.whole = t.whole || lastRun != "" || block != "" || s.hasReport(c)
	return withStdout(done, nil, block)
}

// errNoContainerExec refuses a command without the prefix: it would run on the host.
var errNoContainerExec = errors.New("container-exec not configured (pass --container-exec flag)")

// XdebugEnable/Disable/ContainerStatus run the user-supplied shell commands.

func (s *session) XdebugEnable() (string, error)          { return s.runShell(s.ctx, s.enableCmd) }
func (s *session) XdebugDisable() (string, error)         { return s.runShell(s.ctx, s.disableCmd) }
func (s *session) XdebugContainerStatus() (string, error) { return s.runShell(s.ctx, s.statusCmd) }

// runShell runs a container_* command. The end of callCtx stops it.
func (s *session) runShell(callCtx context.Context, cmd string) (string, error) {
	if cmd == "" {
		return "", fmt.Errorf("command not configured (pass the relevant --xdebug-*-cmd flag)")
	}
	if strings.TrimSpace(s.containerExec) == "" {
		return "", errNoContainerExec
	}
	if err := s.startCommand(); err != nil {
		return "", err
	}
	defer s.cmds.Done()
	ctx, cancel := context.WithTimeout(callCtx, s.containerTimeout)
	defer cancel()
	c, out, killed := s.shellCommand(ctx, s.containerExec+" "+cmd)
	err := runCommandProcess(ctx, c)
	switch {
	case err == nil:
		return out.String(), nil
	case s.ctx.Err() != nil:
		return "", errShutdown
	// The cancel stopped the command, or came before its start.
	case s.callCancelled(callCtx) && (killed() || errors.Is(err, context.Canceled)):
		return "", errCancelled
	case killed():
		return "", fmt.Errorf("the command did not finish within %s, so xdbg stopped it: %s\noutput so far: %s", s.containerTimeout, killedCommandNote, out)
	default:
		return "", fmt.Errorf("%s: %w", out, err)
	}
}

// killedCommandNote says what a kill of the local command does not stop.
const killedCommandNote = "xdbg killed the local command and its child processes, but the process inside the container can still be running"

// shellCommand prepares "sh -c line" in the project directory, with capped
// output and a limited wait for the output pipe. The end of ctx stops the whole
// command tree, see killTree. The returned function reports, after the Wait of
// the command, whether that stopped it.
func (s *session) shellCommand(ctx context.Context, line string) (*exec.Cmd, *commandOutput, func() bool) {
	c := exec.CommandContext(ctx, "sh", "-c", line)
	c.Dir = s.projectDir
	out := &commandOutput{}
	c.Stdout, c.Stderr = out, out
	c.WaitDelay = s.commandWaitDelay
	killTree(s.ctx, c)
	kill := c.Cancel
	var killed atomic.Bool
	c.Cancel = func() error {
		err := kill()
		if err == nil {
			killed.Store(true)
		}
		return err
	}
	// A command can exit by itself at the moment of the kill.
	return c, out, func() bool { return killed.Load() && stoppedBySignal(c) }
}

// runCommandProcess runs c, which shellCommand made with ctx. A command that
// succeeded is not an error, also when a child still holds the output pipe or
// ctx ended at the same moment.
func runCommandProcess(ctx context.Context, c *exec.Cmd) error {
	err := c.Run()
	if ctx.Err() != nil {
		killRest(c)
	}
	if c.ProcessState != nil && c.ProcessState.Success() {
		return nil
	}
	return err
}

// --- waiting for a connection ----------------------------------------------

// waitForSession blocks until the wait of attempt is over (ready) or the engine
// fails to connect. acceptResult carries the accept verdict (nil once a
// connection was accepted, before the handshake). reqDone, when non-nil,
// reports the end of the triggering HTTP request. On success it returns
// nil; otherwise it returns the handshake, request or no-connection error. It
// always releases the listener before returning, so a later listen never sees a
// stale listener, and it never leaves an orphan paused session behind.
func (s *session) waitForSession(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, reqDone <-chan requestResult, timeout time.Duration, noEngineFmt string) error {
	err := s.awaitOutcome(ctx, attempt, ready, acceptResult, reqDone, timeout, noEngineFmt)
	s.release(attempt)
	return err
}

// attemptError returns why the wait of attempt failed, or nil.
func (s *session) attemptError(attempt *acceptAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return attempt.err
}

func (s *session) awaitOutcome(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, reqDone <-chan requestResult, timeout time.Duration, noEngineFmt string) error {
	select {
	case <-ready:
		return s.attemptError(attempt)
	case err := <-acceptResult:
		if err != nil {
			return fmt.Errorf(noEngineFmt, timeout)
		}
		return s.awaitHandshake(ctx, attempt, ready)
	case res := <-reqDone:
		if res.err != nil {
			return s.requestErrorUnlessReady(ctx, attempt, ready, acceptResult, res.err)
		}
		return s.awaitExit(ctx, attempt, ready, acceptResult, fmt.Errorf("no Xdebug connection: the request finished (%s) without one — is Xdebug enabled in the container? (check with container_status, enable with container_enable)", res.status))
	case <-ctx.Done():
		return s.waitError()
	}
}

// waitForCommand waits for a debug session like waitForSession but also watches
// the container command. When the command exits before Xdebug connects, it
// returns promptly with the command output and exit status instead of waiting
// for the whole timeout, and it always releases the listener before returning.
func (s *session) waitForCommand(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, resultCh <-chan commandResult, timeout time.Duration, noEngineFmt string) error {
	err := s.awaitCommand(ctx, attempt, ready, acceptResult, resultCh, timeout, noEngineFmt)
	s.release(attempt)
	return err
}

func (s *session) awaitCommand(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, resultCh <-chan commandResult, timeout time.Duration, noEngineFmt string) error {
	select {
	case <-ready:
		return s.attemptError(attempt)
	case err := <-acceptResult:
		if err != nil {
			return fmt.Errorf(noEngineFmt, timeout)
		}
		return s.awaitHandshake(ctx, attempt, ready)
	case res := <-resultCh:
		return s.awaitCommandExit(ctx, attempt, ready, acceptResult, res)
	case <-ctx.Done():
		return s.waitError()
	}
}

// awaitCommandExit is called when the container command exits before an engine
// connected. It reports the command's own outcome: a command failure with its
// output and exit status, or a success without Xdebug with the output.
func (s *session) awaitCommandExit(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, res commandResult) error {
	return s.awaitExit(ctx, attempt, ready, acceptResult, commandOutcomeError(res))
}

// awaitExit is called when the triggering command or request ends before the
// session is ready. It grants commandExitGrace for an engine that connected just
// before the end, then returns noEngine.
func (s *session) awaitExit(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error, noEngine error) error {
	select {
	case <-ready:
		return s.attemptError(attempt)
	case err := <-acceptResult:
		if err == nil {
			return s.awaitHandshake(ctx, attempt, ready)
		}
		// Accept failed (deadline or listener close): no engine connected.
		return noEngine
	case <-ctx.Done():
		return s.waitError()
	case <-time.After(commandExitGrace):
	}
	// The grace expired, but a connection accepted right at the boundary may
	// still be adopted after this returns — the orphan-session failure #27
	// fixed for the other paths. Settle the accept goroutine first so no path
	// reports noEngine while a live session remains.
	connected, err := s.settleAccepted(ctx, attempt, ready, acceptResult)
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
func (s *session) settleAccepted(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}, acceptResult <-chan error) (connected bool, err error) {
	// Close the listener if no handshake is in progress, so a pending Accept
	// reports instead of returning a connection after we have decided. Do not
	// block on s.mu: adopt may hold it for the whole handshake, and a stuck
	// boundary engine must not delay the result. When adopt holds s.mu a
	// connection was already accepted, so acceptResult reports it below.
	s.releaseIfIdle(attempt)
	select {
	case <-ready:
		return s.adoptedSession(attempt)
	case err := <-acceptResult:
		if err == nil {
			if herr := s.awaitHandshake(ctx, attempt, ready); herr != nil {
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
			return s.adoptedSession(attempt)
		default:
		}
		return false, nil
	}
}

// adoptedSession reports the outcome of an adopt that has finished (ready
// closed). connected is true when the handshake succeeded — a session was
// established, even if a breakpoint-less script already ran to completion —
// and err is the handshake error when it failed.
func (s *session) adoptedSession(attempt *acceptAttempt) (connected bool, err error) {
	if herr := s.attemptError(attempt); herr != nil {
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

// awaitHandshake waits for the wait of attempt to end after Xdebug connected.
// adopt bounds the handshake with s.handshakeTimeout, so this wait is bounded
// too; the grace only covers scheduler delay. If adopt still has not finished,
// the accepted connection is dropped so no orphan paused session remains. A
// published connection whose script still runs stays: the call waits for it
// until its own timeout (see autoRun), and then reports it as running.
func (s *session) awaitHandshake(ctx context.Context, attempt *acceptAttempt, ready <-chan struct{}) error {
	select {
	case <-ready:
		return s.attemptError(attempt)
	case <-time.After(s.handshakeTimeout + s.handshakeGrace):
	case <-ctx.Done():
		return s.waitError()
	}
	s.mu.Lock()
	published := attempt.first != nil
	s.mu.Unlock()
	if published {
		// The script has no breakpoints, or another session waits for it.
		select {
		case <-ready:
			return s.attemptError(attempt)
		case <-ctx.Done():
			return s.waitError()
		}
	}
	s.dropOrphan(attempt, ready)
	return fmt.Errorf("xdebug connected but the DBGp handshake did not finish within %s", s.handshakeTimeout)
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
	// Only the connection of this attempt, when there are several.
	if s.maxSessions > 1 {
		if attempt.first != nil {
			s.dropConnLocked(attempt.first)
		}
	} else if s.cur.live() {
		s.dropLocked()
	}
}

// ListenWait opens the DBGp port, blocks until the next engine connection is
// adopted, then closes the port. Use for CLI/Symfony commands launched
// separately. It also returns when another session pauses at a breakpoint after
// its engine connected (see acceptAttempt.ready).
func (s *session) ListenWait(timeout time.Duration) (string, error) {
	return s.listenWait(s.ctx, timeout)
}

// listenWait is ListenWait for the call of ctx.
func (s *session) listenWait(ctx context.Context, timeout time.Duration) (string, error) {
	attempt, acceptResult, err := s.openOnce(ctx, timeout, 10*time.Second)
	if err != nil {
		return "", err
	}
	if err := s.waitForSession(ctx, attempt, attempt.ready, acceptResult, nil, timeout, "no engine connected within %s"); err != nil {
		if errors.Is(err, errCancelled) {
			s.leave(attempt, false)
		}
		return "", err
	}
	// outcome takes the output first, so that the status does not report it as
	// buffered. The output of a script that still runs comes later.
	c, state, block := s.outcome(attempt, false)
	out, _ := s.status(0, false, &taken{}) //nolint:errcheck // the active session always exists
	if c.currentState() == "no session" {
		if note := c.unfinished(); note != "" {
			if c != s.current() { // the status above is of another session
				note = fmt.Sprintf("session %d: %s", c.id, note)
			}
			out += "\n" + note
		}
	}
	if s.multi() && (state == "break" || state == "running") {
		s.mu.Lock()
		if state == "break" {
			out += "\n" + s.pausedNoteLocked(c)
		} else {
			out += fmt.Sprintf("\nsession %d still running", c.id)
		}
		s.mu.Unlock()
	}
	return withStdout(out, nil, block)
}

// scriptLine is the last line of a run_command result: the script of the session
// that the result describes. An outside request can connect before the command.
func (s *session) scriptLine(c *engineConn) string {
	if c.fileuri == "" {
		return ""
	}
	return "\nscript: " + cleanClientText(s.toHost(c.fileuri), 256)
}

// RunCommand executes a command inside the container (e.g. a Symfony console
// command) and waits for the resulting Xdebug connection. Like doAndWait but
// for CLI commands instead of HTTP requests. When no breakpoints are set and the
// script does not stop, it runs to completion and the command output is
// returned. At a stop, the command output until then is returned. When
// breakpoints are set, the session pauses and the caller drives it with
// run/step — the command output is not available until the script finishes.
//
// When no session is established (no engine connected, or the handshake failed)
// the local command tree is killed and the error carries its output so far.
// Otherwise the command stays alive until it finishes by itself or the server
// ends. A kill of the local docker client does not stop the process inside the
// container. See shellCommand for what the kill stops.
func (s *session) RunCommand(command string, timeout time.Duration) (string, error) {
	return s.runCommand(s.ctx, command, timeout)
}

// runCommand is RunCommand for the call of callCtx.
func (s *session) runCommand(callCtx context.Context, command string, timeout time.Duration) (string, error) {
	if command == "" {
		return "", fmt.Errorf("command required")
	}
	if strings.TrimSpace(s.containerExec) == "" {
		return "", errNoContainerExec
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	attempt, acceptResult, err := s.openOnce(callCtx, timeout, 10*time.Second)
	if err != nil {
		return "", err
	}

	if err := s.startCommand(); err != nil {
		s.release(attempt)
		return "", err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	c, out, killed := s.shellCommand(ctx, s.containerExec+" "+command)

	resultCh := make(chan commandResult, 1)
	done := make(chan struct{})
	late := &lateCommand{name: command, out: out}
	var result commandResult // read it only after done is closed
	go func() {
		defer s.cmds.Done()
		defer close(done)
		defer cancel()
		err := runCommandProcess(ctx, c)
		result = commandResult{out.String(), err}
		s.commandEnded(late, err, killed() || s.ctx.Err() != nil)
		resultCh <- result
		switch {
		case killed():
			// We gave up: that is not news.
		case err != nil:
			log.Printf("command error: %v", err)
		default:
			log.Printf("command completed: %s", command)
		}
	}()

	// keep arranges the report of a command that this call leaves behind.
	keep := func() {
		if !s.keepCommand(late) && s.ctx.Err() == nil {
			s.addReport(lateReport{cmd: late})
		}
	}
	if err := s.waitForCommand(callCtx, attempt, attempt.ready, acceptResult, resultCh, timeout, "no Xdebug connection within %s — is Xdebug enabled in the container? (check with container_status, enable with container_enable)"); err != nil {
		// With a session, the command goes on.
		if errors.Is(err, errCancelled) && s.leave(attempt, true) {
			keep()
			return "", err
		}
		cancel()
		<-done
		var exited commandExitError
		switch {
		case errors.As(err, &exited):
			return "", err
		case killed():
			return "", fmt.Errorf("%w\nthe command was cancelled: %s\noutput so far: %s", err, killedCommandNote, out)
		default:
			return "", fmt.Errorf("%w\ncommand output: %s", err, out)
		}
	}
	printed := s.unreadOutput(attempt)
	c2, state, block := s.outcome(attempt, true)
	script := s.scriptLine(c2)
	if state == "running" {
		res := s.waitText("command", c2, state)
		if shown := late.out.show(); shown != "" {
			res += "\noutput so far: " + shown
		}
		keep()
		return res + script, nil
	}
	if state == "stopping" || state == "no session" {
		// The command output has the script output of block already.
		note := c2.unfinished()
		// Script ran to completion — collect command output. waitForCommand
		// may have received from resultCh already, so wait for done.
		select {
		case <-done:
		case <-time.After(s.commandDoneWait):
		case <-callCtx.Done():
			select {
			case <-done: // finished before the cancel: the result has it all
			default:
				if !s.callCancelled(callCtx) {
					<-done // the end of the server stops the command
					break
				}
				s.mu.Lock()
				// outcome has done it already when first != c2.
				if first := attempt.first; first != nil && first == c2 {
					s.expectLocked(first)
				}
				s.mu.Unlock()
				keep()
				return "", errCancelled
			}
		}
		// keepCommand alone says whether the command still runs: it can end
		// at the limit.
		if shown := late.out.show(); s.keepCommand(late) {
			if note != "" {
				return fmt.Sprintf("command fired; %s\nthe command still runs; output so far: %s%s", note, shown, script), nil
			}
			return fmt.Sprintf("script ran to completion, but the command still runs; output so far: %s%s", shown, script), nil
		}
		<-done
		r := result
		if note != "" {
			if r.err != nil {
				return "", fmt.Errorf("command fired; %s\ncommand output: %s: %w%s", note, r.out, r.err, script)
			}
			return fmt.Sprintf("command fired; %s\ncommand output: %s%s", note, r.out, script), nil
		}
		if r.err != nil {
			return r.out, fmt.Errorf("%s: %w%s", r.out, r.err, script)
		}
		if r.out != "" {
			return r.out + script, nil
		}
		return "command completed" + script, nil
	}
	res := s.waitText("command", c2, state)
	// At a stop, show the script output one time. The command output has it
	// too, with other output, for example stderr. But an outside request can
	// own the session: then the block stays, and status shows the command
	// output later. A binary block has no text to find, so it stays too.
	if state == "break" {
		switch {
		case block == "":
			waitForOutput(callCtx, late.out, "")
			if shown := late.out.show(); shown != "" {
				res += "\noutput so far: " + shown
			}
		case strings.TrimSpace(printed) != "" && waitForOutput(callCtx, late.out, printed):
			if shown := late.out.show(); shown != "" {
				res += "\noutput so far: " + shown
			}
			block = ""
		}
	}
	keep()
	return withStdout(res+script, nil, block)
}

// waitForOutput waits until out has text, or any output when text is empty,
// and reports whether it has it. The copy from the engine can be faster than
// the output pipe of the command.
func waitForOutput(ctx context.Context, out *commandOutput, text string) bool {
	match := func() bool {
		if text == "" {
			return out.hasOutput()
		}
		return out.has(text)
	}
	limit := time.After(commandOutputWait)
	for !match() {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-limit:
			return match()
		case <-ctx.Done():
			return match()
		}
	}
	return true
}
