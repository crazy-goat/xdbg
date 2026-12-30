package main

// The cancel of one tool call with notifications/cancelled. Each call has a
// context of its own, derived from the context of the session, so the end of
// the server ends every call as before.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
)

// errCancelled ends a call that its client cancelled. A call that returns it
// gets no response, so it must leave everything that a result would show for a
// later result. A call of another tool that the client cancelled gets no
// response either, and keepCancelled keeps what it took.
var errCancelled = errors.New("the client cancelled the call")

// maxCancelLog limits the text of the client in the log line of a cancel.
const maxCancelLog = 200

// waitingTools are the tools that wait for the application, a script or a
// command. A cancel ends their wait. When such a call returns a result all the
// same, it finished before the cancel took effect and xdbg sends the result: it
// can be the only copy of output or of an end of a script. The other tools
// answer fast, or wait for a reply of the engine that xdbg must read for the
// protocol. They run to their end, and xdbg drops the response. The data that
// such a response shows one time stays for status, see taken.
var waitingTools = map[string]bool{
	"listen": true, "request": true, "request_from_files": true, "run_command": true,
	"run": true, "run_to_line": true, "step_into": true, "step_over": true, "step_out": true,
	"container_status": true, "container_enable": true, "container_disable": true,
}

// taken is the data that a call took for its result and that no later result
// shows again. The code that takes the data fills it in.
type taken struct {
	session int          // the session of the result and of lastRun
	whole   bool         // all of the result is kept: it has script output, or it hides a late report
	lastRun string       // of status
	reports []lateReport // of status, with their text in shown
	dropped int          // of status: reports_dropped
}

// keepCancelled keeps the data in t for the next status, because the client
// gets no response for its call of tool. result and err are what that response
// had. The reports of a status go back as they were. Each line of the rest
// starts with "> ", so it cannot pass for a line of the status that shows it.
func (s *session) keepCancelled(tool, result string, err error, t *taken) {
	s.repMu.Lock()
	defer s.repMu.Unlock()
	// They are older than the reports that came in the meantime.
	s.reports = append(t.reports, s.reports...)
	s.reportsDropped += t.dropped
	s.trimReportsLocked()
	switch {
	case t.whole:
		if err != nil {
			result = err.Error()
		}
	case t.lastRun != "":
		result = "last_run: " + t.lastRun
	default:
		return
	}
	text := fmt.Sprintf("\ncancelled_call: %s (session %d)\n> %s", tool, t.session, strings.ReplaceAll(result, "\n", "\n> "))
	s.addReportLocked(lateReport{shown: text, awaited: true})
}

// callCancelled reports whether the client cancelled the call of ctx. ctx also
// ends with the server and at the end of its call, which a run that returned
// early outlives. Neither is a cancel of the client, so only the cause counts.
func (s *session) callCancelled(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errCancelled) && s.ctx.Err() == nil
}

// waitError is why a wait ended with the end of the context of its call.
func (s *session) waitError() error {
	if s.ctx.Err() != nil {
		return errShutdown
	}
	return errCancelled
}

// requestKey is the map key of a JSON-RPC id, or "" for a value that is no
// string and no number. The string "1" and the number 1 are different ids.
func requestKey(id json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(id))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return ""
	}
	switch v := v.(type) {
	case string:
		return "s" + v
	case json.Number:
		return "n" + v.String()
	}
	return ""
}

// register makes the context of the tool call with id, so that a cancel can
// find it. The read loop calls it before it reads the next message. end
// releases the context. A client must not use the id of a live call again; when
// it does, a cancel of that id means the first call, and the second one cannot
// be cancelled.
func (m *mcpServer) register(id json.RawMessage) (ctx context.Context, end func()) {
	ctx, cancel := context.WithCancelCause(m.sess.ctx)
	release := func() { cancel(nil) }
	key := requestKey(id)
	m.callMu.Lock()
	defer m.callMu.Unlock()
	if _, live := m.calls[key]; live || key == "" {
		return ctx, release
	}
	if m.calls == nil {
		m.calls = make(map[string]context.CancelCauseFunc)
	}
	m.calls[key] = cancel
	return ctx, func() {
		m.callMu.Lock()
		defer m.callMu.Unlock()
		delete(m.calls, key)
		release()
	}
}

// cancelCall handles notifications/cancelled. A notification gets no reply, so
// a malformed one, and one for an unknown or finished call, do nothing.
func (m *mcpServer) cancelCall(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
		Reason    string          `json:"reason"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	key := requestKey(p.RequestID)
	m.callMu.Lock()
	defer m.callMu.Unlock()
	cancel, ok := m.calls[key]
	if !ok {
		return
	}
	cancel(errCancelled)
	log.Printf("call %s cancelled: %s", cleanClientText(key[1:], maxCancelLog), cleanClientText(p.Reason, maxCancelLog))
}

// expectLocked says that no result reports the end of c, the first connection
// of a call: a later status does. s.mu must be held.
func (s *session) expectLocked(c *engineConn) {
	c.awaited = true
	if !c.live() {
		s.keepReportLocked(c) // it ended, and no result says so
	}
}

// leave ends the wait of a cancelled listen, request or run_command call. It
// reports whether the session of the call exists: then the call leaves it as at
// its time limit, and a later status reports its end. Without a session, the
// call must not get one any more, so leave gives up the connection of a that is
// not published yet. command says that the call is run_command.
func (s *session) leave(a *acceptAttempt, command bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := a.first
	if first == nil {
		a.cancelled = true
		if s.acceptAttempt == a && s.acceptedConn != nil {
			s.acceptedConn.Close() //nolint:errcheck // best-effort cancellation cleanup
			s.acceptedConn = nil
		}
		return false
	}
	first.claims--
	first.fromCommand = command
	s.expectLocked(first)
	return true
}
