package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func stdoutPacket(text string) string {
	return xmlProlog + `<stream type="stdout" encoding="base64"><![CDATA[` +
		base64.StdEncoding.EncodeToString([]byte(text)) + `]]></stream>`
}

// newCaptureSession is a paused session that captures stdout.
func newCaptureSession(t *testing.T) (*session, *fakeEngine) {
	t.Helper()
	eng, conn := newPipe(t)
	s := newSession("/l", "/d")
	s.cur = newEngineConn(s, conn)
	s.cur.state = "break"
	s.cur.stdout = &stdoutBuffer{}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	s.cur.startReader()
	return s, eng
}

// play answers one command: it sends the output packets and then the response.
// The returned channel is closed when it is done.
func play(eng *fakeEngine, response string, output ...string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, tx := eng.readCmd()
		for _, o := range output {
			eng.send(stdoutPacket(o))
		}
		eng.send(xmlProlog + withTx(response, tx))
	}()
	return done
}

const (
	breakResponse = `<response command="run" status="break" reason="ok"/>`
	evalResponse  = `<response command="eval"><property type="int">1</property></response>`
)

func TestStdoutInStepResult(t *testing.T) {
	s, eng := newCaptureSession(t)
	done := play(eng, breakResponse, "OUT-start\n", "OUT-loop-0\n")
	got, err := s.step("step_over", false)
	<-done
	want := "state=break reason=ok\nlocation=-\n--- stdout (21 bytes) ---\n| OUT-start\n| OUT-loop-0\n--- end of stdout ---"
	if err != nil || got != want {
		t.Fatalf("step = %q, %v; want %q", got, err, want)
	}

	done = play(eng, breakResponse)
	got, err = s.step("step_over", false)
	<-done
	if err != nil || strings.Contains(got, "stdout") {
		t.Fatalf("second step = %q, %v; want no output block", got, err)
	}
}

func TestStdoutInEvalAndRunToLine(t *testing.T) {
	s, eng := newCaptureSession(t)
	done := play(eng, evalResponse, "from-eval")
	got, err := s.Eval("print('from-eval')")
	<-done
	if want := "(int) 1\n--- stdout (9 bytes) ---\n| from-eval\n--- end of stdout ---"; err != nil || got != want {
		t.Fatalf("eval = %q, %v; want %q", got, err, want)
	}

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		<-play(eng, `<response command="breakpoint_set" id="7"/>`)
		<-play(eng, breakResponse, "to-line")
		<-play(eng, `<response command="breakpoint_remove"/>`)
	}()
	got, err = s.RunToLine("/l/a.php", 3)
	<-finished
	if err != nil || !strings.HasSuffix(got, "\n--- stdout (7 bytes) ---\n| to-line\n--- end of stdout ---") {
		t.Fatalf("run_to_line = %q, %v; want the output block", got, err)
	}
}

func TestStdoutManyPacketsAreNotSkippedPackets(t *testing.T) {
	s, eng := newCaptureSession(t)
	logs := captureLog(t).String
	done := play(eng, breakResponse, slices.Repeat([]string{"x"}, 2*maxSkippedPackets)...)
	got, err := s.step("run", false)
	<-done
	if err != nil || !strings.Contains(got, "--- stdout (2000 bytes) ---") {
		t.Fatalf("run = %q, %v; want 2000 bytes", got, err)
	}
	if strings.Contains(logs(), "stream") {
		t.Fatalf("captured packets must not be logged: %q", logs())
	}
}

