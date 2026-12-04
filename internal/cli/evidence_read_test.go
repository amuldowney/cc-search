package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/output"
)

func TestReadBudgetPreservesSelectedEvidence(t *testing.T) {
	cfg := fixture(t, []msg{
		{"user", "opening request", 4},
		{"assistant", strings.Repeat("injected skill ", 2000), 3},
		{"assistant", "needle: do not deploy", 2},
		{"user", "later correction remains available", 1},
	})
	got, stderr, code := run(t, cfg, "read", "u-2", "--before", "2", "--after", "1", "--full", "--budget", "80")
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr)
	}
	found := false
	for _, r := range got.Results {
		if r.ID == "u-2" && r.Content == "needle: do not deploy" {
			found = true
		}
	}
	if !found {
		t.Fatalf("selected evidence lost to earlier material: %+v", got)
	}
	if got.Budget.Spent > 80 || !got.Truncated {
		t.Fatalf("budget not accurately reported: %+v", got)
	}
}

func TestContextBudgetPreservesHitsAndTheirMapping(t *testing.T) {
	cfg := fixture(t, []msg{
		{"user", "opening request", 4},
		{"assistant", strings.Repeat("injected skill ", 2000), 3},
		{"assistant", "needle: do not deploy", 2},
		{"user", "later correction remains available", 1},
	})
	var out, stderr bytes.Buffer
	code := Run([]string{"context", "needle", "--hits", "1", "--before", "2", "--after", "1", "--full", "--budget", "80"}, cfg, &out, &stderr)
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	var got output.ContextResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range got.Results {
		if r.ID == "u-2" {
			found = r.Content == "needle: do not deploy" && len(r.HitIDs) == 1 && r.HitIDs[0] == "u-2"
		}
	}
	if !found {
		t.Fatalf("matched evidence or hit mapping lost: %+v", got)
	}
	if got.Budget.Spent > 80 || !got.Truncated {
		t.Fatalf("budget not accurately reported: %+v", got)
	}
}

func TestContextDoesNotDuplicateUnbudgetedHitBodies(t *testing.T) {
	cfg := fixture(t, []msg{{"assistant", "needle " + strings.Repeat("x", 3000), 1}})
	var out, stderr bytes.Buffer
	if code := Run([]string{"context", "needle", "--full", "--budget", "80"}, cfg, &out, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	var got output.ContextResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	spent := 0
	for _, r := range got.Results {
		spent += utf8.RuneCountInString(r.Content) + utf8.RuneCountInString(r.Preview)
	}
	for _, r := range got.Hits {
		spent += utf8.RuneCountInString(r.Content) + utf8.RuneCountInString(r.Preview)
	}
	if spent > 80 || spent != got.Budget.Spent {
		t.Fatalf("returned %d body characters, reported %+v", spent, got.Budget)
	}
}

func TestReadTinyBudgetNeverOverrunsUnicode(t *testing.T) {
	cfg := fixture(t, []msg{{"user", strings.Repeat("猫", 20), 1}})
	got, stderr, code := run(t, cfg, "read", "u-0", "--budget", "1")
	if code != 0 {
		t.Fatalf("%d: %s", code, stderr)
	}
	if len(got.Results) != 1 || utf8.RuneCountInString(got.Results[0].Preview) > 1 || got.Budget.Spent > 1 {
		t.Fatalf("tiny budget overflow: %+v", got)
	}
}

func TestReadRejectsNegativeContextBeforeOpeningIndex(t *testing.T) {
	cfg := Config{IndexPath: filepath.Join(t.TempDir(), "owned.db"), TranscriptDirs: []string{t.TempDir()}}
	_, stderr, code := run(t, cfg, "read", "unused", "--before", "-1")
	if code != 2 {
		t.Fatalf("code=%d stderr=%s; want usage error", code, stderr)
	}
}
