package main

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStackFormatsFrames(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="stack_get" transaction_id="1">` +
		`<stack where="{main}" level="0" type="file" filename="file:///d/index.php" lineno="12"/>` +
		`<stack where="App\Foo-&gt;bar" level="1" type="file" filename="file:///usr/share/php/x.php" lineno="3"/>` +
		`</response>`)

	out, err := s.Stack()
	if command := <-response; command != "stack_get -i 1" {
		t.Fatalf("engine got %q", command)
	}
	want := "#0 {main}  /l/index.php:12\n#1 App\\Foo->bar  /usr/share/php/x.php:3\n"
	if err != nil || out != want {
		t.Fatalf("Stack() = %q, %v; want %q", out, err, want)
	}
}

func TestStackEmpty(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="stack_get" transaction_id="1"/>`)

	out, err := s.Stack()
	<-response
	if err != nil || out != "(no stack — not paused?)" {
		t.Fatalf("Stack() = %q, %v", out, err)
	}
}

func TestContextFormatsVariables(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="context_get" transaction_id="1">` +
		`<property name="$n" type="int"><![CDATA[7]]></property>` +
		`<property name="$s" type="string" encoding="base64"><![CDATA[aGVsbG8=]]></property>` +
		`<property name="$u" type="uninitialized"></property>` +
		`</response>`)

	out, err := s.Context(1, 0)
	if command := <-response; command != "context_get -i 1 -d 1" {
		t.Fatalf("engine got %q", command)
	}
	want := "$n (int) = 7\n$s (string) = hello\n$u (uninitialized) = <uninitialized>\n"
	if err != nil || out != want {
		t.Fatalf("Context() = %q, %v; want %q", out, err, want)
	}
}

func TestContextEmpty(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="context_get" transaction_id="1"/>`)

	out, err := s.Context(0, 0)
	<-response
	if err != nil || out != "(no variables)" {
		t.Fatalf("Context() = %q, %v", out, err)
	}
}

func TestEvalSendsBase64AndDecodesResult(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="eval" transaction_id="1">` +
		`<property type="string" encoding="base64"><![CDATA[YWJj]]></property></response>`)

	out, err := s.Eval(`strtoupper("x")`)
	if command := <-response; command != `eval -i 1 -- c3RydG91cHBlcigieCIp` {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "(string) abc" {
		t.Fatalf("Eval() = %q, %v", out, err)
	}
}

func TestEvalNoResult(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="eval" transaction_id="1"/>`)

	out, err := s.Eval("1")
	if command := <-response; command != "eval -i 1 -- MQ==" {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "(no result)" {
		t.Fatalf("Eval() = %q, %v", out, err)
	}
}

func TestPropertyGetValue(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="property_get" transaction_id="1">` +
		`<property name="$x" fullname="$x" type="int"><![CDATA[42]]></property></response>`)

	out, err := s.PropertyGet("$x", 2, 0, defaultMaxDepth, 4096, 0)
	if command := <-response; command != `property_get -i 1 -d 2 -p 0 -m 4096 -n "$x"` {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "$x (int) = 42" {
		t.Fatalf("PropertyGet() = %q, %v", out, err)
	}
}

func TestPropertyGetNotFound(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="property_get" transaction_id="1"/>`)

	out, err := s.PropertyGet("$nope", 0, 0, defaultMaxDepth, 4096, 0)
	if command := <-response; command != `property_get -i 1 -d 0 -p 0 -m 4096 -n "$nope"` {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "(not found)" {
		t.Fatalf("PropertyGet() = %q, %v", out, err)
	}
}

