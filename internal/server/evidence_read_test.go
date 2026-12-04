package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/output"
)

func TestEvidenceReadBudgetsKeepAddressedAndMatchedRecords(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	for i, text := range []string{"opening request", strings.Repeat("injected skill ", 2000), "needle: do not deploy", "later correction"} {
		fmt.Fprintf(&body, "{\"type\":\"assistant\",\"uuid\":\"m%d\",\"sessionId\":\"s\",\"timestamp\":\"2026-10-01T00:00:0%dZ\",\"message\":{\"content\":%q}}\n", i, i, text)
	}
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
	api, err := New(Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	for _, path := range []string{"/v1/read?id=m2&before=2&after=1&full=true&budget=80", "/v1/context?pattern=needle&hits=1&before=2&after=1&full=true&budget=80"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%d: %s", rec.Code, rec.Body.String())
			}
			var got output.ContextResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			found := false
			spent := 0
			for _, r := range got.Results {
				if r.ID == "m2" && r.Content == "needle: do not deploy" {
					found = true
				}
				spent += utf8.RuneCountInString(r.Content) + utf8.RuneCountInString(r.Preview)
			}
			for _, r := range got.Hits {
				spent += utf8.RuneCountInString(r.Content) + utf8.RuneCountInString(r.Preview)
			}
			if !found || spent > 80 || spent != got.Budget.Spent || !got.Truncated {
				t.Fatalf("lost evidence or inaccurate budget: %+v", got)
			}
			if strings.Contains(path, "context") {
				for _, r := range got.Results {
					if len(r.HitIDs) != 1 || r.HitIDs[0] != "m2" {
						t.Fatalf("incorrect hit mapping: %+v", r)
					}
				}
			}
		})
	}
}
