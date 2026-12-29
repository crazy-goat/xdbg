package main

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// allTools returns the registry with every optional container tool enabled.
func allTools() []mcpTool {
	s := newSession("/l", "/d")
	s.statusCmd = "status"
	s.enableCmd = "enable"
	s.disableCmd = "disable"
	return newMCP(s).tools
}

func readDoc(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestToolsDocumentedInREADME(t *testing.T) {
	readme := readDoc(t, "README.md")
	for _, tool := range allTools() {
		pattern := regexp.MustCompile("(?m)^### .*\\x60xdbg_" + regexp.QuoteMeta(tool.Name) + "\\(")
		if !pattern.Match(readme) {
			t.Errorf("README.md has no heading for tool %q", tool.Name)
		}
	}
}

func TestToolsDocumentedInSkill(t *testing.T) {
	skill := string(readDoc(t, "skills/xdbg/SKILL.md"))
	start := strings.Index(skill, "## Conversation Patterns")
	if start < 0 {
		t.Fatal("SKILL.md has no Conversation Patterns section")
	}
	conversation := skill[start:]
	if next := strings.Index(conversation[1:], "\n## "); next >= 0 {
		conversation = conversation[:next+1]
	}
	conversationTools := map[string]bool{
		"breakpoint_remove": true,
		"breakpoint_clear":  true,
		"step_out":          true,
		"pause":             true,
		"property_set":      true,
	}
	for _, tool := range allTools() {
		search := skill
		if conversationTools[tool.Name] {
			search = conversation
		}
		pattern := regexp.MustCompile("(?m)(^|[^A-Za-z0-9_])(xdbg_)?" + regexp.QuoteMeta(tool.Name) + "([^A-Za-z0-9_]|$)")
		if !pattern.MatchString(search) {
			t.Errorf("SKILL.md does not document tool %q in its required section", tool.Name)
		}
	}
}

func TestREADMEHasNoUnknownTools(t *testing.T) {
	readme := readDoc(t, "README.md")
	known := make(map[string]bool)
	for _, tool := range allTools() {
		known[tool.Name] = true
	}
	for _, match := range regexp.MustCompile(`xdbg_([a-z_]+)\(`).FindAllSubmatch(readme, -1) {
		name := string(match[1])
		if !known[name] {
			t.Errorf("README.md documents xdbg_%s, but the server has no such tool", name)
		}
	}
}

// docParam is one parameter of a README tool heading, for example `int? line`.
type docParam struct {
	typ, name string
	optional  bool
}

var (
	docHeading = regexp.MustCompile("\x60xdbg_([a-z_]+)\\(([^)]*)\\)\x60")
	docParamRe = regexp.MustCompile(`^(map<[a-z]+, ?[a-z]+>|[a-z]+)(\?)? +([A-Za-z_]+)$`)
	// The forms that the README must use in the text of a tool section:
	// "`name` is `a`, `b`, or `c`", "`name` defaults to `x`", "`name` ... (at least 1)",
	// "`name` ... (at most 5)", "`name` ... (at least 0, at most 5)".
	docEnum      = regexp.MustCompile("\x60([A-Za-z_]+)\x60 is (\x60[^\x60]+\x60(?:,? (?:or )?\x60[^\x60]+\x60)+)")
	docDefault   = regexp.MustCompile("\x60([A-Za-z_]+)\x60 defaults to \x60?([^\\s\x60,;.)]+)")
	docMinimum   = regexp.MustCompile("\x60([A-Za-z_]+)\x60[^\x60.]*\\(at least (\\d+)[,)]")
	docMaximum   = regexp.MustCompile("\x60([A-Za-z_]+)\x60[^\x60.]*\\((?:at least \\d+, )?at most (\\d+)\\)")
	docBackticks = regexp.MustCompile("\x60([^\x60]+)\x60")
)

// splitParams splits a signature at the commas outside <>.
func splitParams(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '<':
			depth++
		case '>':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if last := strings.TrimSpace(s[start:]); last != "" {
		out = append(out, last)
	}
	return out
}

// schemaType writes the type of a schema property as the README signatures do.
func schemaType(property map[string]any) string {
	typ, _ := property["type"].(string)
	switch typ {
	case "integer":
		return "int"
	case "boolean":
		return "bool"
	case "object":
		if values, ok := property["additionalProperties"].(map[string]any); ok {
			return "map<string," + schemaType(values) + ">"
		}
	}
	return typ
}

// readmeSections returns the signatures and the text (on one line) of each tool.
func readmeSections(readme string) (params map[string][]docParam, text map[string]string, problems []string) {
	params = make(map[string][]docParam)
	text = make(map[string]string)
	var current []string // tools of the current section
	for _, line := range strings.Split(readme, "\n") {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			current = nil
		}
		if !strings.HasPrefix(line, "### ") {
			for _, name := range current {
				text[name] += " " + strings.TrimSpace(line)
			}
			continue
		}
		for _, match := range docHeading.FindAllStringSubmatch(line, -1) {
			name := match[1]
			if _, exists := params[name]; exists {
				problems = append(problems, fmt.Sprintf("README.md has duplicate tool heading for %q", name))
			}
			current = append(current, name)
			params[name] = nil
			for _, raw := range splitParams(match[2]) {
				m := docParamRe.FindStringSubmatch(raw)
				if m == nil {
					problems = append(problems, fmt.Sprintf("%s: cannot parse README parameter %q", name, raw))
					continue
				}
				params[name] = append(params[name], docParam{typ: strings.ReplaceAll(m[1], " ", ""), name: m[3], optional: m[2] != ""})
			}
		}
	}
	return params, text, problems
}

