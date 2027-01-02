package main

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// engineConn is the state of one DBGp connection. A session has one active
// engineConn (session.cur) and up to --max-sessions-1 others (session.others);
// adopt makes a new one for each connection. The last one stays current after it
// ends, so that status and the breakpoint list can still read what it left.
// Before the first connection cur is an empty engineConn without conn.
//
// Lock order, outermost first:
//
//	session.setupMu -> session.mu -> engineConn.mu -> engineConn.wmu -> engineConn.rmu -> seqGate.mu
//
// setupMu guards the breakpoint list against a setup, which talks to an engine
// while it holds it. Only the setup of a connection and a change of the list
// take it, so status, run, step, stop, detach and the replies never wait for an
// engine that is being set up.
//
// session.rejMu is a leaf below session.mu, and session.openMu is above session.mu. The
// mu of two connections is never held at once. Never take session.mu while
// engineConn.mu, wmu or rmu is held. The gate itself (seqMu, taken with
// LockPaused and RLockPaused) is held across commands: take it while no other
// lock is held; its holder can take any of the locks above. A gate holder takes
// session.mu, for example in finishRead -> applyResp and in step. So no code
// may wait on a gate while it holds session.mu: that would deadlock.
//
// session.mu guards the registry of connections and the data shared by all of
// them. engineConn.mu guards the state of one connection, so that a blocked
// connection does not block the others. wmu serializes the writes (a control
// command waits for it with a limit), rmu guards the reader bookkeeping, and one
// reader goroutine per connection, from startReader until the connection ends,
// owns reading.
type engineConn struct {
	s    *session // for the path translation, the registry and the pause events
	id   int      // session id, set before the connection is published
	conn net.Conn // nil only before the first connection
	r    *bufio.Reader
	// stepTimeout and setupDeadline limit the commands of the setup. lostStep
	// and lostErr name the command that lost the connection. All four belong to
	// the setup, which runs before the reader starts.
	stepTimeout   time.Duration
	setupDeadline time.Time
	lostStep      string
	lostErr       error
	// closed is set when the connection is dropped or replaced.
	closed atomic.Bool
	// quiet marks a run of autoRun: the reader reports no stop of it.
	quiet atomic.Bool
	// answered counts the replies to continuation commands.
	answered  atomic.Int64
	pausedSeq int // session.pauseSeq of the last breakpoint stop; guarded by session.mu
	// The next three fields decide whether the end of the connection needs a
	// report for status, see keepReportLocked. Guarded by session.mu.
	claims      int  // pending calls that report the end themselves
	awaited     bool // a result said that the script runs or is paused
	fromCommand bool // the output of a run_command command holds the script output

	mu       sync.Mutex
	state    string // "no session" | "started" | "break" | "stopping"; read it with stateLocked
	file     string // current location, host path
	line     posInt
	excClass string // exception class or PHP error from the last break, "" otherwise
	excCode  string // DBGp error code of the exception or PHP error, if any
	excMsg   string // exception or PHP error message
	shutdown bool   // stopped on "Fatal error"; stack and context are unavailable
	finished bool   // the engine reported the end of the script
	lastRun  string // result of a run or step that returned early; status shows it once
	bpNotes  string // lines of applyQueued for the current stop
	// removeIDs are the engine ids of removed breakpoints that a running script
	// could not take; applyQueued removes them. Guarded by mu.
	removeIDs []string
	dropped   bool   // the connection ended; a replaced one is only closed
	fileuri   string // script of <init>
	appid     string // process id of <init>; not unique across containers
	// stdout is the script output of this connection; nil without capture.
	stdout     *stdoutBuffer
	asyncBreak bool // engine supports `break` while running (supports_async); optimistic by default
	// bps holds what this engine answered for a pending breakpoint, by qid.
	bps map[string]engineBP

	// seqMu is a read lock for single commands and a write lock for a
	// multi-command sequence such as a temporary feature_set, so no other
	// command runs while the depth is changed. It refuses its callers while a
	// continuation command has no reply.
	seqMu   seqGate
	wmu     writeLock // serializes conn.Write; guards tx
	tx      int
	rmu     sync.Mutex
	reading bool            // the reader goroutine serves this connection
	waiters map[int]*waiter // transaction_id -> waiting command
	// timedOut holds the ids of control commands that timed out without a
	// reply: one can still arrive, and it must not count as a skipped packet
	// of the pending run (#222). Guarded by rmu.
	timedOut map[int]struct{}
	// contTx is the continuation command that has no reply yet, 0 if none. The
	// state is "running" while its waiter is registered, and "unknown" after the
	// command failed without its reply (skipped-packet limit or malformed
	// packet).
	contTx int
	ended  bool // stop or detach ends it; guarded by mu
	// endCause says why xdbg closed the connection itself, for unfinished and
	// the late report; guarded by mu.
	endCause string
	// settled is closed when the goroutine of the last run or step is done with
	// the connection; guarded by mu.
	settled chan struct{}
}

