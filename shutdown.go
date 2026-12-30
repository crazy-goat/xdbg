package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// defaultEOFGrace is how long a pending call can still finish after EOF on
// stdin. A client that pipes its requests and closes stdin gets the answers of
// the calls that are fast.
const defaultEOFGrace = 500 * time.Millisecond

// defaultShutdownLimit bounds the end of the server after the grace: the detach
// of the sessions, the end of the commands and the end of the pending calls.
const defaultShutdownLimit = 2 * time.Second

// signalGrace is how long a command tree has to end after xdbg forwarded a
// signal to it, before xdbg kills it.
const signalGrace = 200 * time.Millisecond

var errShutdown = errors.New("xdbg is shutting down")

// signalCause is the cancel cause of session.ctx after a signal.
type signalCause struct{ sig syscall.Signal }

func (c signalCause) Error() string { return "xdbg got the signal " + c.sig.String() }

// handleSignals starts the end of the server on SIGINT, SIGTERM and SIGHUP. A
// signal that the parent ignores (nohup) stays ignored.
func (s *session) handleSignals() {
	ch := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signal.Notify(ch, sig)
		}
	}
	// Without this, a write to a client that is gone ends the process before it
	// has stopped its commands. Notify, unlike Ignore, is not inherited.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	go func() {
		sig := (<-ch).(syscall.Signal)
		log.Printf("got %s, shutting down", sig)
		s.stopWaits(signalCause{sig})
	}()
}

// stopWaits cancels s.ctx: every wait ends, no new listener or command starts,
// and the commands that run are stopped.
func (s *session) stopWaits(cause error) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	s.cancel(cause)
}

// startCommand counts a shell command, so that shutdown waits for its end. The
// caller calls s.cmds.Done after it.
func (s *session) startCommand() error {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	if s.ctx.Err() != nil {
		return errShutdown
	}
	s.cmds.Add(1)
	return nil
}

// shutdown cancels the waits and the commands, closes the listener and detaches
// every live session, so that its script can run to its end. It returns when all
// of that has ended, or at the end of ctx.
func (s *session) shutdown(ctx context.Context) {
	s.stopWaits(errShutdown)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.mu.Lock()
		s.closeListenerLocked(s.ln)
		conns := s.liveConnsLocked()
		s.mu.Unlock()
		var wg sync.WaitGroup
		for _, c := range conns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// end waits at most controlTimeout for the reply.
				if _, err := s.end(c.id, "detach", "detached", &taken{}); err != nil {
					log.Printf("detach session %d: %v", c.id, err)
				}
			}()
		}
		wg.Wait()
		s.cmds.Wait()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("shutdown: not finished in time")
	}
}

// killTree makes the cancel of c stop every process that c started too: c gets
// a process group of its own. A signal to the process group of xdbg, such as
// Ctrl-C, does not reach that group, so xdbg forwards the signal that it got.
//
// server is the context of the session, not the one of c. The caller of c can
// see the end of server and cancel the context of c before the cause arrives
// there, and then the signal would be lost.
func killTree(server context.Context, c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		var cause signalCause
		if errors.As(context.Cause(server), &cause) {
			syscall.Kill(-c.Process.Pid, cause.sig) //nolint:errcheck // SIGKILL follows
			time.Sleep(signalGrace)
		}
		err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// killRest kills what is left of the process group of c after c.Run. os/exec
// does not call Cancel after it has reaped sh, so a background job of a shell
// that has ended needs this.
//
// sh is reaped here, but its group id is still safe: the kernel does not give
// this number to a new process while the group has a member. Without a member,
// the kill fails with ESRCH. Another group could get the number only if the
// system used up all process ids since the reap, at most commandWaitDelay ago.
func killRest(c *exec.Cmd) {
	if c.Process != nil {
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL) //nolint:errcheck // ESRCH: nothing is left
	}
}

// stoppedBySignal reports whether a signal ended the process of c. Call it
// after c.Wait.
func stoppedBySignal(c *exec.Cmd) bool {
	if c.ProcessState == nil {
		return false
	}
	status, ok := c.ProcessState.Sys().(syscall.WaitStatus)
	return ok && status.Signaled()
}
