package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuldowney/cc-search/internal/output"
)

func scopeFixture(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	write := func(file, session, cwd string, rows []string) {
		t.Helper()
		body := fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z"}`+"\n", session, cwd)
		body += strings.Join(rows, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	message := func(id, timestamp, content string) string {
		return fmt.Sprintf(`{"type":"message","id":%q,"timestamp":%q,"message":{"role":"assistant","content":%q}}`, id, timestamp, content)
	}
	write("a.jsonl", "session-a", "/work/a", []string{
		message("a0", "2026-01-01T00:00:00Z", "scope needle earliest"),
		message("a1", "2026-01-01T00:00:01Z", "scope needle start"),
		message("a2", "2026-01-01T00:00:02Z", "scope needle middle"),
		message("a3", "2026-01-01T00:00:03Z", "scope needle end"),
		message("a4", "2026-01-01T00:00:04Z", "scope needle latest"),
	})
	write("b.jsonl", "session-b", "/work/b", []string{
		message("b0", "2026-01-01T00:00:01Z", "scope needle unrelated session"),
	})
	write("epoch.jsonl", "session-epoch", "/work/epoch", []string{
		message("epoch-zero", "1970-01-01T00:00:00Z", "epochneedle at unix zero"),
	})
	commands := fmt.Sprintf(`{"type":"message","id":"call","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tool-1","name":"bash","arguments":{"command":"scope commandneedle"}}]}}`)
	result := `{"type":"message","id":"result","timestamp":"2026-01-01T00:00:04Z","message":{"role":"toolResult","toolCallId":"tool-1","toolName":"bash","content":[{"type":"text","text":"paired outputneedle"}]}}`
	write("c.jsonl", "session-c", "/work/c", []string{commands, result})
	return Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}
}

func TestAbsoluteScopeBoundariesAndExclusionsBeforeWindows(t *testing.T) {
	cfg := scopeFixture(t)
	got, stderr, code := run(t, cfg, "search", "needle", "--include-current", "--session", "session-a",
		"--since", "2026-01-01T02:00:00+02:00", "--until", "2026-01-01T00:00:04Z",
		"--exclude-id", "session-a:a3", "--window-messages", "1", "--limit", "1")
	if code != 0 || got.Total != 1 || got.Results[0].ID != "session-a:a2" {
		t.Fatalf("timezone/inclusive-exclusive scope must apply exclusions before window and limit: code=%d stderr=%s result=%+v", code, stderr, got)
	}

	got, stderr, code = run(t, cfg, "search", "needle", "--include-current", "--exclude-range", "session-a:a1,session-a:a2", "--limit", "20")
	if code != 0 {
		t.Fatalf("range scope: code=%d stderr=%s", code, stderr)
	}
	ids := map[string]bool{}
	for _, result := range got.Results {
		ids[result.ID] = true
	}
	if ids["session-a:a1"] || ids["session-a:a2"] || !ids["session-a:a0"] || !ids["session-a:a3"] || !ids["session-b:b0"] {
		t.Fatalf("inclusive range should exclude only its source/session window and retain unrelated rows: %+v", got.Results)
	}
}

func TestScopeBeforePerSessionCapsAndLimits(t *testing.T) {
	cfg := scopeFixture(t)
	got, stderr, code := run(t, cfg, "search", "needle", "--include-current", "--exclude-id", "session-a:a4", "--per-session", "1", "--limit", "2")
	if code != 0 || got.Total != 2 {
		t.Fatalf("scoped per-session search: code=%d stderr=%s %+v", code, stderr, got)
	}
	seenA, seenB := false, false
	for _, result := range got.Results {
		seenA = seenA || result.ID == "session-a:a3"
		seenB = seenB || result.ID == "session-b:b0"
	}
	if !seenA || !seenB {
		t.Fatalf("exclusion must apply before per-session cap and total limit: %+v", got.Results)
	}
}

func TestScopeEpochZeroAndHoursIntersect(t *testing.T) {
	cfg := scopeFixture(t)
	epoch, stderr, code := run(t, cfg, "search", "epochneedle", "--include-current", "--session", "session-epoch",
		"--since", "1970-01-01T00:00:00Z", "--until", "1970-01-01T00:00:01Z")
	if code != 0 || epoch.Total != 1 || epoch.Results[0].ID != "session-epoch:epoch-zero" {
		t.Fatalf("epoch-zero boundary: code=%d stderr=%s %+v", code, stderr, epoch)
	}
	intersection, stderr, code := run(t, cfg, "last", "--session", "session-a", "--limit", "0", "--hours", "1", "--since", "2026-01-01T00:00:00Z")
	if code != 0 || intersection.Total != 0 {
		t.Fatalf("--hours must intersect absolute since: code=%d stderr=%s %+v", code, stderr, intersection)
	}
}

func TestScopeRejectsReversedAndCrossSourceRanges(t *testing.T) {
	cfg := scopeFixture(t)
	for _, selector := range []string{"session-a:a3,session-a:a1", "session-a:a1,session-b:b0"} {
		t.Run(selector, func(t *testing.T) {
			var stdout, stderr strings.Builder
			code := Run([]string{"search", "needle", "--include-current", "--exclude-range", selector}, cfg, &stdout, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), "invalid query scope") {
				t.Fatalf("invalid range should be a usage error: code=%d stderr=%s", code, stderr.String())
			}
		})
	}
}

