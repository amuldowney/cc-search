package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuldowney/cc-search/internal/transcript"
)

func TestLastCanReturnIndexedAndVerifiedSourceProvenance(t *testing.T) {
	cfg := fixture(t, []msg{{typ: "user", content: "provenance probe"}})
	for _, tc := range []struct {
		flag, status string
	}{
		{"--provenance", "indexed"},
		{"--verify-source", "verified"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run([]string{"last", tc.flag}, cfg, &stdout, &stderr); code != 0 {
				t.Fatalf("last %s exited %d: %s", tc.flag, code, stderr.String())
			}
			var response struct {
				Results []struct {
					Provenance *transcript.Provenance `json:"provenance"`
				} `json:"results"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v: %s", err, stdout.String())
			}
			if len(response.Results) != 1 {
				t.Fatalf("got %d results, want 1: %s", len(response.Results), stdout.String())
			}
			p := response.Results[0].Provenance
			if p == nil || p.Status != tc.status || p.Platform != "claude" || p.Line != 1 ||
				p.EntryID != "u-0" || p.SourcePath != filepath.Join(cfg.TranscriptDirs[0], "session-a.jsonl") ||
				p.SourceSHA256 == "" || p.RecordSHA256 == "" {
				t.Fatalf("provenance = %+v; output=%s", p, stdout.String())
			}
		})
	}

	var text, stderr bytes.Buffer
	if code := Run([]string{"last", "--provenance", "--format", "text"}, cfg, &text, &stderr); code != 0 {
		t.Fatalf("text provenance exit %d: %s", code, stderr.String())
	}
	for _, want := range []string{"Source platform: claude", "Source line: 1", "Source status: indexed"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("text output missing %q: %s", want, text.String())
		}
	}
}

func TestReadBranchUsesRecordedAncestryAndRejectsAfter(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	body := strings.Join([]string{
		`{"type":"message","id":"root","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"root text"}}`,
		`{"type":"message","id":"sibling","parentId":"root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"sibling text"}}`,
		`{"type":"message","id":"target","parentId":"root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"target text"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{IndexPath: filepath.Join(t.TempDir(), "index.db"), TranscriptDirs: []string{root}}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"read", "target", "--branch", "--before", "5", "--after", "0", "--verify-source"}, cfg, &stdout, &stderr); code != 0 {
		t.Fatalf("branch read exited %d: %s", code, stderr.String())
	}
	var response struct {
		Results []struct {
			ID         string                 `json:"id"`
			Provenance *transcript.Provenance `json:"provenance"`
		} `json:"results"`
		Navigation struct {
			Mode      string `json:"mode"`
			Status    string `json:"status"`
			WorkBound int    `json:"workBound"`
		} `json:"navigation"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode branch response: %v: %s", err, stdout.String())
	}
	if len(response.Results) != 2 || response.Results[0].ID != "root" || response.Results[1].ID != "target" ||
		response.Navigation.Mode != "ancestry" || response.Navigation.Status != "root" || response.Navigation.WorkBound <= 0 {
		t.Fatalf("branch response = %+v: %s", response, stdout.String())
	}
	for _, result := range response.Results {
		if result.Provenance == nil || result.Provenance.Status != "verified" {
			t.Fatalf("branch result missing verified provenance: %+v", result)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"read", "target", "--branch", "--after", "1"}, cfg, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "--after must be 0") {
		t.Fatalf("positive after in branch mode: code=%d stderr=%s", code, stderr.String())
	}
}
