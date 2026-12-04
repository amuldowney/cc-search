package output

import (
	"bytes"
	"strings"
	"testing"
)

func TestTextIncludesExplanationOnlyWhenPresent(t *testing.T) {
	var ordinary bytes.Buffer
	if err := WriteText(&ordinary, Response{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ordinary.String(), "Scope:") {
		t.Fatalf("ordinary text unexpectedly includes explanation: %q", ordinary.String())
	}
	var explained bytes.Buffer
	if err := WriteText(&explained, Response{Explain: &SearchExplanation{
		Query: "needle", Mode: "literal", EffectiveMode: "OR", SourceCWD: "/work",
		Since: "2026-01-01T00:00:00Z", ExcludedIDs: []string{"full-id"}, WindowMessages: 4,
	}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Scope: literal query, effective OR", "Original query: needle", "Source CWD: /work", "Since (inclusive): 2026-01-01T00:00:00Z", "Excluded IDs: full-id", "messages=4"} {
		if !strings.Contains(explained.String(), want) {
			t.Fatalf("text explanation missing %q: %q", want, explained.String())
		}
	}
}

func TestTextEscapesC1ControlsInArgumentsAndDiagnostics(t *testing.T) {
	for _, value := range []any{
		CommandsResponse{Commands: []Command{{Arguments: map[string]any{"command": "\u009b2Jmalicious"}}}},
		InfoResponse{CurrentSession: "\u009b2Jmalicious"},
	} {
		var out bytes.Buffer
		if err := WriteText(&out, value); err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(out.String(), '\u009b') {
			t.Fatalf("raw terminal control escaped sanitization: %q", out.String())
		}
	}
}
