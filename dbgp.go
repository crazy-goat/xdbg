package main

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// quoteArg quotes a DBGp argument. Callers must reject NUL bytes.
func quoteArg(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// DBGp response structs (we only model the fields we use).

type xResp struct {
	XMLName       xml.Name // root element: response, stream, notify, ...
	TransactionID string   `xml:"transaction_id,attr"`
	Status        string   `xml:"status,attr"`
	Reason        string   `xml:"reason,attr"`
	Command       string   `xml:"command,attr"`
	Success       string   `xml:"success,attr"`
	ID            string   `xml:"id,attr"`        // breakpoint_set returns the new id here
	Supported     string   `xml:"supported,attr"` // feature_get: "0" if the engine does not know the feature
	Value         string   `xml:",chardata"`      // feature_get: the feature value
	Message       *xMsg    `xml:"message"`        // xdebug:message on break/step
	Stacks        []xStk   `xml:"stack"`          // stack_get
	Props         []xProp  `xml:"property"`       // context_get / eval / property_get
	Breakpoints   []xBkpt  `xml:"breakpoint"`     // breakpoint_list
	ReturnValue   *struct {
		Props []xProp `xml:"property"`
	} `xml:"return_value"` // xdebug:return_value on return breakpoints
	Error *xErr `xml:"error"`
}

func (r *xResp) err(cmd string) error {
	if r == nil || r.Error == nil {
		return nil
	}
	return fmt.Errorf("%s error %s: %s", cmd, escapeLine(r.Error.Code), escapeLine(strings.TrimSpace(r.Error.Message)))
}

// xStream is a <stream> packet with a piece of the script output.
type xStream struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"` // base64
}

type xMsg struct {
	Filename  string `xml:"filename,attr"`
	Lineno    posInt `xml:"lineno,attr"`
	Exception string `xml:"exception,attr"`
	Code      string `xml:"code,attr"`
	Text      string `xml:",chardata"`
}

type xStk struct {
	Where    string `xml:"where,attr"`
	Level    posInt `xml:"level,attr"`
	Filename string `xml:"filename,attr"`
	Lineno   posInt `xml:"lineno,attr"`
}

type xProp struct {
	Name        string     `xml:"name,attr"`
	Fullname    string     `xml:"fullname,attr"`
	Type        string     `xml:"type,attr"`
	Classname   string     `xml:"classname,attr"`
	Facet       string     `xml:"facet,attr"`
	Encoding    string     `xml:"encoding,attr"`
	Size        lenientInt `xml:"size,attr"`
	Page        lenientInt `xml:"page,attr"`
	PageSize    lenientInt `xml:"pagesize,attr"`
	NumChildren lenientInt `xml:"numchildren,attr"` // real number of children (all pages)
	HasChildren string     `xml:"children,attr"`    // "1" or "0"; empty for scalars
	Value       string     `xml:",chardata"`
	Children    []xProp    `xml:"property"`
}

// lenientInt is an integer XML attribute that never fails decoding: surrounding
// spaces are trimmed, and a malformed, negative or out-of-range value becomes 0.
// Real Xdebug always emits valid integers for size, page, pagesize,
// numchildren, hit_count and hit_value, but other engines occasionally do not
// (issues #100, #134 and #160), and a bad value must not fail the whole
// response.
type lenientInt int

// UnmarshalXMLAttr implements xml.UnmarshalerAttr.
func (n *lenientInt) UnmarshalXMLAttr(attr xml.Attr) error {
	v, err := strconv.Atoi(strings.TrimSpace(attr.Value))
	if err != nil || v < 0 {
		v = 0
	}
	*n = lenientInt(v)
	return nil
}

// posInt is a line number or a stack level. A value that is malformed, negative
// or out of range does not fail decoding (issue #160): it becomes unknownPos,
// which prints as "?" with %s. It is not 0, because 0 looks like real data. An
// absent attribute stays 0.
type posInt int

const unknownPos posInt = -1

// UnmarshalXMLAttr implements xml.UnmarshalerAttr.
func (n *posInt) UnmarshalXMLAttr(attr xml.Attr) error {
	v, err := strconv.Atoi(strings.TrimSpace(attr.Value))
	if err != nil || v < 0 {
		*n = unknownPos
		return nil
	}
	*n = posInt(v)
	return nil
}

