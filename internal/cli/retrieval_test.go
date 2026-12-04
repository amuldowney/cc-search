package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amuldowney/cc-search/internal/output"
)

func retrievalFixture(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	for _, s := range []string{"a", "b"} {
		ts := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
		body := fmt.Sprintf(`{"type":"session","id":"session-%s","cwd":"/work/%s","timestamp":%q}
{"type":"message","id":"message-long-id","timestamp":%q,"message":{"role":"user","content":"deployment decision: preserve snapshots"}}
{"type":"message","id":"call","timestamp":%q,"message":{"role":"assistant","content":[{"type":"toolCall","id":"tool-1","name":"bash","arguments":{"command":"deploy production"}},{"type":"toolCall","id":"tool-2","name":"bash","arguments":{"command":"echo unrelated"}}]}}
{"type":"message","id":"result","timestamp":%q,"message":{"role":"toolResult","toolCallId":"tool-1","toolName":"bash","content":[{"type":"text","text":"successmarker"}]}}
`, s, s, ts, ts, ts, ts)
		if err := os.WriteFile(filepath.Join(root, s+".jsonl"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}
}

func TestRetrievalAliasesAndProjectFilters(t *testing.T) {
	cfg := retrievalFixture(t)
	for _, args := range [][]string{
		{"last", "--limit", "1", "--cwd", "/work/a", "--hours", "2"},
		{"search", "deployment", "--hours", "2", "--cwd", "/work/a"},
		{"context", "deployment", "--hours", "2", "--cwd", "/work/a", "--before", "0", "--after", "0"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			got, stderr, code := run(t, cfg, args...)
			if code != 0 || got.Total != 1 || got.Results[0].SessionID != "session-a" {
				t.Fatalf("code=%d stderr=%s result=%+v", code, stderr, got)
			}
		})
	}
	for _, args := range [][]string{{"search", "deployment", "--cwd", "/work"}, {"last", "--cwd", "/work"}} {
		got, stderr, code := run(t, cfg, args...)
		if code != 0 || got.Total != 0 {
			t.Fatalf("cwd must be exact: %v code=%d stderr=%s result=%+v", args, code, stderr, got)
		}
	}
}

func TestRetrievalTextKeepsFullIDAndJSONDefault(t *testing.T) {
	cfg := retrievalFixture(t)
	var out, errout bytes.Buffer
	args := []string{"search", "deployment", "--cwd", "/work/a", "--format", "text"}
	if code := Run(args, cfg, &out, &errout); code != 0 {
		t.Fatalf("%d: %s", code, errout.String())
	}
	for _, want := range []string{"session-a:message-long-id", "preserve snapshots"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q: %s", want, out.String())
		}
	}
	if json.Valid(out.Bytes()) {
		t.Fatal("text output is JSON")
	}
	got, stderr, code := run(t, cfg, "search", "deployment", "--format", "json")
	if code != 0 || got.Total != 2 {
		t.Fatalf("json: %d %s %+v", code, stderr, got)
	}
}

func TestRetrievalCommandModesAndCurrentSession(t *testing.T) {
	cfg := retrievalFixture(t)
	t.Setenv("PI_SESSION_ID", "session-a")
	tests := []struct {
		args []string
		want int
	}{
		{[]string{"commands", "deploy", "--match", "arguments"}, 1},
		{[]string{"commands", "deploy", "--match", "arguments", "--include-current"}, 2},
		{[]string{"commands", "deploy", "--match", "arguments", "--session", "session-a"}, 1},
		{[]string{"commands", "successmarker", "--match", "output", "--cwd", "/work/b", "--hours", "2"}, 1},
		{[]string{"commands", "successmarker", "--match", "arguments"}, 0},
	}
	for _, tc := range tests {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, errout bytes.Buffer
			if code := Run(tc.args, cfg, &out, &errout); code != 0 {
				t.Fatalf("%d: %s", code, errout.String())
			}
			var got output.CommandsResponse
			decodeValue(t, &out, &got)
			if got.Total != tc.want {
				t.Fatalf("got %+v want %d", got, tc.want)
			}
			for _, c := range got.Commands {
				if strings.Contains(fmt.Sprint(c.Arguments), "unrelated") {
					t.Fatalf("sibling leaked: %+v", c)
				}
			}
		})
	}
}

