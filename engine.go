package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

// readPacket reads one length-prefixed, NUL-terminated DBGp packet: LEN\0XML\0
func (s *session) readPacket() (string, error) { return readPacketFrom(s.r) }

// readPacketFrom reads one DBGp packet from r. It is shared by the synchronous
// handshake (readPacket) and the per-connection reader goroutine.
func readPacketFrom(r *bufio.Reader) (string, error) { return readPacketMax(r, maxPacketLen) }

// readPacketMax reads one DBGp packet with a payload of at most maxLen bytes.
func readPacketMax(r *bufio.Reader, maxLen int) (string, error) {
	lenStr, err := r.ReadString(0)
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
