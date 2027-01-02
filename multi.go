package main

// Several DBGp connections at once: the registry of live connections, the
// listener that the waiting tool calls share, the adoption of a connection, and
// the pause events that end a waiting call early.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

// acceptAttempt is one tool call that waits for the engine: it holds a
// reference to the listener and collects what the call waits for. An attempt of
// one call never touches another one. Guarded by session.mu; ready, result and
// self do not change after the attempt is published.
type acceptAttempt struct {
	ln        net.Listener // the listener of this attempt, nil when it could not open one
	cancelled bool
	reported  bool          // a connection was accepted for this attempt
	taken     bool          // adopt has published or dropped that connection
	stdout    *stdoutBuffer // output of the connection that ended the wait
	deadline  time.Time     // end of the timeout of the call
	result    chan error    // the accept verdict: nil, or why no connection came
	timer     *time.Timer   // the accept deadline

	// ready is closed when the wait is over: the first connection of the call is
	// settled (handshake failed, paused, or script ended), or a session newly
	// paused at a breakpoint.
	ready chan struct{}
	done  bool // ready is closed
	err   error
	first *engineConn // the connection accepted for this call
	conn  *engineConn // the connection that ended the wait
	self  *engineConn // the connection of a waiting run or step, nil otherwise
}

// --- registry ---------------------------------------------------------------
//
// session.cur is the active connection, or the last one that ended when none is
// live. session.others holds the other live connections, ordered by id. So
// others is empty whenever cur is not live.

// liveConnsLocked returns the live connections ordered by id. s.mu must be held.
func (s *session) liveConnsLocked() []*engineConn {
	var conns []*engineConn
	if s.cur.live() {
		conns = append(conns, s.cur)
	}
	conns = append(conns, s.others...)
	slices.SortFunc(conns, func(a, b *engineConn) int { return a.id - b.id })
	return conns
}

// multiLocked reports whether more than one session is live. s.mu must be held.
func (s *session) multiLocked() bool { return len(s.others) > 0 && s.cur.live() }

func (s *session) multi() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.multiLocked()
}

// pickLocked returns the session with the given id; 0 means the active one,
// which may have ended. s.mu must be held.
func (s *session) pickLocked(id int) (*engineConn, error) {
	if id == 0 {
		return s.cur, nil
	}
	var ids []string
	for _, c := range s.liveConnsLocked() {
		if c.id == id {
			return c, nil
		}
		ids = append(ids, strconv.Itoa(c.id))
	}
	live := "no live sessions"
	if len(ids) > 0 {
		live = "live: " + strings.Join(ids, ", ")
	}
	if s.hasReportOf(id) {
		return nil, fmt.Errorf("no session %d (%s); it ended: call status without session for its report", id, live)
	}
	return nil, fmt.Errorf("no session %d (%s)", id, live)
}

func (s *session) pick(id int) (*engineConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pickLocked(id)
}

// lockConn takes the gate of session id (0 = active), for writing when write is
// true. A connection that was replaced during the wait is let go, and the gate
// of its successor is taken. It returns the connection and the unlock function,
// or the refusal of a running script. The caller must not hold s.mu.
func (s *session) lockConn(id int, write bool) (*engineConn, func(), error) {
	for {
		c, err := s.pick(id)
		if err != nil {
			return nil, nil, err
		}
		lock, unlock := c.seqMu.RLockPaused, c.seqMu.RUnlock
		if write {
			lock, unlock = c.seqMu.LockPaused, c.seqMu.Unlock
		}
		if err := lock(); err != nil {
			return nil, nil, s.nameSession(c, err)
		}
		if now, err := s.pick(id); err == nil && now == c {
			return c, unlock, nil
		}
		unlock()
	}
}

// nameSession adds the session id to a refusal when there are several.
func (s *session) nameSession(c *engineConn, err error) error {
	if isRefusal(err) && s.multi() {
		return fmt.Errorf("session %d: %w", c.id, err)
	}
	return err
}

// SessionsList lists the live sessions, the active one marked with `*`.
func (s *session) SessionsList() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := s.sessionLinesLocked()
	if len(lines) == 0 {
		return "(no live sessions)"
	}
	return strings.Join(lines, "\n")
}

// SessionSelect makes session id the active one and returns its status.
// t gets what the status takes.
func (s *session) SessionSelect(id int, t *taken) (string, error) {
	if id == 0 {
		return "", errors.New("session is required (see sessions_list)")
	}
	s.mu.Lock()
	c, err := s.pickLocked(id)
	if err == nil {
		s.makeActiveLocked(c)
	}
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	return s.status(id, true, t)
}

// makeActiveLocked makes the live connection c the active one. s.mu must be
// held.
func (s *session) makeActiveLocked(c *engineConn) {
	i := slices.Index(s.others, c)
	if i < 0 {
		return
	}
	s.others = slices.Delete(s.others, i, i+1)
	if s.cur.live() {
		s.others = append(s.others, s.cur)
		slices.SortFunc(s.others, func(a, b *engineConn) int { return a.id - b.id })
	}
	s.cur = c
}