func (n posInt) String() string {
	if n == unknownPos {
		return "?"
	}
	return strconv.Itoa(int(n))
}

type xBkpt struct {
	ID         string     `xml:"id,attr"`
	Type       string     `xml:"type,attr"`
	Filename   string     `xml:"filename,attr"`
	Lineno     posInt     `xml:"lineno,attr"`
	State      string     `xml:"state,attr"`
	HitCount   lenientInt `xml:"hit_count,attr"`
	HitValue   lenientInt `xml:"hit_value,attr"`
	HitCond    string     `xml:"hit_condition,attr"`
	Expression string     `xml:"expression"`
	Exception  string     `xml:"exception,attr"`
	Function   string     `xml:"function,attr"`
	Class      string     `xml:"class,attr"`
}

type xErr struct {
	Code    string `xml:"code,attr"`
	Message string `xml:"message"`
}

// unmarshal parses DBGp XML, tolerating its declared iso-8859-1 charset
// (content is ASCII/base64, so an identity charset reader is safe).
func unmarshal(data string, v any) error {
	dec := xml.NewDecoder(strings.NewReader(data))
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	return dec.Decode(v)
}

// decodeVal returns a property's value, base64-decoded when needed.
func decodeVal(p xProp) string {
	if p.Encoding == "base64" {
		if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(p.Value)); err == nil {
			return string(dec)
		}
	}
	return strings.TrimSpace(p.Value)
}

// childCount is the number of children of p. numchildren is missing in some
// engines, so the children in the response are the minimum.
func childCount(p xProp) int {
	return max(int(p.NumChildren), len(p.Children))
}

// isContainer reports whether p has child properties.
func isContainer(p xProp) bool {
	return p.Type == "array" || p.Type == "object" || p.HasChildren == "1" || len(p.Children) > 0
}

// typeLabel renders the type with the class name for objects.
func typeLabel(p xProp) string {
	if p.Type == "object" && p.Classname != "" {
		return escapeLine(p.Type + " " + p.Classname)
	}
	return escapeLine(p.Type)
}

// propName returns the full name when the engine sent one, otherwise the name.
// An array key is script data, so the name is escaped.
func propName(p xProp) string {
	if p.Fullname != "" {
		return escapeLine(p.Fullname)
	}
	return escapeLine(p.Name)
}

// isControl reports whether r must not reach a line of xdbg as it is: a line
// break, a tab, or a rune that the output filter drops or changes.
func isControl(r rune) bool {
	return r == '\n' || r == '\t' || outputRune(r) != r
}

