package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

// b64Prop is a string property as Xdebug sends it.
func b64Prop(name, value string) string {
	return `<property name="` + name + `" type="string" encoding="base64"><![CDATA[` +
		base64.StdEncoding.EncodeToString([]byte(value)) + `]]></property>`
}

func strProp(value string) xProp {
	return xProp{Name: "$s", Type: "string", Encoding: "base64", Value: base64.StdEncoding.EncodeToString([]byte(value))}
}

func TestStringsOnOneLine(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"spaces only", "   ", `"   "`},
		{"non-breaking space only", "\u00a0", `"\u00a0"`},
		{"forged state line", "x\nstate=break", `"x\nstate=break"`},
		{"carriage return", "a\rb", `"a\rb"`},
		{"tab", "a\tb", `"a\tb"`},
		{"escape", "a\x1b[2Jb", `"a\x1b[2Jb"`},
		{"C1 control", "a\u009bb", `"a\u009bb"`},
		{"bidi control", "a\u202eb", `"a\u202eb"`},
		{"line separator", "a\u2028b", `"a\u2028b"`},
		{"invalid UTF-8", "a\x9bb", `"a\x9bb"`},
		{"text that looks quoted", `"a\nb"`, `"\"a\\nb\""`},
		{"plain backslash", `a\nb`, `a\nb`},
		{"joiner and non-breaking space stay", "a\u200d\u00a0b", "a\u200d\u00a0b"},
		{"surrounding spaces stay", " x ", " x "},
	} {
		if got := summarize(strProp(tc.in)); got != tc.want {
			t.Errorf("%s: summarize(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestEvalMultiLineStringIsMarked(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{
			"forged lines", "a\n--- end of stdout ---\n--- end of string ---\nstate=break",
			"--- string (57 bytes) ---\n| a\n| --- end of stdout ---\n| --- end of string ---\n| state=break\n--- end of string ---",
		},
		{"final line break", "a\n", "--- string (2 bytes) ---\n| a\n| \n--- end of string ---"},
		{"tab and backslash", "\ta\\n\nb", "--- string (6 bytes) ---\n| \ta\\n\n| b\n--- end of string ---"},
		{"CRLF", "a\r\nb", "--- string (4 bytes, CRLF line ends) ---\n| a\n| b\n--- end of string ---"},
		{"mixed line ends", "a\r\nb\nc", `(string) "a\r\nb\nc"`},
		{"control character", "a\n\x1bb", `(string) "a\n\x1bb"`},
		{"line breaks only", "\n\n", `(string) "\n\n"`},
		{"long", strings.Repeat("x", 400) + "\ny", "--- string (402 bytes) ---\n| " + strings.Repeat("x", 400) + "\n| y\n--- end of string ---"},
	} {
		s, eng := newActiveSession(t, "break")
		response := eng.answer(xmlProlog + `<response command="eval" transaction_id="1">` + b64Prop("", tc.in) + `</response>`)
		out, err := s.Eval("$s")
		<-response
		if err != nil || out != tc.want {
			t.Errorf("%s: Eval() = %q, %v; want %q", tc.name, out, err, tc.want)
		}
	}
}

func TestPropertyGetMultiLineString(t *testing.T) {
	p := strProp("SELECT *\nFROM t")
	want := "$s (string) =\n--- string (15 bytes) ---\n| SELECT *\n| FROM t\n--- end of string ---"
	if got := formatTree(p, 1); got != want {
		t.Fatalf("formatTree = %q, want %q", got, want)
	}
	p.Size = 20
	if got, note := formatTree(p, 1), "\n(20 bytes, showing 15; use maxData=0 for all)"; got != want+note {
		t.Fatalf("formatTree = %q, want %q", got, want+note)
	}
	// A child stays on one line.
	got := formatTree(xProp{Name: "$a", Type: "array", Children: []xProp{p}}, 1)
	if want := `$s (string) = "SELECT *\nFROM t"`; !strings.Contains(got, want) {
		t.Fatalf("formatTree = %q, want the line %q", got, want)
	}
}

// A name with an array key from the script must not start a new line.
func TestNamesStayOnOneLine(t *testing.T) {
	p := xProp{Name: "$a[\"\nstate=break\"]", Type: "int", Value: "1"}
	want := `$a["\nstate=break"] (int) = 1`
	if got := formatTree(p, 1); got != want {
		t.Errorf("formatTree = %q, want %q", got, want)
	}
	if got := formatLocals([]xProp{p}); got != "locals:\n  "+want {
		t.Errorf("formatLocals = %q", got)
	}
}