// dropConnLocked closes c and removes it from the registry. When the active
// session ends, the one with the lowest id becomes active. s.mu must be held.
func (s *session) dropConnLocked(c *engineConn) {
	if i := slices.Index(s.others, c); i >= 0 {
		s.others = slices.Delete(s.others, i, i+1)
	} else if c != s.cur {
		return // replaced, or never published
	}
	live := c.live()
	c.mu.Lock()
	c.dropLocked()
	c.mu.Unlock()
	if live && c.claims == 0 {
		s.keepReportLocked(c)
	}
	if !s.cur.live() && len(s.others) > 0 {
		s.cur = s.others[0]
		s.others = slices.Delete(s.others, 0, 1)
	}
}

// --- listener ---------------------------------------------------------------

// openOnce starts waiting for an engine: it opens the DBGp port, or joins the
// listener that another waiting call holds, and registers an attempt. The call
// releases the attempt when it returns, and the port closes with the last one,
// so browser/curl requests can never connect to a session nobody waits for.
// With --max-sessions 1 the port also closes when the adopt of the first
// connection returns. Connections over the limit are rejected (see
// rejectConn), so they do not hang in the listen backlog and do not stay
// unnoticed.
//
// The second result receives the accept verdict: nil once a connection was
// accepted for this attempt (before the DBGp handshake starts), or a non-nil
// error when the accept deadline expired or the listener was closed. Waiters
// use it to tell "no engine connected" from "engine connected but the handshake
// is still running".
//
// If the port is already in use, openOnce waits up to portWait for it to become
// free. This lets multiple MCP instances coexist — one debugs while the other
// waits for its turn.
func (s *session) openOnce(ctx context.Context, timeout, portWait time.Duration) (*acceptAttempt, <-chan error, error) {
	attempt := &acceptAttempt{result: make(chan error, 1), ready: make(chan struct{}), deadline: time.Now().Add(timeout)}
	if err := s.attach(ctx, attempt, portWait, true); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	if !attempt.reported && !attempt.cancelled {
		attempt.timer = time.AfterFunc(timeout, func() { s.expire(attempt) })
	}
	s.mu.Unlock()
	return attempt, attempt.result, nil
}

// attach gives attempt a the listener, opening it when nobody holds it. With
// first, the attempt waits for an engine of its own: only one attempt does so
// at a time, and it is refused when the session limit is reached.
func (s *session) attach(ctx context.Context, a *acceptAttempt, portWait time.Duration, first bool) error {
	deadline := time.Now().Add(portWait)
	for {
		if ctx.Err() != nil {
			return s.waitError()
		}
		if first {
			// The holder can wait long for the port, and a cancel must end
			// this call meanwhile.
			select {
			case s.openMu <- struct{}{}:
			case <-ctx.Done():
				return s.waitError()
			}
		} else if !s.openMu.LockWithin(0) {
			return errors.New("another call is opening it")
		}
		s.mu.Lock()
		if first && s.maxSessions > 1 {
			if n := len(s.liveConnsLocked()) + len(s.joining); n >= s.maxSessions {
				reason := s.busyReasonLocked()
				s.mu.Unlock()
				s.openMu.Unlock()
				return fmt.Errorf("%d debug sessions already active (--max-sessions %d) — %s", n, s.maxSessions, reason)
			}
			if s.slotBusyLocked() {
				s.mu.Unlock()
				s.openMu.Unlock()
				if time.Now().After(deadline) {
					return errors.New("debug session already active — another call is waiting for an engine")
				}
				time.Sleep(20 * time.Millisecond)
				continue
			}
		}
		ln := s.ln
		if ln == nil || s.maxSessions <= 1 {
			s.mu.Unlock()
			var err error
			if first {
				// With one session, acquireListener also refuses a second one.
				if ln, err = s.acquireListener(ctx, max(0, time.Until(deadline))); err == nil {
					s.setPortBusy(false)
				}
			} else {
				ln, err = s.tryListen()
			}
			if err != nil {
				s.openMu.Unlock()
				return err
			}
			s.mu.Lock()
			s.ln = ln
			go s.acceptLoop(ln)
			log.Printf("DBGp listener open %s (local=%s docker=%s)", s.dbgAddr, s.localRoot, s.dockerRoot)
		}
		a.ln = ln
		if s.waiting == nil {
			s.waiting = make(map[*acceptAttempt]struct{})
		}
		s.waiting[a] = struct{}{}
		if first {
			s.acceptAttempt = a
		}
		s.mu.Unlock()
		s.openMu.Unlock()
		return nil
	}
}

// tryListen opens the DBGp port for a run or step: one attempt, without waiting
// and without naming a holder, which needs lsof and is slow. A change of the
// outcome is logged once. The caller holds s.openMu.
func (s *session) tryListen() (net.Listener, error) {
	_, port, err := net.SplitHostPort(s.dbgAddr)
	// See acquireListener for why a successful Listen is not enough.
	if err == nil && port != "0" && mayBeHeld(s.dbgAddr) {
		err = errors.New("another process listens on it")
	} else {
		var ln net.Listener
		if ln, err = net.Listen("tcp", s.dbgAddr); err == nil {
			s.setPortBusy(false)
			return ln, nil
		}
	}
	if !s.portBusy {
		log.Printf("xdebug port %s is busy, run and step go on without new sessions: %v", s.dbgAddr, err)
		s.portBusy = true
	}
	return nil, err
}

// setPortBusy records that the port could be opened. The caller holds s.openMu.
func (s *session) setPortBusy(busy bool) {
	if s.portBusy && !busy {
		log.Printf("xdebug port %s is free again", s.dbgAddr)
	}
	s.portBusy = busy
}