func TestPropertySetSendsBase64(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="property_set" transaction_id="1" success="1"/>`)

	out, err := s.PropertySet("$x", `"hi"`)
	if command := <-response; command != `property_set -i 1 -n "$x" -- ImhpIg==` {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != `$x = "hi"` {
		t.Fatalf("PropertySet() = %q, %v", out, err)
	}
}

func TestStepReportsStateReasonLocation(t *testing.T) {
	s, eng := newActiveSession(t, "started")
	response := eng.answer(xmlProlog + `<response xmlns:xdebug="https://xdebug.org/dbgp/xdebug" command="step_into" transaction_id="1" status="break" reason="ok">` +
		`<xdebug:message filename="file:///d/src/A.php" lineno="9"/></response>`)

	out, err := s.step("step_into", false)
	if command := <-response; command != "step_into -i 1" {
		t.Fatalf("engine got %q", command)
	}
	want := "state=break reason=ok\nlocation=/l/src/A.php:9"
	if err != nil || out != want {
		t.Fatalf("step() = %q, %v; want %q", out, err, want)
	}
	if status := s.Status(); status != "state=break\nlocation=/l/src/A.php:9\nbreakpoints=0" {
		t.Fatalf("Status() = %q", status)
	}
}

func TestSetBreakpointValidation(t *testing.T) {
	s := newSession("/l", "/d")
	for _, input := range []struct {
		file string
		line int
	}{{"", 3}, {"a.php", 0}, {"a.php", -1}} {
		if _, err := s.SetBreakpoint(bp{file: input.file, line: input.line}); err == nil || !strings.Contains(err.Error(), "file and line>0 required") {
			t.Errorf("SetBreakpoint(bp{file: %q, line: %d}) error = %v", input.file, input.line, err)
		}
	}
	for _, tc := range []struct {
		b   bp
		err string
	}{
		{bp{file: "a.php", line: 3, hitValue: 3, hitCond: "<"}, "hit_condition must be one of >=, ==, %"},
		{bp{file: "a.php", line: 3, hitCond: "=="}, "hit_condition needs hit_value"},
		{bp{file: "a.php", line: 3, hitValue: 0, hitCond: ">="}, "hit_condition needs hit_value"},
		{bp{file: "a.php", line: 3, hitValue: -1}, "hit_value must be >= 0"},
	} {
		if _, err := s.SetBreakpoint(tc.b); err == nil || err.Error() != tc.err {
			t.Errorf("SetBreakpoint(%+v) error = %v; want %q", tc.b, err, tc.err)
		}
	}
	if len(s.pending) != 0 {
		t.Fatalf("invalid input must not queue a breakpoint: %+v", s.pending)
	}
}

// The schema has minimum 0 for hit_value: 0 is no hit filter.
func TestSetBreakpointAcceptsZeroHitValue(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.SetBreakpoint(bp{file: "a.php", line: 3, hitValue: 0})
	if err != nil || out != "breakpoint queued q1 /l/a.php:3 (applied on next session)" {
		t.Fatalf("SetBreakpoint() = %q, %v", out, err)
	}
}

func TestSetBreakpointQueuedHitConditionDefaults(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.SetBreakpoint(bp{file: "a.php", line: 4, hitValue: 3})
	if err != nil || out != "breakpoint queued q1 /l/a.php:4 hit>=3 (applied on next session)" {
		t.Fatalf("SetBreakpoint() = %q, %v", out, err)
	}
	if len(s.pending) != 1 || s.pending[0].hitCond != ">=" || s.pending[0].hitValue != 3 {
		t.Fatalf("pending = %+v; want default hitCond >= and hitValue 3", s.pending)
	}
	list, err := s.BreakpointList()
	if err != nil || list != "queued q1 /l/a.php:4 hit>=3\n" {
		t.Fatalf("BreakpointList = %q, %v; want the hit count", list, err)
	}
}

func TestSetBreakpointQueuedWithoutSession(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.SetBreakpoint(bp{file: "/l/src/A.php", line: 5})
	if err != nil || out != "breakpoint queued q1 /l/src/A.php:5 (applied on next session)" {
		t.Fatalf("SetBreakpoint() = %q, %v", out, err)
	}
	if len(s.pending) != 1 || s.pending[0] != (bp{file: "/d/src/A.php", line: 5, qid: "q1"}) {
		t.Fatalf("pending = %+v", s.pending)
	}
}

func TestSetBreakpointAppliedInSession(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="breakpoint_set" transaction_id="1" state="enabled" id="12"/>`)

	out, err := s.SetBreakpoint(bp{file: "src/A.php", line: 5})
	if command := <-response; command != `breakpoint_set -i 1 -t line -f "file:///d/src/A.php" -n 5` {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "breakpoint set id=12 /l/src/A.php:5" {
		t.Fatalf("SetBreakpoint() = %q, %v", out, err)
	}
	if len(s.pending) != 1 || engineIDAt(s, 0) != "12" {
		t.Fatalf("pending = %+v", s.pending)
	}
}

