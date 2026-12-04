package index

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/amuldowney/cc-search/internal/transcript"
)

const provenanceSchema = `
CREATE TABLE IF NOT EXISTS file_evidence (
  path         TEXT PRIMARY KEY,
  sourceSHA256 TEXT NOT NULL,
  platform     TEXT NOT NULL,
  coverage     TEXT NOT NULL
);

-- One small locator per physical source line. Raw transcript payloads remain
-- outside SQLite; this table is only sufficient for provenance and ancestry.
CREATE TABLE IF NOT EXISTS source_records (
  sourcePath   TEXT NOT NULL,
  line         INTEGER NOT NULL,
  entryId      TEXT,
  parentEntryId TEXT,
  parentKnown  INTEGER NOT NULL,
  recordType   TEXT NOT NULL,
  recordSHA256 TEXT NOT NULL,
  messageID    TEXT,
  PRIMARY KEY(sourcePath, line)
);
CREATE INDEX IF NOT EXISTS idx_source_records_entry ON source_records(sourcePath, entryId);
CREATE INDEX IF NOT EXISTS idx_source_records_message ON source_records(messageID);
`

// migrateProvenance adds the version 10 source-evidence tables without reading
// or rebuilding transcripts or changing the existing message/FTS read models.
func migrateProvenance(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version == schemaVersion {
		return nil
	}
	if version != 9 {
		return fmt.Errorf("provenance migration requires schema version 9, got %d", version)
	}
	if _, err := tx.Exec(provenanceSchema); err != nil {
		return fmt.Errorf("create provenance schema: %w", err)
	}
	if _, err := tx.Exec(`PRAGMA user_version = 10`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit provenance migration: %w", err)
	}
	return nil
}

type provenanceRow struct {
	id, entryID, sourcePath                 string
	line                                    sql.NullInt64
	parentEntryID, recordType, recordSHA256 sql.NullString
	platform, sourceSHA256, coverage        sql.NullString
}

// AnnotateProvenance batch-loads source evidence for messages. Without verify,
// this is an index-only operation; source files are opened only on explicit
// verification requests.
func (d *DB) AnnotateProvenance(messages []transcript.Message, verify bool) error {
	if len(messages) == 0 {
		return nil
	}
	byID := make(map[string][]int, len(messages))
	ids := make([]string, 0, len(messages))
	for i := range messages {
		if messages[i].ID == "" {
			continue
		}
		if _, exists := byID[messages[i].ID]; !exists {
			ids = append(ids, messages[i].ID)
		}
		byID[messages[i].ID] = append(byID[messages[i].ID], i)
	}
	if len(ids) == 0 {
		return nil
	}

	rowsByID := make(map[string]provenanceRow, len(ids))
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		placeholders := strings.TrimSuffix(strings.Repeat("?,", end-start), ",")
		args := make([]any, 0, end-start)
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		rows, err := d.sql.Query(`SELECT m.id, m.entryId, m.sourcePath,
			r.line, r.parentEntryId, r.recordType, r.recordSHA256,
			f.platform, f.sourceSHA256, f.coverage
			FROM messages m
			LEFT JOIN source_records r ON r.messageID = m.id
			LEFT JOIN file_evidence f ON f.path = m.sourcePath
			WHERE m.id IN (`+placeholders+`)`, args...)
		if err != nil {
			return fmt.Errorf("load provenance metadata: %w", err)
		}
		for rows.Next() {
			var row provenanceRow
			if err := rows.Scan(&row.id, &row.entryID, &row.sourcePath, &row.line,
				&row.parentEntryID, &row.recordType, &row.recordSHA256,
				&row.platform, &row.sourceSHA256, &row.coverage); err != nil {
				rows.Close()
				return fmt.Errorf("read provenance metadata: %w", err)
			}
			rowsByID[row.id] = row
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read provenance metadata: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	for id, indices := range byID {
		row, found := rowsByID[id]
		for _, index := range indices {
			msg := &messages[index]
			prov := &transcript.Provenance{EntryID: msg.EntryID, Status: "unindexed",
				Coverage: transcript.ProvenanceCoverage}
			if found {
				prov.SourcePath = row.sourcePath
				prov.EntryID = row.entryID
				if row.line.Valid {
					prov.Line = int(row.line.Int64)
				}
				if row.parentEntryID.Valid {
					prov.ParentEntryID = row.parentEntryID.String
				}
				if row.recordType.Valid {
					prov.RecordType = row.recordType.String
				}
				if row.recordSHA256.Valid {
					prov.RecordSHA256 = row.recordSHA256.String
				}
				if row.platform.Valid {
					prov.Platform = row.platform.String
				}
				if row.sourceSHA256.Valid {
					prov.SourceSHA256 = row.sourceSHA256.String
				}
				if row.coverage.Valid {
					prov.Coverage = row.coverage.String
				}
				if row.line.Valid && row.recordSHA256.Valid && row.sourceSHA256.Valid {
					prov.Status = "indexed"
				}
			}
			msg.Provenance = prov
		}
	}
	if !verify {
		return nil
	}

	verified := make(map[string]string)
	for _, id := range ids {
		for _, index := range byID[id] {
			prov := messages[index].Provenance
			if prov == nil || prov.Status != "indexed" || prov.SourcePath == "" {
				if prov != nil {
					prov.Status = "unavailable"
				}
				continue
			}
			status, done := verified[prov.SourcePath]
			if !done {
				digest, err := digestTranscript(prov.SourcePath)
				switch {
				case err != nil:
					status = "unavailable"
				case digest != prov.SourceSHA256:
					status = "changed"
				default:
					status = "verified"
				}
				verified[prov.SourcePath] = status
			}
			prov.Status = status
		}
	}
	return nil
}

func digestTranscript(path string) (string, error) {
	file, err := openTranscript(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash source %s: %w", path, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// scanLinePreservingCarriageReturn mirrors Scanner's line split while retaining
// a carriage return that is part of the exact source record bytes.
func scanLinePreservingCarriageReturn(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
