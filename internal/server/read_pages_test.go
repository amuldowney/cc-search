package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/output"
)

func pageAPI(t *testing.T, contents []string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	var body strings.Builder
	for i, text := range contents {
		fmt.Fprintf(&body, "{\"type\":\"assistant\",\"uuid\":\"m%d\",\"sessionId\":\"s\",\"timestamp\":\"2026-10-01T00:00:0%dZ\",\"message\":{\"content\":%q}}\n", i, i, text)
	}
	path := filepath.Join(dir, "s.jsonl")
	if err := os.WriteFile(path, []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
	api, err := New(Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close() })
	return api, path
}
func callPageAPI(t *testing.T, api *Server, query string) (output.Response, int) {
	t.Helper()
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/read?"+query, nil))
	var got output.Response
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
	}
	return got, rec.Code
}

func TestReadPageAPIReconstructsUnicode(t *testing.T) {
	body := strings.Repeat("猫🙂e\u0301\n", 8) + "END"
	api, _ := pageAPI(t, []string{body})
	var assembled strings.Builder
	cursor := ""
	offset := 0
	for i := 0; i < 100; i++ {
		query := "id=m0&page_size=4&budget=3"
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		got, status := callPageAPI(t, api, query)
		if status != 200 || got.Page == nil || len(got.Results) != 1 {
			t.Fatalf("%d %+v", status, got)
		}
		part := got.Results[0].Content
		if got.Page.Offset != offset || got.Page.NextOffset != offset+utf8.RuneCountInString(part) || utf8.RuneCountInString(part) > 3 || got.Page.Unit != "runes" {
			t.Fatalf("invalid page: %+v", got)
		}
		assembled.WriteString(part)
		offset = got.Page.NextOffset
		cursor = got.Page.Cursor
		if got.Page.Complete {
			break
		}
		if cursor == "" {
			t.Fatal("missing continuation")
		}
	}
	if assembled.String() != body {
		t.Fatalf("got %q want %q", assembled.String(), body)
	}
}

func TestReadPageAPIRejectsChangedSourceAndInvalidModes(t *testing.T) {
	api, path := pageAPI(t, []string{strings.Repeat("original ", 30), "another"})
	for _, query := range []string{
		"id=m0&page_size=0", "id=m0&page_size=100001", "id=m0&cursor=garbage",
		"id=m0&page_size=5&after=1", "id=m0&through=m1&ids=m1", "id=m0&through=m1&limit=0",
	} {
		if _, status := callPageAPI(t, api, query); status != 400 {
			t.Fatalf("%s: %d, want400", query, status)
		}
	}
	first, status := callPageAPI(t, api, "id=m0&page_size=5")
	if status != 200 || first.Page == nil || first.Page.Cursor == "" {
		t.Fatalf("%d %+v", status, first)
	}
	if _, status := callPageAPI(t, api, "id=m1&cursor="+url.QueryEscape(first.Page.Cursor)); status != 400 {
		t.Fatalf("wrong ID cursor: %d", status)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "original", "modified")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, status := callPageAPI(t, api, "id=m0&cursor="+url.QueryEscape(first.Page.Cursor)); status != 409 {
		t.Fatalf("changed source cursor: %d", status)
	}
}

func TestContextFullBodyAPIKeepsLateMatchAndReportsOmittedPrefix(t *testing.T) {
	api, _ := pageAPI(t, []string{strings.Repeat("雪 unrelated prefix ", 1000) + "correction: do not deploy"})
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/context?pattern=deploy&full=true&budget=80&before=0&after=0", nil))
	var got output.ContextResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || len(got.Results) != 1 || !strings.Contains(got.Results[0].Content, "do not deploy") || got.Results[0].BodyRange == nil || got.Results[0].BodyRange.Offset == 0 || got.Results[0].RestartCursor == "" {
		t.Fatalf("late evidence lost or not addressed: %d %+v", rec.Code, got)
	}
}

func TestReadRangeAndMultipleIDsAPI(t *testing.T) {
	api, _ := pageAPI(t, []string{"first", "second", "third", "fourth"})
	many, status := callPageAPI(t, api, "id=m2&id=m0&ids=m2&full=true")
	if status != 200 || many.Total != 2 || many.Results[0].ID != "m0" || many.Results[1].ID != "m2" {
		t.Fatalf("%d %+v", status, many)
	}
	first, status := callPageAPI(t, api, "id=m0&through=m3&limit=2&full=true")
	if status != 200 || first.Range == nil || first.Range.NextID != "m2" || first.Total != 2 {
		t.Fatalf("%d %+v", status, first)
	}
	next, status := callPageAPI(t, api, "id=m2&through=m3&limit=2&source_version="+first.Range.SourceVersion+"&full=true")
	if status != 200 || next.Total != 2 || next.Range == nil || next.Range.NextID != "" {
		t.Fatalf("%d %+v", status, next)
	}
}