func TestStdoutStatusAndRefusedCallsKeepOutput(t *testing.T) {
	s, eng := newCaptureSession(t)
	run := callAsync(func() (string, error) { return s.step("run", false) })
	_, tx := eng.readCmd()
	eng.send(stdoutPacket("abc"))
	// The reader has handled the first packet when it takes the second one.
	eng.send(stdoutPacket(""))

	for range 2 {
		if got := s.Status(); !strings.Contains(got, "state=running") || !strings.Contains(got, "\nstdout_buffered=3 bytes") {
			t.Fatalf("status = %q; want the buffered size", got)
		}
	}
	if got := await(t, callAsync(func() (string, error) { return s.Eval("1") })); strings.Contains(got, "stdout") {
		t.Fatalf("refused eval = %q; want no output", got)
	}
	eng.send(xmlProlog + withTx(breakResponse, tx))
	if got := await(t, run); !strings.Contains(got, "| abc\n") {
		t.Fatalf("run = %q; want the output", got)
	}
	if got := s.Status(); strings.Contains(got, "stdout") {
		t.Fatalf("status = %q; want an empty buffer", got)
	}
}

func TestStdoutInFailedCommandError(t *testing.T) {
	s, eng := newCaptureSession(t)
	done := play(eng, `<response command="eval"><error code="206"><message>boom</message></error></response>`, "before-error")
	_, err := s.Eval("f()")
	<-done
	want := "eval error 206: boom\n--- stdout (12 bytes) ---\n| before-error\n--- end of stdout ---"
	if err == nil || err.Error() != want {
		t.Fatalf("eval error = %v; want %q", err, want)
	}

	// The connection ends during a run: the error carries the output.
	run := callAsync(func() (string, error) { return s.step("run", false) })
	eng.readCmd()
	eng.send(stdoutPacket("last words"))
	_ = eng.conn.Close()
	if got := await(t, run); !strings.HasPrefix(got, "error: ") || !strings.Contains(got, "| last words\n") {
		t.Fatalf("run = %q; want an error with the output", got)
	}
}

func TestStdoutPauseDoesNotTake(t *testing.T) {
	s, eng := newCaptureSession(t)
	done := play(eng, `<response command="break" success="1"/>`, "kept")
	got, err := s.step("break", false)
	<-done
	if err != nil || strings.Contains(got, "stdout") {
		t.Fatalf("pause = %q, %v; want no output block", got, err)
	}
	if got := s.Status(); !strings.Contains(got, "stdout_buffered=4 bytes") {
		t.Fatalf("status = %q; want the output kept", got)
	}
}

func TestStdoutBlock(t *testing.T) {
	block := func(writes ...string) string {
		b := &stdoutBuffer{}
		for _, w := range writes {
			b.write([]byte(w))
		}
		return b.take()
	}
	if got := block(); got != "" {
		t.Errorf("empty = %q", got)
	}
	// Output cannot pass for a line of xdbg, also not with a carriage return.
	got := block("a\r\n--- end of stdout ---\rstate=break\n\n")
	want := "--- stdout (38 bytes) ---\n| a\n| --- end of stdout ---\n| state=break\n| \n--- end of stdout ---"
	if got != want {
		t.Errorf("block = %q; want %q", got, want)
	}
	for _, binary := range []string{"\xff\xfe", "a\x00"} {
		if got := block(binary); got != "--- stdout (2 bytes) ---\n[2 bytes of binary output]\n--- end of stdout ---" {
			t.Errorf("binary %q = %q", binary, got)
		}
	}

	got = block(strings.Repeat("a", 204800))
	if !strings.HasPrefix(got, "--- stdout (204800 bytes) ---\n") || strings.Count(got, "a") != maxStdout ||
		!strings.Contains(got, "\n[... 139264 bytes dropped ...]\n") {
		t.Errorf("cap: %d a, %.80q", strings.Count(got, "a"), got)
	}

	// The cut does not split a rune, and later writes do not fill the gap.
	got = block(strings.Repeat("a", maxStdout-1), "é", "z")
	if strings.Contains(got, "binary") || strings.ContainsAny(got, "éz") ||
		!strings.Contains(got, "a\n[... 3 bytes dropped ...]\n") {
		t.Errorf("rune cut: %.80q", got[len(got)-80:])
	}
}

