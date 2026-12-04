package index

import (
	"path/filepath"
	"testing"
)

func TestActivityScopeMatchesEffectiveMetadataPrecedence(t *testing.T) {
	db, dir := newIndex(t, []msg{{"user", "needle child brief", 2}, {"assistant", "needle nested launch", 1}})
	path := filepath.Join(dir, "session-a.jsonl")
	if _, err := db.sql.Exec(`INSERT INTO activities(activityId,recordSourcePath,parentSourcePath,childSessionPath) VALUES('parent-activity','/parent.jsonl','/parent.jsonl',?)`, path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`UPDATE messages SET activityId='nested-activity',activityRole='start' WHERE id='session-a-1'`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, role, want string }{
		{"parent-activity", "child", "session-a-0"}, {"nested-activity", "start", "session-a-1"},
	} {
		got, err := db.Search(SearchOptions{Query: "needle", Scope: QueryScope{ActivityID: tc.id, ActivityRole: tc.role}})
		if err != nil || len(got) != 1 || got[0].ID != tc.want || got[0].ActivityID != tc.id || got[0].ActivityRole != tc.role {
			t.Fatalf("scope must match the returned metadata, not a shadowed fallback: %+v %v", got, err)
		}
	}
}