// engineBP is the result of breakpoint_set in one engine.
type engineBP struct {
	id  string // assigned by the engine on apply
	err string // why the last apply failed
}

// newEngineConn returns the state for conn; conn is nil for the empty state
// before the first connection.
func newEngineConn(s *session, conn net.Conn) *engineConn {
	c := &engineConn{
		s:          s,
		conn:       conn,
		state:      "no session",
		asyncBreak: true, // assume the engine can break while running until it says otherwise
		wmu:        make(writeLock, 1),
	}
	if conn != nil {
		c.r = bufio.NewReader(conn)
	}
	c.seqMu.changed.L = &c.seqMu.mu
	return c
}

// writeLock is a mutex that can be waited for with a limit or with a channel,
// such as the end of a context. A write can block for as long as the engine
// does not read, and a control command must not. session.openMu is one too.
type writeLock chan struct{}

func (l writeLock) Lock() { l <- struct{}{} }

// Unlock panics on an unlocked lock, as sync.Mutex does.
func (l writeLock) Unlock() {
	select {
	case <-l:
	default:
		panic("writeLock: unlock of unlocked lock")
	}
}

// LockWithin takes the lock and reports true, or reports false after d. With a
// zero or negative d it does not wait.
func (l writeLock) LockWithin(d time.Duration) bool {
	if d <= 0 {
		select {
		case l <- struct{}{}:
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case l <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}

// live reports whether the connection is neither dropped nor replaced.
func (c *engineConn) live() bool { return c.conn != nil && !c.closed.Load() }

// errEnded is what a pending command returns when stop or detach ended its
// session and the engine confirmed the end of the script.
var errEnded = errors.New("stop or detach ended the session")

// closeError returns the error for the commands that were pending when the
// connection ended with err. After stop or detach, the caller ended the session
// itself, so err must not look like a network failure (#207).
func (c *engineConn) closeError(err error) error {
	c.mu.Lock()
	ended := c.ended
	c.mu.Unlock()
	if !ended {
		return err
	}
	if note := c.unfinished(); note != "" {
		return errors.New(note)
	}
	return errEnded
}

// unfinished says why the end of the script of an ended session is unknown. It
// returns "" when the engine reported that end.
func (c *engineConn) unfinished() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.finished:
		return ""
	case c.ended:
		return "stop or detach ended the session before the script reported its end; the script may still run"
	case c.endCause != "":
		return "xdbg closed the connection before the script reported its end: " + c.endCause + "; the script may still run"
	default:
		return "the Xdebug connection closed before the script reported its end; the script may still run"
	}
}

// close closes a live connection.
func (c *engineConn) close() {
	if c.live() {
		c.closed.Store(true)
		c.conn.Close() //nolint:errcheck // nothing to do with a failed close
	}
}

// engineBP returns what this engine answered for the pending entry qid.
func (c *engineConn) engineBP(qid string) engineBP {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bps[qid]
}

// setEngineBPLocked records the answer of this engine for the pending entry
// qid. Caller holds c.mu.
func (c *engineConn) setEngineBPLocked(qid string, b engineBP) {
	if c.bps == nil {
		c.bps = make(map[string]engineBP)
	}
	c.bps[qid] = b
}

func (c *engineConn) setEngineBP(qid string, b engineBP) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setEngineBPLocked(qid, b)
}

// handleOfLocked returns the handle of the breakpoint with engine id id, or id
// when it has none (the temporary breakpoint of run_to_line). Caller holds c.mu.
func (c *engineConn) handleOfLocked(id string) string {
	for qid, b := range c.bps {
		if b.id == id {
			return qid
		}
	}
	return id
}