func TestScopeSelectorCapIsExplicitUsageError(t *testing.T) {
	args := []string{"search", "needle"}
	for i := 0; i < 129; i++ {
		args = append(args, "--exclude-id", "full-id")
	}
	path := filepath.Join(t.TempDir(), "must-not-open.db")
	var stdout, stderr strings.Builder
	if code := Run(args, Config{IndexPath: path, TranscriptDirs: []string{t.TempDir()}}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "at most 128") {
		t.Fatalf("selector overflow must be explicit usage error: code=%d stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("selector overflow opened index: %v", err)
	}
}

func TestScopeLastContextAndCommandPairing(t *testing.T) {
	cfg := scopeFixture(t)
	last, stderr, code := run(t, cfg, "last", "--session", "session-a", "--limit", "0",
		"--since", "2026-01-01T00:00:01Z", "--until", "2026-01-01T00:00:04Z", "--exclude-id", "session-a:a2")
	if code != 0 || last.Total != 2 || last.Results[0].ID != "session-a:a3" || last.Results[1].ID != "session-a:a1" {
		t.Fatalf("last scope did not honor half-open dates and exclusions: code=%d stderr=%s result=%+v", code, stderr, last)
	}

	context, stderr, code := run(t, cfg, "context", "needle", "--session", "session-a", "--include-current",
		"--since", "2026-01-01T00:00:02Z", "--until", "2026-01-01T00:00:04Z",
		"--exclude-id", "session-a:a2", "--before", "3", "--after", "3", "--hits", "1")
	if code != 0 {
		t.Fatalf("context scope: code=%d stderr=%s", code, stderr)
	}
	for _, result := range context.Results {
		if result.ID == "session-a:a0" || result.ID == "session-a:a1" || result.ID == "session-a:a2" || result.ID == "session-a:a4" {
			t.Fatalf("context expansion leaked a scoped-out neighbor: %+v", result)
		}
	}

	commands, stderr, code := runCommandsOutput(t, cfg, "commands", "commandneedle", "--session", "session-c",
		"--since", "2026-01-01T00:00:03Z", "--until", "2026-01-01T00:00:04Z", "--full")
	if code != 0 || len(commands) != 1 || commands[0].MessageID != "session-c:call" || !strings.Contains(commands[0].Output, "paired outputneedle") {
		t.Fatalf("command invocation scope must preserve its exact paired output: code=%d stderr=%s commands=%+v", code, stderr, commands)
	}
	commands, stderr, code = runCommandsOutput(t, cfg, "commands", "commandneedle", "--session", "session-c", "--exclude-id", "session-c:call")
	if code != 0 || len(commands) != 0 {
		t.Fatalf("explicitly seen command invocation was not excluded: code=%d stderr=%s commands=%+v", code, stderr, commands)
	}
}

func TestScopeInvalidInputsFailBeforeIndexOpen(t *testing.T) {
	for _, args := range [][]string{
		{"search", "needle", "--since", "2026-01-01T00:00:00", "--include-current"},
		{"search", "needle", "--since", "2026-01-01T00:00:02Z", "--until", "2026-01-01T00:00:02Z"},
		{"last", "--since", "2026-01-01T00:00:03Z", "--until", "2026-01-01T00:00:02Z"},
		{"context", "needle", "--exclude-range", "a1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "must-not-open.db")
			var stdout, stderr strings.Builder
			if code := Run(args, Config{IndexPath: path, TranscriptDirs: []string{t.TempDir()}}, &stdout, &stderr); code != 2 {
				t.Fatalf("invalid scope code=%d stderr=%s", code, stderr.String())
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("invalid scope opened index: %v", err)
			}
		})
	}
}

