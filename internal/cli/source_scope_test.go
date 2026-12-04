package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/amuldowney/cc-search/internal/output"
)

func sourceFilterFixture(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	parent := filepath.Join(root, "parent.jsonl")
	child := filepath.Join(root, "child.jsonl")
	files := map[string]string{
		"claude.jsonl": `{"uuid":"claude-message","sessionId":"claude","type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"scope needle Claude"}}` + "\n",
		"codex.jsonl":  `{"type":"session_meta","timestamp":"2026-01-01T00:00:10Z","payload":{"id":"codex","cwd":"/work"}}` + "\n" + `{"type":"response_item","timestamp":"2026-01-01T00:00:11Z","payload":{"id":"codex-message","type":"message","role":"user","content":[{"type":"input_text","text":"scope needle Codex"}]}}` + "\n",
		"parent.jsonl": fmt.Sprintf(`{"type":"session","id":"pi-parent","cwd":"/work"}
{"type":"message","id":"launch","parentId":null,"timestamp":"2026-01-01T00:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"scope needle parent"},{"type":"toolCall","id":"parent-tool","name":"bash","arguments":{"command":"needle parent"}}]}}
{"type":"custom","customType":"pi:activity-started","id":"activity-start","parentId":"launch","timestamp":"2026-01-01T00:00:06Z","data":{"activityId":"filter-activity","kind":"agent","namespace":"test","status":"running","startedAt":1767225606000}}
{"type":"custom","customType":"pi:activity-linked","id":"activity-link","parentId":"activity-start","timestamp":"2026-01-01T00:00:07Z","data":{"activityId":"filter-activity","sessionFile":%q}}
`, child),
		"child.jsonl": fmt.Sprintf(`{"type":"session","id":"pi-child","cwd":"/work","parentSession":%q,"visibility":"attached"}
{"type":"message","id":"brief","parentId":null,"timestamp":"2026-01-01T00:00:08Z","message":{"role":"user","content":"scope needle child brief"}}
{"type":"message","id":"call","parentId":"brief","timestamp":"2026-01-01T00:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"scope needle child call"},{"type":"toolCall","id":"child-tool","name":"bash","arguments":{"command":"needle child"}}]}}
`, parent),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}
}

func TestSourceAndActivityFiltersApplyBeforeLimitsAndContext(t *testing.T) {
	cfg := sourceFilterFixture(t)
	for _, args := range [][]string{
		{"search", "needle", "--platform", "claude", "--window-messages", "1", "--limit", "1", "--provenance"},
		{"last", "--platform", "claude", "--limit", "1", "--provenance"},
		{"context", "needle", "--platform", "claude", "--before", "10", "--after", "10", "--provenance"},
	} {
		got, stderr, code := run(t, cfg, args...)
		if code != 0 || got.Total != 1 || got.Results[0].SessionID != "claude" || got.Results[0].Provenance == nil || got.Results[0].Provenance.Platform != "claude" {
			t.Fatalf("args=%v code=%d %s %+v", args, code, stderr, got)
		}
	}
	for _, cmd := range []string{"search", "context"} {
		args := []string{cmd, "needle", "--platform", "pi", "--activity", "filter-activity", "--activity-role", "child", "--provenance", "--explain"}
		got, stderr, code := run(t, cfg, args...)
		if code != 0 || got.Total != 2 {
			t.Fatalf("activity %v: %d %s %+v", args, code, stderr, got)
		}
		if got.Explain == nil || got.Explain.Platform != "pi" || got.Explain.ActivityID != "filter-activity" || got.Explain.ActivityRole != "child" {
			t.Fatalf("incomplete scope explanation: %+v", got.Explain)
		}
		for _, r := range got.Results {
			if r.ActivityID != "filter-activity" || r.ActivityRole != "child" || r.SessionID != "pi-child" {
				t.Fatalf("unscoped neighbor: %+v", r)
			}
		}
	}
	var out, stderr bytes.Buffer
	code := Run([]string{"commands", "needle", "--platform", "pi", "--activity", "filter-activity", "--activity-role", "child"}, cfg, &out, &stderr)
	var got output.CommandsResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%d %s %v", code, stderr.String(), err)
	}
	if code != 0 || got.Total != 1 || got.Commands[0].SessionID != "pi-child" {
		t.Fatalf("command source scope: %d %s %+v", code, stderr.String(), got)
	}
}

func TestSourceScopesPreserveFamilyAndExplicitSeenExclusions(t *testing.T) {
	cfg := sourceFilterFixture(t)
	t.Setenv("PI_SESSION_ID", "pi-parent")
	for _, cmd := range []string{"search", "context"} {
		got, stderr, code := run(t, cfg, cmd, "needle", "--platform", "pi", "--explain")
		if code != 0 || got.Total != 0 || got.Explain == nil || got.Explain.ExcludedSessionFamilyID != "pi-parent" {
			t.Fatalf("source scope lost family boundary: %d %s %+v", code, stderr, got)
		}
		got, stderr, code = run(t, cfg, cmd, "needle", "--platform", "pi", "--session", "pi-child", "--exclude-id", "pi-child:brief")
		if code != 0 || got.Total != 1 || got.Results[0].ID != "pi-child:call" {
			t.Fatalf("explicit session bypassed seen exclusions: %d %s %+v", code, stderr, got)
		}
	}
}

func TestSourceFiltersRejectUnknownValuesBeforeOpeningIndex(t *testing.T) {
	for _, args := range [][]string{
		{"search", "needle", "--platform", "unknown"}, {"context", "needle", "--activity-role", "human"},
		{"last", "--platform", ""}, {"commands", "needle", "--activity", ""},
		{"search", "needle", "--platform", "pi", "--platform", "claude"},
	} {
		cfg := Config{IndexPath: filepath.Join(t.TempDir(), "must-not-exist.db"), TranscriptDirs: []string{t.TempDir()}}
		_, stderr, code := run(t, cfg, args...)
		if code != 2 {
			t.Fatalf("%v: %d %s", args, code, stderr)
		}
		if _, err := os.Stat(cfg.IndexPath); !os.IsNotExist(err) {
			t.Fatalf("invalid source filter opened index: %v", err)
		}
	}
}
