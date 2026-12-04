package index

import (
	"path/filepath"
	"testing"
)

func TestAbsoluteScopeUsesCorrectHalfOpenMillisecondThresholds(t *testing.T) {
	dir := t.TempDir()
	writeRawTranscript(t, dir, "epoch", []string{
		`{"uuid":"minus","sessionId":"epoch","type":"assistant","timestamp":"1969-12-31T23:59:59.999Z","message":{"content":"scope needle"}}`,
		`{"uuid":"zero","sessionId":"epoch","type":"assistant","timestamp":"1970-01-01T00:00:00.000Z","message":{"content":"scope needle"}}`,
		`{"uuid":"one","sessionId":"epoch","type":"assistant","timestamp":"1970-01-01T00:00:00.001Z","message":{"content":"scope needle"}}`,
	})
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Sync(dir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ since, until, want string }{
		{"1970-01-01T00:00:00.0005Z", "1970-01-01T00:00:00.0015Z", "one"},
		{"1969-12-31T23:59:59.9995Z", "1970-01-01T00:00:00.0005Z", "zero"},
		{"1970-01-01T00:00:00.0001Z", "1970-01-01T00:00:00.0009Z", ""},
	} {
		t.Run(tc.since, func(t *testing.T) {
			scope, err := ParseQueryScope(&tc.since, &tc.until, nil, nil)
			if err != nil {
				t.Fatalf("nonempty precise interval rejected: %v", err)
			}
			hits, err := db.Search(SearchOptions{Query: "needle", Scope: scope, ProseOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(hits) != 0 {
					t.Fatalf("interval has no representable indexed millisecond, got %+v", hits)
				}
			} else if len(hits) != 1 || hits[0].ID != tc.want {
				t.Fatalf("wrong half-open threshold: %+v; want %s", hits, tc.want)
			}
		})
	}
}