// slotBusyLocked reports whether another call still waits for its first engine,
// or adopt has not taken it yet. s.mu must be held.
func (s *session) slotBusyLocked() bool {
	a := s.acceptAttempt
	if a == nil || a.cancelled || a.taken || a.ln != s.ln {
		return false
	}
	_, ok := s.waiting[a]
	return ok
}

// acceptLoop owns Accept of ln. A connection goes to the attempt that waits for
// its first engine; without one it still joins, for the calls that wait for a
// run or a sub-request.
func (s *session) acceptLoop(ln net.Listener) {
	used := false // with --max-sessions 1, only the first connection is adopted
	defer func() {
		if r := recover(); r != nil {
			log.Printf("DBGp accept goroutine panic: %v", r)
		}
		s.mu.Lock()
		s.closeListenerLocked(ln)
		s.mu.Unlock()
		log.Printf("DBGp listener closed")
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.ln != ln {
			s.mu.Unlock()
			conn.Close() //nolint:errcheck // accepted while the listener was closing
			continue
		}
		if !s.wantedLocked(ln) {
			s.mu.Unlock()
			conn.Close() //nolint:errcheck // every call that waited for it gave up
			continue
		}
		if s.maxSessions <= 1 && used || s.maxSessions > 1 && len(s.liveConnsLocked())+len(s.joining) >= s.maxSessions {
			limit := max(1, s.maxSessions)
			s.mu.Unlock()
			s.reject(conn, 2*limit)
			continue
		}
		used = true
		var owner *acceptAttempt
		if a := s.acceptAttempt; a != nil && a.ln == ln && !a.reported && !a.cancelled {
			owner = a
			s.claimLocked(owner, conn, owner.result)
		}
		if s.joining == nil {
			s.joining = make(map[net.Conn]struct{})
		}
		s.joining[conn] = struct{}{}
		s.mu.Unlock()
		go s.serveConn(owner, conn, ln)
	}
}

// reject turns conn away, see rejectConn. At most maxWaiting rejections read
// <init> at a time; the others are closed at once and counted.
func (s *session) reject(conn net.Conn, maxWaiting int) {
	if s.rejecting.Add(1) <= int64(maxWaiting) {
		go func() {
			defer s.rejecting.Add(-1)
			s.rejectConn(conn)
		}()
		return
	}
	s.rejecting.Add(-1)
	s.countRejected("? (too many at once, <init> not read)")
	conn.Close() //nolint:errcheck // nothing to lose on a rejected connection
}

// wantedLocked reports whether a call still waits on ln. s.mu must be held.
func (s *session) wantedLocked(ln net.Listener) bool {
	for a := range s.waiting {
		if a.ln == ln && !a.cancelled {
			return true
		}
	}
	return false
}

// claimLocked makes conn the engine that the attempt waits for. s.mu must be
// held.
// acceptResult is buffered, so publishing the connection and making the
// successful accept observable remain one atomic step under mu.
func (s *session) claimLocked(a *acceptAttempt, conn net.Conn, acceptResult chan<- error) {
	a.reported = true
	a.stopTimer()
	s.acceptedConn = conn
	acceptResult <- nil
}

func (s *session) serveConn(owner *acceptAttempt, conn net.Conn, ln net.Listener) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("DBGp adopt goroutine panic: %v", r)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.joining, conn)
		if s.maxSessions <= 1 {
			s.closeListenerLocked(ln)
		}
	}()
	s.adoptAccepted(owner, conn)
}

// acceptConnection publishes a connection accepted for attempt and adopts it,
// unless the caller cancelled in between. Then it closes the listener.
func (s *session) acceptConnection(attempt *acceptAttempt, conn net.Conn, ln net.Listener, acceptResult chan<- error) {
	defer ln.Close() //nolint:errcheck // listener is also closed by the accept goroutine
	s.mu.Lock()
	if attempt.cancelled || s.acceptAttempt != attempt {
		conn.Close() //nolint:errcheck // best-effort cleanup of a late connection
		s.mu.Unlock()
		return
	}
	s.claimLocked(attempt, conn, acceptResult)
	s.mu.Unlock()
	s.adoptAccepted(attempt, conn)
}

// send delivers the accept verdict once.
func (a *acceptAttempt) send(err error) {
	select {
	case a.result <- err:
	default:
	}
}

func (a *acceptAttempt) stopTimer() {
	if a.timer != nil {
		a.timer.Stop()
	}
}

// expire gives up the accept of a at its deadline.
func (s *session) expire(a *acceptAttempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !a.reported {
		a.cancelled = true
		s.releaseLocked(a)
	}
}

// release gives up the reference of a to the listener; the last one closes it.
func (s *session) release(a *acceptAttempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked(a)
}

// releaseIfIdle is release without blocking on s.mu. It is a best-effort close:
// when adopt holds s.mu a connection was already accepted and there is nothing
// to unblock.
func (s *session) releaseIfIdle(a *acceptAttempt) {
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	s.releaseLocked(a)
}

func (s *session) releaseLocked(a *acceptAttempt) {
	a.stopTimer()
	delete(s.waiting, a)
	if a.ln == nil {
		return
	}
	if !a.reported {
		a.cancelled = true // it must not claim a later connection
		a.send(net.ErrClosed)
	}
	if a.ln != s.ln {
		return
	}
	for other := range s.waiting {
		if other.ln == s.ln {
			return
		}
	}
	s.closeListenerLocked(s.ln)
}