func TestBreakpointClearAllWithoutSession(t *testing.T) {
	s := newSession("/l", "/d")
	s.pending = []bp{{file: "/d/a.php", line: 1}, {file: "/d/b.php", line: 2}}

	out, err := s.BreakpointClearAll()
	if err != nil || out != "cleared 2 breakpoint(s)" || s.pending != nil {
		t.Fatalf("BreakpointClearAll() = %q, %v, pending %+v", out, err, s.pending)
	}
}

func TestBreakpointClearAllRemovesApplied(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{
		applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q1"}),
		{file: "/d/b.php", line: 2, qid: "q2"},
		applied(s, "9", bp{file: "/d/c.php", line: 4, qid: "q3"}),
	}
	commands := make(chan string, 2)
	go func() {
		for i := 0; i < 2; i++ {
			command, tx := eng.readCmd()
			name, args, ok := strings.Cut(command, " ")
			if !ok {
				eng.t.Errorf("engine got malformed command %q", command)
				return
			}
			commands <- fmt.Sprintf("%s -i %s %s", name, tx, args)
			eng.send(xmlProlog + fmt.Sprintf(`<response command="breakpoint_remove" transaction_id="%s"/>`, tx))
		}
	}()

	out, err := s.BreakpointClearAll()
	if err != nil || out != "cleared 3 breakpoint(s)" {
		t.Fatalf("BreakpointClearAll() = %q, %v", out, err)
	}
	for _, want := range []string{"breakpoint_remove -i 1 -d 3", "breakpoint_remove -i 2 -d 9"} {
		select {
		case command := <-commands:
			if command != want {
				t.Errorf("engine got %q, want %q", command, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("engine did not get %q", want)
		}
	}
}

func TestDetachSendsDetachAndDropsConnection(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="detach" transaction_id="1" status="stopping"/>`)

	out, err := s.Detach()
	if command := <-response; command != "detach -i 1" {
		t.Fatalf("engine got %q", command)
	}
	if err != nil || out != "detached" || s.cur.live() || s.cur.state != "no session" {
		t.Fatalf("Detach() = %q, %v; conn nil %v, state %q", out, err, !s.cur.live(), s.cur.state)
	}
}

func TestStopWithoutSession(t *testing.T) {
	s := newSession("/l", "/d")
	out, err := s.Stop()
	if err != nil || out != "stopped" || s.cur.state != "no session" {
		t.Fatalf("Stop() = %q, %v, state %q", out, err, s.cur.state)
	}
}

// Every tool that prints a value shows distinct markers (issue #101).
func TestToolsShowValueMarkers(t *testing.T) {
	for _, tc := range []struct{ typ, marker string }{
		{"string", `""`},
		{"null", "null"},
		{"uninitialized", "<uninitialized>"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			prop := `<property name="$v" type="` + tc.typ + `"></property>`
			check := func(tool, command, want string, call func(*session) (string, error)) {
				t.Helper()
				s, eng := newActiveSession(t, "break")
				response := eng.answer(xmlProlog + `<response command="` + command + `" transaction_id="1">` + prop + `</response>`)
				out, err := call(s)
				<-response
				if err != nil || out != want {
					t.Fatalf("%s = %q, %v; want %q", tool, out, err, want)
				}
			}
			line := "$v (" + tc.typ + ") = " + tc.marker
			check("context", "context_get", line+"\n", func(s *session) (string, error) { return s.Context(0, 0) })
			check("eval", "eval", "("+tc.typ+") "+tc.marker, func(s *session) (string, error) { return s.Eval("$v") })
			check("property_get", "property_get", line, func(s *session) (string, error) {
				return s.PropertyGet("$v", 0, 0, defaultMaxDepth, 4096, 0)
			})
			check("watch_list", "eval", "watches:\n  [1] $v = ("+tc.typ+") "+tc.marker, func(s *session) (string, error) {
				s.watches = []watch{{id: 1, expr: "$v"}}
				return s.WatchList()
			})

			s, _ := newActiveSession(t, "break")
			r := &xResp{Status: "break"}
			r.ReturnValue = &struct {
				Props []xProp `xml:"property"`
			}{Props: []xProp{{Type: tc.typ}}}
			want := "\nreturn_value=(" + tc.typ + ") " + tc.marker
			if out := s.cur.stepOutputLocked(r); !strings.HasSuffix(out, want) {
				t.Fatalf("step output = %q; want suffix %q", out, want)
			}
		})
	}
}

// waitBlocked waits until a goroutine that runs method is blocked with the
// given wait reason.
func waitBlocked(t *testing.T, reason, method string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		n := runtime.Stack(buf, true)
		for n == len(buf) { // truncated dump
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "["+reason) && (strings.Contains(g, "(*session)."+method+"(") || strings.Contains(g, "(*engineConn)."+method+"(")) {
				return
			}
		}
	}
	t.Fatalf("%s did not block on %s", method, reason)
}

// waitBlockedOnSeq waits until method is blocked on seqMu, that
// is, after it took its snapshot and before it sends.
func waitBlockedOnSeq(t *testing.T, method string) {
	t.Helper()
	waitBlocked(t, "sync.Cond.Wait", method)
}

// replaceSession makes s adopt a new engine, which applies the pending
// breakpoints with engine id 77. The returned channel receives every later
// command that is not part of the handshake.
func replaceSession(t *testing.T, s *session) <-chan string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return replaceSessionLocked(t, s)
}

// replaceSessionLocked is replaceSession for a caller that holds s.mu.
func replaceSessionLocked(t *testing.T, s *session) <-chan string {
	t.Helper()
	eng, conn := newPipe(t)
	commands := make(chan string, 10)
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/new.php"/>`)
		for {
			command, tx, err := eng.readCmdErr()
			if err != nil {
				return
			}
			name, _, _ := strings.Cut(command, " ")
			reply := `<response command="` + name + `" id="77"/>`
			switch name {
			case "feature_get":
				reply = featureAsyncResponse
			case "feature_set":
			default:
				commands <- command
			}
			eng.send(xmlProlog + withTx(reply, tx))
		}
	}()
	applied := len(s.pending)
	s.adoptLocked(conn)
	for range applied {
		if command := <-commands; !strings.HasPrefix(command, "breakpoint_set ") {
			t.Errorf("handshake sent %q; want breakpoint_set", command)
		}
	}
	return commands
}