// escapeLine writes the control characters of s as Go escapes (\n, \r, \x1b,
// \u202e), so that text of the script or the engine stays on one line. Tabs stay.
func escapeLine(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r != '\t' && isControl(r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// markLines writes each line of text after "| ", so that it cannot pass for a
// line of xdbg.
func markLines(b *strings.Builder, text string) {
	for _, line := range strings.Split(text, "\n") {
		b.WriteString("| " + line + "\n")
	}
}

// stringBlock renders a multi-line string value as a marked block. It reports
// false for a value without a line break or with only whitespace, and when the
// block would hide something: invalid UTF-8, mixed line ends or another control
// character. Such a value is shown on one line.
func stringBlock(v string) (string, bool) {
	text, ends := v, ""
	if n := strings.Count(v, "\r\n"); n > 0 && n == strings.Count(v, "\n") {
		text, ends = strings.ReplaceAll(v, "\r\n", "\n"), ", CRLF line ends"
	}
	hidden := func(r rune) bool { return r != '\n' && r != '\t' && isControl(r) }
	if !strings.Contains(text, "\n") || strings.TrimSpace(text) == "" || !utf8.ValidString(text) || strings.IndexFunc(text, hidden) >= 0 {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- string (%d bytes%s) ---\n", len(v), ends)
	markLines(&b, text)
	b.WriteString("--- end of string ---")
	return b.String(), true
}

// Markers for values that would otherwise render as nothing (issue #101). The
// empty string renders as "" through renderString.
const (
	nullMarker          = "null"
	uninitializedMarker = "<uninitialized>"
)

// needsQuotes reports whether the string t, shown as it is, would be unclear:
// it looks empty, looks like a marker, or has characters that need an escape.
func needsQuotes(t string) bool {
	return strings.TrimSpace(t) == "" || t == nullMarker || t == uninitializedMarker ||
		!utf8.ValidString(t) || strings.IndexFunc(t, isControl) >= 0
}

// renderString returns a string value as summarize shows it: unchanged, except
// when needsQuotes reports true for it. Such a string, and a quoted form of it
// (such as `""`), is Go-quoted.
func renderString(v string) string {
	for t := v; ; {
		if needsQuotes(t) {
			return strconv.Quote(v)
		}
		u, err := strconv.Unquote(t)
		if err != nil || strconv.Quote(u) != t {
			return v
		}
		t = u
	}
}

// summarize renders a property as one readable line.
func summarize(p xProp) string {
	if isContainer(p) {
		n := childCount(p)
		return typeLabel(p) + " {" + strconv.Itoa(n) + " children}"
	}
	v := decodeVal(p)
	switch p.Type {
	case "null":
		return nullMarker
	case "uninitialized":
		return uninitializedMarker
	case "string":
		v = renderString(v)
	default:
		v = escapeLine(v)
	}
	if r := []rune(v); len(r) > 300 {
		v = string(r[:300]) + "…"
	}
	return v
}

// scalarValue renders a scalar property value. Strings show the full decoded
// value (the response cut bounds very large output); other scalars use summarize.
func scalarValue(p xProp) string {
	if p.Type == "string" {
		return strconv.Quote(decodeVal(p))
	}
	return summarize(p)
}

// facetSuffix renders ", facet" when the engine sent a facet.
func facetSuffix(p xProp) string {
	if p.Facet == "" {
		return ""
	}
	return ", " + escapeLine(p.Facet)
}

// formatTree renders a property and its children up to levels levels deep.
func formatTree(p xProp, levels int) string {
	var b strings.Builder
	n := childCount(p)
	if isContainer(p) {
		fmt.Fprintf(&b, "%s (%s) %d children", propName(p), typeLabel(p), n)
		pages := 0
		if p.PageSize > 0 && n > 0 {
			pages = (n + int(p.PageSize) - 1) / int(p.PageSize)
		}
		if pages > 1 {
			fmt.Fprintf(&b, ", page %d of %d (%d per page)", p.Page, pages, p.PageSize)
		}
		b.WriteString("\n")
		if len(p.Children) == 0 {
			if pages > 0 && int(p.Page) >= pages {
				b.WriteString("(no children on this page)\n")
			}
		} else if levels > 0 {
			for _, c := range p.Children {
				writeChild(&b, c, 1, levels-1)
			}
		}
		if pages > 1 && int(p.Page)+1 < pages {
			fmt.Fprintf(&b, "(more: page=%d)\n", p.Page+1)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	fmt.Fprintf(&b, "%s (%s%s) =", propName(p), typeLabel(p), facetSuffix(p))
	value, sep := " "+scalarValue(p), " "
	if p.Type == "string" {
		if block, ok := stringBlock(decodeVal(p)); ok {
			value, sep = "\n"+block, "\n"
		}
	}
	b.WriteString(value)
	if p.Type == "string" {
		if shown := len(decodeVal(p)); int(p.Size) > shown {
			fmt.Fprintf(&b, "%s(%d bytes, showing %d; use maxData=0 for all)", sep, p.Size, shown)
		}
	}
	return b.String()
}

// writeChild writes one child line and its descendants.
func writeChild(b *strings.Builder, p xProp, indent, levels int) {
	prefix := strings.Repeat("  ", indent)
	if isContainer(p) {
		n := childCount(p)
		fmt.Fprintf(b, "%s%s (%s%s) {%d children}\n", prefix, propName(p), typeLabel(p), facetSuffix(p), n)
		if levels > 0 {
			for _, c := range p.Children {
				writeChild(b, c, indent+1, levels-1)
			}
		}
		return
	}
	line := fmt.Sprintf("%s%s (%s%s) = %s", prefix, propName(p), typeLabel(p), facetSuffix(p), scalarValue(p))
	if p.Type == "string" {
		if shown := len(decodeVal(p)); int(p.Size) > shown {
			line += fmt.Sprintf(" (%d bytes, showing %d; use maxData=0 for all)", p.Size, shown)
		}
	}
	b.WriteString(line + "\n")
}