// closeListenerLocked closes ln and tells every attempt that still waits for a
// connection from it. s.mu must be held.
func (s *session) closeListenerLocked(ln net.Listener) {
	if ln == nil {
		return
	}
	ln.Close() //nolint:errcheck // a second close is harmless
	if s.ln != ln {
		return
	}
	s.ln = nil
	for a := range s.waiting {
		if a.ln == ln && !a.reported {
			a.send(net.ErrClosed)
		}
	}
}

// closeLn closes the listener for every attempt.
func (s *session) closeLn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeListenerLocked(s.ln)
}

// --- adoption ---------------------------------------------------------------

// pendingConn is a connection with the <init> packet read, not yet published.
type pendingConn struct {
	c        *engineConn
	deadline time.Time // of the handshake
	step     string    // the failed step of the handshake
	err      error     // why it failed
}

// prepare reads <init>. It needs no lock, so an engine that stays silent blocks
// nobody.
func (s *session) prepare(conn net.Conn) pendingConn {
	c := newEngineConn(s, conn)
	if s.captureStdout {
		c.stdout = &stdoutBuffer{}
	}
	// A stuck or half-connected engine must not block forever: the deadline
	// turns it into a read/write error.
	p := pendingConn{c: c, deadline: time.Now().Add(s.handshakeTimeout)}
	conn.SetDeadline(p.deadline) //nolint:errcheck // fails only on a closed connection
	if err := c.readInit(); err != nil {
		p.step, p.err = "read init", err
		var parse initError
		if errors.As(err, &parse) {
			p.step, p.err = "parse init", parse.error
		}
	}
	return p
}

// setupStepTimeout is the default limit of one setup command, see
// session.setupStepTimeout.
const setupStepTimeout = 2 * time.Second

// setup sends the feature and breakpoint commands to a connection that is not
// published yet. Each command has the limit step, and all of them end at the
// handshake deadline.
func (s *session) setup(p *pendingConn, pending []bp, step time.Duration) {
	if p.err != nil {
		return
	}
	p.c.stepTimeout, p.c.setupDeadline = step, p.deadline
	p.step, p.err = p.c.setup(pending)
}

// register sets up and publishes p, without s.mu during the commands. setupMu
// keeps the breakpoint list as it is until p is published, so it cannot miss a
// change. cancelled, called with s.mu held, can turn the connection away.
func (s *session) register(p pendingConn, attempt *acceptAttempt, cancelled func() bool) (run func()) {
	s.setupMu.RLock()
	defer s.setupMu.RUnlock()
	s.mu.Lock()
	pending, step := slices.Clone(s.pending), s.setupStepTimeout
	s.mu.Unlock()
	s.setup(&p, pending, step)
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancelled != nil && cancelled() {
		return nil
	}
	return s.publishLocked(p, attempt)
}

// adopt takes over a freshly accepted engine connection: reads <init>, sets
// features, applies pending breakpoints, and wakes any waiter. A connection that
// runs on at once (see publishLocked) is driven before adopt returns.
func (s *session) adopt(conn net.Conn) {
	if run := s.register(s.prepare(conn), nil, nil); run != nil {
		run()
	}
}

// adoptAccepted adopts conn only while the attempt that accepted it remains
// active; attempt is nil for a connection that no call waits for as its own.
// Checking under mu makes cancellation and the start of adoption mutually
// exclusive.
func (s *session) adoptAccepted(attempt *acceptAttempt, conn net.Conn) {
	cancelled := func() bool {
		if attempt == nil || !attempt.cancelled && s.acceptAttempt == attempt {
			return false
		}
		if s.acceptedConn == conn {
			s.acceptedConn = nil
		}
		delete(s.joining, conn)
		// A canceller may have closed conn already; a second Close is harmless.
		conn.Close() //nolint:errcheck // best-effort cleanup of a late connection
		return true
	}
	s.mu.Lock()
	stop := cancelled()
	s.mu.Unlock()
	if stop {
		return
	}
	if run := s.register(s.prepare(conn), attempt, cancelled); run != nil {
		run()
	}
}

// adoptLocked adopts conn while s.mu is already held, which also keeps the
// breakpoint list as it is.
func (s *session) adoptLocked(conn net.Conn) {
	p := s.prepare(conn)
	s.setup(&p, s.pending, s.setupStepTimeout)
	if run := s.publishLocked(p, nil); run != nil {
		s.mu.Unlock()
		defer s.mu.Lock()
		run()
	}
}