func assertNoCommands(t *testing.T, commands <-chan string) {
	t.Helper()
	select {
	case command := <-commands:
		t.Errorf("replacement engine got %q; want nothing", command)
	default:
	}
}

// The session is replaced after the clear has taken the list: the second id must
// not reach the replacement.
func TestBreakpointClearAllSessionReplaced(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{
		applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q1"}),
		applied(s, "9", bp{file: "/d/b.php", line: 2, qid: "q2"}),
	}

	result := make(chan string, 1)
	go func() {
		out, err := s.BreakpointClearAll()
		result <- fmt.Sprint(out, err)
	}()
	eng.readCmd() // the first removal gets no reply
	s.mu.Lock()
	s.pending = append(s.pending, bp{file: "/d/c.php", line: 3, qid: "q3"})
	s.mu.Unlock()
	commands := replaceSession(t, s)

	want := "cleared 2 breakpoint(s)\nnote: the session was replaced during the clear; breakpoints of the new session stay (see breakpoint_list)<nil>"
	if got := <-result; got != want {
		t.Errorf("BreakpointClearAll() = %q, want %q", got, want)
	}
	assertNoCommands(t, commands)
	if want := []pendingEntry{{bp{file: "/d/c.php", line: 3, qid: "q3"}, engineBP{id: "77"}}}; !slices.Equal(pendingEntries(s), want) {
		t.Errorf("pending = %+v, want %+v", pendingEntries(s), want)
	}
}

