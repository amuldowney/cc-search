package index

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReconciliationPreservesRowsIfRootDisappearsAfterWalk(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "gone", []msg{{"user", "preserveifrootdisappears", 1}})
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	// This is the boundary between a completed enumeration and its missing-file
	// sweep: disappearance of the root is not evidence of intentional deletion.
	if err := db.reconcileMissingFiles(root, map[string]struct{}{}); err == nil {
		t.Fatal("missing root accepted as a complete scan")
	}
	hits, err := db.Search(SearchOptions{Query: "preserveifrootdisappears"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("unavailable root pruned prior evidence: %+v %v", hits, err)
	}
}
