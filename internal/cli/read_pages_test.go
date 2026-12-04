package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/output"
)

type pageReply struct {
	output.Response
	Page *struct {
		Offset        int    `json:"offset"`
		NextOffset    int    `json:"nextOffset"`
		Total         int    `json:"total"`
		Unit          string `json:"unit"`
		Cursor        string `json:"cursor"`
		Complete      bool   `json:"complete"`
		SourceVersion string `json:"sourceVersion"`
	} `json:"page"`
	OmittedIDs []string `json:"omittedIds"`
	Range      *struct {
		NextID        string `json:"nextId"`
		SourceVersion string `json:"sourceVersion"`
	} `json:"range"`
}

func runPage(t *testing.T, cfg Config, args ...string) (pageReply, string, int) {
	t.Helper()
	var out, errout bytes.Buffer
	code := Run(args, cfg, &out, &errout)
	var r pageReply
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatalf("invalid JSON %v: %s", err, out.String())
		}
	}
	return r, errout.String(), code
}

func TestReadPagesReconstructUnicodeExactly(t *testing.T) {
	body := strings.Repeat("猫e\u0301🙂\n", 13) + "END"
	cfg := fixture(t, []msg{{"assistant", body, 1}})
	var assembled strings.Builder
	cursor := ""
	offset := 0
	version := ""
	for n := 0; n < 100; n++ {
		args := []string{"read", "u-0", "--page-size", "7", "--budget", "6"}
		if cursor != "" {
			args = append(args, "--cursor", cursor)
		}
		got, stderr, code := runPage(t, cfg, args...)
		if code != 0 {
			t.Fatalf("code=%d: %s", code, stderr)
		}
		if got.Page == nil || len(got.Results) != 1 || got.Page.Unit != "runes" {
			t.Fatalf("missing exact page metadata: %+v", got)
		}
		p := got.Page
		part := got.Results[0].Content
		if bounds := got.Results[0].BodyRange; bounds == nil || (bounds.Complete && (bounds.Offset != 0 || bounds.NextOffset != bounds.Total)) {
			t.Fatalf("a partial page was labelled a whole body: %+v", got)
		}
		if p.Offset != offset || p.NextOffset != offset+utf8.RuneCountInString(part) || p.Total != utf8.RuneCountInString(body) || utf8.RuneCountInString(part) > 6 {
			t.Fatalf("gap/overlap/budget: %+v", got)
		}
		if len(p.SourceVersion) != 64 {
			t.Fatalf("missing source version: %+v", p)
		}
		if version != "" && version != p.SourceVersion {
			t.Fatal("mixed source versions")
		}
		version = p.SourceVersion
		assembled.WriteString(part)
		offset = p.NextOffset
		cursor = p.Cursor
		if p.Complete {
			if cursor != "" {
				t.Fatal("complete page has cursor")
			}
			break
		}
		if cursor == "" || part == "" {
			t.Fatal("unfinished page cannot advance")
		}
	}
	if assembled.String() != body {
		t.Fatalf("pages differ: got %q want %q", assembled.String(), body)
	}
}