func TestRetrievalRejectsInvalidFlagsBeforeOpeningIndex(t *testing.T) {
	for _, args := range [][]string{
		{"last", "2", "--limit", "3"}, {"last", "--limit", "-1"},
		{"search", "deploy", "--hours", "1", "--window-hours", "2"},
		{"search", "deploy", "--per-session", "-1"}, {"search", "deploy", "--limit", "-1"},
		{"context", "deploy", "--window-messages", "-1"}, {"commands", "deploy", "--match", "bogus"},
		{"last", "--format", "bogus"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "must-not-open.db")
			var out, errout bytes.Buffer
			if code := Run(args, Config{IndexPath: path, TranscriptDirs: []string{t.TempDir()}}, &out, &errout); code != 2 {
				t.Fatalf("code=%d stderr=%s", code, errout.String())
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("invalid flags opened index: %v", err)
			}
		})
	}
}

func TestLastExplicitZeroLimitIsUnlimited(t *testing.T) {
	msgs := make([]msg, 12)
	for i := range msgs {
		msgs[i] = msg{"user", "deploy", i}
	}
	cfg := fixture(t, msgs)
	got, stderr, code := run(t, cfg, "last", "--limit", "0")
	if code != 0 || got.Total != 12 {
		t.Fatalf("code=%d stderr=%s total=%d", code, stderr, got.Total)
	}
}

func TestRetrievalDiversityFlags(t *testing.T) {
	cfg := retrievalFixture(t)
	got, stderr, code := run(t, cfg, "search", "deployment", "--per-session", "1", "--reduce-noise", "--limit", "2")
	if code != 0 || got.Total != 2 || got.Results[0].SessionID == got.Results[1].SessionID {
		t.Fatalf("code=%d stderr=%s %+v", code, stderr, got)
	}
}

func writeFamilySession(t *testing.T, root, filename, sessionID, parentPath, content string) string {
	t.Helper()
	path := filepath.Join(root, filename+".jsonl")
	header := fmt.Sprintf(`{"type":"session","id":%q,"timestamp":"2026-08-25T00:00:00Z","cwd":"/work"`, sessionID)
	if parentPath != "" {
		header += fmt.Sprintf(`,"parentSession":%q,"visibility":"attached"`, parentPath)
	}
	header += "}\n"
	body := header + fmt.Sprintf(`{"type":"message","id":%q,"timestamp":"2026-08-25T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":%q}]}}`+"\n", "message-"+sessionID, content) +
		fmt.Sprintf(`{"type":"message","id":%q,"timestamp":"2026-08-25T00:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":%q,"name":"bash","arguments":{"command":"familycommand"}}]}}`+"\n", "call-"+sessionID, "tool-"+sessionID)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func familyRetrievalFixture(t *testing.T) (Config, map[string]string) {
	t.Helper()
	root := t.TempDir()
	paths := map[string]string{}
	paths["root"] = writeFamilySession(t, root, "root", "root", "", "familyneedle")
	paths["child"] = writeFamilySession(t, root, "child", "child", paths["root"], "familyneedle")
	paths["grandchild"] = writeFamilySession(t, root, "grandchild", "grandchild", paths["child"], "familyneedle")
	paths["sibling"] = writeFamilySession(t, root, "sibling", "sibling", paths["root"], "familyneedle")
	// Some recorded parentSession values use the parent ID rather than its path.
	paths["id-child"] = writeFamilySession(t, root, "id-child", "id-child", "root", "familyneedle")
	// This child has no parentSession header. Its parent's recorded activity link
	// is still authoritative even though the activity completed.
	paths["completed"] = writeFamilySession(t, root, "completed", "completed-child", "", "familyneedle")
	rootBody, err := os.ReadFile(paths["root"])
	if err != nil {
		t.Fatal(err)
	}
	rootBody = append(rootBody, []byte(fmt.Sprintf(
		`{"type":"custom","customType":"pi:activity-linked","id":"link-completed","timestamp":"2026-08-25T00:00:03Z","data":{"activityId":"completed-activity","sessionFile":%q}}`+"\n"+
			`{"type":"custom","customType":"pi:activity-terminal","id":"terminal-completed","timestamp":"2026-08-25T00:01:00Z","data":{"activityId":"completed-activity","status":"completed","resultSummary":"finished"}}`+"\n", paths["completed"]))...)
	if err := os.WriteFile(paths["root"], rootBody, 0o600); err != nil {
		t.Fatal(err)
	}
	paths["foreign"] = writeFamilySession(t, root, "foreign", "foreign-root", "", "unrelated")
	foreignBody, err := os.ReadFile(paths["foreign"])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths["foreign"], []byte(strings.ReplaceAll(string(foreignBody), "familycommand", "unrelatedcommand")), 0o600); err != nil {
		t.Fatal(err)
	}
	paths["foreign-child"] = writeFamilySession(t, root, "foreign-child", "foreign-child", paths["foreign"], "familyneedle")
	paths["orphan"] = writeFamilySession(t, root, "orphan", "orphan-child", "", "familyneedle")
	return Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}, paths
}