func (c *engineConn) forgetBP(qid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.bps, qid)
}

// keepBPs takes over the answers of old that c does not have itself.
func (c *engineConn) keepBPs(old map[string]engineBP) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for qid, b := range old {
		if _, ok := c.bps[qid]; !ok {
			c.setEngineBPLocked(qid, b)
		}
	}
}

// copyBPs returns a copy of the breakpoint answers.
func (c *engineConn) copyBPs() map[string]engineBP {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.bps)
}

// currentState is stateLocked for a caller that does not hold c.mu.
func (c *engineConn) currentState() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

// output returns the output buffer of a live connection, nil otherwise.
func (c *engineConn) output() *stdoutBuffer {
	if !c.live() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout
}

// initError marks an <init> that was read but is not one.
type initError struct{ error }

// readInit reads the <init> packet.
func (c *engineConn) readInit() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	initXML, err := readPacketMax(c.r, maxInitLen)
	if err != nil {
		return err
	}
	var ir struct {
		XMLName xml.Name
		Fileuri string `xml:"fileuri,attr"`
		Appid   string `xml:"appid,attr"`
	}
	if err := unmarshal(initXML, &ir); err != nil {
		return initError{err}
	}
	if ir.XMLName.Local != "init" {
		return initError{fmt.Errorf("unexpected DBGp packet <%s>", ir.XMLName.Local)}
	}
	c.state = "started"
	c.fileuri, c.appid = ir.Fileuri, ir.Appid
	return nil
}

// setup sets the features and applies the pending breakpoints, after readInit
// and before the reader goroutine starts. On a failure it returns the failed
// step and the error. The connection is not published yet, and the caller holds
// session.setupMu or session.mu, not c.mu.
func (c *engineConn) setup(pending []bp) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	log.Printf("session started: %s", cleanClientText(c.s.toHost(c.fileuri), 256))

	c.rawLocked("feature_set", "-n max_depth -v "+strconv.Itoa(defaultMaxDepth)) //nolint:errcheck // best-effort feature negotiation
	c.rawLocked("feature_set", "-n max_children -v 100")                         //nolint:errcheck // best-effort feature negotiation
	c.rawLocked("feature_set", "-n max_data -v 4096")                            //nolint:errcheck // best-effort feature negotiation
	c.rawLocked("feature_set", "-n breakpoint_details -v 1")                     //nolint:errcheck // best-effort, Xdebug >= 3.3
	c.rawLocked("feature_set", "-n breakpoint_include_return_value -v 1")        //nolint:errcheck // best-effort, Xdebug >= 3.3
	c.negotiateAsyncBreakLocked()
	c.copyStdoutLocked()
	for _, p := range pending {
		if c.lostErr != nil {
			break
		}
		r, _, err := c.rawLocked("breakpoint_set", p.setArgs())
		if err != nil {
			c.setEngineBPLocked(p.qid, engineBP{err: err.Error()})
			switch p.kind {
			case "exception":
				log.Printf("breakpoint exception %s rejected: %v", p.exception, err)
			case "call", "return":
				log.Printf("breakpoint %s rejected: %v", p.describe(c.s.toHost), err)
			default:
				log.Printf("breakpoint %s:%d rejected: %v", p.file, p.line, err)
			}
			continue
		}
		c.setEngineBPLocked(p.qid, engineBP{id: r.ID})
	}
	// An engine error leaves a command without effect; a lost connection fails
	// the handshake, with the first command that did not get through.
	return c.lostStep, c.lostErr
}

// setNotes records the lines of applyQueued, for the results that are built
// from the state of c.
func (c *engineConn) setNotes(notes string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bpNotes = notes
}

// setEndCause records why xdbg closed the connection itself, so that the texts
// of its end name the cause.
func (c *engineConn) setEndCause(cause string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endCause = cause
}