func TestReadCursorRejectsChangedOrMissingSource(t *testing.T) {
	for _, change := range []string{"replace", "remove"} {
		t.Run(change, func(t *testing.T) {
			cfg := fixture(t, []msg{{"assistant", strings.Repeat("original ", 100), 1}})
			first, stderr, code := runPage(t, cfg, "read", "u-0", "--page-size", "9")
			if code != 0 || first.Page == nil || first.Page.Cursor == "" {
				t.Fatalf("first: %d %s %+v", code, stderr, first)
			}
			p := filepath.Join(cfg.TranscriptDirs[0], "session-a.jsonl")
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if change == "remove" {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			} else {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, bytes.ReplaceAll(b, []byte("original"), []byte("modified")), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			_, stderr, code = runPage(t, cfg, "read", "u-0", "--cursor", first.Page.Cursor)
			if code == 0 || (!strings.Contains(stderr, "source") && !strings.Contains(stderr, "changed")) {
				t.Fatalf("stale cursor accepted: %d %s", code, stderr)
			}
		})
	}
}

func TestReadCursorIsBoundToMessageAndView(t *testing.T) {
	cfg := fixture(t, []msg{{"assistant", strings.Repeat("original ", 100), 2}, {"assistant", "second", 1}})
	first, stderr, code := runPage(t, cfg, "read", "u-0", "--page-size", "5", "--all")
	if code != 0 || first.Page == nil {
		t.Fatalf("%d %s %+v", code, stderr, first)
	}
	for _, args := range [][]string{
		{"read", "u-1", "--all", "--cursor", first.Page.Cursor},
		{"read", "u-0", "--cursor", first.Page.Cursor},
	} {
		_, stderr, code := runPage(t, cfg, args...)
		if code == 0 {
			t.Fatalf("mismatched cursor accepted: %v %s", args, stderr)
		}
	}
}

func TestReadInvalidPagesFailBeforeOpeningIndex(t *testing.T) {
	for _, args := range [][]string{
		{"read", "unused", "--page-size", "0"},
		{"read", "unused", "--page-size", "100001"},
		{"read", "unused", "--cursor", "not:a:cursor"},
		{"read", "unused", "--page-size", "5", "--before", "1"},
		{"read", "unused", "--through", "other", "--id", "third"},
	} {
		cfg := Config{IndexPath: filepath.Join(t.TempDir(), "must-not-create.db"), TranscriptDirs: []string{t.TempDir()}}
		_, stderr, code := runPage(t, cfg, args...)
		if code != 2 {
			t.Fatalf("args=%v code=%d %s", args, code, stderr)
		}
		if _, err := os.Stat(cfg.IndexPath); !os.IsNotExist(err) {
			t.Fatalf("invalid page opened index: %v %v", args, err)
		}
	}
}

func TestReadMultipleIDsDeduplicatesAndReportsOmissions(t *testing.T) {
	cfg := conversation(t, 6)
	got, stderr, code := runPage(t, cfg, "read", "id03", "--id", "id01", "--id", "id03", "--full", "--budget", "9")
	if code != 0 {
		t.Fatalf("%d: %s", code, stderr)
	}
	if got.Total != 1 || got.Results[0].ID != "id01" || len(got.OmittedIDs) != 1 || got.OmittedIDs[0] != "id03" || !got.Truncated {
		t.Fatalf("batch not deduplicated/ordered/accounted: %+v", got)
	}
}

func TestReadRangeBoundedContinuation(t *testing.T) {
	cfg := conversation(t, 6)
	first, stderr, code := runPage(t, cfg, "read", "id01", "--through", "id05", "--limit", "2", "--full")
	if code != 0 || first.Range == nil {
		t.Fatalf("%d %s %+v", code, stderr, first)
	}
	if first.Total != 2 || first.Results[0].ID != "id01" || first.Results[1].ID != "id02" || first.Range.NextID != "id03" || len(first.Range.SourceVersion) != 64 {
		t.Fatalf("bad range: %+v", first)
	}
	second, stderr, code := runPage(t, cfg, "read", first.Range.NextID, "--through", "id05", "--limit", "3", "--source-version", first.Range.SourceVersion, "--full")
	if code != 0 || second.Total != 3 || second.Results[0].ID != "id03" || second.Results[2].ID != "id05" || second.Range == nil || second.Range.NextID != "" {
		t.Fatalf("range continuation: %d %s %+v", code, stderr, second)
	}
}

func TestContextFullBudgetKeepsLateMatchedPassage(t *testing.T) {
	cfg := fixture(t, []msg{{"assistant", strings.Repeat("unrelated prefix ", 3000) + "correction: do not deploy", 1}})
	got, stderr, code := runPage(t, cfg, "context", "deploy", "--before", "0", "--after", "0", "--hits", "1", "--full", "--budget", "80")
	if code != 0 || len(got.Results) != 1 || !strings.Contains(got.Results[0].Content, "do not deploy") {
		t.Fatalf("full context lost its matched passage: %d %s %+v", code, stderr, got)
	}
	if got.Results[0].BodyRange == nil || got.Results[0].BodyRange.Offset == 0 {
		t.Fatalf("non-prefix evidence fragment lacks exact offsets: %+v", got)
	}
}

func TestClippedLegacyReadHasAnExactContinuation(t *testing.T) {
	body := strings.Repeat("猫🙂文字", 10) + "END"
	cfg := fixture(t, []msg{{"assistant", body, 1}})
	first, stderr, code := runPage(t, cfg, "read", "u-0", "--full", "--budget", "6")
	if code != 0 || len(first.Results) != 1 || first.Results[0].Cursor == "" || first.Results[0].BodyRange == nil {
		t.Fatalf("missing exact continuation: %d %s %+v", code, stderr, first)
	}
	var assembled strings.Builder
	assembled.WriteString(first.Results[0].Content)
	cursor := first.Results[0].Cursor
	for i := 0; cursor != "" && i < 50; i++ {
		next, stderr, code := runPage(t, cfg, "read", "u-0", "--cursor", cursor, "--page-size", "7")
		if code != 0 || next.Page == nil {
			t.Fatalf("%d %s %+v", code, stderr, next)
		}
		assembled.WriteString(next.Results[0].Content)
		cursor = next.Page.Cursor
	}
	if assembled.String() != body {
		t.Fatalf("legacy+pages lost text: %q", assembled.String())
	}
}

func TestReadRangeReportsBudgetOmissionsAndSourceChanges(t *testing.T) {
	cfg := conversation(t, 6)
	first, stderr, code := runPage(t, cfg, "read", "id01", "--through", "id05", "--limit", "3", "--full", "--budget", "9")
	if code != 0 || first.Range == nil || first.Range.NextID != "id02" || len(first.OmittedIDs) != 2 {
		t.Fatalf("range budget skipped evidence: %d %s %+v", code, stderr, first)
	}
	p := filepath.Join(cfg.TranscriptDirs[0], "session-a.jsonl")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, bytes.ReplaceAll(b, []byte("message 1"), []byte("changed 1")), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code = runPage(t, cfg, "read", "id02", "--through", "id05", "--source-version", first.Range.SourceVersion)
	if code == 0 {
		t.Fatalf("range continued across source change: %s", stderr)
	}
}

func TestReadRangeRejectsCrossSessionAndReversedBounds(t *testing.T) {
	cfg := retrievalFixture(t)
	for _, args := range [][]string{
		{"read", "session-a:message-long-id", "--through", "session-b:message-long-id"},
		{"read", "session-a:result", "--through", "session-a:message-long-id"},
	} {
		_, stderr, code := runPage(t, cfg, args...)
		if code == 0 {
			t.Fatalf("invalid range accepted: %v %s", args, stderr)
		}
	}
}