// The session is replaced while the clear waits for seqMu: adopt applies the
// entries again, so the clear must remove them from the replacement.
func TestBreakpointClearAllSessionReplacedWhileWaiting(t *testing.T) {
	s, _ := newActiveSession(t, "break")
	s.pending = []bp{applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q1"})}

	gate := &s.cur.seqMu // the replacement has its own gate
	gate.Lock()          // park the clear
	result := make(chan string, 1)
	go func() {
		out, err := s.BreakpointClearAll()
		result <- fmt.Sprint(out, err)
	}()
	waitBlockedOnSeq(t, "BreakpointClearAll")
	commands := replaceSession(t, s)
	gate.Unlock()

	if got := <-result; got != "cleared 1 breakpoint(s)<nil>" {
		t.Errorf("BreakpointClearAll() = %q", got)
	}
	select {
	case got := <-commands:
		if got != "breakpoint_remove -d 77" {
			t.Errorf("replacement engine got %q; want the removal of id 77", got)
		}
	default:
		t.Error("the replacement engine keeps the breakpoint")
	}
	assertNoCommands(t, commands)
	if len(s.pending) != 0 {
		t.Errorf("pending = %+v; want none", s.pending)
	}
}

const removeReplacedQ1 = "session was replaced during the removal; breakpoint q1 is still set, retry with q1"

// The old engine confirms the removal, but adopt applies the entry again before
// the list is updated.
func TestBreakpointRemoveSessionReplacedAfterReply(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q1"})}
	result := make(chan string, 1)
	go func() {
		out, err := s.BreakpointRemove("q1")
		result <- fmt.Sprint(out, err)
	}()
	_, tx := eng.readCmd()
	s.mu.Lock() // park the removal after the reply, before it updates the list
	eng.send(xmlProlog + withTx(`<response command="breakpoint_remove"/>`, tx))
	waitBlocked(t, "sync.Mutex.Lock", "applyResp")
	commands := replaceSessionLocked(t, s)
	s.mu.Unlock()

	if got := <-result; got != removeReplacedQ1 {
		t.Errorf("BreakpointRemove() = %q, want %q", got, removeReplacedQ1)
	}
	assertNoCommands(t, commands)
	if want := []pendingEntry{{bp{file: "/d/a.php", line: 1, qid: "q1"}, engineBP{id: "77"}}}; !slices.Equal(pendingEntries(s), want) {
		t.Errorf("pending = %+v, want %+v", pendingEntries(s), want)
	}
}

func TestBreakpointRemoveSessionReplaced(t *testing.T) {
	s, _ := newActiveSession(t, "break")
	s.pending = []bp{applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q1"})}

	gate := &s.cur.seqMu // the replacement has its own gate
	gate.Lock()          // park the removal between its snapshot and its command
	result := make(chan error, 1)
	go func() {
		_, err := s.BreakpointRemove("q1")
		result <- err
	}()
	waitBlockedOnSeq(t, "BreakpointRemove")
	commands := replaceSession(t, s)
	gate.Unlock()

	if err := <-result; err == nil || err.Error() != removeReplacedQ1 {
		t.Errorf("BreakpointRemove() error = %v, want %q", err, removeReplacedQ1)
	}
	assertNoCommands(t, commands)
	if want := []pendingEntry{{bp{file: "/d/a.php", line: 1, qid: "q1"}, engineBP{id: "77"}}}; !slices.Equal(pendingEntries(s), want) {
		t.Errorf("pending = %+v, want %+v", pendingEntries(s), want)
	}
}

func TestRunToLineSessionReplacedDuringRun(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	// The replacement needs a breakpoint, else adopt runs the script to the end.
	s.pending = []bp{{file: "/d/a.php", line: 1, qid: "q1"}}
	running := make(chan struct{})
	go func() {
		_, tx := eng.readCmd()
		eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="5"/>`, tx))
		eng.readCmd() // run: no reply
		close(running)
	}()
	result := make(chan error, 1)
	go func() {
		_, err := s.RunToLine("a.php", 9)
		result <- err
	}()
	<-running
	commands := replaceSession(t, s)

	if err := <-result; err == nil {
		t.Error("RunToLine() = nil error, want the lost connection")
	}
	assertNoCommands(t, commands)
}

// liveSetters are the three tools that set a breakpoint in a live session.
var liveSetters = []struct {
	method, command string
	set             func(*session) (string, error)
}{
	{"SetBreakpoint", `breakpoint_set -t line -f "file:///d/b.php" -n 9`,
		func(s *session) (string, error) { return s.SetBreakpoint(bp{file: "b.php", line: 9}) }},
	{"SetExceptionBreakpoint", "",
		func(s *session) (string, error) { return s.SetExceptionBreakpoint("RuntimeException", 0, "") }},
	{"SetFunctionBreakpoint", "",
		func(s *session) (string, error) { return s.SetFunctionBreakpoint("f", "", "", 0, "") }},
}

// startLiveSet starts set on a session with one applied breakpoint and returns
// once the old engine has received the command.
func startLiveSet(t *testing.T, set func(*session) (string, error)) (*session, *fakeEngine, string, <-chan string) {
	t.Helper()
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{applied(s, "3", bp{file: "/d/a.php", line: 1, qid: "q0"})}
	result := make(chan string, 1)
	go func() {
		out, err := set(s)
		if err != nil {
			out = "error: " + err.Error()
		}
		result <- out
	}()
	_, tx := eng.readCmd()
	return s, eng, tx, result
}

// assertSetOnReplacement checks that the replacement got the new breakpoint
// exactly once and that pending holds only ids of the replacement.
func assertSetOnReplacement(t *testing.T, s *session, out, command string, commands <-chan string) {
	t.Helper()
	if !strings.Contains(out, "set id=77 ") {
		t.Errorf("reply = %q; want the id of the replacement", out)
	}
	select {
	case got := <-commands:
		if !strings.HasPrefix(got, "breakpoint_set ") || command != "" && got != command {
			t.Errorf("replacement engine got %q; want %q", got, command)
		}
	default:
		t.Error("replacement engine did not get the new breakpoint")
	}
	assertNoCommands(t, commands)
	if len(s.pending) != 2 || engineIDAt(s, 0) != "77" || engineIDAt(s, 1) != "77" {
		t.Errorf("pending = %+v; want two breakpoints with replacement ids", s.pending)
	}
}

func TestSetBreakpointSessionReplacedAfterReply(t *testing.T) {
	for _, tc := range liveSetters {
		t.Run(tc.method, func(t *testing.T) {
			s, eng, tx, result := startLiveSet(t, tc.set)
			s.mu.Lock() // park the setter after the reply, before it records the id
			eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="5"/>`, tx))
			waitBlocked(t, "sync.Mutex.Lock", "applyResp")
			commands := replaceSessionLocked(t, s)
			s.mu.Unlock()

			assertSetOnReplacement(t, s, <-result, tc.command, commands)
		})
	}
}