// statements collects what a section says about each parameter.
func statements(re *regexp.Regexp, section string) map[string][]string {
	out := make(map[string][]string)
	for _, m := range re.FindAllStringSubmatch(section, -1) {
		out[m[1]] = append(out[m[1]], m[2])
	}
	return out
}

// failFunc records one problem of a tool.
type failFunc func(format string, args ...any)

// checkSignature compares the names, types and optional marks of a heading with
// the input schema.
func checkSignature(documented []docParam, schema, properties map[string]any, fail failFunc) {
	required, ok := schema["required"].([]string)
	if !ok && schema["required"] != nil {
		fail("schema required is not a string list: %#v", schema["required"])
	}
	seen := make(map[string]bool, len(documented))
	for _, p := range documented {
		if seen[p.name] {
			fail("README.md repeats parameter %q", p.name)
		}
		seen[p.name] = true
		property, ok := properties[p.name].(map[string]any)
		if !ok {
			fail("README.md parameter %q is not in the input schema", p.name)
			continue
		}
		if want := schemaType(property); p.typ != want {
			fail("parameter %q: README type %q, schema type %q", p.name, p.typ, want)
		}
		if want := !slices.Contains(required, p.name); p.optional != want {
			fail("parameter %q: README optional=%t, schema optional=%t", p.name, p.optional, want)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		if !seen[name] {
			fail("schema parameter %q is not in the README.md heading", name)
		}
	}
}

// checkValues compares the enum values, defaults, minimums and maximums that a
// section states with the input schema.
func checkValues(section string, properties map[string]any, fail failFunc) {
	enums := statements(docEnum, section)
	defaults := statements(docDefault, section)
	minimums := statements(docMinimum, section)
	maximums := statements(docMaximum, section)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		property, _ := properties[name].(map[string]any)
		description, _ := property["description"].(string)
		if strings.TrimSpace(description) == "" {
			fail("parameter %q has no schema description", name)
		}
		checkEnum(name, property["enum"], enums[name], fail)
		checkStated(name, "default", schemaValue(property, "default"), defaults[name], fail)
		checkStated(name, "minimum", schemaValue(property, "minimum"), minimums[name], fail)
		checkStated(name, "maximum", schemaValue(property, "maximum"), maximums[name], fail)
	}
}

// schemaValue writes the value of a schema key; "" means that the key is absent.
func schemaValue(property map[string]any, key string) string {
	if v, ok := property[key]; ok {
		return fmt.Sprint(v)
	}
	return ""
}

func checkEnum(name string, schema any, lists []string, fail failFunc) {
	enum, ok := schema.([]string)
	if !ok && schema != nil {
		fail("parameter %q: schema enum is not a string list: %#v", name, schema)
		return
	}
	if len(enum) > 0 && len(lists) == 0 {
		fail("parameter %q: README has no enum values, schema enum %q", name, enum)
	}
	for _, list := range lists {
		var values []string
		for _, m := range docBackticks.FindAllStringSubmatch(list, -1) {
			values = append(values, m[1])
		}
		if !slices.Equal(slices.Sorted(slices.Values(values)), slices.Sorted(slices.Values(enum))) {
			fail("parameter %q: README enum %q, schema enum %q", name, values, enum)
		}
	}
}

// checkStated compares a default or a limit; "" means that the schema has none.
func checkStated(name, what, want string, stated []string, fail failFunc) {
	if want != "" && len(stated) == 0 {
		fail("parameter %q: README has no %s, schema %s %q", name, what, what, want)
	}
	for _, got := range stated {
		if got != want {
			fail("parameter %q: README %s %q, schema %s %q", name, what, got, what, want)
		}
	}
}

// sharedSessionText returns the section that states, once for all session
// tools, what the `session` argument is.
func sharedSessionText(readme string) string {
	_, section, _ := strings.Cut(readme, "\n## Multiple sessions\n")
	section, _, _ = strings.Cut(section, "\n##")
	return " " + strings.ReplaceAll(section, "\n", " ")
}

