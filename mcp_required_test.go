package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// argValue returns a value the schema accepts for a property, so a test can send every other
// required argument and leave out only the one it checks.
func argValue(prop map[string]any) any {
	typ, _ := prop["type"].(string)
	switch typ {
	case "integer":
		return 1
	case "boolean":
		return true
	case "object":
		return map[string]any{}
	case "array":
		return []any{}
	}
	return "x"
}

// Every tool that lists a required argument must refuse a call that leaves it out and name it,
// and a null must count as leaving it out.
func TestCallRefusesAMissingRequiredArgument(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	checked := 0
	for _, tool := range m.tools {
		required, ok := tool.InputSchema["required"].([]string)
		if !ok || len(required) == 0 {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		for _, name := range required {
			// sessionArg checks session and has its own text ("session is required").
			if name == "session" {
				continue
			}
			args := map[string]any{}
			for _, other := range required {
				if other == name {
					continue
				}
				p, _ := props[other].(map[string]any)
				args[other] = argValue(p)
			}
			want := fmt.Sprintf("%s: %s required", tool.Name, name)
			if _, err := m.call(context.Background(), tool.Name, args); err == nil || err.Error() != want {
				t.Errorf("%s without %q: err = %v", tool.Name, name, err)
			}
			args[name] = nil
			if _, err := m.call(context.Background(), tool.Name, args); err == nil || err.Error() != want {
				t.Errorf("%s with a null %q: err = %v", tool.Name, name, err)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no tool has a required argument, so the check is not exercised")
	}
}

// An empty string the client sends is a value, not a missing argument: the tool keeps its own text.
func TestCallKeepsItsOwnTextForAnEmptyRequiredValue(t *testing.T) {
	m := newMCP(newSession("/l", "/d"))
	_, err := m.call(context.Background(), "run_command", map[string]any{"command": ""})
	if err == nil || err.Error() != "command required" {
		t.Fatalf("err = %v, want the tool's own text for an empty command", err)
	}
	// property_set accepts an empty value: the call goes on to the session check.
	_, err = m.call(context.Background(), "property_set", map[string]any{"name": "$x", "value": ""})
	if err == nil || strings.Contains(err.Error(), "required") {
		t.Fatalf("err = %v, want the error for a missing session", err)
	}
}