func TestRetrievalExcludesRecordedSessionFamily(t *testing.T) {
	cfg, _ := familyRetrievalFixture(t)
	t.Setenv("PI_SESSION_ID", "root")

	search, stderr, code := run(t, cfg, "search", "familyneedle")
	if code != 0 || search.Total != 2 {
		t.Fatalf("default search should retain only unrelated and unlinked history: code=%d stderr=%s results=%+v", code, stderr, search.Results)
	}
	for _, result := range search.Results {
		if result.SessionID != "foreign-child" && result.SessionID != "orphan-child" {
			t.Errorf("recorded family session leaked into search: %+v", result)
		}
	}

	var context output.ContextResponse
	var stdout, errout bytes.Buffer
	if code := Run([]string{"context", "familyneedle", "--before", "0", "--after", "0"}, cfg, &stdout, &errout); code != 0 {
		t.Fatalf("context code=%d stderr=%s", code, errout.String())
	}
	decodeValue(t, &stdout, &context)
	if context.TotalHits != 2 || context.Total != 2 {
		t.Fatalf("context should exclude the connected family: %+v", context)
	}
	for _, result := range context.Results {
		if result.SessionID != "foreign-child" && result.SessionID != "orphan-child" {
			t.Errorf("recorded family session leaked into context expansion: %+v", result)
		}
	}

	stdout.Reset()
	errout.Reset()
	if code := Run([]string{"commands", "familycommand"}, cfg, &stdout, &errout); code != 0 {
		t.Fatalf("commands code=%d stderr=%s", code, errout.String())
	}
	var commands output.CommandsResponse
	decodeValue(t, &stdout, &commands)
	if commands.Total != 2 {
		t.Fatalf("commands should exclude the connected family: %+v", commands)
	}
	for _, command := range commands.Commands {
		if command.SessionID != "foreign-child" && command.SessionID != "orphan-child" {
			t.Errorf("recorded family session leaked into commands: %+v", command)
		}
	}

	stdout.Reset()
	errout.Reset()
	if code := Run([]string{"commands", "familycommand", "--include-current"}, cfg, &stdout, &errout); code != 0 {
		t.Fatalf("commands include-current code=%d stderr=%s", code, errout.String())
	}
	decodeValue(t, &stdout, &commands)
	if commands.Total != 8 {
		t.Fatalf("commands --include-current should restore the family: %+v", commands)
	}
	stdout.Reset()
	errout.Reset()
	if code := Run([]string{"commands", "familycommand", "--session", "child"}, cfg, &stdout, &errout); code != 0 {
		t.Fatalf("commands explicit session code=%d stderr=%s", code, errout.String())
	}
	decodeValue(t, &stdout, &commands)
	if commands.Total != 1 || commands.Commands[0].SessionID != "child" {
		t.Fatalf("commands explicit session should override family exclusion: %+v", commands)
	}

	stdout.Reset()
	errout.Reset()
	if code := Run([]string{"context", "familyneedle", "--include-current", "--hits", "0", "--before", "0", "--after", "0"}, cfg, &stdout, &errout); code != 0 {
		t.Fatalf("context include-current code=%d stderr=%s", code, errout.String())
	}
	decodeValue(t, &stdout, &context)
	if context.TotalHits != 8 || context.Total != 8 {
		t.Fatalf("context --include-current should restore the family: %+v", context)
	}
}