// checkToolDocs compares the README tool sections with the input schemas.
func checkToolDocs(readme string, tools []mcpTool) []string {
	docParams, docText, problems := readmeSections(readme)
	for _, tool := range tools {
		fail := func(format string, args ...any) {
			problems = append(problems, tool.Name+": "+fmt.Sprintf(format, args...))
		}
		properties, ok := tool.InputSchema["properties"].(map[string]any)
		if !ok {
			fail("input schema has no properties object")
			continue
		}
		documented, exists := docParams[tool.Name]
		if !exists {
			fail("README.md has no tool heading")
			continue
		}
		checkSignature(documented, tool.InputSchema, properties, fail)
		section := docText[tool.Name]
		if sessionTools[tool.Name] {
			section += sharedSessionText(readme)
		}
		checkValues(section, properties, fail)
	}
	return problems
}

func TestREADMEToolParamsMatchSchema(t *testing.T) {
	for _, problem := range checkToolDocs(string(readDoc(t, "README.md")), allTools()) {
		t.Error(problem)
	}
}

func TestCheckToolDocs(t *testing.T) {
	newTools := func() []mcpTool {
		return []mcpTool{{Name: "demo", InputSchema: obj(map[string]any{
			"file":    prop("string", "path"),
			"count":   map[string]any{"type": "integer", "minimum": 1, "maximum": 9, "description": "count"},
			"mode":    map[string]any{"type": "string", "enum": []string{"a", "b"}, "default": "a", "description": "mode"},
			"headers": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "headers"},
			"locals":  map[string]any{"type": "boolean", "default": false, "description": "locals"},
		}, "file")}}
	}
	const good = "### \x60xdbg_demo(string file, int? count, string? mode, map<string,string>? headers, bool? locals)\x60\n" +
		"\x60count\x60 is a count (at least 1, at most 9). \x60mode\x60 is \x60a\x60 or\n\x60b\x60. \x60mode\x60 defaults to \x60a\x60.\n" +
		"\x60locals\x60 defaults to \x60false\x60.\n"

	for _, tc := range []struct {
		name, old, new, want string
		schema               func(map[string]any) // changes the input schema
	}{
		{name: "good"},
		{"type", "int? count", "string? count", `demo: parameter "count": README type "string", schema type "int"`, nil},
		{"map type", "map<string,string>?", "map<string,int>?", `README type "map<string,int>", schema type "map<string,string>"`, nil},
		{"required written as optional", "string file", "string? file", `parameter "file": README optional=true, schema optional=false`, nil},
		{"optional written as required", "bool? locals", "bool locals", `parameter "locals": README optional=false, schema optional=true`, nil},
		{"unknown parameter", "string file,", "string file, int other,", `parameter "other" is not in the input schema`, nil},
		{"missing parameter", ", bool? locals", "", `schema parameter "locals" is not in the README.md heading`, nil},
		{"no type", "string file", "file", `cannot parse README parameter "file"`, nil},
		{"enum value", "or\n\x60b\x60", "or\n\x60c\x60", `README enum ["a" "c"], schema enum ["a" "b"]`, nil},
		{"no enum", "\x60mode\x60 is", "mode is", `README has no enum values`, nil},
		{"default", "to \x60false\x60", "to \x60true\x60", `README default "true", schema default "false"`, nil},
		{"no default", "\x60locals\x60 defaults", "locals defaults", `README has no default, schema default "false"`, nil},
		{"maximum", "at most 9", "at most 8", `README maximum "8", schema maximum "9"`, nil},
		{"no maximum", ", at most 9", "", `README has no maximum, schema maximum "9"`, nil},
		{"minimum", "at least 1", "at least 0", `README minimum "0", schema minimum "1"`, nil},
		{"no minimum", "at least 1, ", "", `README has no minimum, schema minimum "1"`, nil},
		{"text of another section", "\x60locals\x60 defaults", "\n## Other\n\x60locals\x60 defaults", `README has no default`, nil},
		{"no heading", "xdbg_demo", "xdbg_other", "README.md has no tool heading", nil},
		{"enum of another type", "\x60mode\x60 is", "mode is", `parameter "mode": schema enum is not a string list`, func(schema map[string]any) {
			schema["properties"].(map[string]any)["mode"].(map[string]any)["enum"] = []any{"a", "b"}
		}},
		{"required of another type", "", "", `schema required is not a string list`, func(schema map[string]any) {
			schema["required"] = []any{"file"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(good, tc.old) {
				t.Fatalf("the good README has no %q", tc.old)
			}
			tools := newTools()
			if tc.schema != nil {
				tc.schema(tools[0].InputSchema)
			}
			problems := checkToolDocs(strings.Replace(good, tc.old, tc.new, 1), tools)
			if tc.want == "" {
				if len(problems) != 0 {
					t.Errorf("unexpected problems: %q", problems)
				}
				return
			}
			if !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Errorf("problems %q, want %q", problems, tc.want)
			}
		})
	}
}