func TestStdoutMasksCookies(t *testing.T) {
	b := &stdoutBuffer{}
	written := 0
	// One value in several packets, several cookies and mixed case.
	for _, w := range []string{
		"Set-Cookie: a=sec", "ret1; path=/; HttpOnly", "\r\n",
		"set-cookie: b=\"secret2;secret3\"; Path=/\r\n",
		"SET-COOKIE:c=secret4; secret5; Max-Age=60\r\n",
		"Set-Cookie: secret6\r\n",
		"X-Other: shown\r\n",
	} {
		b.write([]byte(w))
		written += len(w)
	}
	want := fmt.Sprintf("--- stdout (%d bytes) ---\n", written) +
		"| Set-Cookie: a=<hidden>; path=/; HttpOnly\n" +
		"| set-cookie: b=<hidden>\n" +
		"| SET-COOKIE:c=<hidden>; Max-Age=60\n" +
		"| Set-Cookie: <hidden>\n" +
		"| X-Other: shown\n" +
		"--- end of stdout ---"
	if got := b.take(); got != want {
		t.Errorf("block = %q; want %q", got, want)
	}

	// The cap cuts the value in the middle.
	head := strings.Repeat("x", maxStdout-22) + "\n"
	b.write([]byte(head + "Set-Cookie: s=secretsecretsecret; path=/\r\n"))
	got := b.take()
	if strings.Contains(got, "secr") || !strings.Contains(got, "\n| Set-Cookie: s=<hidden>\n[... ") {
		t.Errorf("cut value: %q", got[len(got)-120:])
	}
}

// takes writes each group and takes the buffer after it.
func takes(groups ...[]string) []string {
	b := &stdoutBuffer{}
	var out []string
	for _, group := range groups {
		for _, w := range group {
			b.write([]byte(w))
		}
		// The lines of the block, without its header and end.
		lines := strings.Split(b.take(), "\n")
		if len(lines) > 1 {
			out = append(out, strings.Join(lines[1:len(lines)-1], "\n"))
		} else {
			out = append(out, "")
		}
	}
	return out
}

