package index

import (
	"path/filepath"
	"testing"
)

func TestExpandContextExcludingFamilyDropsUnfilteredHits(t *testing.T) {
	root := t.TempDir()
	parentPath := writeTranscript(t, root, "root", []msg{
		{"user", "familyneedle parent", 5},
		{"assistant", "parent context", 4},
	})
	writeRawTranscript(t, root, "child", []string{
		`{"type":"session","id":"child","timestamp":"2026-08-25T00:00:00Z","parentSession":"` + parentPath + `","visibility":"attached"}`,
		`{"type":"message","id":"child-hit","timestamp":"2026-08-25T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"familyneedle child"}]}}`,
	})
	writeTranscript(t, root, "history", []msg{{"user", "familyneedle history", 1}})

	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	hits, err := db.Search(SearchOptions{Query: "familyneedle", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("search hits = %d, want parent, child and history", len(hits))
	}

	context, err := db.ExpandContextExcludingSessionFamily(hits, 2, 2, false, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(context) != 1 || context[0].Message.SessionID != "history" {
		t.Fatalf("family messages re-entered context expansion: %+v", context)
	}
}