func TestScopeExplainIsOptInAndActionable(t *testing.T) {
	cfg := scopeFixture(t)
	plain, stderr, code := run(t, cfg, "search", "needle", "--include-current", "--limit", "1")
	if code != 0 || plain.Total != 1 {
		t.Fatalf("ordinary search: code=%d stderr=%s %+v", code, stderr, plain)
	}
	var ordinary map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mustJSON(t, plain)), &ordinary); err != nil {
		t.Fatal(err)
	}
	if _, ok := ordinary["explain"]; ok {
		t.Fatalf("explain appeared without opt-in: %s", mustJSON(t, plain))
	}
	var out, errout strings.Builder
	if code := Run([]string{"search", "needle", "--include-current", "--since", "2026-01-01T00:00:01Z", "--exclude-id", "session-a:a0", "--window-messages", "3", "--explain"}, cfg, &out, &errout); code != 0 {
		t.Fatalf("explained search code=%d stderr=%s", code, errout.String())
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(out.String()), &response); err != nil {
		t.Fatal(err)
	}
	explain, ok := response["explain"].(map[string]any)
	if !ok || explain["query"] != "needle" || explain["mode"] != "literal" || explain["effectiveMode"] != "AND" {
		t.Fatalf("explanation missing query/mode diagnostics: %s", out.String())
	}
	if _, ok := explain["since"]; !ok || explain["windowMessages"] != float64(3) {
		t.Fatalf("explanation missing effective time/window settings: %s", out.String())
	}
	var relaxedOut, relaxedErr strings.Builder
	if code := Run([]string{"search", "missing needle", "--include-current", "--explain"}, cfg, &relaxedOut, &relaxedErr); code != 0 {
		t.Fatalf("relaxed explanation code=%d stderr=%s", code, relaxedErr.String())
	}
	var relaxedResponse struct {
		Relaxed bool `json:"relaxed"`
		Explain struct {
			Mode          string `json:"mode"`
			EffectiveMode string `json:"effectiveMode"`
			Relaxed       bool   `json:"relaxed"`
		} `json:"explain"`
	}
	if err := json.Unmarshal([]byte(relaxedOut.String()), &relaxedResponse); err != nil {
		t.Fatal(err)
	}
	if !relaxedResponse.Relaxed || relaxedResponse.Explain.Mode != "literal" || relaxedResponse.Explain.EffectiveMode != "OR" || !relaxedResponse.Explain.Relaxed {
		t.Fatalf("relaxation diagnostics mismatch: %s", relaxedOut.String())
	}
	if len(response) == 0 {
		t.Fatal("empty response")
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func runCommandsOutput(t *testing.T, cfg Config, args ...string) ([]output.Command, string, int) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := Run(args, cfg, &stdout, &stderr)
	var response output.CommandsResponse
	if stdout.Len() > 0 {
		if err := json.Unmarshal([]byte(stdout.String()), &response); err != nil {
			t.Fatalf("stdout is not commands JSON: %v: %s", err, stdout.String())
		}
	}
	return response.Commands, stderr.String(), code
}