func TestStdoutCookieLines(t *testing.T) {
	for name, tc := range map[string]struct {
		groups [][]string
		want   []string
	}{
		"folded with space":   {[][]string{{"Set-Cookie: s=abc\r\n SECRET\r\n SECRET2\r\nX: y\r\n"}}, []string{"| Set-Cookie: s=<hidden>\n| <hidden>\n| X: y"}},
		"folded with tab":     {[][]string{{"Set-Cookie: s=abc\r\n", "\tSECRET\r\nX: y"}}, []string{"| Set-Cookie: s=<hidden>\n| <hidden>\n| X: y"}},
		"bare CR":             {[][]string{{"Set-Cookie: a=sec\rSECRET\nX: y"}}, []string{"| Set-Cookie: a=<hidden>\n| X: y"}},
		"CR in attributes":    {[][]string{{"Set-Cookie: a=1; path=/\rSECRET\n"}}, []string{"| Set-Cookie: a=<hidden>; path=/"}},
		"after a bare CR":     {[][]string{{"x\rSet-Cookie: a=SECRET\n"}}, []string{"| x\n| Set-Cookie: a=<hidden>"}},
		"indented with space": {[][]string{{"  Set-Cookie: a=SECRET\n"}}, []string{"|   Set-Cookie: a=<hidden>"}},
		"indented with tab":   {[][]string{{"\tset-cookie: b=SECRET\n"}}, []string{"| \tset-cookie: b=<hidden>"}},
		"two takes": {
			[][]string{{"Set-Cookie: s=sec"}, {"retvalue"}, {"SECRET\r\n SECRET\r\nX: y\r\n"}},
			[]string{"| Set-Cookie: s=<hidden>", "", "| <hidden>\n| X: y"},
		},
		"split name": {
			[][]string{{"a\n Set-Coo"}, {"kie: s=SECRET\n"}},
			[]string{"| a\n|  Set-Coo", "| kie: s=<hidden>"},
		},
		"not a cookie": {[][]string{{"Set-Coo"}, {"l\n"}}, []string{"| Set-Coo", "| l"}},
		"take before the value": {
			[][]string{{"Set-Cookie:"}, {" s=SECRET\n"}},
			[]string{"| Set-Cookie:", "|  s=<hidden>"},
		},
		"controls": {
			[][]string{{"\x1b[2Ja\x07b\u2028c\u202ed\te\x1b]0;t\x07\n"}},
			[]string{"| [2Jab\n| cd\te]0;t"},
		},
		"indented text after a cookie": {
			[][]string{{"Set-Cookie: a=1\n    code();\n  Set-Cookie: b=2\nX: y\nSet-Cookie: c=3\n z\n"}},
			[]string{"| Set-Cookie: a=<hidden>\n| <hidden>\n| X: y\n| Set-Cookie: c=<hidden>\n| <hidden>"},
		},
		"text before": {
			[][]string{{"DEBUG Set-Cookie: sid=SECRET\n    [0] => set-cookie: a=SECRET; path=/\n    [1] => X\nok\n"}},
			[]string{"| DEBUG Set-Cookie: sid=<hidden>\n| <hidden>\n| ok"},
		},
		"print_r": {
			[][]string{{"    [0] => Set-Cookie: sid=SECRET\n)\n"}},
			[]string{"|     [0] => Set-Cookie: sid=<hidden>\n| )"},
		},
		"mid-line split": {
			[][]string{{"a Set-Co", "ok"}, {"ie: s=SEC"}, {"RET\nX: y"}},
			[]string{"| a Set-Cook", "| ie: s=<hidden>", "| X: y"},
		},
		"false starts": {
			[][]string{{"sset-cookie: a=SECRET\nset-set-cookie: b=SECRET\nsSet-Set-Cookie: c=SECRET\n"}},
			[]string{"| sset-cookie: a=<hidden>\n| set-set-cookie: b=<hidden>\n| sSet-Set-Cookie: c=<hidden>"},
		},
		"two in one line": {
			[][]string{{"Set-Cookie: a=SEC1 Set-Cookie: b=SEC2\nSet-Cookie: a=SEC1; Set-Cookie: b=SEC2\n" +
				"Set-Cookie: a=SEC1; path=/ Set-Cookie: b=SEC2; secure\nSet-Cookie: SEC1 Set-Cookie: b=SEC2\n"}},
			[]string{"| Set-Cookie: a=<hidden>\n| Set-Cookie: a=<hidden>\n| Set-Cookie: a=<hidden>\n| Set-Cookie: <hidden>"},
		},
		"ordinary text": {
			[][]string{{"set the cookie: x=1 Set-Cookies: y=2 asset-cooki\n  indented\n"}},
			[]string{"| set the cookie: x=1 Set-Cookies: y=2 asset-cooki\n|   indented"},
		},
		"spaces and joiners":     {[][]string{{"a\u00a0b\u3000c\u200cd\u200de\n"}}, []string{"| a\u00a0b\u3000c\u200cd\u200de"}},
		"separators":             {[][]string{{"a\u2028b\u2029c\u202a\u2066d"}}, []string{"| a\n| b\n| cd"}},
		"rune split over takes":  {[][]string{{"a\xc3"}, {"\xa9"}}, []string{"| a", "| é"}},
		"rune split over writes": {[][]string{{"\xc3", "\xa9"}}, []string{"| é"}},
		"only half a rune":       {[][]string{{"\xc3"}, {"\xa9"}}, []string{"", "| é"}},
	} {
		if got := takes(tc.groups...); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %q; want %q", name, got, tc.want)
		}
	}
}