// publishLocked registers a connection after its handshake. s.mu is held. When
// the script has to run at once, it returns the function that does so; the
// caller calls it without s.mu. That is the case without breakpoints, and for a
// connection that joins other sessions: they may wait for its answer.
func (s *session) publishLocked(p pendingConn, attempt *acceptAttempt) func() {
	c := p.c
	delete(s.joining, c.conn)
	if s.acceptedConn == c.conn {
		s.acceptedConn = nil
	}
	if attempt != nil {
		attempt.taken = true
	}
	s.adoptErr = nil

	// With one session, a new connection replaces the current one.
	replace := s.maxSessions <= 1 || !s.cur.live()
	// A finished script cannot wait for this connection; a running or paused
	// one can.
	othersActive := false
	if !replace {
		for _, other := range s.liveConnsLocked() {
			othersActive = othersActive || other.currentState() != "stopping"
		}
	}
	if replace {
		// Keep the old answers where the setup has none, also when it failed.
		c.keepBPs(s.cur.copyBPs())
	}
	step, err := p.step, p.err
	// A connection lost since the setup is not a session.
	if err == nil && !c.live() {
		step, err = "setup", errors.New("connection closed")
	}
	if err != nil {
		s.failAdoptLocked(c, attempt, step, err)
		return nil
	}

	s.nextID++
	c.id = s.nextID
	previous := s.cur
	if replace {
		previous.endContinuation()
		previous.abandonReader()
		s.cur = c
	} else {
		s.others = append(s.others, c)
	}
	if attempt != nil {
		attempt.first = c
		c.claims++ // until outcome
	}
	if replace {
		previous.close()
	}
	noBreakpoints := len(s.pending) == 0
	if c.live() {
		c.conn.SetDeadline(time.Time{}) //nolint:errcheck // fails only on a closed connection
		// autoRun reports the stop itself, after it has set the queued
		// breakpoints.
		c.quiet.Store(noBreakpoints || othersActive)
		if replace {
			s.startReader(c, previous)
		} else {
			c.startReader()
		}
		if noBreakpoints || othersActive {
			// Refused from now on, not only once run is sent.
			c.mu.Lock()
			c.state = "running"
			c.mu.Unlock()
			c.seqMu.refuse(errScriptRunning)
			return func() { s.autoRun(c, attempt) }
		}
		// A new paused session is more useful than a finished one.
		if !replace && s.cur.currentState() == "stopping" {
			s.makeActiveLocked(c)
		}
	}
	s.settleAdoptLocked(c, attempt)
	return nil
}

// startReader starts the reader of c, which replaces previous.
func (s *session) startReader(c, previous *engineConn) {
	previous.abandonReader()
	c.startReader()
}

// failAdoptLocked closes a connection whose handshake failed and wakes the
// waiters with the error. s.mu must be held.
func (s *session) failAdoptLocked(c *engineConn, attempt *acceptAttempt, step string, err error) {
	// Without a live session, status shows what the failed one left.
	if !s.cur.live() {
		s.cur.abandonReader()
		s.cur = c
		s.failHandshakeLocked(step, err)
	} else {
		log.Printf("%s: %v", step, err)
		c.mu.Lock()
		c.dropLocked()
		c.mu.Unlock()
		s.adoptErr = handshakeFailure(step, err)
		s.signalReadyLocked()
	}
	if attempt != nil {
		s.settleLocked(attempt, c, handshakeFailure(step, err))
	}
}

func handshakeFailure(step string, err error) error {
	return fmt.Errorf("DBGp handshake failed after Xdebug connected (%s): %w", step, err)
}

// settleAdoptLocked wakes the waiters of an adopt that has ended. s.mu must be
// held.
func (s *session) settleAdoptLocked(c *engineConn, attempt *acceptAttempt) {
	if attempt != nil {
		s.settleLocked(attempt, c, nil)
	}
	s.signalReadyLocked()
}