// dropLocked closes the engine connection and resets its state. Caller holds
// c.mu.
func (c *engineConn) dropLocked() {
	c.close()
	c.dropped = true
	c.state = "no session"
	c.endContinuation()
	c.clearLocationLocked()
	c.excClass, c.excCode, c.excMsg = "", "", ""
	c.shutdown = false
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
	errNoSession     = errors.New("no active session")
	errScriptRunning = errors.New("the script is still running: check status, or use stop or detach")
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

// copyStdoutLocked asks the engine to send a copy of the script output. Mode 1
// (copy) leaves the output of the application unchanged; mode 2 would take it
// away from the HTTP response and the command. Without support the session
// runs on without capture. Caller holds c.mu; only runs during the handshake.
func (c *engineConn) copyStdoutLocked() {
	if c.stdout == nil {
		return
	}
	r, _, err := c.rawLocked("stdout", "-c 1")
	if err == nil && r.Success == "0" {
		err = errors.New(`success="0"`)
	}
	if err != nil {
		log.Printf("stdout capture not available, continuing without it: %v", err)
		c.stdout = nil
	}
}

// negotiateAsyncBreakLocked asks the engine whether it can interrupt a running
// script (DBGp feature supports_async). The value is the text of <response>.
// When it is "0", or the engine does not know the feature (supported="0"), pause
// cannot work and is rejected early instead of blocking. The optimistic default
// stays only after an engine error, a read error, or a reply that has neither a
// value nor supported="0". Caller holds c.mu; only runs during the handshake,
// before the reader starts.
func (c *engineConn) negotiateAsyncBreakLocked() {
	r, _, err := c.rawLocked("feature_get", "-n supports_async")
	if err != nil {
		return
	}
	c.asyncBreak = r.Supported != "0" && strings.TrimSpace(r.Value) != "0"
	if !c.asyncBreak {
		log.Printf("engine reports supports_async=0: pause cannot interrupt a running run")
	}
}

// --- wire protocol ----------------------------------------------------------

// readPacket reads one length-prefixed, NUL-terminated DBGp packet: LEN\0XML\0
func (c *engineConn) readPacket() (string, error) { return readPacketFrom(c.r) }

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
// commands go through send, which holds no lock while waiting. Caller holds c.mu.
func (c *engineConn) rawLocked(name, args string) (*xResp, string, error) {
	if !c.live() {
		return nil, "", errNoSession
	}
	if c.stepTimeout > 0 {
		deadline := time.Now().Add(c.stepTimeout)
		if c.setupDeadline.Before(deadline) {
			deadline = c.setupDeadline
		}
		c.conn.SetDeadline(deadline) //nolint:errcheck // fails only on a closed connection
	}
	c.wmu.Lock()
	c.tx++
	tx := c.tx
	line := name + " -i " + strconv.Itoa(tx)
	if args != "" {
		line += " " + args
	}
	_, werr := c.conn.Write([]byte(line + "\x00"))
	c.wmu.Unlock()
	if werr != nil {
		c.lostStep, c.lostErr = name+" "+args, werr
		c.dropLocked()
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
		xmlStr, err = c.readPacket()
		if err != nil {
			c.lostStep, c.lostErr = name+" "+args, err
			c.dropLocked() // keep the #36 behaviour: drop the connection on a read error
			return nil, "", err
		}
		r = xResp{}
		if err = unmarshal(xmlStr, &r); err != nil {
			return nil, xmlStr, fmt.Errorf("parse %s response: %w", name, err)
		}
		if r.XMLName.Local == "response" && r.TransactionID == want {
			break
		}
		if c.stdout.collect(r.XMLName.Local, xmlStr) {
			continue // output does not count toward maxSkippedPackets
		}
		log.Printf("dropping DBGp packet while waiting for %s (tx %s): <%s transaction_id=%q>", name, want, r.XMLName.Local, r.TransactionID)
		skipped++
	}
	c.applyRespLocked(&r)
	return &r, xmlStr, r.err(name)
}

// writeTimeout limits one write of a command that has no limit of its own: an
// engine that stopped reading must not hold the call until stop, detach or the
// end of the connection. It does not limit the wait for the reply.
var writeTimeout = 30 * time.Second

// send sends one DBGp command on this connection and waits for its reply,
// without taking seqMu: the caller holds it, or sends a control command. The
// check that the connection still reads is atomic with the waiter registration.
// A non-zero timeout (a control command) is one limit for the wait for the write
// lock, the write and the wait for the reply together. Without a timeout, only
// the write has a limit, writeTimeout. A control command that timed out without
// a byte leaves the stream intact, and the connection stays. Any other failed
// write drops the connection: it can leave a part of the command in the stream,
// or the engine did not read for the whole writeTimeout.
func (c *engineConn) send(name, args string, timeout time.Duration) (*xResp, string, error) {
	if !c.live() {
		return nil, "", errNoSession
	}

	w := &waiter{ch: make(chan readResult, 1), done: make(chan struct{}), continuation: isContinuation(name)}
	deadline := time.Now().Add(timeout) // used only with a timeout
	if timeout <= 0 {
		c.wmu.Lock()
	} else if !c.wmu.LockWithin(time.Until(deadline)) {
		return nil, "", fmt.Errorf("%s: not sent within %s: the write of another command is blocked", name, timeout)
	}
	c.rmu.Lock()
	if !c.reading {
		c.rmu.Unlock()
		c.wmu.Unlock()
		return nil, "", errNoSession
	}
	// Assign the transaction id only once we know the command will be sent, so
	// a rejected call does not leave a gap.
	c.tx++
	tx := c.tx
	c.waiters[tx] = w
	if w.continuation {
		// Set before the write, so the reply cannot come first.
		c.contTx = tx
		c.seqMu.refuse(errScriptRunning)
	}
	c.rmu.Unlock()

	line := name + " -i " + strconv.Itoa(tx)
	if args != "" {
		line += " " + args
	}
	// deadline includes the wait for the write lock.
	limit, writeEnd := timeout, deadline
	if timeout <= 0 {
		limit, writeEnd = writeTimeout, time.Now().Add(writeTimeout)
	}
	_ = c.conn.SetWriteDeadline(writeEnd)
	n, werr := c.conn.Write([]byte(line + "\x00"))
	_ = c.conn.SetWriteDeadline(time.Time{})
	c.wmu.Unlock()
	if werr != nil {
		c.removeWaiter(tx, w)
		if w.continuation {
			c.endContinuation() // never sent
		}
		close(w.done)
		if n == 0 && errors.Is(werr, os.ErrDeadlineExceeded) {
			if timeout <= 0 {
				c.s.dropConn(c) // the commands that follow must not wait again
			}
			return nil, "", fmt.Errorf("%s: not sent within %s: the engine did not read it", name, limit)
		}
		c.s.dropConn(c)
		return nil, "", werr
	}
	defer close(w.done)
	defer c.removeWaiter(tx, w)

	var timeoutCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(time.Until(deadline))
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
		return c.finishRead(name, strconv.Itoa(tx), res)
	case <-timeoutCh:
		// The reply can still arrive: keep the id, so it is dropped instead of
		// counting against the pending run (#222).
		c.forgetReply(tx)
		return nil, "", fmt.Errorf("%s: no response within %s", name, timeout)
	}
}