func TestStdoutCountsAgreeAtCap(t *testing.T) {
	const tail = "\nSet-Cookie: s=SECRETVALUE\nKEEP\n"
	for _, before := range []int{maxStdout, maxStdout - 20} {
		b := &stdoutBuffer{}
		b.write([]byte(strings.Repeat("x", before)))
		b.write([]byte(tail))
		got := b.take()
		total := before + len(tail)
		if !strings.HasPrefix(got, fmt.Sprintf("--- stdout (%d bytes) ---\n", total)) ||
			!strings.Contains(got, fmt.Sprintf("\n[... %d bytes dropped ...]\n", total-maxStdout)) ||
			strings.Contains(got, "SEC") || strings.Contains(got, "KEEP") {
			t.Errorf("%d bytes before: %q", before, got[len(got)-120:])
		}
	}

	// A cookie line that begins in the dropped part stays hidden after a take.
	b := &stdoutBuffer{}
	b.write([]byte(strings.Repeat("x", maxStdout)))
	b.write([]byte("\nSet-Cookie: s=SEC"))
	if got := b.take(); strings.Contains(got, "Set-Cookie") {
		t.Errorf("dropped line shown: %q", got[len(got)-120:])
	}
	b.write([]byte("RET\nX: y\n"))
	if got := b.take(); strings.Contains(got, "RET") || !strings.Contains(got, "| X: y\n") {
		t.Errorf("after the take: %q", got)
	}
}

// adoptFake runs adopt against a fake engine that sends output before its reply
// to run, and returns the commands. replies overrides responses by command name.
func adoptFake(t *testing.T, s *session, replies map[string]string, output ...string) []string {
	t.Helper()
	eng, conn := newPipe(t)
	done := make(chan []string, 1)
	go func() {
		var cmds []string
		eng.send(xmlProlog + `<init fileuri="file:///d/index.php"/>`)
		for {
			cmd, tx, err := eng.readCmdErr()
			if err != nil {
				done <- cmds
				return
			}
			cmds = append(cmds, cmd)
			name := strings.Fields(cmd)[0]
			response := replies[name]
			if response == "" {
				response = `<response command="` + name + `" success="1" status="break" id="1"/>`
			}
			if name == "run" {
				for _, o := range output {
					eng.send(stdoutPacket(o))
				}
				response = `<response command="run" status="stopping" reason="ok"/>`
			}
			eng.send(xmlProlog + withTx(response, tx))
			if name == "stop" || name == "breakpoint_set" {
				done <- cmds
				return
			}
		}
	}()
	s.adopt(conn)
	select {
	case cmds := <-done:
		return cmds
	case <-time.After(3 * time.Second):
		t.Fatal("the fake engine did not finish")
		return nil
	}
}

func TestAdoptSendsStdoutCopy(t *testing.T) {
	s := newSession("/l", "/d")
	s.captureStdout = true
	cmds := adoptFake(t, s, nil, "all")
	want := []string{
		"feature_set -n max_depth -v 3",
		"feature_set -n max_children -v 100",
		"feature_set -n max_data -v 4096",
		"feature_set -n breakpoint_details -v 1",
		"feature_set -n breakpoint_include_return_value -v 1",
		"feature_get -n supports_async",
		"stdout -c 1",
		"run",
		"stop",
	}
	if !slices.Equal(cmds, want) {
		t.Fatalf("commands = %q; want %q", cmds, want)
	}
	// No call waited for this script, so the status reports its end.
	if got := s.Status(); !strings.HasSuffix(got, "ended: session 1: script completed\n--- stdout (3 bytes) ---\n| all\n--- end of stdout ---") {
		t.Fatalf("status = %q; want the output of the run without breakpoints", got)
	}

	// A new session drops the output of the old one.
	s.pending = []bp{{file: "/d/a.php", line: 3, qid: "q1"}}
	adoptFake(t, s, nil)
	if got := s.Status(); strings.Contains(got, "stdout") {
		t.Fatalf("status = %q; want no output of the old session", got)
	}
}