// autoRun runs the script of a new connection: one without breakpoints, or one
// that joins while other sessions exist. When the script ends, autoRun drops the
// connection, so the request isn't left blocked, also for external requests
// (browser, curl) that no one drives explicitly: after `run` the engine reaches
// "stopping" (script done) and waits for one more command before it releases the
// connection — `stop` lets the request return. When the script stops, for
// example at a breakpoint or at xdebug_break(), the session stays.
//
// The run has no deadline: the script can take any time, and a connection that
// xdbg closed would hide its end. The call that waits for the connection ends at
// its own limit and reports the script as running.
func (s *session) autoRun(c *engineConn, attempt *acceptAttempt) {
	if attempt != nil {
		// A handshake that ended late leaves the script a short time to finish.
		limit := time.AfterFunc(max(time.Until(attempt.deadline), commandExitGrace), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.settleLocked(attempt, c, nil)
		})
		defer limit.Stop()
	}
	// The gate, as the caller of a run holds it: nobody else gets it between the
	// stop and the queued breakpoints.
	c.seqMu.acquire(true, false) //nolint:errcheck // never refused
	defer c.seqMu.Unlock()
	r, _, err := c.send("run", "", 0)
	switch {
	case r != nil && r.Status == "stopping":
		c.send("stop", "", s.handshakeTimeout) //nolint:errcheck // best-effort stop
		s.dropConn(c)
	case err != nil || r.Status != "break":
		if err != nil {
			log.Printf("session %d: %v", c.id, err)
		}
		// Only the reply of the engine names a cause; a lost connection keeps
		// its own text.
		if r != nil {
			cause := fmt.Sprintf("the run reply had status %q", r.Status)
			if err != nil {
				cause = err.Error()
			}
			c.setEndCause(truncateBytes(escapeLine(cause), 200))
		}
		s.dropConn(c)
	default:
		c.setNotes(s.applyQueued(c))
		c.quiet.Store(false)
		s.pausedNow(c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleAdoptLocked(c, attempt)
}

// --- pause events -----------------------------------------------------------

// settleLocked ends the wait of a with connection c. s.mu must be held.
func (s *session) settleLocked(a *acceptAttempt, c *engineConn, err error) {
	if a.done {
		return
	}
	a.done, a.conn, a.err = true, c, err
	a.stdout = c.stdout // also of a connection that has ended
	if a.ready != nil {
		close(a.ready)
	}
}

// pausedNow records that c has just stopped at a breakpoint: it becomes the
// active session when the active one is not paused, and the calls that wait for
// another session end.
func (s *session) pausedNow(c *engineConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.live() || !slices.Contains(s.liveConnsLocked(), c) {
		return
	}
	s.pauseSeq++
	c.pausedSeq = s.pauseSeq
	c.awaited = true
	if state := s.cur.currentState(); c != s.cur && (!s.cur.live() || state != "break" && state != "started") {
		s.makeActiveLocked(c)
	}
	for a := range s.waiting {
		// A call that waits for its own engine ends only after that engine has
		// connected: before that, nothing it started can wait for another one.
		if a.self != c && (a.self != nil || a.first != nil) {
			s.settleLocked(a, c, nil)
		}
	}
}

// watchPauses registers a run or step of c: it waits for the sessions that pause
// after since, and it keeps the DBGp port open, so that sub-requests can join.
func (s *session) watchPauses(c *engineConn, since int) *acceptAttempt {
	w := &acceptAttempt{ready: make(chan struct{}), self: c}
	s.mu.Lock()
	if s.maxSessions <= 1 {
		s.mu.Unlock()
		return w
	}
	if s.waiting == nil {
		s.waiting = make(map[*acceptAttempt]struct{})
	}
	s.waiting[w] = struct{}{}
	// A pause between the start of the call and this registration counts too.
	for _, other := range s.liveConnsLocked() {
		if other != c && other.pausedSeq > since && other.currentState() == "break" {
			s.settleLocked(w, other, nil)
		}
	}
	open := s.dbgAddr != ""
	s.mu.Unlock()
	if open {
		// The call works without the port, for example while an IDE holds it.
		s.attach(s.ctx, w, 0, false) //nolint:errcheck // tryListen logs a busy port
	}
	return w
}

// continuation runs body, which sends a continuation command to c, under the
// gate of c that the caller holds. It returns when body does, or earlier when
// another session pauses at a breakpoint: c may wait for that one. The
// goroutine that runs body owns the gate; after an early return it keeps the
// result in c.lastRun for status. early reports that case: the output of the
// script then stays buffered for the next result of c. The cancel of the call
// of ctx returns early too, with errCancelled. body asks cancelled before it
// sends a command that moves the script.
func (s *session) continuation(ctx context.Context, c *engineConn, unlock func(), since int, body func(cancelled func() bool) (string, error)) (out string, early bool, err error) {
	type result struct {
		out string
		err error
	}
	settled := make(chan struct{})
	c.mu.Lock()
	c.lastRun, c.settled = "", settled
	c.mu.Unlock()
	s.mu.Lock()
	c.claims++
	s.mu.Unlock()
	w := s.watchPauses(c, since)
	defer s.release(w)
	answered := c.answered.Load()
	done := make(chan result, 1)
	abandoned := false    // guarded by s.mu
	stillRunning := false // a result said that the script runs; guarded by s.mu
	// After such a result, body sends its command also when a cancel comes.
	cancelled := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !stillRunning && s.callCancelled(ctx)
	}
	go func() {
		defer close(settled)
		out, err := body(cancelled)
		unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if !abandoned {
			c.claims--
			c.mu.Lock()
			if c.finished {
				c.awaited = false // the result has the end of the script
			}
			c.mu.Unlock()
			// The connection dropped under the claim, and this result does
			// not say so.
			if err == nil && c.awaited && !c.live() && c.claims == 0 {
				s.keepReportLocked(c)
			}
			done <- result{out, err}
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		// After stop or detach there is nothing left to report, and neither is
		// there after a cancel that came before the command was sent. The error
		// of a lost connection is in the report of the ended session, not in
		// lastRun; an error that came while the connection lives is kept.
		if !c.ended && !errors.Is(err, errCancelled) && (err == nil || c.live()) {
			c.lastRun = c.summaryLocked(err)
		}
	}()

	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		s.mu.Lock()
		// The end of the server detaches the session, which ends body. After
		// the reply of the engine, body is about to end, and its result is the
		// only copy of the stop.
		if len(done) == 0 && s.callCancelled(ctx) && c.live() && c.answered.Load() == answered {
			abandoned = true
			c.claims--
			c.awaited = true // no result says that the script ends
			s.mu.Unlock()
			return "", true, errCancelled
		}
		s.mu.Unlock()
		r = <-done
	case <-w.ready:
		s.mu.Lock()
		select {
		case r = <-done:
			s.mu.Unlock()
		default:
			// The state of both sessions is read in one critical section.
			if c.live() && c.answered.Load() == answered {
				abandoned = true
				c.claims--
				c.awaited = true // the result says that it still runs
				defer s.mu.Unlock()
				// body may have seen the cancel already and sent nothing.
				if s.callCancelled(ctx) {
					return "", true, errCancelled
				}
				stillRunning = true
				return fmt.Sprintf("session %d still running; %s\nsession %d can wait for session %d: run session %d until its script finishes, then call stop with session=%d",
					c.id, s.pausedNoteLocked(w.conn), c.id, w.conn.id, w.conn.id, w.conn.id), true, nil
			}
			s.mu.Unlock()
			r = <-done
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if r.err != nil && !c.live() && c.id != 0 && s.cur.live() {
		next := ""
		if s.cur.currentState() == "running" {
			next = "; call status for its result"
		}
		return r.out, false, fmt.Errorf("session %d ended: %w; it is closed and needs no stop; the active session is now %d%s", c.id, r.err, s.cur.id, next)
	}
	if w.conn != nil && w.conn.live() && w.conn.currentState() == "break" {
		note := s.pausedNoteLocked(w.conn)
		if r.err != nil {
			return r.out, false, fmt.Errorf("%w\n%s", r.err, note)
		}
		r.out += "\n" + note
	}
	return r.out, false, r.err
}

// pausedNoteLocked tells the caller about the newly paused session c and what to
// call next. s.mu must be held.
func (s *session) pausedNoteLocked(c *engineConn) string {
	c.mu.Lock()
	note := fmt.Sprintf("session %d paused at %s", c.id, c.location())
	if exception := c.exceptionLocked(200); exception != "" {
		note += "\n" + truncateBytes(exception, 300)
	}
	note += c.bpNotes
	c.mu.Unlock()
	if c == s.cur {
		return note + fmt.Sprintf("\nsession %d is now the active session: call stack, context or run/step to drive it; sessions_list shows all sessions", c.id)
	}
	return note + "\n" + s.notActiveNoteLocked(c)
}

// notActiveNoteLocked says how to drive c, which is not the active session.
// s.mu must be held.
func (s *session) notActiveNoteLocked(c *engineConn) string {
	return fmt.Sprintf("session %d stays the active session; to drive session %d, call session_select with session=%d, or pass session=%d to the other tools",
		s.cur.id, c.id, c.id, c.id)
}

// summaryLocked is the short result of a run or step that nobody waited for.
// c.mu must be held.
func (c *engineConn) summaryLocked(err error) string {
	if err != nil {
		return "error: " + truncateBytes(escapeLine(err.Error()), 500)
	}
	state := c.stateLocked()
	out := fmt.Sprintf("state=%s location=%s", state, c.location())
	if c.excClass != "" {
		out += " exception=" + escapeLine(c.excClass)
		if c.excMsg != "" {
			out += ": " + truncateBytes(escapeLine(c.excMsg), 200)
		}
	}
	if state == "stopping" {
		out += fmt.Sprintf(" (script finished; call stop with session=%d to let its request end)", c.id)
	}
	return out + c.bpNotes
}

// sessionLinesLocked is one line per live session. s.mu must be held.
func (s *session) sessionLinesLocked() []string {
	var lines []string
	for _, c := range s.liveConnsLocked() {
		mark := " "
		if c == s.cur {
			mark = "*"
		}
		c.mu.Lock()
		lines = append(lines, fmt.Sprintf("%s %d state=%s location=%s fileuri=%s appid=%s", mark, c.id, c.stateLocked(), c.location(),
			cleanClientText(s.toHost(c.fileuri), 256), cleanClientText(c.appid, 64)))
		c.mu.Unlock()
	}
	return lines
}

// unreadOutput is the script output that the result of a has to show, as text.
func (s *session) unreadOutput(a *acceptAttempt) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return a.stdout.text()
}

// outcome returns the connection that ended the wait of a, its state, and the
// unread script output unless the script still runs. It also decides who
// reports the end of the first connection of the call: the result of this call,
// or a later status. s.mu makes that decision atomic with the drop of the
// connection. command says that the call is run_command.
func (s *session) outcome(a *acceptAttempt, command bool) (*engineConn, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := a.conn
	if c == nil {
		c = a.first
	}
	if c == nil {
		c = s.cur
	}
	state := c.currentState()
	if first := a.first; first != nil {
		first.claims--
		first.fromCommand = command
		if first != c || state != "stopping" && state != "no session" {
			s.expectLocked(first)
		}
	}
	var output string
	if state != "running" {
		output = a.stdout.take()
	}
	return c, state, output
}

// waitText is the result of a request or command whose script has not ended.
// The argument what names what the call fired.
func (s *session) waitText(what string, c *engineConn, state string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	several := s.multiLocked() || c != s.cur
	name := "session"
	if several {
		name = fmt.Sprintf("session %d", c.id)
	}
	// With one session, only a stop after a reply to run or a step differs from
	// the start. answered counts it together with the new state, so it is
	// current also before pausedNow.
	if state == "break" && !several && c.answered.Load() == 0 {
		state = "started"
	}
	var out string
	switch state {
	case "break":
		c.mu.Lock()
		out = fmt.Sprintf("%s fired; %s paused at %s — call run/step to drive", what, name, c.location()) + c.bpNotes
		c.mu.Unlock()
	case "running":
		return fmt.Sprintf("%s fired; %s still running — check status", what, name)
	default:
		out = fmt.Sprintf("%s fired; %s paused at script start — call run/step to drive", what, name)
	}
	if several && c != s.cur {
		out += "\n" + s.notActiveNoteLocked(c)
	}
	return out
}

// --- late reports -----------------------------------------------------------
//
// A script or a command can end after the call that started it. The next status
// shows such an end once. session.repMu guards the lists. It is a leaf lock.

// maxReports is how many unread reports xdbg keeps, see addReportLocked.
const maxReports = 5

// lateReport is the end of a session or of a run_command command that no
// result has shown, or what a cancelled call took. One of conn, cmd and shown
// is set; a report that goes back after a cancelled status keeps conn.
type lateReport struct {
	conn        *engineConn
	awaited     bool // show the end also without output
	fromCommand bool // the command report has the output
	cmd         *lateCommand
	shown       string // the status lines, when they are made already
}

// lateCommand is the command of a run_command call. repMu guards late, done and
// err.
type lateCommand struct {
	name string
	out  *commandOutput
	late bool // the call returned while the command still ran
	done bool
	err  error
}

// keepReportLocked keeps a report of the dropped connection c, when there is
// something to tell: a result said that the script goes on, or output is
// unread. s.mu must be held.
func (s *session) keepReportLocked(c *engineConn) {
	c.mu.Lock()
	ended, output := c.ended, c.stdout
	c.mu.Unlock()
	// The result of stop or detach tells the end.
	if ended || !c.awaited && (c.fromCommand || output.size() == 0) {
		return
	}
	s.addReport(lateReport{conn: c, awaited: c.awaited, fromCommand: c.fromCommand})
}

// addReport keeps r for status.
func (s *session) addReport(r lateReport) {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	s.addReportLocked(r)
}

// addReportLocked adds r. A full list first loses its oldest report that
// nobody awaits, and only then its oldest one. s.repMu must be held.
func (s *session) addReportLocked(r lateReport) {
	s.reports = append(s.reports, r)
	s.trimReportsLocked()
}

// trimReportsLocked drops the reports over maxReports. s.repMu must be held.
func (s *session) trimReportsLocked() {
	for len(s.reports) > maxReports {
		i := max(0, slices.IndexFunc(s.reports, func(r lateReport) bool { return r.cmd == nil && !r.awaited }))
		s.reports = slices.Delete(s.reports, i, i+1)
		s.reportsDropped++
	}
}

// hasReportOf reports whether a report of the ended session id waits for status.
func (s *session) hasReportOf(id int) bool {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	return slices.ContainsFunc(s.reports, func(r lateReport) bool { return r.conn != nil && r.conn.id == id })
}

// hasReport reports whether a report of c waits for status.
func (s *session) hasReport(c *engineConn) bool {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	return slices.ContainsFunc(s.reports, func(r lateReport) bool { return r.conn == c })
}

// keepCommand is called when a run_command call returns before the end of its
// command: the end then gets a report. It reports false when the command has
// ended in the meantime.
func (s *session) keepCommand(cmd *lateCommand) bool {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	if cmd.done {
		return false
	}
	cmd.late = true
	s.running = append(s.running, cmd)
	return true
}

// commandEnded records the end of cmd. killed says that xdbg stopped it, which
// is not news.
func (s *session) commandEnded(cmd *lateCommand, err error, killed bool) {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	cmd.done, cmd.err = true, err
	if !cmd.late {
		return
	}
	s.running = slices.DeleteFunc(s.running, func(c *lateCommand) bool { return c == cmd })
	if !killed {
		s.addReportLocked(lateReport{cmd: cmd})
	}
}

// takeReports returns the status lines of the unread reports, which are gone
// after it, and of the commands that still run. t gets the unread reports.
func (s *session) takeReports(t *taken) string {
	s.repMu.Lock()
	reports, dropped, running := s.reports, s.reportsDropped, slices.Clone(s.running)
	s.reports, s.reportsDropped = nil, 0
	s.repMu.Unlock()
	var out string
	if dropped > 0 {
		out += fmt.Sprintf("\nreports_dropped=%d", dropped)
	}
	t.dropped = dropped
	for _, r := range reports {
		text := r.text()
		if text == "" {
			continue
		}
		out += text
		// A command report is never the first to drop, also without cmd.
		r.awaited = r.awaited || r.cmd != nil
		r.cmd, r.shown = nil, text
		t.reports = append(t.reports, r)
	}
	for _, cmd := range running {
		out += "\ncommand_running: " + cleanClientText(cmd.name, 200)
	}
	return out
}

// text is the status lines of r, or "" when another result has shown all of it.
func (r lateReport) text() string {
	if r.shown != "" {
		return r.shown
	}
	if cmd := r.cmd; cmd != nil {
		how := "completed"
		if cmd.err != nil {
			how = truncateBytes(escapeLine(cmd.err.Error()), 500)
		}
		out := fmt.Sprintf("\ncommand_ended: %s: %s", cleanClientText(cmd.name, 200), how)
		if block := cmd.out.takeUnseen(); block != "" {
			out += "\n" + block
		}
		return out
	}
	c := r.conn
	c.mu.Lock()
	ended, finished, cause, output, lastRun := c.ended, c.finished, c.endCause, c.stdout, c.lastRun
	c.lastRun = ""
	c.mu.Unlock()
	if ended {
		return "" // stop or detach came after the drop
	}
	block := output.take()
	if r.fromCommand {
		block = "" // taken all the same, so that it does not count as unread
	}
	if block == "" && !r.awaited {
		return ""
	}
	how := "the connection closed before the script reported its end"
	switch {
	case finished:
		how = "script completed"
	case cause != "":
		how = "xdbg closed the connection before the script reported its end: " + cause
	}
	out := fmt.Sprintf("\nended: session %d: %s", c.id, how)
	// Where the script paused. The end itself, or the error of the lost
	// connection, is in the line above.
	if lastRun != "" && !finished {
		out += fmt.Sprintf("\nlast_run: session %d: %s", c.id, lastRun)
	}
	if block != "" {
		out += "\n" + block
	}
	return out
}
