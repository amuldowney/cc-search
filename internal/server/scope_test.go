package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAPIScopeParityAndExplainOptIn(t *testing.T) {
	root := t.TempDir()
	write := func(file, session string, rows ...string) {
		t.Helper()
		body := fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z"}`+"\n", session, "/work/"+session)
		body += strings.Join(rows, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	message := func(id, timestamp, content string) string {
		return fmt.Sprintf(`{"type":"message","id":%q,"timestamp":%q,"message":{"role":"assistant","content":%q}}`, id, timestamp, content)
	}
	write("a.jsonl", "session-a",
		message("a0", "2026-01-01T00:00:00Z", "api needle start"),
		message("a1", "2026-01-01T00:00:01Z", "api needle middle"),
		message("a2", "2026-01-01T00:00:02Z", "api needle end"))
	write("b.jsonl", "session-b", message("b0", "2026-01-01T00:00:01Z", "api needle unrelated"))
	call := `{"type":"message","id":"call","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tool-1","name":"bash","arguments":{"command":"api commandneedle"}}]}}`
	result := `{"type":"message","id":"result","timestamp":"2026-01-01T00:00:04Z","message":{"role":"toolResult","toolCallId":"tool-1","toolName":"bash","content":[{"type":"text","text":"api pairedoutput"}]}}`
	write("c.jsonl", "session-c", call, result)
	api, err := New(Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()

	for _, path := range []string{
		"/v1/search?pattern=needle&session=session-a&limit=1&since=2026-01-01T00%3A00%3A00Z&until=2026-01-01T00%3A00%3A03Z&exclude_id=session-a%3Aa1&exclude_id=session-a%3Aa0",
		"/v1/last?session=session-a&count=0&since=2026-01-01T00%3A00%3A00Z&until=2026-01-01T00%3A00%3A03Z&exclude_range=session-a%3Aa0%2Csession-a%3Aa1",
	} {
		w := httptest.NewRecorder()
		api.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: status=%d body=%s", path, w.Code, w.Body.String())
		}
		var response struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.Total != 1 || response.Results[0].ID != "session-a:a2" {
			t.Fatalf("CLI/API scope parity mismatch for %s: %s", path, w.Body.String())
		}
	}

	contextResponse := httptest.NewRecorder()
	api.Handler().ServeHTTP(contextResponse, httptest.NewRequest("GET", "/v1/context?pattern=needle&session=session-a&since=2026-01-01T00%3A00%3A01Z&until=2026-01-01T00%3A00%3A03Z&exclude_id=session-a%3Aa1&before=5&after=5", nil))
	var contextResult struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
		Total int `json:"total"`
	}
	if contextResponse.Code != 200 || json.Unmarshal(contextResponse.Body.Bytes(), &contextResult) != nil || contextResult.Total != 1 || contextResult.Results[0].ID != "session-a:a2" {
		t.Fatalf("context scope parity/leak: status=%d body=%s", contextResponse.Code, contextResponse.Body.String())
	}

	commandResponse := httptest.NewRecorder()
	api.Handler().ServeHTTP(commandResponse, httptest.NewRequest("GET", "/v1/commands?pattern=commandneedle&session=session-c&since=2026-01-01T00%3A00%3A03Z&until=2026-01-01T00%3A00%3A04Z&full=true", nil))
	var commands struct {
		Commands []struct {
			MessageID string `json:"messageId"`
			Output    string `json:"output"`
		} `json:"commands"`
		Total int `json:"total"`
	}
	if commandResponse.Code != 200 || json.Unmarshal(commandResponse.Body.Bytes(), &commands) != nil || commands.Total != 1 || commands.Commands[0].MessageID != "session-c:call" || commands.Commands[0].Output != "api pairedoutput" {
		t.Fatalf("command scope must retain exact paired output: status=%d body=%s", commandResponse.Code, commandResponse.Body.String())
	}

	plain := httptest.NewRecorder()
	api.Handler().ServeHTTP(plain, httptest.NewRequest("GET", "/v1/search?pattern=needle&session=session-a", nil))
	var compact map[string]json.RawMessage
	if err := json.Unmarshal(plain.Body.Bytes(), &compact); err != nil {
		t.Fatal(err)
	}
	if _, exists := compact["explain"]; exists {
		t.Fatalf("explain should be opt-in: %s", plain.Body.String())
	}
	explained := httptest.NewRecorder()
	api.Handler().ServeHTTP(explained, httptest.NewRequest("GET", "/v1/context?pattern=needle&session=session-a&since=2026-01-01T00%3A00%3A00Z&exclude_id=a0&explain=true&before=1&after=1", nil))
	if explained.Code != 200 || !strings.Contains(explained.Body.String(), `"explain"`) || !strings.Contains(explained.Body.String(), `"query":"needle"`) {
		t.Fatalf("explain=true response missing diagnostics: %d %s", explained.Code, explained.Body.String())
	}
}

func TestAPIInvalidAbsoluteScopeDoesNotOpenRequestIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	api, err := New(Config{IndexPath: path, TranscriptDirs: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	_ = api.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	for _, target := range []string{
		"/v1/search?pattern=x&since=2026-01-01T00%3A00%3A00&until=2026-01-01T00%3A00%3A01Z",
		"/v1/search?pattern=x&since=2026-01-01T00%3A00%3A01Z&until=2026-01-01T00%3A00%3A01Z",
		"/v1/search?pattern=x&since=2026-01-01T00%3A00%3A00Z&since=2026-01-01T00%3A00%3A01Z",
		"/v1/search?pattern=x&exclude_id=" + strings.Repeat("x&exclude_id=", 128) + "x",
	} {
		w := httptest.NewRecorder()
		api.Handler().ServeHTTP(w, httptest.NewRequest("GET", target, nil))
		if w.Code != 400 {
			t.Fatalf("invalid request %s status=%d body=%s", target, w.Code, w.Body.String())
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("invalid request opened its index: %v", err)
		}
	}
}