func TestOldConnectionOutputStaysOld(t *testing.T) {
	s, eng := newCaptureSession(t)
	old := s.cur.stdout
	old.write([]byte("Set-Cookie: s=x"))
	s.pending = []bp{{file: "/d/a.php", line: 3, qid: "q1"}}
	s.captureStdout = true
	adoptFake(t, s, nil)
	// The old reader may still have packets to handle.
	old.write([]byte("old"))
	if got := s.Status(); strings.Contains(got, "stdout") {
		t.Fatalf("status = %q; want no output of the old connection", got)
	}
	s.cur.stdout.write([]byte("new"))
	if got := s.cur.stdout.take(); !strings.Contains(got, "| new\n") {
		t.Fatalf("block = %q; want the line state of a new connection", got)
	}
	_ = eng.conn.Close()
}

func TestCaptureStdoutDisabled(t *testing.T) {
	s := newSession("/l", "/d")
	cmds := adoptFake(t, s, nil, "ignored")
	for _, c := range cmds {
		if strings.HasPrefix(c, "stdout") {
			t.Fatalf("commands = %q; want no stdout command", cmds)
		}
	}
	if got := s.Status(); strings.Contains(got, "stdout") {
		t.Fatalf("status = %q; want no output", got)
	}
}

func TestCaptureStdoutRefused(t *testing.T) {
	logs := captureLog(t).String
	s := newSession("/l", "/d")
	s.captureStdout = true
	cmds := adoptFake(t, s, map[string]string{"stdout": `<response command="stdout" success="0"/>`})
	if !slices.Contains(cmds, "run") || s.cur.stdout != nil {
		t.Fatalf("commands = %q, buffer = %v; want the session to run without capture", cmds, s.cur.stdout)
	}
	if n := strings.Count(logs(), "stdout capture"); n != 1 {
		t.Fatalf("log = %q; want one line about the capture", logs())
	}
}

func TestCaptureStdoutFlagDefault(t *testing.T) {
	f := newRootCmd().PersistentFlags().Lookup("capture-stdout")
	if f == nil || f.DefValue != "true" {
		t.Fatalf("--capture-stdout = %+v; want default true", f)
	}
}