// finishRead parses a reply delivered by the reader and applies it to the
// connection. It mirrors the matching rawLocked does during the handshake.
func (c *engineConn) finishRead(name, wantTx string, res readResult) (*xResp, string, error) {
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
		c.applyResp(&r)
	}
	return &r, res.xml, r.err(name)
}

// applyResp records the state and location carried by a response.
func (c *engineConn) applyResp(r *xResp) {
	// Waits for an adopt that is running, as the calls that follow do.
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	// The engine can close right after its reply (to stop, for example): a
	// dropped connection keeps its reset state.
	if !c.dropped {
		c.applyRespLocked(r)
	}
}

// applyRespLocked records the state, location and exception details carried by
// a response. Caller holds c.mu.
func (c *engineConn) applyRespLocked(r *xResp) {
	if r.Status != "" {
		c.state = escapeLine(r.Status) // printed on state= lines
		// The reply to run or step_* can have no message, so the old location
		// must not stay then (#218). Other replies of a paused engine can carry
		// status="break" too: the script did not move, so the location stays.
		if r.Status != "break" || isContinuation(r.Command) {
			c.clearLocationLocked()
		}
		if r.Message != nil {
			c.excClass = r.Message.Exception
			c.excCode = r.Message.Code
			c.excMsg = strings.TrimSpace(r.Message.Text)
		} else {
			c.excClass, c.excCode, c.excMsg = "", "", ""
		}
		c.shutdown = c.excClass == "Fatal error"
	}
	if r.Message != nil && r.Message.Filename != "" {
		c.file, c.line = c.s.toHost(r.Message.Filename), r.Message.Lineno
	}
}

