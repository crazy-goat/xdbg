package main

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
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
	ID            string   `xml:"id,attr"`    // breakpoint_set returns the new id here
	Message       *xMsg    `xml:"message"`    // xdebug:message on break/step
	Stacks        []xStk   `xml:"stack"`      // stack_get
	Props         []xProp  `xml:"property"`   // context_get / eval / property_get
	Breakpoints   []xBkpt  `xml:"breakpoint"` // breakpoint_list
	ReturnValue   *struct {
		Props []xProp `xml:"property"`
	} `xml:"return_value"` // xdebug:return_value on return breakpoints
	Error *xErr `xml:"error"`
}

func (r *xResp) err(cmd string) error {
	if r == nil || r.Error == nil {
		return nil
	}
	return fmt.Errorf("%s error %s: %s", cmd, r.Error.Code, strings.TrimSpace(r.Error.Message))
}

type xMsg struct {
	Filename  string `xml:"filename,attr"`
	Lineno    int    `xml:"lineno,attr"`
	Exception string `xml:"exception,attr"`
	Code      string `xml:"code,attr"`
	Text      string `xml:",chardata"`
}

type xStk struct {
	Where    string `xml:"where,attr"`
	Level    int    `xml:"level,attr"`
	Filename string `xml:"filename,attr"`
	Lineno   int    `xml:"lineno,attr"`
}

type xProp struct {
	Name        string  `xml:"name,attr"`
	Fullname    string  `xml:"fullname,attr"`
	Type        string  `xml:"type,attr"`
	Classname   string  `xml:"classname,attr"`
	Facet       string  `xml:"facet,attr"`
	Encoding    string  `xml:"encoding,attr"`
	Size        int     `xml:"size,attr"`
	Page        int     `xml:"page,attr"`
	PageSize    int     `xml:"pagesize,attr"`
	NumChildren int     `xml:"numchildren,attr"` // real number of children (all pages)
	HasChildren string  `xml:"children,attr"`    // "1" or "0"; empty for scalars
	Value       string  `xml:",chardata"`
	Children    []xProp `xml:"property"`
}

// lenientInt is an integer XML attribute that never fails decoding: surrounding
// spaces are trimmed, and a malformed, negative or out-of-range value becomes 0.
// Real Xdebug always emits valid integers for size, page and pagesize, but other
// engines occasionally do not (issue #134), and a bad value must not fail the
// whole property_get response.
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

// UnmarshalXMLAttr decodes the numchildren attribute leniently: surrounding
// spaces are trimmed as encoding/xml does for int fields, and a malformed,
// negative or out-of-range value falls back to 0 instead of failing the whole
// response, and
// summarize then reports len(p.Children). Real Xdebug always emits a valid
// integer, but other engines occasionally do not (issue #100). UnmarshalXML
// calls it for every attribute of a property element.
func (p *xProp) UnmarshalXMLAttr(attr xml.Attr) error {
	if attr.Name.Local != "numchildren" {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(attr.Value))
	if err != nil || n < 0 {
		return nil
	}
	p.NumChildren = n
	return nil
}

// UnmarshalXML implements xml.Unmarshaler, so encoding/xml calls it for every
// property element, nested ones included (Children is []xProp). It decodes the
// other fields through a local struct without numchildren, so the decoder never
// parses that attribute as an int, and it takes NumChildren from
// UnmarshalXMLAttr. A plain DecodeElement into xProp would call UnmarshalXML
// again and recurse.
func (p *xProp) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	for _, attr := range start.Attr {
		if err := p.UnmarshalXMLAttr(attr); err != nil {
			return err
		}
	}
	var field struct {
		Name        string     `xml:"name,attr"`
		Fullname    string     `xml:"fullname,attr"`
		Type        string     `xml:"type,attr"`
		Classname   string     `xml:"classname,attr"`
		Facet       string     `xml:"facet,attr"`
		Encoding    string     `xml:"encoding,attr"`
		Size        lenientInt `xml:"size,attr"`
		Page        lenientInt `xml:"page,attr"`
		PageSize    lenientInt `xml:"pagesize,attr"`
		HasChildren string     `xml:"children,attr"`
		Value       string     `xml:",chardata"`
		Children    []xProp    `xml:"property"`
	}
	if err := d.DecodeElement(&field, &start); err != nil {
		return err
	}
	p.Name = field.Name
	p.Fullname = field.Fullname
	p.Type = field.Type
	p.Classname = field.Classname
	p.Facet = field.Facet
	p.Encoding = field.Encoding
	p.Size = int(field.Size)
	p.Page = int(field.Page)
	p.PageSize = int(field.PageSize)
	p.HasChildren = field.HasChildren
	p.Value = field.Value
	p.Children = field.Children
	return nil
}

