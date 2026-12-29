package main

import (
	"strings"
	"testing"
)

// --- malformed lineno, level, hit_count and hit_value (issue #160) ----------

func TestStackMalformedLevelAndLine(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="stack_get" transaction_id="1">` +
		`<stack where="{main}" level="x" filename="file:///d/a.php" lineno="1.5"/>` +
		`<stack where="f" level="-1" filename="file:///d/a.php" lineno=""/>` +
		`<stack where="g" level=" 2 " filename="file:///d/a.php" lineno="99999999999999999999"/>` +
		`<stack where="h" filename="file:///d/a.php"/>` +
		`</response>`)

	out, err := s.Stack()
	<-response
	want := "#? {main}  /l/a.php:?\n#? f  /l/a.php:?\n#2 g  /l/a.php:?\n#0 h  /l/a.php:0\n"
	if err != nil || out != want {
		t.Fatalf("Stack() = %q, %v; want %q", out, err, want)
	}
}

func TestStepMalformedLine(t *testing.T) {
	s, eng := newActiveSession(t, "started")
	response := eng.answer(xmlProlog + `<response command="step_into" transaction_id="1" status="break" reason="ok">` +
		`<message filename="file:///d/a.php" lineno="abc"/>` +
		`<breakpoint id="7" type="line" filename="file:///d/a.php" lineno="abc" hit_value="abc" hit_condition="&gt;="/>` +
		`</response>`)

	out, err := s.step("step_into", false)
	<-response
	want := "state=break reason=ok\nlocation=/l/a.php:?\nbreakpoint=id=7 /l/a.php:?"
	if err != nil || out != want {
		t.Fatalf("step() = %q, %v; want %q", out, err, want)
	}
	if status := s.Status(); status != "state=break\nlocation=/l/a.php:?\nbreakpoints=0" {
		t.Fatalf("Status() = %q", status)
	}
}

func TestBreakpointListMalformedAttrs(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="breakpoint_list" transaction_id="1">` +
		`<breakpoint id="7" type="line" state="enabled" filename="file:///d/a.php" lineno="abc" hit_count="x" hit_value="y" hit_condition="&gt;="/>` +
		`</response>`)

	out, err := s.BreakpointList()
	<-response
	want := "id=7 enabled /l/a.php:? hits=0"
	if err != nil || strings.TrimSpace(out) != want {
		t.Fatalf("BreakpointList() = %q, %v; want %q", out, err, want)
	}
}

// An unknown line is not compared with the target line of run_to_line.
func TestRunToLineMalformedLine(t *testing.T) {
	for _, tc := range []struct {
		file      string
		otherNote bool
	}{{"a.php", false}, {"b.php", true}} {
		s, eng := newActiveSession(t, "break")
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, reply := range []string{
				`<response command="breakpoint_set" id="5"/>`,
				`<response command="run" status="break" reason="ok"><message filename="file:///d/` + tc.file + `" lineno="abc"/></response>`,
				`<response command="breakpoint_remove"/>`,
			} {
				_, tx := eng.readCmd()
				eng.send(xmlProlog + withTx(reply, tx))
			}
		}()

		out, err := s.RunToLine("a.php", 9)
		<-done
		if err != nil || !strings.Contains(out, "location=/l/"+tc.file+":?") ||
			strings.Contains(out, "another breakpoint") != tc.otherNote {
			t.Errorf("RunToLine() stopped in %s = %q, %v", tc.file, out, err)
		}
	}
}

// --- engine status, reason, breakpoint state and id (issue #164) ------------

func TestEngineStatusAndBreakpointTextStaysOnOneLine(t *testing.T) {
	s, eng := newActiveSession(t, "started")
	response := eng.answer(xmlProlog + `<response command="step_into" transaction_id="1" status="odd&#10;a" reason="ok&#10;b">` +
		`<breakpoint id="7&#10;c" type="line" filename="file:///d/a.php" lineno="3"/></response>`)
	out, err := s.step("step_into", false)
	<-response
	want := `state=odd\na reason=ok\nb` + "\nlocation=-\n" + `breakpoint=id=7\nc /l/a.php:3`
	if err != nil || out != want {
		t.Fatalf("step() = %q, %v; want %q", out, err, want)
	}
	if status := s.Status(); status != `state=odd\na`+"\nlocation=-\nbreakpoints=0" {
		t.Fatalf("Status() = %q", status)
	}

	s, eng = newActiveSession(t, "break")
	response = eng.answer(xmlProlog + `<response command="breakpoint_list" transaction_id="1">` +
		`<breakpoint id="7&#10;c" type="line" state="on&#10;d" filename="file:///d/a.php" lineno="3"/></response>`)
	out, err = s.BreakpointList()
	<-response
	if want := `id=7\nc on\nd /l/a.php:3 hits=0`; err != nil || strings.TrimSpace(out) != want {
		t.Fatalf("BreakpointList() = %q, %v; want %q", out, err, want)
	}

	s, eng = newActiveSession(t, "break")
	response = eng.answer(xmlProlog + `<response command="breakpoint_set" transaction_id="1" id="7&#10;c"/>`)
	id, err := s.SetBreakpoint(bp{file: "a.php", line: 3})
	<-response
	if err != nil || !strings.HasPrefix(id, `breakpoint set id=7\nc `) {
		t.Fatalf("SetBreakpoint() = %q, %v", id, err)
	}
}

// --- a break reply without a location (issue #218) --------------------------

func TestBreakReplyWithoutLocationClearsPreviousLocation(t *testing.T) {
	s, eng := newActiveSession(t, "started")
	first := eng.answer(xmlProlog + `<response command="step_into" status="break" reason="ok">` +
		`<message filename="file:///d/a.php" lineno="3"/></response>`)
	out, err := s.step("step_into", false)
	<-first
	if err != nil || !strings.Contains(out, "location=/l/a.php:3") {
		t.Fatalf("first step() = %q, %v; want the location /l/a.php:3", out, err)
	}

	second := eng.answer(xmlProlog + `<response command="step_over" status="break" reason="ok"/>`)
	out, err = s.step("step_over", false)
	<-second
	if err != nil || !strings.Contains(out, "\nlocation=-") || strings.Contains(out, "a.php") {
		t.Fatalf("step() without a message = %q, %v; want location=-", out, err)
	}
	if status := s.Status(); !strings.Contains(status, "\nlocation=-\n") {
		t.Fatalf("Status() = %q; want location=-", status)
	}
}

// A reply that does not continue the script keeps the location, also when the
// engine puts status="break" on it.
func TestOtherBreakRepliesKeepLocation(t *testing.T) {
	for _, command := range []string{"eval", "breakpoint_set", "context_get"} {
		s, eng := newActiveSession(t, "started")
		done := eng.answer(xmlProlog + `<response command="step_into" status="break" reason="ok">` +
			`<message filename="file:///d/a.php" lineno="3"/></response>`)
		if _, err := s.step("step_into", false); err != nil {
			t.Fatal(err)
		}
		<-done
		done = eng.answer(xmlProlog + `<response command="` + command + `" status="break" reason="ok"/>`)
		if _, _, err := s.cur.send(command, "", 0); err != nil {
			t.Fatal(err)
		}
		<-done
		if status := s.Status(); !strings.Contains(status, "\nlocation=/l/a.php:3") {
			t.Errorf("Status() after %s = %q; want the location to stay", command, status)
		}
	}
}