// startStdoutEngine connects a fake engine to the listener that s opens.
func startStdoutEngine(s *session, output ...string) <-chan error {
	done := make(chan error, 1)
	go func() {
		for range 200 {
			if addr := listenerAddr(s); addr != "" {
				done <- dialCommandEngine(addr, output...)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		done <- errors.New("no listener")
	}()
	return done
}

func TestStdoutInRequestAndListen(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.captureStdout = true
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if err := <-startStdoutEngine(s, "page"); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	got, err := s.DoRequest(server.URL, "GET", nil, "", 2*time.Second)
	want := "request fired; script ran to completion\n--- stdout (4 bytes) ---\n| page\n--- end of stdout ---"
	if err != nil || got != want {
		t.Fatalf("request = %q, %v; want %q", got, err, want)
	}

	engine := startStdoutEngine(s, "cli")
	got, err = s.ListenWait(2 * time.Second)
	if e := <-engine; e != nil {
		t.Fatal(e)
	}
	if err != nil || !strings.HasSuffix(got, "breakpoints=0\n--- stdout (3 bytes) ---\n| cli\n--- end of stdout ---") {
		t.Fatalf("listen = %q, %v; want the output block", got, err)
	}
}

func TestStdoutInRunCommandOnlyOnce(t *testing.T) {
	s := newSession("/l", "/d")
	s.dbgAddr = "127.0.0.1:0"
	s.captureStdout = true
	s.containerExec = "sleep 0.3; echo"
	engine := startStdoutEngine(s, "hello")
	got, err := s.RunCommand("hello", 2*time.Second)
	if e := <-engine; e != nil {
		t.Fatal(e)
	}
	if err != nil || got != "hello\nscript: /l/index.php" {
		t.Fatalf("run_command = %q, %v; want the command output and the script only", got, err)
	}
	if got := s.Status(); strings.Contains(got, "stdout") {
		t.Fatalf("status = %q; want a cleared buffer", got)
	}
}

// outputBlock is the block of the output "abc\n".
const outputBlock = "\n--- stdout (4 bytes) ---\n| abc\n--- end of stdout ---"

var endCommands = []struct {
	name, done string
	end        func(*session, int) (string, error)
}{
	{"stop", "stopped", func(s *session, id int) (string, error) { return s.end(id, "stop", "stopped", &taken{}) }},
	{"detach", "detached", func(s *session, id int) (string, error) { return s.end(id, "detach", "detached", &taken{}) }},
}

func TestStdoutInStopAndDetachResult(t *testing.T) {
	for _, tc := range endCommands {
		response := `<response command="` + tc.name + `" status="stopped"/>`
		t.Run(tc.name+" unread", func(t *testing.T) {
			s, eng := newCaptureSession(t)
			old := s.cur.stdout
			old.write([]byte("abc\n"))
			done := play(eng, response)
			got, err := tc.end(s, 0)
			<-done
			if want := tc.done + outputBlock; err != nil || got != want {
				t.Fatalf("%s = %q, %v; want %q", tc.name, got, err, want)
			}
			// The connection is gone and the output was shown.
			if got, err := tc.end(s, 0); err != nil || got != tc.done {
				t.Fatalf("second %s = %q, %v; want no block", tc.name, got, err)
			}
			// A late packet: no result can show it, so status does not report it.
			old.write([]byte("late"))
			if got := s.Status(); strings.Contains(got, "stdout") {
				t.Fatalf("status = %q; want no buffered output", got)
			}
		})
		t.Run(tc.name+" during the wait", func(t *testing.T) {
			s, eng := newCaptureSession(t)
			done := play(eng, response, "abc\n")
			got, err := tc.end(s, 0)
			<-done
			if want := tc.done + outputBlock; err != nil || got != want {
				t.Fatalf("%s = %q, %v; want %q", tc.name, got, err, want)
			}
		})
		t.Run(tc.name+" without output", func(t *testing.T) {
			s, eng := newCaptureSession(t)
			done := play(eng, response)
			got, err := tc.end(s, 0)
			<-done
			if err != nil || got != tc.done {
				t.Fatalf("%s = %q, %v; want %q", tc.name, got, err, tc.done)
			}
		})
		t.Run(tc.name+" without an answer", func(t *testing.T) {
			s, eng := newCaptureSession(t)
			s.cur.stdout.write([]byte("abc\n"))
			eng.drain()
			got, err := tc.end(s, 0)
			if want := tc.done + "\nthe engine did not answer, so xdbg dropped the connection; the script may still run" + outputBlock; err != nil || got != want {
				t.Fatalf("%s = %q, %v; want %q", tc.name, got, err, want)
			}
		})
		t.Run(tc.name+" after the engine closed", func(t *testing.T) {
			s, eng := newCaptureSession(t)
			s.cur.stdout.write([]byte("abc\n"))
			_ = eng.conn.Close()
			waitFor(t, "the drop", func() bool { return !s.cur.live() })
			got, err := tc.end(s, 0)
			if want := tc.done + outputBlock; err != nil || got != want {
				t.Fatalf("%s = %q, %v; want %q", tc.name, got, err, want)
			}
		})
	}
}

// The pending run and the call that ends the session both take the output:
// one of the two results has it.
func TestStdoutOfPendingRunShownOnce(t *testing.T) {
	for _, tc := range endCommands {
		for _, answered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s answered=%t", tc.name, answered), func(t *testing.T) {
				s, eng := newCaptureSession(t)
				run := callAsync(func() (string, error) { return s.step("run", false) })
				_, runTx := eng.readCmd()
				ended := callAsync(func() (string, error) { return tc.end(s, 0) })
				_, tx := eng.readCmd()
				eng.send(stdoutPacket("abc\n"))
				if answered {
					eng.send(xmlProlog + withTx(`<response command="run" status="stopping"/>`, runTx))
					eng.send(xmlProlog + withTx(`<response command="`+tc.name+`" status="stopped"/>`, tx))
				} else {
					// The reader has handled the output when it takes this.
					eng.send(stdoutPacket(""))
				}
				both := await(t, run) + "\n" + await(t, ended)
				if n := strings.Count(both, "| abc\n"); n != 1 {
					t.Fatalf("results = %q; want the output once, got %d", both, n)
				}
			})
		}
	}
}