type xBkpt struct {
	ID         string `xml:"id,attr"`
	Type       string `xml:"type,attr"`
	Filename   string `xml:"filename,attr"`
	Lineno     int    `xml:"lineno,attr"`
	State      string `xml:"state,attr"`
	HitCount   int    `xml:"hit_count,attr"`
	HitValue   int    `xml:"hit_value,attr"`
	HitCond    string `xml:"hit_condition,attr"`
	Expression string `xml:"expression"`
	Exception  string `xml:"exception,attr"`
	Function   string `xml:"function,attr"`
	Class      string `xml:"class,attr"`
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

// isContainer reports whether p has child properties.
func isContainer(p xProp) bool {
	return p.Type == "array" || p.Type == "object" || p.HasChildren == "1" || len(p.Children) > 0
}

// typeLabel renders the type with the class name for objects.
func typeLabel(p xProp) string {
	if p.Type == "object" && p.Classname != "" {
		return p.Type + " " + p.Classname
	}
	return p.Type
}

// propName returns the full name when the engine sent one, otherwise the name.
func propName(p xProp) string {
	if p.Fullname != "" {
		return p.Fullname
	}
	return p.Name
}

// summarize renders a property as one readable line.
func summarize(p xProp) string {
	if isContainer(p) {
		n := max(p.NumChildren, len(p.Children)) // numchildren is missing in some engines
		return typeLabel(p) + " {" + strconv.Itoa(n) + " children}"
	}
	v := decodeVal(p)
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
	return ", " + p.Facet
}

// formatTree renders a property and its children up to levels levels deep.
func formatTree(p xProp, levels int) string {
	var b strings.Builder
	n := max(p.NumChildren, len(p.Children))
	if isContainer(p) {
		fmt.Fprintf(&b, "%s (%s) %d children", propName(p), typeLabel(p), n)
		pages := 0
		if p.PageSize > 0 && n > 0 {
			pages = (n + p.PageSize - 1) / p.PageSize
		}
		if pages > 1 {
			fmt.Fprintf(&b, ", page %d of %d (%d per page)", p.Page, pages, p.PageSize)
		}
		b.WriteString("\n")
		if len(p.Children) == 0 {
			if pages > 0 && p.Page >= pages {
				b.WriteString("(no children on this page)\n")
			}
		} else if levels > 0 {
			for _, c := range p.Children {
				writeChild(&b, c, 1, levels-1)
			}
		}
		if pages > 1 && p.Page+1 < pages {
			fmt.Fprintf(&b, "(more: page=%d)\n", p.Page+1)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	fmt.Fprintf(&b, "%s (%s%s) = %s", propName(p), typeLabel(p), facetSuffix(p), scalarValue(p))
	if p.Type == "string" {
		if shown := len(decodeVal(p)); p.Size > shown {
			fmt.Fprintf(&b, " (%d bytes, showing %d; use maxData=0 for all)", p.Size, shown)
		}
	}
	return b.String()
}

// writeChild writes one child line and its descendants.
func writeChild(b *strings.Builder, p xProp, indent, levels int) {
	prefix := strings.Repeat("  ", indent)
	if isContainer(p) {
		n := max(p.NumChildren, len(p.Children))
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
		if shown := len(decodeVal(p)); p.Size > shown {
			line += fmt.Sprintf(" (%d bytes, showing %d; use maxData=0 for all)", p.Size, shown)
		}
	}
	b.WriteString(line + "\n")
}