// removeWaiter drops tx from the waiter table when it is still ours.
func (c *engineConn) removeWaiter(tx int, w *waiter) {
	c.rmu.Lock()
	if c.waiters != nil && c.waiters[tx] == w {
		delete(c.waiters, tx)
	}
	c.rmu.Unlock()
}

// --- reader goroutine -------------------------------------------------------

// startReader launches the goroutine that owns reading for this connection. It
// is called at the end of a successful adopt, after the synchronous handshake is
// done, so the reader never steals the <init> or handshake replies.
func (c *engineConn) startReader() {
	c.rmu.Lock()
	c.reading = true
	c.waiters = make(map[int]*waiter)
	c.setContLocked(0, nil)
	c.rmu.Unlock()
	go c.readLoop(c.r, c.stdout)
}

// abandonReader detaches the reader of a replaced connection. Its reader then
// returns without failing the waiting commands, so fail them here with a
// connection-closed error: a command such as a timeout-less run must not block
// forever.
func (c *engineConn) abandonReader() {
	c.rmu.Lock()
	previous := c.waiters
	c.waiters = nil
	c.timedOut = nil
	c.reading = false
	c.setContLocked(0, nil)
	c.rmu.Unlock()
	for _, w := range previous {
		deliver(w, readResult{err: fmt.Errorf("connection closed")})
	}
}

// readLoop reads packets and routes each <response> to its waiter by
// transaction_id. stdout streams go to out, the buffer of this connection.
// Other stream, notify and unsolicited packets are logged and dropped, as
// rawLocked did (#33), and counted against each pending command; a malformed
// packet fails every waiter because it cannot be attributed. When the
// connection ends, every pending waiter is failed and the connection is dropped.
func (c *engineConn) readLoop(r *bufio.Reader, out *stdoutBuffer) {
	for {
		xmlStr, err := readPacketFrom(r)
		if err != nil {
			c.finishReader(err)
			return
		}
		var resp xResp
		if perr := unmarshal(xmlStr, &resp); perr != nil {
			log.Printf("dropping malformed DBGp packet: %v", perr)
			c.failWaiters(perr, xmlStr)
			continue
		}
		// Stored before a later reply is delivered, so the command sees it.
		if out.collect(resp.XMLName.Local, xmlStr) {
			continue
		}
		if resp.XMLName.Local == "response" && resp.TransactionID != "" {
			// Before the delivery: the command must find the new state.
			if c.settleContinuation(&resp) && resp.Status == "break" && !c.quiet.Load() {
				c.s.pausedNow(c)
			}
			if c.deliverResponse(resp.TransactionID, xmlStr) {
				continue
			}
		}
		if resp.XMLName.Local == "response" && c.takeLateReply(resp.TransactionID) {
			// The reply to a control command that timed out: the pending run
			// skipped nothing (#222).
			log.Printf("dropping the late reply to %s, which timed out", resp.TransactionID)
			continue
		}
		log.Printf("dropping DBGp packet while waiting: <%s transaction_id=%q>", resp.XMLName.Local, resp.TransactionID)
		// A delivered response does not reach this line; every dropped packet counts.
		c.countSkipped()
	}
}

// deliverResponse hands a response to the waiter for tx, if one is registered
// for this connection. It reports whether a waiter existed. The waiter is
// no longer pending afterwards.
func (c *engineConn) deliverResponse(txStr, xmlStr string) bool {
	tx, err := strconv.Atoi(txStr)
	if err != nil {
		return false
	}
	c.rmu.Lock()
	if !c.reading {
		c.rmu.Unlock()
		return false
	}
	w := c.waiters[tx]
	delete(c.waiters, tx)
	c.rmu.Unlock()
	if w == nil {
		return false
	}
	deliver(w, readResult{xml: xmlStr})
	return true
}

// forgetReply records tx as a reply that is no longer wanted, so that a late
// one is dropped without counting against the pending commands (#222).
func (c *engineConn) forgetReply(tx int) {
	c.rmu.Lock()
	if c.reading {
		if c.timedOut == nil {
			c.timedOut = make(map[int]struct{})
		}
		c.timedOut[tx] = struct{}{}
	}
	c.rmu.Unlock()
}

