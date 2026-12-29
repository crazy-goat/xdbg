package main

import (
	"bufio"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestQuoteArg(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", `""`},
		{"variable", "$x", `"$x"`},
		{"spaces", "$arr['a b']", `"$arr['a b']"`},
		{"double quotes", `$a["k"]`, `"$a[\"k\"]"`},
		{"backslash", `a\b`, `"a\\b"`},
		{"quotes and backslash", `$a["a\b"]`, `"$a[\"a\\b\"]"`},
		{"trailing backslash", `a\`, `"a\\"`},
		{"non-ASCII", "$arr['żółć']", `"$arr['żółć']"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quoteArg(tc.in); got != tc.want {
				t.Fatalf("quoteArg(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

// --- DBGp packet framing (readPacket) ---------------------------------------

func readerFor(data string) *session {
	s := newSession("", "")
	s.cur.r = bufio.NewReader(strings.NewReader(data))
	return s
}

func TestReadPacketValid(t *testing.T) {
	s := readerFor("5\x00hello\x00")
	got, err := s.cur.readPacket()
	if err != nil || got != "hello" {
		t.Fatalf("readPacket = %q, %v; want %q", got, err, "hello")
	}
}

func TestReadPacketEmptyPayload(t *testing.T) {
	s := readerFor("0\x00\x00")
	got, err := s.cur.readPacket()
	if err != nil || got != "" {
		t.Fatalf("readPacket = %q, %v; want empty payload", got, err)
	}
}

func TestReadPacketSequential(t *testing.T) {
	s := readerFor("1\x00a\x003\x00bcd\x00")
	for _, want := range []string{"a", "bcd"} {
		got, err := s.cur.readPacket()
		if err != nil || got != want {
			t.Fatalf("readPacket = %q, %v; want %q", got, err, want)
		}
	}
}

func TestReadPacketBadLength(t *testing.T) {
	s := readerFor("nope\x00xx\x00")
	got, err := s.cur.readPacket()
	if err == nil || !strings.Contains(err.Error(), "bad length") {
		t.Fatalf("readPacket = %q, %v; want a bad length error", got, err)
	}
}

func TestReadPacketTruncatedBody(t *testing.T) {
	// Announces 10 bytes, delivers 3, then EOF.
	s := readerFor("10\x00abc")
	got, err := s.cur.readPacket()
	if err == nil {
		t.Fatalf("readPacket = %q, %v; want a truncation error", got, err)
	}
}

func TestReadPacketMissingLengthTerminator(t *testing.T) {
	// No NUL after the length: the reader hits EOF before any delimiter.
	s := readerFor("5hello")
	got, err := s.cur.readPacket()
	if err == nil {
		t.Fatalf("readPacket = %q, %v; want an error for a missing terminator", got, err)
	}
}

func TestReadPacketLengthLineTooLong(t *testing.T) {
	// 21 digits and no NUL: reading must fail without waiting for more bytes.
	s := readerFor(strings.Repeat("1", maxLengthLine+1))
	got, err := s.cur.readPacket()
	if err == nil || !strings.Contains(err.Error(), "length line longer than 20 bytes") || got != "" {
		t.Fatalf("readPacket = %q, %v; want a length line error", got, err)
	}
}

// --- XML parsing (unmarshal) ------------------------------------------------

func TestUnmarshalMalformed(t *testing.T) {
	for name, xml := range map[string]string{
		"unclosed tag": `<response command="eval" status="break"`,
		"not xml":      `just text`,
		"empty":        ``,
	} {
		t.Run(name, func(t *testing.T) {
			var r xResp
			if err := unmarshal(xml, &r); err == nil {
				t.Fatalf("unmarshal(%q) = nil error, want an error", xml)
			}
		})
	}
}

func TestUnmarshalResponseFields(t *testing.T) {
	xml := xmlProlog + `<response command="stack_get" status="break" reason="ok" id="7">` +
		`<message filename="file:///d/index.php" lineno="12"/>` +
		`<stack level="0" where="main" filename="file:///d/a.php" lineno="3"/>` +
		`<stack level="1" where="foo" filename="file:///d/b.php" lineno="9"/>` +
		`<breakpoint id="5" type="line" state="enabled" filename="file:///d/a.php" lineno="3"/>` +
		`<error code="12"><message>boom</message></error>` +
		`</response>`

	var r xResp
	if err := unmarshal(xml, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Status != "break" || r.Reason != "ok" || r.Command != "stack_get" || r.ID != "7" {
		t.Fatalf("attributes = %+v", r)
	}
	if r.Message == nil || r.Message.Lineno != 12 || !strings.HasSuffix(r.Message.Filename, "index.php") {
		t.Fatalf("message = %+v", r.Message)
	}
	if len(r.Stacks) != 2 || r.Stacks[1].Where != "foo" || r.Stacks[1].Lineno != 9 {
		t.Fatalf("stacks = %+v", r.Stacks)
	}
	if len(r.Breakpoints) != 1 || r.Breakpoints[0].ID != "5" || r.Breakpoints[0].State != "enabled" {
		t.Fatalf("breakpoints = %+v", r.Breakpoints)
	}
	if r.Error == nil || r.Error.Code != "12" || r.Error.Message != "boom" {
		t.Fatalf("error = %+v", r.Error)
	}
}

func TestXRespError(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp *xResp
		want string
	}{
		{"nil response", nil, ""},
		{"no engine error", &xResp{}, ""},
		{"engine error", &xResp{Error: &xErr{Code: "300", Message: " \ncan not get property\t "}}, "property_get error 300: can not get property"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.resp.err("property_get")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			} else if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestUnmarshalDeclaredLatin1Charset(t *testing.T) {
	// The DBGp engine declares iso-8859-1; the identity charset reader must accept it.
	var r xResp
	if err := unmarshal(xmlProlog+`<response status="break"/>`, &r); err != nil {
		t.Fatalf("unmarshal with iso-8859-1 prolog: %v", err)
	}
	if r.Status != "break" {
		t.Fatalf("status = %q, want break", r.Status)
	}
}

func TestUnmarshalNestedProperties(t *testing.T) {
	xml := xmlProlog + `<response command="context_get" status="break">` +
		`<property name="$arr" type="array" children="2">` +
		`<property name="0" type="int"><![CDATA[1]]></property>` +
		`<property name="1" type="int"><![CDATA[2]]></property>` +
		`</property>` +
		`</response>`
	var r xResp
	if err := unmarshal(xml, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(r.Props) != 1 || len(r.Props[0].Children) != 2 {
		t.Fatalf("props = %+v", r.Props)
	}
	if got := decodeVal(r.Props[0].Children[1]); got != "2" {
		t.Fatalf("child value = %q, want 2", got)
	}
}

// --- value decoding (decodeVal) ---------------------------------------------

func TestDecodeValPlain(t *testing.T) {
	if got := decodeVal(xProp{Type: "string", Value: "  hello  "}); got != "hello" {
		t.Fatalf("decodeVal = %q, want %q", got, "hello")
	}
}

func TestDecodeValBase64(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte("héllo wörld"))
	p := xProp{Type: "string", Encoding: "base64", Value: "  " + enc + "\n"}
	if got := decodeVal(p); got != "héllo wörld" {
		t.Fatalf("decodeVal = %q, want the decoded UTF-8 text", got)
	}
}

func TestDecodeValBase64KeepsWhitespace(t *testing.T) {
	for _, want := range []string{"  x", "x  ", "  x  ", "   "} {
		p := xProp{Type: "string", Encoding: "base64", Value: base64.StdEncoding.EncodeToString([]byte(want))}
		if got := decodeVal(p); got != want {
			t.Fatalf("decodeVal = %q, want %q", got, want)
		}
	}
}

func TestDecodeValInvalidBase64FallsBack(t *testing.T) {
	p := xProp{Type: "string", Encoding: "base64", Value: "not base64!"}
	if got := decodeVal(p); got != "not base64!" {
		t.Fatalf("decodeVal = %q, want the raw value on a decode failure", got)
	}
}

// --- one-line rendering (summarize) -----------------------------------------

func TestSummarizeChildren(t *testing.T) {
	for _, tc := range []struct{ name, xml, want string }{
		{
			"real numchildren exceeds the received page",
			`<property name="$arr" type="array" children="1" numchildren="300" page="0" pagesize="100">` +
				`<property name="0" type="int"><![CDATA[1]]></property>` +
				`<property name="1" type="int"><![CDATA[2]]></property>` +
				`</property>`,
			"array {300 children}",
		},
		{
			"empty array",
			`<property name="$arr" type="array" children="0" numchildren="0"></property>`,
			"array {0 children}",
		},
		{
			"object at the depth limit without child elements",
			`<property name="$obj" type="object" children="1" numchildren="5"></property>`,
			"object {5 children}",
		},
		{
			"array without numchildren falls back to the received count",
			`<property name="$arr" type="array">` +
				`<property name="0" type="int"><![CDATA[1]]></property>` +
				`<property name="1" type="int"><![CDATA[2]]></property>` +
				`</property>`,
			"array {2 children}",
		},
		{
			"scalar int",
			`<property name="$i" type="int"><![CDATA[7]]></property>`,
			"7",
		},
		{
			"base64 string",
			`<property name="$s" type="string" encoding="base64"><![CDATA[aGk=]]></property>`,
			"hi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r xResp
			if err := unmarshal(xmlProlog+`<response command="context_get" status="break">`+tc.xml+`</response>`, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(r.Props) != 1 {
				t.Fatalf("props = %+v, want exactly one", r.Props)
			}
			if got := summarize(r.Props[0]); got != tc.want {
				t.Fatalf("summarize = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSummarizeObjectClassname(t *testing.T) {
	var r xResp
	xml := `<property name="$obj" type="object" classname="Node" children="1" numchildren="5"></property>`
	if err := unmarshal(xmlProlog+`<response command="context_get" status="break">`+xml+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got, want := summarize(r.Props[0]), "object Node {5 children}"; got != want {
		t.Fatalf("summarize = %q, want %q", got, want)
	}
}

func TestFormatTreePaging(t *testing.T) {
	makeProp := func(page int) xProp {
		var r xResp
		xml := `<property name="$big" fullname="$big" type="array" children="1" numchildren="300" page="` +
			strconv.Itoa(page) + `" pagesize="100"><property name="k" fullname="x" type="int">1</property></property>`
		if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+xml+`</response>`, &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return r.Props[0]
	}
	out := formatTree(makeProp(1), 1)
	if !strings.Contains(out, "page 1 of 3") || !strings.Contains(out, "(more: page=2)") {
		t.Fatalf("page 1 output = %q; want page 1 of 3 and more page=2", out)
	}
	out = formatTree(makeProp(2), 1)
	if !strings.Contains(out, "page 2 of 3") || strings.Contains(out, "more:") {
		t.Fatalf("page 2 output = %q; want page 2 of 3 without more", out)
	}
}

func TestFormatTreeFullnameDecoded(t *testing.T) {
	var r xResp
	xml := `<property name="$a" type="array" children="1" numchildren="1">` +
		`<property name="k" fullname="$a[&quot;k&quot;]-&gt;x" type="int">1</property></property>`
	if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+xml+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := formatTree(r.Props[0], 1)
	found := false
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `$a["k"]->x`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("formatTree = %q; want a child line starting with the decoded fullname", out)
	}
}

func TestFormatTreeTruncatedString(t *testing.T) {
	var r xResp
	enc := base64.StdEncoding.EncodeToString([]byte("0123456789"))
	xml := `<property name="$s" fullname="$s" type="string" size="5000" encoding="base64">` + enc + `</property>`
	if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+xml+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := formatTree(r.Props[0], 1)
	if !strings.Contains(out, "5000 bytes") {
		t.Fatalf("formatTree = %q; want the size note", out)
	}
}

func TestUnmarshalPropertyDecodeError(t *testing.T) {
	// An error while decoding a nested property must surface from unmarshal.
	// The size attribute is lenient (issue #134), so use a mismatched end tag.
	var r xResp
	xml := xmlProlog + `<response command="context_get" status="break">` +
		`<property name="$arr" type="array" children="1">` +
		`<property name="bad" type="int">1</propert></property>` +
		`</property></response>`
	if err := unmarshal(xml, &r); err == nil {
		t.Fatal("unmarshal = nil error, want a property decode error")
	}
}

func TestFormatTreeNoChildrenOnPage(t *testing.T) {
	var r xResp
	xml := `<property name="$big" type="array" children="0" numchildren="100" page="2" pagesize="50"></property>`
	if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+xml+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := formatTree(r.Props[0], 1)
	if !strings.Contains(out, "page 2 of 2 (50 per page)") || !strings.Contains(out, "(no children on this page)") {
		t.Fatalf("formatTree = %q; want the empty last-page note", out)
	}
	if strings.Contains(out, "more:") {
		t.Fatalf("formatTree = %q; last page must not show a more hint", out)
	}
}

func TestFormatTreeNestedChildAndTruncatedString(t *testing.T) {
	var r xResp
	enc := base64.StdEncoding.EncodeToString([]byte("0123456789"))
	xml := `<property name="$outer" type="array" children="2" numchildren="2">` +
		`<property name="node" fullname="$outer['node']" type="object" classname="Node" facet="public" children="1" numchildren="1">` +
		`<property name="s" fullname="$outer['node']-&gt;s" type="string" encoding="base64" size="500">` + enc + `</property>` +
		`</property>` +
		`<property name="n" type="int">7</property>` +
		`</property>`
	if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+xml+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := formatTree(r.Props[0], 3)
	for _, want := range []string{
		"$outer (array) 2 children",
		"  $outer['node'] (object Node, public) {1 children}",
		`    $outer['node']->s (string) = "0123456789" (500 bytes, showing 10; use maxData=0 for all)`,
		"  n (int) = 7",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("formatTree = %q; want line %q", out, want)
		}
	}
	shallow := formatTree(r.Props[0], 1)
	if !strings.Contains(shallow, "  $outer['node'] (object Node, public) {1 children}") {
		t.Fatalf("formatTree(levels=1) = %q; want the container child line", shallow)
	}
	if strings.Contains(shallow, "->s") {
		t.Fatalf("formatTree(levels=1) = %q; must not descend past the depth limit", shallow)
	}
}

func TestSummarizeShortValue(t *testing.T) {
	if got := summarize(xProp{Type: "int", Value: "42"}); got != "42" {
		t.Fatalf("summarize = %q, want 42", got)
	}
}

func TestSummarizeTruncatesLongValue(t *testing.T) {
	long := strings.Repeat("x", 400)
	got := summarize(xProp{Type: "string", Value: long})
	if len([]rune(got)) != 301 || !strings.HasSuffix(got, "…") {
		t.Fatalf("summarize length = %d, want 301 ending in an ellipsis", len([]rune(got)))
	}
}

func TestSummarizeTruncatesLongUTF8Value(t *testing.T) {
	long := "a" + strings.Repeat("é", 350)
	got := summarize(xProp{Type: "string", Value: long})
	if !utf8.ValidString(got) {
		t.Fatalf("summarize = %q, want valid UTF-8", got)
	}
	if n := utf8.RuneCountInString(got); n != 301 {
		t.Fatalf("summarize length = %d, want 301 runes", n)
	}
	if want := "a" + strings.Repeat("é", 299) + "…"; got != want {
		t.Fatalf("summarize = %q, want %q", got, want)
	}
}

// --- lenient numchildren attribute (issue #100) -------------------------------

func TestUnmarshalMalformedNumChildren(t *testing.T) {
	for _, tc := range []struct {
		name, xml, want string
		wantNum         lenientInt
	}{
		{
			"malformed numchildren",
			`<property name="$arr" type="array" children="1" numchildren="abc">` +
				`<property name="0" type="int"><![CDATA[1]]></property>` +
				`<property name="1" type="int"><![CDATA[2]]></property>` +
				`</property>`,
			"array {2 children}", 0,
		},
		{
			"negative numchildren",
			`<property name="$arr" type="array" children="1" numchildren="-5">` +
				`<property name="0" type="int"><![CDATA[1]]></property>` +
				`</property>`,
			"array {1 children}", 0,
		},
		{
			"overflowing numchildren",
			`<property name="$arr" type="array" children="1" numchildren="99999999999999999999999"></property>`,
			"array {0 children}", 0,
		},
		{
			"space-padded numchildren",
			`<property name="$arr" type="array" children="1" numchildren=" 5 ">` +
				`<property name="0" type="int"><![CDATA[1]]></property>` +
				`</property>`,
			"array {5 children}", 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r xResp
			if err := unmarshal(xmlProlog+`<response command="context_get" status="break">`+tc.xml+`</response>`, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(r.Props) != 1 {
				t.Fatalf("props = %+v, want exactly one", r.Props)
			}
			if got := summarize(r.Props[0]); got != tc.want {
				t.Fatalf("summarize = %q, want %q", got, tc.want)
			}
			if got := r.Props[0].NumChildren; got != tc.wantNum {
				t.Fatalf("NumChildren = %d, want %d", got, tc.wantNum)
			}
		})
	}
}

func TestUnmarshalMalformedNumChildrenNested(t *testing.T) {
	var r xResp
	x := `<property name="$outer" type="array" children="1" numchildren="1">` +
		`<property name="inner" type="array" children="1" numchildren="abc">` +
		`<property name="0" type="int"><![CDATA[1]]></property>` +
		`<property name="1" type="int"><![CDATA[2]]></property>` +
		`</property>` +
		`</property>`
	if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+x+`</response>`, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(r.Props) != 1 || len(r.Props[0].Children) != 1 {
		t.Fatalf("props = %+v, want one outer property with one child", r.Props)
	}
	if got, want := summarize(r.Props[0]), "array {1 children}"; got != want {
		t.Fatalf("outer summarize = %q, want %q", got, want)
	}
	if got, want := summarize(r.Props[0].Children[0]), "array {2 children}"; got != want {
		t.Fatalf("inner summarize = %q, want %q", got, want)
	}
}

// --- lenient size, page and pagesize attributes (issue #134) -----------------

func TestUnmarshalMalformedSizePageAttrs(t *testing.T) {
	for _, tc := range []struct {
		name, attrs          string
		size, page, pageSize lenientInt
	}{
		{"valid", `size="7" page="2" pagesize="32"`, 7, 2, 32},
		{"space-padded", `size=" 7 " page=" 2 " pagesize=" 32 "`, 7, 2, 32},
		{"malformed", `size="abc" page="x1" pagesize=""`, 0, 0, 0},
		{"negative", `size="-3" page="-1" pagesize="-32"`, 0, 0, 0},
		{"overflowing", `size="99999999999999999999999" page="99999999999999999999999" pagesize="99999999999999999999999"`, 0, 0, 0},
		{"one bad value", `size="abc" page="2" pagesize="32"`, 0, 2, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r xResp
			x := `<property name="$s" type="string" ` + tc.attrs + `><![CDATA[hi]]></property>`
			if err := unmarshal(xmlProlog+`<response command="property_get" status="break">`+x+`</response>`, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(r.Props) != 1 {
				t.Fatalf("props = %+v, want exactly one", r.Props)
			}
			p := r.Props[0]
			if p.Size != tc.size || p.Page != tc.page || p.PageSize != tc.pageSize || p.Value != "hi" {
				t.Fatalf("size/page/pagesize/value = %d/%d/%d/%q, want %d/%d/%d/%q",
					p.Size, p.Page, p.PageSize, p.Value, tc.size, tc.page, tc.pageSize, "hi")
			}
		})
	}
}

func TestXMsgParsesException(t *testing.T) {
	const xml = xmlProlog + `<response command="run" transaction_id="2" status="break" reason="ok">` +
		`<xdebug:message filename="file:///app/t.php" lineno="14" exception="Fatal error" code="1"><![CDATA[Uncaught MyEx: uncaught boom]]></xdebug:message></response>`
	var r xResp
	if err := unmarshal(xml, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Message == nil {
		t.Fatal("Message is nil; want the parsed xdebug:message")
	}
	if r.Message.Exception != "Fatal error" || r.Message.Code != "1" ||
		strings.TrimSpace(r.Message.Text) != "Uncaught MyEx: uncaught boom" {
		t.Fatalf("Message = %+v; want exception, code and text", *r.Message)
	}
	if r.Message.Filename != "file:///app/t.php" || r.Message.Lineno != 14 {
		t.Fatalf("Message location = %s:%d; want file:///app/t.php:14", r.Message.Filename, r.Message.Lineno)
	}
}

// --- empty, null and uninitialized markers (issue #101) -----------------------

func TestSummarizeValueMarkers(t *testing.T) {
	str := func(v string) string {
		return `<property type="string" encoding="base64">` + base64.StdEncoding.EncodeToString([]byte(v)) + `</property>`
	}
	for _, tc := range []struct{ name, xml, want string }{
		{"empty string", str(""), `""`},
		{"null", `<property type="null"></property>`, "null"},
		{"uninitialized", `<property type="uninitialized"></property>`, "<uninitialized>"},
		{"literal null string", str("null"), `"null"`},
		{"literal uninitialized string", str("<uninitialized>"), `"<uninitialized>"`},
		{"literal two quotes", str(`""`), `"\"\""`},
		{"literal quoted null", str(`"null"`), `"\"null\""`},
		{"other quoted string stays raw", str(`"abc"`), `"abc"`},
		{"back-quoted null stays raw", str("`null`"), "`null`"},
		{"other string stays raw", str("hello"), "hello"},
		{"int", `<property type="int">0</property>`, "0"},
		{"bool", `<property type="bool">1</property>`, "1"},
		{"float", `<property type="float">1.5</property>`, "1.5"},
		{"resource", `<property type="resource">null</property>`, "null"},
		{"other type without text", `<property type="foo"></property>`, ""},
		{"whitespace string is quoted", str("  "), `"  "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r xResp
			if err := unmarshal(xmlProlog+`<response command="eval" status="break">`+tc.xml+`</response>`, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := summarize(r.Props[0]); got != tc.want {
				t.Fatalf("summarize = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValueMarkersInTreeAndLocals(t *testing.T) {
	props := []xProp{
		{Name: "$e", Type: "string"},
		{Name: "$n", Type: "null"},
		{Name: "$u", Type: "uninitialized"},
	}
	want := "\n  $e (string) = \"\"\n  $n (null) = null\n  $u (uninitialized) = <uninitialized>"
	if got := formatTree(xProp{Name: "$a", Type: "array", Children: props}, 1); got != "$a (array) 3 children"+want {
		t.Fatalf("formatTree = %q", got)
	}
	if got := formatLocals(props); got != "locals:"+want {
		t.Fatalf("formatLocals = %q", got)
	}
	// Another type without text keeps the "name (type) = value" shape.
	if got := formatLocals([]xProp{{Name: "$x", Type: "foo"}}); got != "locals:\n  $x (foo) = " {
		t.Fatalf("formatLocals = %q", got)
	}
}

// --- child count (issue #161) ------------------------------------------------

func TestChildCount(t *testing.T) {
	two := []xProp{{}, {}}
	for _, tc := range []struct {
		p    xProp
		want int
	}{
		{xProp{NumChildren: 5, Children: two}, 5},
		{xProp{Children: two}, 2}, // no numchildren from the engine
		{xProp{NumChildren: 1, Children: two}, 2},
		{xProp{}, 0},
	} {
		if got := childCount(tc.p); got != tc.want {
			t.Errorf("childCount(numchildren=%d, %d children) = %d, want %d", tc.p.NumChildren, len(tc.p.Children), got, tc.want)
		}
	}
}