func TestSetBreakpointSessionReplacedInFlight(t *testing.T) {
	for _, tc := range liveSetters {
		t.Run(tc.method, func(t *testing.T) {
			s, _, _, result := startLiveSet(t, tc.set)
			commands := replaceSession(t, s) // the old engine never replies

			assertSetOnReplacement(t, s, <-result, tc.command, commands)
		})
	}
}

func TestSetBreakpointSessionEndedAfterReply(t *testing.T) {
	for _, tc := range liveSetters {
		t.Run(tc.method, func(t *testing.T) {
			s, eng, tx, result := startLiveSet(t, tc.set)
			s.mu.Lock()
			eng.send(xmlProlog + withTx(`<response command="breakpoint_set" id="5"/>`, tx))
			waitBlocked(t, "sync.Mutex.Lock", "applyResp")
			s.dropLocked()
			s.mu.Unlock()

			if out := <-result; !strings.Contains(out, "queued") {
				t.Errorf("reply = %q; want a queued breakpoint", out)
			}
			if len(s.pending) != 2 || engineIDAt(s, 1) != "" {
				t.Errorf("pending = %+v; want the new breakpoint without an id", s.pending)
			}
		})
	}
}

func TestBreakpointRemoveListChangedDuringCommand(t *testing.T) {
	queued := func(s *session) (string, error) { return s.BreakpointRemove("q1") }
	all := func(s *session) (string, error) {
		s.mu.Lock() // what a concurrent clear does to the list
		defer s.mu.Unlock()
		s.pending = nil
		return "", nil
	}
	for name, tc := range map[string]struct {
		concurrent func(*session) (string, error)
		want       []bp
	}{
		"earlier entry removed": {queued, []bp{{qid: "q3"}}},
		"list cleared":          {all, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, eng := newActiveSession(t, "break")
			s.pending = []bp{{qid: "q1"}, applied(s, "3", bp{qid: "q2"}), {qid: "q3"}}
			result := make(chan error, 1)
			go func() {
				_, err := s.BreakpointRemove("q2")
				result <- err
			}()
			_, tx := eng.readCmd()
			if _, err := tc.concurrent(s); err != nil {
				t.Fatal(err)
			}
			eng.send(xmlProlog + withTx(`<response command="breakpoint_remove"/>`, tx))

			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(s.pending, tc.want) {
				t.Errorf("pending = %+v, want %+v", s.pending, tc.want)
			}
		})
	}
}