func TestFamilyExclusionPrecedesWindowsAndLimits(t *testing.T) {
	windowRoot := t.TempDir()
	rootPath := filepath.Join(windowRoot, "root.jsonl")
	windowBody := func(id, parent, timestamp string) []byte {
		header := fmt.Sprintf(`{"type":"session","id":%q,"timestamp":"2026-08-24T00:00:00Z","cwd":"/work"`, id)
		if parent != "" {
			header += fmt.Sprintf(`,"parentSession":%q,"visibility":"attached"`, parent)
		}
		return []byte(header + "}\n" + fmt.Sprintf(`{"type":"message","id":%q,"timestamp":%q,"message":{"role":"user","content":[{"type":"text","text":"familywindowneedle"}]}}`+"\n", "message-"+id, timestamp))
	}
	if err := os.WriteFile(rootPath, windowBody("root", "", "2026-08-26T00:00:01Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(windowRoot, "child.jsonl"), windowBody("child", rootPath, "2026-08-26T00:00:02Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(windowRoot, "history.jsonl"), windowBody("history", "", "2026-08-25T00:00:01Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	windowCfg := Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{windowRoot}}
	t.Setenv("PI_SESSION_ID", "root")
	got, stderr, code := run(t, windowCfg, "search", "familywindowneedle", "--window-messages", "1")
	if code != 0 || got.Total != 1 || got.Results[0].SessionID != "history" {
		t.Fatalf("search family filter must precede the message window: code=%d stderr=%s results=%+v", code, stderr, got.Results)
	}

	commandRoot := t.TempDir()
	commandRootPath := writeFamilySession(t, commandRoot, "root", "root", "", "irrelevant")
	childPath := writeFamilySession(t, commandRoot, "child", "child", commandRootPath, "irrelevant")
	writeFamilySession(t, commandRoot, "history", "history", "", "irrelevant")
	for _, path := range []string{commandRootPath, childPath} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(body), "2026-08-25T00:00:02Z", "2026-08-26T00:00:02Z")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(filepath.Join(commandRoot, "history.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commandRoot, "history.jsonl"), []byte(strings.ReplaceAll(string(body), "2026-08-25T00:00:02Z", "2026-08-24T00:00:02Z")), 0o600); err != nil {
		t.Fatal(err)
	}
	commandCfg := Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{commandRoot}}
	var stdout, errout bytes.Buffer
	if code := Run([]string{"commands", "familycommand", "--limit", "1"}, commandCfg, &stdout, &errout); code != 0 {
		t.Fatalf("commands code=%d stderr=%s", code, errout.String())
	}
	var commands output.CommandsResponse
	decodeValue(t, &stdout, &commands)
	if commands.Total != 1 || commands.Commands[0].SessionID != "history" {
		t.Fatalf("command family filter must precede the limit: %+v", commands)
	}
}

func TestRetrievalFamilyCyclesTerminate(t *testing.T) {
	root := t.TempDir()
	pathA := filepath.Join(root, "cycle-a.jsonl")
	pathB := filepath.Join(root, "cycle-b.jsonl")
	writeFamilySession(t, root, "cycle-a", "cycle-a", pathB, "familyneedle")
	writeFamilySession(t, root, "cycle-b", "cycle-b", pathA, "familyneedle")
	writeFamilySession(t, root, "history", "history", "", "familyneedle")
	cfg := Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}
	t.Setenv("PI_SESSION_ID", "cycle-a")
	got, stderr, code := run(t, cfg, "search", "familyneedle")
	if code != 0 || got.Total != 1 || got.Results[0].SessionID != "history" {
		t.Fatalf("cycle should be traversed once and excluded: code=%d stderr=%s results=%+v", code, stderr, got.Results)
	}
}

func TestRetrievalFamilyTraversalFromChildAndBypasses(t *testing.T) {
	cfg, _ := familyRetrievalFixture(t)
	t.Setenv("PI_SESSION_ID", "child")

	got, stderr, code := run(t, cfg, "search", "familyneedle")
	if code != 0 || got.Total != 2 {
		t.Fatalf("invocation from a child should exclude its ancestors, siblings, and descendants: code=%d stderr=%s results=%+v", code, stderr, got.Results)
	}
	for _, result := range got.Results {
		if result.SessionID != "foreign-child" && result.SessionID != "orphan-child" {
			t.Errorf("family session leaked from child invocation: %+v", result)
		}
	}

	included, stderr, code := run(t, cfg, "search", "familyneedle", "--include-current")
	if code != 0 || included.Total != 8 {
		t.Fatalf("include-current should bypass family exclusion: code=%d stderr=%s results=%+v", code, stderr, included.Results)
	}
	explicit, stderr, code := run(t, cfg, "search", "familyneedle", "--session", "root")
	if code != 0 || explicit.Total != 1 || explicit.Results[0].SessionID != "root" {
		t.Fatalf("explicit session should override family exclusion: code=%d stderr=%s results=%+v", code, stderr, explicit.Results)
	}
}