func TestContextCannotForgeLines(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="context_get" transaction_id="1">` +
		b64Prop("$s", "x\nstate=break\n--- end of stdout ---") + `</response>`)
	out, err := s.Context(0, 0)
	<-response
	want := "$s (string) = \"x\\nstate=break\\n--- end of stdout ---\"\n"
	if err != nil || out != want {
		t.Fatalf("Context() = %q, %v; want %q", out, err, want)
	}
}

func TestEngineTextStaysOnOneLine(t *testing.T) {
	c := &engineConn{excClass: "Exception", excMsg: "boom\nstate=break\x1b"}
	if got, want := c.exceptionLocked(500), `exception=Exception: boom\nstate=break\x1b`; got != want {
		t.Errorf("exceptionLocked = %q, want %q", got, want)
	}
	r := &xResp{Error: &xErr{Code: "206", Message: "bad\nstate=break"}}
	if got, want := r.err("eval").Error(), `eval error 206: bad\nstate=break`; got != want {
		t.Errorf("err = %q, want %q", got, want)
	}
}

func TestCommandOutputHasNoControlCharacters(t *testing.T) {
	const raw = "\x1b]0;title\x07a\tb\r\n\u202ec\rd\x00\u009b\n"
	const want = "]0;titlea\tb\nc\nd"
	o := &commandOutput{}
	_, _ = o.Write([]byte(raw))
	if got := o.String(); got != want {
		t.Errorf("commandOutput = %q, want %q", got, want)
	}

	s := newSession(t.TempDir(), "/d")
	s.containerExec = "printf"
	if got, err := s.runShell(s.ctx, `'\033[31ma\007\tb\n'`); err != nil || got != "[31ma\tb" {
		t.Errorf("runShell = %q, %v", got, err)
	}
	if _, err := s.runShell(s.ctx, `'\033bad'; exit 1`); err == nil || err.Error() != "bad: exit status 1" {
		t.Errorf("runShell error = %v", err)
	}
}

func TestStackAndLocationStayOnOneLine(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="stack_get" transaction_id="1">` +
		`<stack where="f&#10;state=break" level="0" filename="file:///d/a&#10;b.php" lineno="2"/></response>`)
	out, err := s.Stack()
	<-response
	want := "#0 f\\nstate=break  /l/a\\nb.php:2\n"
	if err != nil || out != want {
		t.Errorf("Stack() = %q, %v; want %q", out, err, want)
	}
	c := &engineConn{state: "break", file: "/l/a\nb.php", line: 2}
	if got, want := c.location(), `/l/a\nb.php:2`; got != want {
		t.Errorf("location() = %q, want %q", got, want)
	}
}

func TestBreakpointTextStaysOnOneLine(t *testing.T) {
	const want = `/l/a.php:3 if $a ||\n$b`
	b := bp{file: "/l/a.php", line: 3, condition: "$a ||\n$b"}
	if got := b.describe(func(s string) string { return s }); got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}
	e := xBkpt{Filename: "/l/a.php", Lineno: 3, Expression: base64.StdEncoding.EncodeToString([]byte("$a ||\n$b"))}
	if got := describeEngineBkpt(e, func(s string) string { return s }); got != want {
		t.Errorf("describeEngineBkpt = %q, want %q", got, want)
	}
}

func TestEngineNamesAndClassesStayOnOneLine(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"object class", typeLabel(xProp{Type: "object", Classname: "A\nB"}), `object A\nB`},
		{"type", typeLabel(xProp{Type: "a\nb"}), `a\nb`},
		{"facet", facetSuffix(xProp{Facet: "a\nb"}), `, a\nb`},
		{"non-string value", summarize(xProp{Type: "resource", Value: "a\x1bb\nc"}), `a\x1bb\nc`},
		{"invalid byte and tab in a name", propName(xProp{Name: "$a\t\xff"}), "$a\t" + `\xff`},
		{"error code", (&xResp{Error: &xErr{Code: "5\n6", Message: "m"}}).err("eval").Error(), `eval error 5\n6: m`},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	c := &engineConn{state: "break", excClass: "Foo\nstate=break", excCode: "1\n2"}
	if got, want := c.exceptionLocked(500), `exception=Foo\nstate=break (code 1\n2)`; got != want {
		t.Errorf("exceptionLocked = %q, want %q", got, want)
	}
	c.excMsg = "a\nb"
	if got, want := c.summaryLocked(nil), `state=break location=- exception=Foo\nstate=break: a\nb`; got != want {
		t.Errorf("summaryLocked = %q, want %q", got, want)
	}
	out := c.stepOutputLocked(&xResp{ReturnValue: &struct {
		Props []xProp `xml:"property"`
	}{[]xProp{{Type: "a\nb", Value: "1"}}}})
	if !strings.Contains(out, `return_value=(a\nb) 1`) {
		t.Errorf("stepOutputLocked = %q", out)
	}
}

func TestStringBlockRefusesInvalidUTF8(t *testing.T) {
	if got, ok := stringBlock("a\nb\xff"); ok {
		t.Fatalf("stringBlock = %q, want false", got)
	}
}

func TestEvalOneLineStringIsComplete(t *testing.T) {
	long := strings.Repeat("x", 400)
	for _, tc := range []struct{ name, in, attr, want string }{
		{"plain", long, "", "(string) " + long},
		{"quoted", long + "\x1b", "", `(string) "` + long + `\x1b"`},
		{"cut by the engine", long + "\x1b", ` size="1005"`, `(string) "` + long + `\x1b" (1005 bytes, showing 401)`},
		{"cut block", "a\nb", ` size="9"`, "--- string (3 bytes) ---\n| a\n| b\n--- end of string ---\n(9 bytes, showing 3)"},
	} {
		s, eng := newActiveSession(t, "break")
		prop := strings.Replace(b64Prop("", tc.in), "<property", "<property"+tc.attr, 1)
		response := eng.answer(xmlProlog + `<response command="eval" transaction_id="1">` + prop + `</response>`)
		out, err := s.Eval("$s")
		<-response
		if err != nil || out != tc.want {
			t.Errorf("%s: Eval() = %q, %v; want %q", tc.name, out, err, tc.want)
		}
	}
}

func TestPropertyGetCutBlockKeepsItsEndLine(t *testing.T) {
	s, eng := newActiveSession(t, "break")
	response := eng.answer(xmlProlog + `<response command="property_get" transaction_id="1">` +
		b64Prop("$s", strings.Repeat("line\n", 20000)) + `</response>`)
	out, err := s.PropertyGet("$s", 0, 0, defaultMaxDepth, 0, 0)
	<-response
	want := "\n--- end of string ---\n… (string and output cut at 64 KB)"
	if err != nil || !strings.HasSuffix(out, want) || strings.Contains(out, "\n\n") {
		t.Fatalf("PropertyGet() ends with %q, %v; want %q", out[max(0, len(out)-80):], err, want)
	}
}