// A connection that does not answer supports_async starts optimistic, also when
// the engine before it answered 0.
func TestAdoptStartsWithAsyncBreakPerConnection(t *testing.T) {
	s := newSession("/l", "/d")
	s.pending = []bp{{file: "/d/a.php", line: 3, qid: "q1"}}
	adoptFake(t, s, map[string]string{
		"feature_get": noAsyncResponse,
	})
	if _, err := s.step("break", false); err == nil || !strings.Contains(err.Error(), "supports_async=0") {
		t.Fatalf("pause = %v; want a supports_async=0 error", err)
	}

	eng, conn := newPipe(t)
	pauses := make(chan string, 1)
	go func() {
		eng.send(xmlProlog + `<init fileuri="file:///d/new.php"/>`)
		for {
			command, tx, err := eng.readCmdErr()
			if err != nil {
				return
			}
			name, _, _ := strings.Cut(command, " ")
			reply := `<response command="` + name + `" id="1"/>`
			switch name {
			case "feature_get":
				reply = `<response command="feature_get"><error code="3"><message>invalid</message></error></response>`
			case "break":
				pauses <- command
			}
			eng.send(xmlProlog + withTx(reply, tx))
		}
	}()
	s.adopt(conn)

	if _, err := s.step("break", false); err != nil {
		t.Fatalf("pause = %v; want it sent to the new engine", err)
	}
	<-pauses
}

// A reply that was read from the old connection, but is applied after the
// replacement, leaves the new connection alone.
func TestLateReplyDoesNotChangeReplacedSession(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{{file: "/d/a.php", line: 3, qid: "q1"}}
	old := s.cur
	result := make(chan error, 1)
	go func() {
		_, _, err := s.cmd("status", "")
		result <- err
	}()
	_, tx := eng.readCmd()

	s.mu.Lock() // park the waiter after the delivery, before it applies the reply
	eng.send(xmlProlog + withTx(`<response command="status" status="break">`+
		`<xdebug:message filename="file:///d/old.php" lineno="9"/></response>`, tx))
	waitBlocked(t, "sync.Mutex.Lock", "applyResp")
	commands := replaceSessionLocked(t, s)
	replacement, wantTx := s.cur, s.cur.tx
	s.mu.Unlock()

	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got := s.Status(); !strings.Contains(got, "state=started\nlocation=-\n") || s.cur != replacement || s.cur.tx != wantTx {
		t.Errorf("Status = %q, tx = %d; want the new session unchanged, tx = %d", got, s.cur.tx, wantTx)
	}
	if got := old.location(); got != "/l/old.php:9" {
		t.Errorf("old location = %q; want the late reply applied to its own connection", got)
	}
	assertNoCommands(t, commands)
}

