package index

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/amuldowney/cc-search/internal/transcript"
	"github.com/klauspost/compress/zstd"
)

func TestProvenanceStoresExactPhysicalAddressesAndBridgesMetadataEdges(t *testing.T) {
	root := t.TempDir()
	claudePath := filepath.Join(root, "claude.jsonl")
	claudeLines := []string{
		`{"type":"user","uuid":"claude-root","parentUuid":null,"sessionId":"claude-session","timestamp":"2026-12-04T00:00:00Z","message":{"content":"root answer"}}`,
		`{malformed source record`,
		`{"type":"progress","uuid":"metadata-edge","parentUuid":"claude-root","sessionId":"claude-session","timestamp":"2026-12-04T00:00:00Z"}`,
		`{"type":"assistant","uuid":"claude-child","parentUuid":"metadata-edge","sessionId":"claude-session","timestamp":"2026-12-04T00:00:00Z","message":{"content":"child answer"}}`,
	}
	claudeBody := strings.Join(claudeLines, "\r\n") + "\r\n"
	if err := os.WriteFile(claudePath, []byte(claudeBody), 0600); err != nil {
		t.Fatal(err)
	}

	piPath := filepath.Join(root, "pi.jsonl")
	piBody := strings.Join([]string{
		`{"type":"session","id":"pi-session","timestamp":"2026-12-04T00:00:00Z"}`,
		`{"type":"message","id":"pi-root","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"pi root"}}`,
		`{"type":"message","id":"pi-child","parentId":"pi-root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"pi child"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(piPath, []byte(piBody), 0600); err != nil {
		t.Fatal(err)
	}

	codexPath := filepath.Join(root, "rollout.jsonl")
	codexLine := `{"type":"response_item","timestamp":"2026-12-04T00:00:00Z","payload":{"type":"message","role":"user","id":"codex-root","parent_id":null,"content":[{"type":"input_text","text":"codex root"}]}}`
	codexBody := codexLine + "\n"
	if err := os.WriteFile(codexPath, []byte(codexBody), 0600); err != nil {
		t.Fatal(err)
	}

	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}

	messages := []transcript.Message{{ID: "claude-session:claude-child"}, {ID: "pi-session:pi-child"}, {ID: "codex-root"}}
	if err := db.AnnotateProvenance(messages, false); err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		id, entryID, platform, source string
		line                          int
		parent                        string
		body                          []byte
		record                        []byte
	}{
		{"claude-session:claude-child", "claude-child", "claude", claudePath, 4, "metadata-edge", []byte(claudeBody), []byte(claudeLines[3] + "\r")},
		{"pi-session:pi-child", "pi-child", "pi", piPath, 3, "pi-root", []byte(piBody), []byte(strings.Split(piBody, "\n")[2])},
		{"codex-root", "codex-root", "codex", codexPath, 1, "", []byte(codexBody), []byte(codexLine)},
	}
	for i, check := range checks {
		prov := messages[i].Provenance
		if prov == nil || prov.Status != "indexed" || prov.Platform != check.platform || prov.SourcePath != check.source ||
			prov.Line != check.line || prov.EntryID != check.entryID || prov.ParentEntryID != check.parent ||
			prov.Coverage != transcript.ProvenanceCoverage {
			t.Fatalf("provenance for %s = %+v", check.id, prov)
		}
		whole := sha256.Sum256(check.body)
		record := sha256.Sum256(check.record)
		if prov.SourceSHA256 != hex.EncodeToString(whole[:]) || prov.RecordSHA256 != hex.EncodeToString(record[:]) {
			t.Fatalf("hashes for %s = source %s record %s", check.id, prov.SourceSHA256, prov.RecordSHA256)
		}
	}

	branch, navigation, err := db.ReadBranch("claude-session:claude-child", 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(branch) != 2 || branch[0].ID != "claude-session:claude-root" || branch[1].ID != "claude-session:claude-child" {
		t.Fatalf("branch = %+v; metadata-only ancestor should bridge to root", branch)
	}
	if navigation.Mode != "ancestry" || navigation.Status != "root" || navigation.WorkBound <= navigation.Work {
		t.Fatalf("navigation = %+v", navigation)
	}
}

func TestPiAncestryBridgesSkippedActivityMetadata(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pi-session.jsonl")
	body := strings.Join([]string{
		`{"type":"message","id":"root","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"root"}}`,
		`{"type":"custom","customType":"pi:activity-started","id":"activity-marker","parentId":"root","timestamp":"2026-12-04T00:00:00Z","data":{"activityId":"activity-1","status":"running"}}`,
		`{"type":"message","id":"child","parentId":"activity-marker","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"child"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()
	got, navigation, err := db.ReadBranch("child", 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].EntryID != "root" || got[1].EntryID != "child" || navigation.Status != "root" {
		t.Fatalf("Pi metadata bridge = %+v navigation=%+v", got, navigation)
	}
}

func TestProvenanceVerifyChangedAndUnavailableWithoutRelocation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	line := `{"type":"user","uuid":"addressed","parentUuid":null,"sessionId":"s","timestamp":"2026-12-04T00:00:00Z","message":{"content":"before"}}`
	body := []byte(line + "\n")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	messages := []transcript.Message{{ID: "s:addressed"}}
	if err := db.AnnotateProvenance(messages, false); err != nil {
		t.Fatal(err)
	}
	if messages[0].Provenance.Status != "indexed" {
		t.Fatalf("index-only annotation attempted to require source: %+v", messages[0].Provenance)
	}
	changedSource := `{"type":"user","uuid":"addressed","parentUuid":null,"sessionId":"s","timestamp":"2026-12-04T00:00:00Z","message":{"content":"replacement at old line"}}` + "\n" + strings.Replace(line, "before", "changed", 1) + "\n"
	if err := os.WriteFile(path, []byte(changedSource), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.AnnotateProvenance(messages, true); err != nil {
		t.Fatal(err)
	}
	if messages[0].Provenance.Status != "changed" || messages[0].Provenance.Line != 1 {
		t.Fatalf("changed source was relocated: %+v", messages[0].Provenance)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := db.AnnotateProvenance(messages, true); err != nil {
		t.Fatal(err)
	}
	if messages[0].Provenance.Status != "unavailable" {
		t.Fatalf("missing source status = %q", messages[0].Provenance.Status)
	}
}

func TestCompressedProvenanceHashesDecodedStream(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "rollout.jsonl.zst")
	body := []byte(strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"compressed-session"}}`,
		`{"type":"response_item","timestamp":"2026-12-04T00:00:00Z","payload":{"type":"message","role":"user","id":"compressed-id","parent_id":null,"content":[{"type":"input_text","text":"compressed source"}]}}`,
	}, "\n") + "\n")
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressed := encoder.EncodeAll(body, nil)
	encoder.Close()
	if err := os.WriteFile(path, compressed, 0600); err != nil {
		t.Fatal(err)
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()
	messages := []transcript.Message{{ID: "compressed-id"}}
	if err := db.AnnotateProvenance(messages, true); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	if got := messages[0].Provenance; got.Status != "verified" || got.SourceSHA256 != hex.EncodeToString(digest[:]) || got.Line != 2 {
		t.Fatalf("compressed provenance = %+v", got)
	}
}

func TestBranchNavigationStopsOnRecordedFailuresAndNeverIncludesSiblings(t *testing.T) {
	tests := []struct {
		name, body, target, status string
		want                       []string
	}{
		{
			name: "fork follows only its recorded parent",
			body: strings.Join([]string{
				`{"type":"message","id":"root","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"root"}}`,
				`{"type":"message","id":"sibling","parentId":"root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"sibling"}}`,
				`{"type":"message","id":"target","parentId":"root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"target"}}`,
			}, "\n"),
			target: "target", status: "root", want: []string{"root", "target"},
		},
		{
			name:   "missing parent",
			body:   `{"type":"message","id":"target","parentId":"gone","timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"target"}}`,
			target: "target", status: "missing-parent", want: []string{"target"},
		},
		{
			name: "duplicate parent identity",
			body: strings.Join([]string{
				`{"type":"message","id":"duplicate","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"one"}}`,
				`{"type":"message","id":"duplicate","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"two"}}`,
				`{"type":"message","id":"target","parentId":"duplicate","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"target"}}`,
			}, "\n"),
			target: "target", status: "ambiguous-parent", want: []string{"target"},
		},
		{
			name: "cycle",
			body: strings.Join([]string{
				`{"type":"message","id":"a","parentId":"b","timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"a"}}`,
				`{"type":"message","id":"b","parentId":"a","timestamp":"2026-12-04T00:00:00Z","message":{"role":"assistant","content":"b"}}`,
			}, "\n"),
			target: "a", status: "cycle", want: []string{"b", "a"},
		},
		{
			name:   "unknown parent field is not root",
			body:   `{"type":"message","id":"target","timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"target"}}`,
			target: "target", status: "unknown", want: []string{"target"},
		},
		{
			name:   "unknown format parent is not trusted",
			body:   `{"type":"unknown","id":"target","parentId":"root","timestamp":"2026-12-04T00:00:00Z","content":"target"}`,
			target: "target", status: "unknown", want: []string{"target"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			db := openSyncedTranscript(t, root)
			defer db.Close()
			got, navigation, err := db.ReadBranch(tc.target, 8, true)
			if err != nil {
				t.Fatal(err)
			}
			if navigation.Status != tc.status || navigation.WorkBound <= navigation.Work {
				t.Fatalf("navigation = %+v; want status %s", navigation, tc.status)
			}
			ids := make([]string, len(got))
			for i := range got {
				ids[i] = got[i].EntryID
			}
			if strings.Join(ids, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("branch IDs = %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestBranchDoesNotJumpToMatchingEntryInAnotherSource(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"a.jsonl": `{"type":"message","id":"target","parentId":"root","timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"target"}}`,
		"b.jsonl": `{"type":"message","id":"root","parentId":null,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"other source root"}}`,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()
	got, navigation, err := db.ReadBranch("target", 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "target" || navigation.Status != "missing-parent" {
		t.Fatalf("cross-source branch=%+v navigation=%+v", got, navigation)
	}
}

func TestBranchWorkBoundIsFinite(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "deep.jsonl")
	var lines []string
	for i := 0; i < maxBranchWork+5; i++ {
		parent := "null"
		if i > 0 {
			parent = `"entry-` + strconv.Itoa(i-1) + `"`
		}
		lines = append(lines, `{"type":"message","id":"entry-`+strconv.Itoa(i)+`","parentId":`+parent+`,"timestamp":"2026-12-04T00:00:00Z","message":{"role":"user","content":"entry"}}`)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()
	got, navigation, err := db.ReadBranch("entry-260", 400, true)
	if err != nil {
		t.Fatal(err)
	}
	if navigation.Status != "bounded" || !navigation.WorkLimitReached || navigation.Work != maxBranchWork || navigation.WorkBound != maxBranchWork || len(got) != maxBranchWork+1 {
		t.Fatalf("bounded branch len=%d navigation=%+v", len(got), navigation)
	}
}

func TestRedactedCodexFallbackIDDoesNotRebase(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "rollout.jsonl")
	line := `{"type":"response_item","timestamp":"2026-12-04T00:00:00Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"original sensitive text"}]}}`
	if err := os.WriteFile(path, []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db := openSyncedTranscript(t, root)
	defer db.Close()
	original, err := db.Last(LastOptions{N: 1})
	if err != nil || len(original) != 1 || !strings.HasPrefix(original[0].ID, "codex-") {
		t.Fatalf("fallback ID = %+v err=%v", original, err)
	}
	oldID := original[0].ID
	changed := strings.Replace(line, "original sensitive text", "redacted text", 1)
	if err := os.WriteFile(path, []byte(changed+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Rebuild(root, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ReadBranch(oldID, 1, true); !errors.Is(err, ErrNoSuchID) {
		t.Fatalf("old hash-derived address error = %v, want ErrNoSuchID", err)
	}
}

func TestVersion9MigrationPreservesRowsAndMarksFilesForReindex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v9.db")
	legacy, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	oldSchema := strings.TrimSuffix(schema, provenanceSchema)
	if _, err := legacy.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "legacy.jsonl")
	if err := os.WriteFile(source, []byte("legacy source"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO messages(rowid,id,entryId,sourcePath,sessionId,timestamp,type,content,prose,charCount,toolCalls,toolResults)
		VALUES (77,'legacy','legacy',?,'s',1,'user','legacy needle','legacy needle',13,'[]','[]')`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO files(path,mtime,size) VALUES (?, ?, ?)`, source, info.ModTime().UnixMilli(), info.Size()); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`PRAGMA user_version=9`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.sql.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 10 {
		t.Fatalf("migration version=%d err=%v", version, err)
	}
	var rowID int64
	if err := db.sql.QueryRow(`SELECT rowid FROM messages WHERE id='legacy'`).Scan(&rowID); err != nil || rowID != 77 {
		t.Fatalf("legacy message rowid=%d err=%v", rowID, err)
	}
	if !db.changed(source, info) {
		t.Fatal("v9 file without evidence was considered current instead of requiring reindex")
	}
	messages := []transcript.Message{{ID: "legacy"}}
	if err := db.AnnotateProvenance(messages, false); err != nil {
		t.Fatal(err)
	}
	if messages[0].Provenance == nil || messages[0].Provenance.Status != "unindexed" {
		t.Fatalf("legacy provenance = %+v", messages[0].Provenance)
	}
	if err := db.AnnotateProvenance(messages, true); err != nil {
		t.Fatal(err)
	}
	if messages[0].Provenance.Status != "unavailable" {
		t.Fatalf("legacy verification status = %q", messages[0].Provenance.Status)
	}
}

func openSyncedTranscript(t *testing.T, root string) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Sync(root); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}