// Session 1 returns early from run, so its output waits for its next result.
// Each of the two sessions has its own output.
func TestStdoutOfEarlyReturnInStopAndDetach(t *testing.T) {
	const otherBlock = "\n--- stdout (6 bytes) ---\n| other\n--- end of stdout ---"
	for _, tc := range endCommands {
		for active, line := range map[int]string{1: "\nactive session is now 2 (state=break)", 2: ""} {
			t.Run(fmt.Sprintf("%s active=%d", tc.name, active), func(t *testing.T) {
				s := newMultiSession(t, 3, true)
				s.captureStdout = true
				addr, result := listen(t, s)
				a := dialMulti(t, addr, "a.php")
				await(t, result)

				run := callAsync(func() (string, error) { return s.step("run", false) })
				a.next("run")
				a.write(`<stream type="stdout" encoding="base64">YWJjCg==</stream>`) // "abc\n"
				waitFor(t, "the listener", func() bool { return listenerAddr(s) != "" })
				b := dialMulti(t, listenerAddr(s), "b.php")
				cmd := b.next("run")
				b.write(`<stream type="stdout" encoding="base64">b3RoZXIK</stream>`) // "other\n"
				b.breakAt(cmd, "b.php", "4")
				if got := await(t, run); !strings.HasPrefix(got, "session 1 still running") || strings.Contains(got, "stdout") {
					t.Fatalf("run = %q; want an early return without output", got)
				}
				if _, err := s.SessionSelect(active, &taken{}); err != nil {
					t.Fatal(err)
				}

				for _, step := range []struct {
					id     int
					engine *multiEngine
					want   string
				}{{1, a, tc.done + line + outputBlock}, {2, b, tc.done + otherBlock}} {
					ended := callAsync(func() (string, error) { return tc.end(s, step.id) })
					step.engine.reply(step.engine.next(tc.name), `<response command="`+tc.name+`" status="stopped"/>`)
					if got := await(t, ended); got != step.want {
						t.Fatalf("%s session %d = %q; want %q", tc.name, step.id, got, step.want)
					}
				}
			})
		}
	}
}

// The caller ended the session, so the pending call must not report a network
// failure (#207).
func TestPendingCallSaysThatTheSessionWasEnded(t *testing.T) {
	for _, tc := range endCommands {
		for _, cmd := range []string{"run", "step_over"} {
			for _, answered := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s answered=%t", tc.name, cmd, answered), func(t *testing.T) {
					s, eng := newCaptureSession(t)
					pending := make(chan error, 1)
					go func() {
						_, err := s.step(cmd, false)
						pending <- err
					}()
					eng.readCmd()
					ended := callAsync(func() (string, error) { return tc.end(s, 0) })
					_, tx := eng.readCmd()
					if answered {
						eng.send(xmlProlog + withTx(`<response command="`+tc.name+`" status="stopped"/>`, tx))
					}
					if got := await(t, ended); !strings.HasPrefix(got, tc.done) {
						t.Fatalf("%s = %q; want %q first", tc.name, got, tc.done)
					}
					select {
					case err := <-pending:
						if err == nil || !strings.Contains(err.Error(), "stop or detach ended the session") ||
							strings.Contains(err.Error(), "closed network connection") {
							t.Fatalf("pending %s = %v; want that stop or detach ended the session", cmd, err)
						}
					case <-time.After(10 * time.Second):
						t.Fatalf("pending %s did not return", cmd)
					}
				})
			}
		}
	}
}