// takeLateReply reports whether tx belongs to a command that timed out, and
// removes it: the reply it waited for is here at last.
func (c *engineConn) takeLateReply(txStr string) bool {
	tx, err := strconv.Atoi(txStr)
	if err != nil {
		return false
	}
	c.rmu.Lock()
	_, ok := c.timedOut[tx]
	delete(c.timedOut, tx)
	c.rmu.Unlock()
	return ok
}

// countSkipped counts one dropped packet against every pending command and
// fails the commands that reached maxSkippedPackets. A later reply for a failed
// command finds no waiter, so it is dropped too. For a continuation command,
// contTx stays set without a waiter, which makes the state "unknown".
func (c *engineConn) countSkipped() {
	c.rmu.Lock()
	if !c.reading {
		c.rmu.Unlock()
		return
	}
	stuck := make(map[int]*waiter)
	for tx, w := range c.waiters {
		w.skipped++
		if w.skipped >= maxSkippedPackets {
			stuck[tx] = w
			delete(c.waiters, tx)
			if w.continuation {
				c.seqMu.refuse(errStateUnknown)
			}
		}
	}
	c.rmu.Unlock()
	for tx, w := range stuck {
		deliver(w, readResult{err: fmt.Errorf("no response with transaction_id %d %w", tx, errSkippedLimit)})
	}
}

// settleContinuation ends the running state when r is the reply to the
// continuation command, also a late reply to one that already failed. The new
// state is visible before other commands are accepted again. It reports whether
// r was that reply.
func (c *engineConn) settleContinuation(r *xResp) bool {
	// Other replies must not wait for mu here.
	c.rmu.Lock()
	mine := c.contTx != 0 && r.TransactionID == strconv.Itoa(c.contTx)
	c.rmu.Unlock()
	if !mine {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if !c.live() || !c.reading || c.contTx == 0 || r.TransactionID != strconv.Itoa(c.contTx) {
		return false
	}
	c.applyRespLocked(r)
	c.bpNotes = ""
	// Only run and step_* report the end of the script, not stop or detach.
	c.finished = c.finished || r.Status == "stopping"
	c.setContLocked(0, nil)
	c.answered.Add(1)
	return true
}

// setContLocked records the continuation command without a reply and what
// seqMu answers meanwhile. Caller holds c.rmu.
func (c *engineConn) setContLocked(tx int, refusal error) {
	c.contTx = tx
	c.seqMu.refuse(refusal)
}

func (c *engineConn) endContinuation() {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	c.setContLocked(0, nil)
}

// stateLocked is the state of the connection, including a continuation command
// without a reply. Caller holds c.mu.
func (c *engineConn) stateLocked() string {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	switch {
	case c.contTx == 0:
		return c.state
	case c.waiters[c.contTx] != nil:
		return "running"
	default:
		return "unknown"
	}
}

// failWaiters fails every registered waiter with err and clears the table.
func (c *engineConn) failWaiters(err error, xmlStr string) {
	c.rmu.Lock()
	if !c.reading {
		c.rmu.Unlock()
		return
	}
	ws := c.waiters
	c.waiters = make(map[int]*waiter)
	// A malformed packet cannot be shown to be the reply to the continuation
	// command, so contTx stays: the state becomes "unknown".
	if ws[c.contTx] != nil {
		c.seqMu.refuse(errStateUnknown)
	}
	c.rmu.Unlock()
	for _, w := range ws {
		deliver(w, readResult{xml: xmlStr, err: err})
	}
}

// finishReader drops the connection (when it is still current) and then fails the
// pending waiters, so a caller woken by the failure observes state=no session.
func (c *engineConn) finishReader(err error) {
	c.rmu.Lock()
	if !c.reading {
		c.rmu.Unlock()
		return
	}
	ws := c.waiters
	c.waiters = nil
	c.timedOut = nil
	c.reading = false
	c.setContLocked(0, nil)
	c.rmu.Unlock()

	c.s.dropConn(c)

	err = c.closeError(err)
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

func (c *engineConn) clearLocationLocked() {
	c.file, c.line = "", 0
}

// location is the paused location, "-" if there is none or the last one is
// stale. Caller holds c.mu.
func (c *engineConn) location() string {
	state := c.stateLocked()
	if c.file == "" || state == "running" || state == "unknown" {
		return "-"
	}
	return fmt.Sprintf("%s:%s", escapeLine(c.file), c.line)
}