// The session is replaced between two commands of one property_get: the rest of
// the sequence stays on the old connection and does not reach the new engine.
func TestPropertyGetStaysOnItsConnection(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	s.pending = []bp{{file: "/d/a.php", line: 3, qid: "q1"}}
	result := make(chan error, 1)
	go func() {
		_, err := s.PropertyGet("$x", 0, 0, defaultMaxDepth+1, 100, 0)
		result <- err
	}()
	_, tx := eng.readCmd() // feature_set max_depth

	s.mu.Lock() // park the sequence between feature_set and property_get
	eng.send(xmlProlog + withTx(`<response command="feature_set" success="1"/>`, tx))
	waitBlocked(t, "sync.Mutex.Lock", "applyResp")
	commands := replaceSessionLocked(t, s)
	s.mu.Unlock()

	if err := <-result; err == nil || err.Error() != "no active session" {
		t.Fatalf("PropertyGet = %v; want no active session", err)
	}
	assertNoCommands(t, commands)
}

// eval and watches show the type, as context does (issue #165). Without it the
// string "42" and the integer 42 look the same.
func TestEvalAndWatchesShowType(t *testing.T) {
	for _, tc := range []struct{ name, prop, want string }{
		{"string", `<property type="string" size="2">42</property>`, "(string) 42"},
		{"status text", `<property type="string" size="11">state=break</property>`, "(string) state=break"},
		{"cut string", `<property type="string" size="20">abc</property>`, "(string) abc (20 bytes, showing 3)"},
		{"int", `<property type="int">42</property>`, "(int) 42"},
		{"float", `<property type="float">1.5</property>`, "(float) 1.5"},
		{"class with a line break", `<property type="object" classname="Foo&#10;Bar" children="1" numchildren="2"></property>`, `(object Foo\nBar) object Foo\nBar {2 children}`},
		{"array", `<property type="array" children="1" numchildren="3"></property>`, "(array) array {3 children}"},
		{"null", `<property type="null"></property>`, "(null) null"},
		{"object", `<property type="object" classname="Foo" children="1" numchildren="2"></property>`, "(object Foo) object Foo {2 children}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := xmlProlog + `<response command="eval" transaction_id="1">` + tc.prop + `</response>`

			s, eng := newActiveSession(t, "break")
			response := eng.answer(reply)
			out, err := s.Eval("$v")
			<-response
			if err != nil || out != tc.want {
				t.Fatalf("Eval() = %q, %v; want %q", out, err, tc.want)
			}

			s, eng = newActiveSession(t, "break")
			response = eng.answer(reply)
			s.watches = []watch{{id: 1, expr: "$v"}}
			out, err = s.WatchList()
			<-response
			// A watch line has no size note.
			want := "watches:\n  [1] $v = " + strings.TrimSuffix(tc.want, " (20 bytes, showing 3)")
			if err != nil || out != want {
				t.Fatalf("WatchList() = %q, %v; want %q", out, err, want)
			}
		})
	}
}

func TestFormatLocalsEmptyFrame(t *testing.T) {
	if got, want := formatLocals(nil), "locals: (no variables)"; got != want {
		t.Fatalf("formatLocals(nil) = %q; want %q", got, want)
	}
}

func TestReturnValueShowsClassName(t *testing.T) {
	for class, shown := range map[string]string{
		"Foo":                            "Foo",
		"Foo\x1b[2J\nstate=break reason": `Foo\x1b[2J\nstate=break reason`,
	} {
		s, _ := newActiveSession(t, "break")
		r := &xResp{Status: "break"}
		r.ReturnValue = &struct {
			Props []xProp `xml:"property"`
		}{Props: []xProp{{Type: "object", Classname: class, NumChildren: 2}}}
		want := fmt.Sprintf("\nreturn_value=(object %s) object %s {2 children}", shown, shown)
		if out := s.cur.stepOutputLocked(r); !strings.HasSuffix(out, want) {
			t.Errorf("step output = %q; want suffix %q", out, want)
		}
	}
}

func TestPropertySetReplyStaysOnOneLine(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="property_set" transaction_id="1" success="1"/>`)
	out, err := s.PropertySet("$a['x\ny']", "\"1\nstate=break\x1b\"")
	<-response
	if want := `$a['x\ny'] = "1\nstate=break\x1b"`; err != nil || out != want {
		t.Fatalf("PropertySet() = %q, %v; want %q", out, err, want)
	}
}
