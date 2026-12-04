package index

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestMissingTranscriptReconcilesAllIndexedProjections(t *testing.T) {
	for _, mode := range []string{"refresh", "rebuild"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			indexPath := filepath.Join(t.TempDir(), "index.db")
			vanishingPath := filepath.Join(root, "vanishing.jsonl")
			writeRawTranscript(t, root, "vanishing", []string{
				`{"type":"session","version":3,"id":"shared-session","timestamp":"2026-08-25T02:34:00Z"}`,
				`{"type":"message","id":"vanishing-user","timestamp":"2026-08-25T02:34:01Z","message":{"role":"user","content":[{"type":"text","text":"vanishingbodyword"}]}}`,
				`{"type":"message","id":"vanishing-call","timestamp":"2026-08-25T02:34:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"vanishing-tool","name":"Bash","arguments":{"command":"vanishingcommandword"}}]}}`,
				`{"type":"message","id":"vanishing-result","timestamp":"2026-08-25T02:34:03Z","message":{"role":"toolResult","toolCallId":"vanishing-tool","toolName":"Bash","content":[{"type":"text","text":"vanishingoutputword"}]}}`,
				`{"type":"custom","customType":"pi:activity-started","id":"vanishing-start","parentId":"vanishing-call","timestamp":"2026-08-25T02:34:04Z","data":{"activityId":"vanishing-activity","kind":"agent","namespace":"test","status":"running","startedAt":1787625244000,"title":"vanishingactivityword"}}`,
			})
			writeRawTranscript(t, root, "survivor", []string{
				`{"type":"message","id":"survivor-message","sessionId":"shared-session","timestamp":"2026-08-25T02:34:05Z","message":{"role":"user","content":"survivormarkerword"}}`,
				`{"type":"message","id":"survivor-call","sessionId":"shared-session","timestamp":"2026-08-25T02:34:06Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"survivor-tool","name":"Bash","arguments":{"command":"survivingcommandword"}}]}}`,
				`{"type":"message","id":"survivor-result","sessionId":"shared-session","timestamp":"2026-08-25T02:34:07Z","message":{"role":"toolResult","toolCallId":"survivor-tool","toolName":"Bash","content":[{"type":"text","text":"survivingoutputword"}]}}`,
			})
			writeRawTranscript(t, root, "parent", []string{
				`{"type":"session","version":3,"id":"parent-session","timestamp":"2026-08-25T02:34:00Z"}`,
				`{"type":"message","id":"parent-call","timestamp":"2026-08-25T02:34:01Z","message":{"role":"assistant","content":"launching child"}}`,
				`{"type":"custom","customType":"pi:activity-started","id":"parent-start","parentId":"parent-call","timestamp":"2026-08-25T02:34:02Z","data":{"activityId":"parent-activity","kind":"agent","namespace":"test","status":"running","startedAt":1787625242000,"title":"preserved parent activity"}}`,
				fmt.Sprintf(`{"type":"custom","customType":"pi:activity-linked","id":"parent-link","parentId":"parent-start","timestamp":"2026-08-25T02:34:03Z","data":{"activityId":"parent-activity","sessionFile":%q}}`, vanishingPath),
			})

			db, err := Open(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Sync(root); err != nil {
				t.Fatal(err)
			}

			if n := commandCount(t, db, "vanishingcommandword", "arguments"); n != 1 {
				t.Fatalf("before removal, command argument matches = %d, want 1", n)
			}
			if n := commandCount(t, db, "vanishingoutputword", "output"); n != 1 {
				t.Fatalf("before removal, command output matches = %d, want 1", n)
			}
			var survivorLinks int
			if err := db.sql.QueryRow(`SELECT count(*) FROM tool_results r JOIN tool_invocations i ON i.invocationId = r.invocationId
				WHERE r.messageId = (SELECT id FROM messages WHERE entryId = 'survivor-result')
				AND i.messageId = (SELECT id FROM messages WHERE entryId = 'survivor-call')`).Scan(&survivorLinks); err != nil || survivorLinks != 1 {
				t.Fatalf("before removal, shared-session survivor tool link count = %d, err=%v", survivorLinks, err)
			}
			var activityCount int
			if err := db.sql.QueryRow(`SELECT count(*) FROM activities WHERE activityId = 'vanishing-activity'`).Scan(&activityCount); err != nil || activityCount != 1 {
				t.Fatalf("before removal, vanishing activity count = %d, err=%v", activityCount, err)
			}
			messageIDs := sourceMessageIDs(t, db, vanishingPath)
			if len(messageIDs) == 0 {
				t.Fatal("fixture did not index any vanishing-source messages")
			}
			if err := os.Remove(vanishingPath); err != nil {
				t.Fatal(err)
			}

			switch mode {
			case "refresh":
				if err := db.ReleaseLifecycleLock(); err != nil {
					t.Fatal(err)
				}
				if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err != nil {
					t.Fatal(err)
				}
			case "rebuild":
				if _, err := db.Rebuild(root, ""); err != nil {
					t.Fatal(err)
				}
			}

			if got, err := db.Search(SearchOptions{Query: "vanishingbodyword"}); err != nil || len(got) != 0 {
				t.Fatalf("removed source remains in message FTS: results=%+v err=%v", got, err)
			}
			if got, err := db.Search(SearchOptions{Query: "survivormarkerword", SessionID: "shared-session"}); err != nil || len(got) != 1 {
				t.Fatalf("shared-session survivor = %+v, err=%v; want one unaffected source", got, err)
			}
			if err := db.sql.QueryRow(`SELECT count(*) FROM tool_results r JOIN tool_invocations i ON i.invocationId = r.invocationId
				WHERE r.messageId = (SELECT id FROM messages WHERE entryId = 'survivor-result')
				AND i.messageId = (SELECT id FROM messages WHERE entryId = 'survivor-call')`).Scan(&survivorLinks); err != nil || survivorLinks != 1 {
				t.Errorf("shared-session survivor tool link count = %d, err=%v; want 1", survivorLinks, err)
			}
			for _, table := range []string{"messages", "sessions", "source_projections", "files", "file_evidence", "source_records"} {
				var count int
				column := "sourcePath"
				if table == "files" || table == "file_evidence" {
					column = "path"
				}
				query := fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s = ?`, table, column)
				if err := db.sql.QueryRow(query, vanishingPath).Scan(&count); err != nil || count != 0 {
					t.Errorf("%s retains removed source: count=%d err=%v", table, count, err)
				}
			}
			for _, table := range []string{"message_projections", "tool_invocations", "tool_results"} {
				var count int
				query := fmt.Sprintf(`SELECT count(*) FROM %s WHERE messageId IN (%s)`, table, placeholders(len(messageIDs)))
				args := make([]any, len(messageIDs))
				for i, id := range messageIDs {
					args[i] = id
				}
				if err := db.sql.QueryRow(query, args...).Scan(&count); err != nil || count != 0 {
					t.Errorf("%s retains removed source messages: count=%d err=%v", table, count, err)
				}
			}
			if err := db.sql.QueryRow(`SELECT count(*) FROM activities WHERE activityId = 'vanishing-activity'`).Scan(&activityCount); err != nil || activityCount != 0 {
				t.Errorf("removed activity count = %d, err=%v; want 0", activityCount, err)
			}
			if n := commandCount(t, db, "vanishingcommandword", "arguments"); n != 0 {
				t.Errorf("removed command arguments still searchable: %d results", n)
			}
			if n := commandCount(t, db, "vanishingoutputword", "output"); n != 0 {
				t.Errorf("removed command output still searchable: %d results", n)
			}
			var parentChildPath, parentTitle string
			if err := db.sql.QueryRow(`SELECT childSessionPath, title FROM activities WHERE activityId = 'parent-activity'`).Scan(&parentChildPath, &parentTitle); err != nil {
				t.Fatalf("unaffected parent's valid activity was removed: %v", err)
			}
			if parentChildPath != vanishingPath || parentTitle != "preserved parent activity" {
				t.Errorf("parent activity = path %q title %q; want its original child relationship and title", parentChildPath, parentTitle)
			}
		})
	}
}

func TestRefreshDoesNotPruneMissingRootOrIncompleteScan(t *testing.T) {
	t.Run("missing root", func(t *testing.T) {
		root := t.TempDir()
		indexPath := filepath.Join(t.TempDir(), "index.db")
		writeTranscript(t, root, "old", []msg{{"user", "missingrootpreservesnapshot", 1}})
		if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err != nil {
			t.Fatalf("missing roots remain intentionally ignored by refresh: %v", err)
		}
		reader, err := OpenReader(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		got, err := reader.Search(SearchOptions{Query: "missingrootpreservesnapshot"})
		if err != nil || len(got) != 1 {
			t.Fatalf("missing root changed prior snapshot: results=%+v err=%v", got, err)
		}
	})

	t.Run("failed file transaction", func(t *testing.T) {
		root := t.TempDir()
		indexPath := filepath.Join(t.TempDir(), "index.db")
		missingPath := writeTranscript(t, root, "old", []msg{{"user", "failedscanpreservessnapshot", 1}})
		if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(missingPath); err != nil {
			t.Fatal(err)
		}
		writeTranscript(t, root, "new", []msg{{"user", "insertmustfail", 1}})
		writer, err := Open(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.sql.Exec(`CREATE TRIGGER fail_reconcile_test BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'injected indexing failure'); END`); err != nil {
			writer.Close()
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "injected indexing failure") {
			t.Fatalf("refresh error = %v, want injected indexing failure", err)
		}
		reader, err := OpenReader(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		got, err := reader.Search(SearchOptions{Query: "failedscanpreservessnapshot"})
		reader.Close()
		if err != nil || len(got) != 1 {
			t.Fatalf("incomplete scan changed prior snapshot: results=%+v err=%v", got, err)
		}
		writer, err = Open(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.sql.Exec(`DROP TRIGGER fail_reconcile_test`); err != nil {
			writer.Close()
			t.Fatal(err)
		}
		writer.Close()
		if _, err := Refresh(indexPath, []string{root}, RefreshOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		reader, err = OpenReader(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		got, err = reader.Search(SearchOptions{Query: "failedscanpreservessnapshot"})
		if err != nil || len(got) != 0 {
			t.Fatalf("complete scan did not reconcile missing source: results=%+v err=%v", got, err)
		}
	})
}

func TestMissingTranscriptReconciliationIsRootScopedAcrossOverlap(t *testing.T) {
	parent := t.TempDir()
	nested := filepath.Join(parent, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	unrelated := t.TempDir()
	parentPath := writeTranscript(t, parent, "parent-source", []msg{{"user", "parentrootmarker", 1}})
	nestedPath := writeTranscript(t, nested, "nested-source", []msg{{"user", "nestedrootmarker", 1}})
	unrelatedPath := writeTranscript(t, unrelated, "other-source", []msg{{"user", "unrelatedrootmarker", 1}})
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Sync(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Sync(unrelated); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{parentPath, nestedPath, unrelatedPath} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Sync(nested); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, parentPath, true)
	assertSourcePresence(t, db, nestedPath, false)
	assertSourcePresence(t, db, unrelatedPath, true)

	if _, err := db.Sync(unrelated); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, parentPath, true)
	assertSourcePresence(t, db, unrelatedPath, false)

	if _, err := db.Sync(parent); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, parentPath, false)
}

func TestScopedRebuildDoesNotReconcileOtherSessions(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(t.TempDir(), "index.db")
	missingPath := writeTranscript(t, root, "session-a", []msg{{"user", "scopedmissingmarker", 1}})
	writeTranscript(t, root, "session-b", []msg{{"user", "scopedrebuildsurvivor", 1}})
	db, err := Open(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(missingPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Rebuild(root, "session-b"); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, missingPath, true)
	if got, err := db.Search(SearchOptions{Query: "scopedrebuildsurvivor"}); err != nil || len(got) != 1 {
		t.Fatalf("scoped rebuild changed selected session: results=%+v err=%v", got, err)
	}
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, missingPath, false)
}

func TestMissingCompressedSourceReconcilesAfterSiblingTransitionAndPreservesSharedSession(t *testing.T) {
	root := t.TempDir()
	plainPath := filepath.Join(root, "rollout-shared-session.jsonl")
	compressedPath := plainPath + ".zst"
	compressedBody := strings.Join([]string{
		`{"timestamp":"2026-08-01T00:00:00Z","type":"session_meta","payload":{"id":"shared-session","cwd":"/work"}}`,
		`{"timestamp":"2026-08-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","id":"compressedversionword","content":[{"type":"input_text","text":"compressedversionword"}]}}`,
	}, "\n") + "\n"
	writeZstdTranscript(t, compressedPath, compressedBody)
	otherPath := filepath.Join(root, "other-shared-session.jsonl")
	if err := os.WriteFile(otherPath, []byte(strings.Join([]string{
		`{"timestamp":"2026-08-01T00:00:00Z","type":"session_meta","payload":{"id":"shared-session","cwd":"/work"}}`,
		`{"timestamp":"2026-08-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","id":"othersessionfileword","content":[{"type":"input_text","text":"othersessionfileword"}]}}`,
	}, "\n")+"\n"), 0o644); err != nil {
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
	assertSourcePresence(t, db, compressedPath, true)

	plainBody := strings.ReplaceAll(compressedBody, "compressedversionword", "plainversionword")
	if err := os.WriteFile(plainPath, []byte(plainBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, plainPath, true)
	assertSourcePresence(t, db, compressedPath, false)
	if got, err := db.Search(SearchOptions{Query: "plainversionword"}); err != nil || len(got) != 1 {
		t.Fatalf("plain sibling did not replace compressed source: results=%+v err=%v", got, err)
	}

	if err := os.Remove(plainPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, compressedPath, true)
	assertSourcePresence(t, db, plainPath, false)
	if got, err := db.Search(SearchOptions{Query: "compressedversionword"}); err != nil || len(got) != 1 {
		t.Fatalf("compressed sibling did not replace plain source: results=%+v err=%v", got, err)
	}

	if err := os.Remove(compressedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Sync(root); err != nil {
		t.Fatal(err)
	}
	assertSourcePresence(t, db, compressedPath, false)
	if got, err := db.Search(SearchOptions{Query: "compressedversionword"}); err != nil || len(got) != 0 {
		t.Fatalf("missing compressed source remains indexed: results=%+v err=%v", got, err)
	}
	if got, err := db.Search(SearchOptions{Query: "othersessionfileword", SessionID: "shared-session"}); err != nil || len(got) != 1 {
		t.Fatalf("other file with shared session ID was lost: results=%+v err=%v", got, err)
	}
}

func writeZstdTranscript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(file)
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, err := encoder.Write([]byte(body)); err != nil {
		encoder.Close()
		file.Close()
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func commandCount(t *testing.T, db *DB, query, match string) int {
	t.Helper()
	commands, err := db.Commands(CommandOptions{Query: query, Match: match})
	if err != nil {
		t.Fatalf("search commands for %q: %v", query, err)
	}
	return len(commands)
}

func assertSourcePresence(t *testing.T, db *DB, path string, want bool) {
	t.Helper()
	var count int
	if err := db.sql.QueryRow(`SELECT count(*) FROM files WHERE path = ?`, path).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if (count == 1) != want {
		t.Errorf("source %q present=%v, want %v (files count=%d)", path, count == 1, want, count)
	}
}

func sourceMessageIDs(t *testing.T, db *DB, path string) []string {
	t.Helper()
	rows, err := db.sql.Query(`SELECT id FROM messages WHERE sourcePath = ?`, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
