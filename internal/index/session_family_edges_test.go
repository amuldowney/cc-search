package index

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestSessionFamilyDoesNotMergeDifferentUnknownIdentityPaths(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, r := range [][3]string{{"/a.jsonl", "a", "/unknown-a.jsonl"}, {"/b.jsonl", "b", "/unknown-b.jsonl"}, {"/unknown-a.jsonl", "", ""}, {"/unknown-b.jsonl", "", ""}} {
		if _, err := db.sql.Exec(`INSERT INTO sessions(sourcePath,sessionId,parentSession) VALUES(?,?,?)`, r[0], r[1], r[2]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.sessionFamilyIDs("a")
	if err != nil || !slices.Contains(got, "a") || slices.Contains(got, "b") {
		t.Fatalf("unrelated unknown paths merged through empty identity: %v %v", got, err)
	}
}

func TestSessionFamilyLinksCompressedActivitySourceAlias(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, r := range [][2]string{{"/parent.jsonl", "parent"}, {"/child.jsonl.zst", "child"}} {
		if _, err := db.sql.Exec(`INSERT INTO sessions(sourcePath,sessionId) VALUES(?,?)`, r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.sql.Exec(`INSERT INTO activities(activityId,recordSourcePath,parentSourcePath,parentSessionId,childSessionPath) VALUES('activity','/parent.jsonl','/parent.jsonl','parent','/child.jsonl')`); err != nil {
		t.Fatal(err)
	}
	got, err := db.sessionFamilyIDs("parent")
	if err != nil || !slices.Contains(got, "child") {
		t.Fatalf("compressed representation lost recorded activity link: %v %v", got, err)
	}
}
