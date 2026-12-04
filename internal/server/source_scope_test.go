package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/amuldowney/cc-search/internal/output"
)

func TestAPISourceAndActivityScopesComposeWithRelaxation(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent.jsonl")
	files := map[string]string{
		"claude.jsonl": `{"uuid":"claude","sessionId":"claude","type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"scope needle Claude"}}` + "\n",
		"parent.jsonl": `{"type":"session","id":"pi-parent","cwd":"/work"}` + "\n" + `{"type":"message","id":"parent","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"scope needle parent"}}` + "\n",
		"child.jsonl": fmt.Sprintf(`{"type":"session","id":"pi-child","cwd":"/work","visibility":"attached","parentSession":%q}
{"type":"message","id":"brief","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":"scope needle child brief"}}
{"type":"message","id":"call","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"scope needle child call"},{"type":"toolCall","id":"child-tool","name":"bash","arguments":{"command":"needle child"}}]}}
`, parent),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	api, err := New(Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	for _, path := range []string{
		"/v1/search?pattern=needle&platform=claude&window_messages=1&limit=1&provenance=true",
		"/v1/context?pattern=needle&platform=claude&before=20&after=20&provenance=true",
		"/v1/last?platform=claude&limit=1&provenance=true",
	} {
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var got output.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 200 || got.Total != 1 || got.Results[0].Provenance == nil || got.Results[0].Provenance.Platform != "claude" {
			t.Fatalf("%s: %d %+v", path, rec.Code, got)
		}
	}
	for _, kind := range []string{"search", "context"} {
		path := "/v1/" + kind + "?pattern=needle%20absent&platform=pi&activity=pi-child&activity_role=child&explain=true"
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var got output.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 200 || got.Total != 2 || !got.Relaxed {
			t.Fatalf("%s: %d %+v", path, rec.Code, got)
		}
		if got.Explain == nil || got.Explain.Platform != "pi" || got.Explain.ActivityID != "pi-child" || got.Explain.ActivityRole != "child" {
			t.Fatalf("missing source explanation: %+v", got.Explain)
		}
		for _, r := range got.Results {
			if r.SessionID != "pi-child" || r.ActivityID != "pi-child" || r.ActivityRole != "child" {
				t.Fatalf("relaxation lost source scope: %+v", r)
			}
		}
	}
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/commands?pattern=needle&platform=pi&activity=pi-child&activity_role=child", nil))
	var commands output.CommandsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &commands); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || commands.Total != 1 || commands.Commands[0].SessionID != "pi-child" {
		t.Fatalf("command scope: %d %+v", rec.Code, commands)
	}
	for _, query := range []string{"platform=unknown", "platform=pi&platform=claude", "platform=", "activity_role=human", "activity="} {
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/search?pattern=needle&"+query, nil))
		if rec.Code != 400 {
			t.Fatalf("invalid source scope %s: %d %s", query, rec.Code, rec.Body.String())
		}
	}
}
