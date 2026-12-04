// Package index stores transcript messages in a SQLite database with an FTS5
// index and answers memory-refresh and concept-research queries against it.
package index

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mattn/go-sqlite3"

	"github.com/amuldowney/cc-search/internal/redact"
	"github.com/amuldowney/cc-search/internal/transcript"
)

// schemaVersion is bumped whenever the tables change. Versions 7 through 9
// upgrade through additive read-projection, command-search, and evidence migrations.
const schemaVersion = 10

// SchemaVersion is the current derived-index schema version.
const SchemaVersion = schemaVersion

var (
	errSchemaMismatch = errors.New("incompatible index schema")
	errNewerSchema    = errors.New("index schema is newer than this binary")
)

const schema = `
CREATE TABLE IF NOT EXISTS messages (
  id           TEXT PRIMARY KEY,
  entryId      TEXT NOT NULL,
  sourcePath   TEXT NOT NULL,
  sessionId    TEXT,
  timestamp    INTEGER,
  type         TEXT,
  content      TEXT,
  prose        TEXT,
  charCount    INTEGER,
  activityId   TEXT,
  activityRole TEXT,
  toolCalls    TEXT,
  toolResults  TEXT
);

-- content is everything (tool calls, command output); prose is only what was
-- actually said, so a search can skip matches that live in tool arguments.
--
-- The porter stemmer folds inflected forms together, so "cache" finds
-- "caching" and "deploy" finds "deployed". Identifiers are unaffected: there
-- is nothing to stem in display.cpp or 192.168.1.112, and measurement over the
-- real corpus showed their hit counts unchanged.
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  content,
  prose,
  content=messages,
  content_rowid=rowid,
  tokenize='porter unicode61'
);

CREATE INDEX IF NOT EXISTS idx_session_time ON messages(sessionId, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_source_path ON messages(sourcePath);

-- Session headers are metadata, not searchable messages. Attached sessions are
-- retained here so child activity transcripts can be linked back to parents.
CREATE TABLE IF NOT EXISTS sessions (
  sourcePath       TEXT PRIMARY KEY,
  sessionId        TEXT NOT NULL,
  parentSession    TEXT,
  cwd              TEXT,
  visibility       TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_id ON sessions(sessionId);

-- Durable activity markers live in the parent session. The child transcript is
-- linked by path and resolved to its session id through the sessions table.
CREATE TABLE IF NOT EXISTS activities (
  activityId        TEXT PRIMARY KEY,
  recordSourcePath  TEXT NOT NULL,
  parentSourcePath  TEXT NOT NULL,
  parentSessionId   TEXT,
  parentActivityId  TEXT,
  childSessionPath  TEXT,
  status            TEXT,
  startedAt         INTEGER,
  completedAt       INTEGER,
  kind              TEXT,
  namespace         TEXT,
  title             TEXT,
  description       TEXT,
  model             TEXT,
  effort            TEXT,
  resultSummary     TEXT,
  toolUses          INTEGER,
  startEntryId      TEXT,
  startParentId     TEXT,
  linkedEntryId     TEXT,
  terminalEntryId   TEXT,
  terminalParentId  TEXT
);
CREATE INDEX IF NOT EXISTS idx_activities_parent_session ON activities(parentSessionId);
CREATE INDEX IF NOT EXISTS idx_activities_child_path ON activities(childSessionPath);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, content, prose) VALUES (new.rowid, new.content, new.prose);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, content, prose)
    VALUES ('delete', old.rowid, old.content, old.prose);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, content, prose)
    VALUES ('delete', old.rowid, old.content, old.prose);
  INSERT INTO messages_fts(rowid, content, prose) VALUES (new.rowid, new.content, new.prose);
END;

-- Tracks the mtime/size of each indexed transcript so a rescan only touches
-- files that actually changed.
CREATE TABLE IF NOT EXISTS files (
  path  TEXT PRIMARY KEY,
  mtime INTEGER,
  size  INTEGER
);
` + projectionSchema + commandSearchSchema + provenanceSchema

// DB is an open index database.
type DB struct {
	sql            *sql.DB
	lifecycle      *lifecycleLock
	path           string
	readerSnapshot bool
}

// SyncStats reports what a Sync changed.
type SyncStats struct {
	SessionsIndexed int
	MessagesIndexed int
	FilesSkipped    int
}

// LastOptions selects the most recent messages.
type LastOptions struct {
	N         int
	Hours     int
	SessionID string
	CWD       string
	Type      string
	Scope     QueryScope
	ProseOnly bool
	// PreviewLength uses cached bodies up to 512 runes; zero or larger values use full bodies.
	PreviewLength int
}

// SearchOptions selects messages matching a full-text query.
type SearchOptions struct {
	Query          string
	Limit          int
	WindowMessages int
	WindowHours    int
	SessionID      string
	// ExcludeSessionID removes one session unless SessionID explicitly selects it.
	ExcludeSessionID string
	// ExcludeSessionFamilyID removes the recorded connected family containing
	// this session unless SessionID explicitly selects a session.
	ExcludeSessionFamilyID string
	Type                   string
	ProseOnly              bool
	// Any matches messages containing any term rather than all of them.
	Any bool
	// Raw passes Query to FTS5 untouched, so it may use OR, NOT, NEAR,
	// grouping and phrases. Punctuation must then be quoted by the caller.
	Raw bool
	// CWD restricts results to transcripts whose recorded working directory exactly matches.
	CWD string
	// PerSession limits each session before the overall Limit; zero means no cap.
	PerSession int
	// Scope restricts messages by absolute time and explicit caller exclusions.
	Scope QueryScope
	// ReduceNoise demotes copied skill frontmatter and echoed cc-search response JSON.
	ReduceNoise bool
	// MatchOffsets hydrates source-view match spans only for selected full-body hits.
	MatchOffsets bool
	// PreviewLength uses cached bodies up to 512 runes; zero or larger values use full bodies.
	PreviewLength int
}

// Open opens (creating if needed) the index at path and holds the lifecycle
// lock until ReleaseLifecycleLock or Close is called. Callers should release
// it after synchronization and before running normal queries.
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	lifecycle, err := acquireLifecycleLock(path)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*DB, error) {
		return nil, errors.Join(err, lifecycle.Close())
	}

	db, err := open(path)
	if err == nil {
		db.lifecycle = lifecycle
		db.path = path
		return db, nil
	}
	if !shouldRebuild(err) {
		return fail(err)
	}

	if err := removeDatabaseFiles(path); err != nil {
		return fail(err)
	}
	db, err = open(path)
	if err != nil {
		return fail(err)
	}
	db.lifecycle = lifecycle
	db.path = path
	return db, nil
}

func removeDatabaseFiles(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("discard index %q: %w", path, err)
		}
	}
	return nil
}

func shouldRebuild(err error) bool {
	if errors.Is(err, errSchemaMismatch) {
		return true
	}
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code {
	case sqlite3.ErrCorrupt, sqlite3.ErrNotADB, sqlite3.ErrFormat:
		return true
	default:
		return false
	}
}

func open(path string) (*DB, error) {
	dsn, err := sqliteDSN(path, false)
	if err != nil {
		return nil, err
	}
	handle, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}

	var version int
	if err := handle.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		handle.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	empty, err := isEmpty(handle)
	if err != nil {
		handle.Close()
		return nil, fmt.Errorf("check schema contents: %w", err)
	}
	if version != schemaVersion && version != 7 && version != 8 && version != 9 && !empty {
		handle.Close()
		if version > schemaVersion {
			return nil, fmt.Errorf("%w: index has schema version %d, but this binary supports %d; deploy a newer cc-search",
				errNewerSchema, version, schemaVersion)
		}
		return nil, fmt.Errorf("%w: index has schema version %d, want %d",
			errSchemaMismatch, version, schemaVersion)
	}

	// Persist WAL once; already-configured opens must not take a write lock.
	var journalMode string
	if err := handle.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		handle.Close()
		return nil, fmt.Errorf("read journal mode: %w", err)
	}
	if journalMode != "wal" {
		if _, err := handle.Exec(`PRAGMA journal_mode = WAL`); err != nil {
			handle.Close()
			return nil, fmt.Errorf("enable WAL: %w", err)
		}
	}
	if version == 7 && !empty {
		if err := migrateReadProjections(handle); err != nil {
			handle.Close()
			return nil, fmt.Errorf("migrate read projections: %w", err)
		}
		version = 8
	}
	if version == 8 && !empty {
		if err := migrateCommandSearch(handle); err != nil {
			handle.Close()
			return nil, fmt.Errorf("migrate command search: %w", err)
		}
		version = 9
	}
	if version == 9 && !empty {
		if err := migrateProvenance(handle); err != nil {
			handle.Close()
			return nil, fmt.Errorf("migrate provenance: %w", err)
		}
	}
	if empty {
		if _, err := handle.Exec(schema); err != nil {
			handle.Close()
			return nil, fmt.Errorf("create schema: %w", err)
		}
		if _, err := handle.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
			handle.Close()
			return nil, fmt.Errorf("set schema version: %w", err)
		}
	}
	// Full integrity checking is intentionally not done here. This function
	// runs before every CLI query, and quick_check scans the entire database
	// (including the large FTS tables). `doctor` calls DB.Check explicitly.
	return &DB{sql: handle}, nil
}

// isEmpty reports whether the database has no tables yet, which is how a
// freshly created file is told apart from one written by another version.
func isEmpty(handle *sql.DB) (bool, error) {
	var tables int
	if err := handle.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table'`).
		Scan(&tables); err != nil {
		return false, err
	}
	return tables == 0, nil
}

// ReleaseLifecycleLock releases the cross-process lock after synchronization.
// It is safe to call more than once.
func (d *DB) ReleaseLifecycleLock() error {
	if d == nil || d.lifecycle == nil {
		return nil
	}
	err := d.lifecycle.Close()
	d.lifecycle = nil
	return err
}

// WithLifecycleLock runs fn while holding the cross-process lifecycle lock.
// Reuse Open's initial lock when it is still held; otherwise acquire the
// path-specific lock for the duration of the callback.
func (d *DB) WithLifecycleLock(fn func() error) (err error) {
	if d.lifecycle != nil {
		return fn()
	}
	lifecycle, err := acquireLifecycleLock(d.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lifecycle.Close()) }()
	return fn()
}

// Close releases the database handle and any lifecycle lock still held.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var rollbackErr error
	if d.readerSnapshot {
		_, rollbackErr = d.sql.Exec(`ROLLBACK`)
		d.readerSnapshot = false
	}
	return errors.Join(rollbackErr, d.sql.Close(), d.ReleaseLifecycleLock())
}

// Sync indexes any transcript file in dir that changed since the last sync.
func (d *DB) Sync(dir string) (SyncStats, error) {
	return d.sync(dir, "", false)
}

// Rebuild discards the index and rebuilds it from dir. When sessionID is
// non-empty only that session is rebuilt.
func (d *DB) Rebuild(dir, sessionID string) (SyncStats, error) {
	return d.sync(dir, sessionID, true)
}

// CountContentMatches checks indexed message content without returning any
// content. It is used by transcript redaction to verify that the recent slice
// of SQLite/FTS no longer contains detected credentials.
func (d *DB) CountContentMatches(since time.Time, secretValues []string) (int, error) {
	rows, err := d.sql.Query(`SELECT content FROM messages WHERE timestamp >= ?`, since.UnixMilli())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	matches := 0
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return 0, err
		}
		matches += redact.CountMatches(content, secretValues)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return matches, nil
}

func (d *DB) sync(dir, sessionID string, force bool) (SyncStats, error) {
	var stats SyncStats

	rootInfo, err := os.Lstat(dir)
	if err != nil {
		return stats, fmt.Errorf("read transcript dir: %w", err)
	}
	if !rootInfo.IsDir() {
		return stats, fmt.Errorf("read transcript dir: %q is not a directory", dir)
	}
	rootPath, err := filepath.Abs(dir)
	if err != nil {
		return stats, fmt.Errorf("resolve transcript dir: %w", err)
	}
	rootPath = filepath.Clean(rootPath)
	seenPaths := make(map[string]struct{})

	// Walk recursively: pi and Codex both keep transcripts below nested
	// session roots. Missing-source reconciliation is only safe after this
	// complete walk succeeds.
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !isTranscriptFile(entry.Name()) {
			return nil
		}
		// Codex keeps cold rollouts as .jsonl.zst. When both representations
		// briefly exist, prefer the plain file just as Codex does.
		if strings.HasSuffix(entry.Name(), ".jsonl.zst") {
			plain := strings.TrimSuffix(path, ".zst")
			if _, statErr := os.Stat(plain); statErr == nil {
				return nil
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				return statErr
			}
		}
		session := transcriptSessionName(entry.Name())
		if sessionID != "" && !sessionMatches(session, sessionID) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			// A file that vanishes or becomes inaccessible during enumeration
			// makes this scan incomplete; preserve the previous snapshot.
			return err
		}
		canonicalPath, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		seenPaths[canonicalPath] = struct{}{}
		if !force && !d.changed(canonicalPath, info) {
			stats.FilesSkipped++
			return nil
		}
		n, err := d.indexFile(canonicalPath, session, info)
		if err != nil {
			return err
		}
		stats.SessionsIndexed++
		stats.MessagesIndexed += n
		return nil
	})
	if err != nil {
		return stats, fmt.Errorf("read transcript dir: %w", err)
	}
	if sessionID == "" {
		if err := checkScannedRoot(rootPath, rootInfo); err != nil {
			return stats, err
		}
		if err := d.reconcileMissingFiles(rootPath, seenPaths); err != nil {
			return stats, err
		}
	}
	if err := d.reconcileAttachedActivities(); err != nil {
		return stats, err
	}
	return stats, nil
}

// reconcileMissingFiles removes rows only for previously indexed sources that
// are absent beneath rootPath after a complete full-root scan. It intentionally
// leaves present-but-unrecognized files and sources owned by other roots alone.
func (d *DB) reconcileMissingFiles(rootPath string, seenPaths map[string]struct{}) error {
	rootInfo, err := os.Lstat(rootPath)
	if err != nil || !rootInfo.IsDir() {
		return fmt.Errorf("transcript root unavailable before reconciliation: %q", rootPath)
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT path FROM files`)
	if err != nil {
		return fmt.Errorf("read indexed sources for reconciliation: %w", err)
	}
	var candidates []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			rows.Close()
			return fmt.Errorf("read indexed source path: %w", err)
		}
		inside, err := pathWithinRoot(path, rootPath)
		if err != nil {
			rows.Close()
			return fmt.Errorf("check indexed source ownership: %w", err)
		}
		if !inside {
			continue
		}
		if _, seen := seenPaths[path]; seen {
			continue
		}
		candidates = append(candidates, path)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read indexed source paths: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close indexed source paths: %w", err)
	}

	affectedSessions := make(map[string]struct{})
	for _, path := range candidates {
		_, err := os.Lstat(path)
		if err == nil {
			// A complete walk may legitimately omit an extant non-transcript
			// path (for example, after a filename extension change).
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check indexed source %q: %w", path, err)
		}

		messages, err := tx.Query(`SELECT DISTINCT COALESCE(sessionId, '') FROM messages WHERE sourcePath = ?`, path)
		if err != nil {
			return fmt.Errorf("read sessions for missing source: %w", err)
		}
		for messages.Next() {
			var session string
			if err := messages.Scan(&session); err != nil {
				messages.Close()
				return fmt.Errorf("read session for missing source: %w", err)
			}
			if session != "" {
				affectedSessions[session] = struct{}{}
			}
		}
		if err := messages.Err(); err != nil {
			messages.Close()
			return fmt.Errorf("read sessions for missing source: %w", err)
		}
		if err := messages.Close(); err != nil {
			return fmt.Errorf("close sessions for missing source: %w", err)
		}
		if err := deleteTranscriptRows(tx, path); err != nil {
			return fmt.Errorf("delete missing transcript %q: %w", path, err)
		}
	}
	for _, session := range readDistinct(affectedSessions) {
		if err := rebuildToolLinks(tx, session); err != nil {
			return fmt.Errorf("rebuild tool links after source reconciliation: %w", err)
		}
	}
	if err := checkScannedRoot(rootPath, rootInfo); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit missing-source reconciliation: %w", err)
	}
	return nil
}

// A disappearing or replaced root (including an unmounted storage root) is not
// proof that each of its previously indexed files was intentionally deleted.
func checkScannedRoot(root string, scanned os.FileInfo) error {
	current, err := os.Lstat(root)
	if err != nil || !current.IsDir() || !os.SameFile(scanned, current) {
		return fmt.Errorf("transcript root changed or unavailable during scan: %q", root)
	}
	return nil
}

func pathWithinRoot(path, root string) (bool, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	relative, err := filepath.Rel(root, absolute)
	if err != nil {
		return false, err
	}
	return relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)), nil
}

// reconcileAttachedActivities preserves the relationship even when a child
// file is present but its parent activity markers are unavailable or old.
func (d *DB) reconcileAttachedActivities() error {
	_, err := d.sql.Exec(`
		INSERT OR IGNORE INTO activities (
			activityId, recordSourcePath, parentSourcePath, childSessionPath, status)
		SELECT child.sessionId, child.sourcePath, child.parentSession, child.sourcePath, 'running'
		FROM sessions child
		WHERE child.visibility = 'attached'
		  AND child.parentSession IS NOT NULL
		  AND child.parentSession != ''
		  AND NOT EXISTS (
			SELECT 1 FROM activities activity
			WHERE activity.childSessionPath = child.sourcePath
		  )`)
	if err != nil {
		return fmt.Errorf("reconcile attached activities: %w", err)
	}
	return nil
}

// sessionMatches reports whether a filename-derived session name is the one
// asked for. pi filenames are <timestamp>_<uuid>, while Codex rollout names
// commonly use hyphens before the session UUID.
func sessionMatches(session, sessionID string) bool {
	return session == sessionID || strings.HasSuffix(session, "_"+sessionID) ||
		strings.HasSuffix(session, "-"+sessionID)
}

func isTranscriptFile(name string) bool {
	return strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst")
}

func transcriptSessionName(name string) string {
	if strings.HasSuffix(name, ".jsonl.zst") {
		return strings.TrimSuffix(name, ".jsonl.zst")
	}
	return strings.TrimSuffix(name, ".jsonl")
}

// changed reports whether path differs from what the files table recorded.
func (d *DB) changed(path string, info os.FileInfo) bool {
	var mtime, size int64
	err := d.sql.QueryRow(`SELECT mtime, size FROM files WHERE path = ?`, path).Scan(&mtime, &size)
	if err != nil {
		return true
	}
	if mtime != info.ModTime().UnixMilli() || size != info.Size() {
		return true
	}
	var evidence int
	if err := d.sql.QueryRow(`SELECT count(*) FROM file_evidence WHERE path = ?`, path).Scan(&evidence); err != nil || evidence == 0 {
		return true
	}
	return false
}

// indexFile replaces every indexed message for one session with the current
// contents of its transcript.
func (d *DB) indexFile(path, session string, info os.FileInfo) (int, error) {
	file, err := openTranscript(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	// Parse before starting the transaction so Pi's header session ID is
	// available when removing the previous contents of a changed file. Pi
	// filenames include a timestamp (<timestamp>_<uuid>), while its messages
	// use the bare UUID from the session header. Codex may store the same JSONL
	// as a zstd-compressed .jsonl.zst file.
	// Keep the established bound for ordinary transcripts. Compressed Codex
	// rollouts commonly contain larger tool-output records, so give those a
	// larger (still bounded) limit.
	maxLineSize := 16 * 1024 * 1024
	if strings.HasSuffix(path, ".jsonl.zst") {
		maxLineSize = 64 * 1024 * 1024
	}
	sourceHash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(file, sourceHash))
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(scanLinePreservingCarriageReturn)
	parser := new(transcript.Parser)
	messages := []transcript.Message{}
	messageLines := []int{}
	sourceRecords := []transcript.RecordEvidence{}
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		rawLine := scanner.Bytes()
		msg, ok := parser.ParseLine(rawLine)
		sourceRecords = append(sourceRecords, parser.LastRecordEvidence())
		if !ok {
			continue
		}
		if msg.Provenance == nil {
			msg.Provenance = &transcript.Provenance{}
		}
		msg.Provenance.SourcePath = path
		msg.Provenance.Line = lineNumber
		msg.Provenance.EntryID = msg.EntryID
		msg.Provenance.RecordSHA256 = sourceRecords[len(sourceRecords)-1].RecordSHA256
		msg.Provenance.Coverage = transcript.ProvenanceCoverage
		rawSessionID := msg.SessionID
		if msg.SessionID == "" {
			msg.SessionID = session
		}
		if rawSessionID != "" && rawSessionID != session && !parser.IsCodex() {
			// Pi message IDs are only unique within a session. Keep the
			// transcript ID recognizable while making the index key global so
			// messages from different sessions cannot overwrite each other.
			// Codex response-item IDs are already globally useful; collision
			// handling below only disambiguates the rare duplicate file case.
			msg.ID = rawSessionID + ":" + msg.ID
		}
		messages = append(messages, msg)
		messageLines = append(messageLines, lineNumber)
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("scan %s: %w", path, err)
	}
	if err := d.ensureUniqueMessageIDs(messages, path); err != nil {
		return 0, err
	}
	sourceSHA256 := hex.EncodeToString(sourceHash.Sum(nil))
	for i := range messages {
		messages[i].Provenance.SourceSHA256 = sourceSHA256
		messages[i].Provenance.Platform = parser.Platform()
	}
	linkActivityParents(messages, parser.ActivityEvents())
	tx, err := d.sql.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	affectedSessions := map[string]struct{}{}
	for _, source := range transcriptSiblings(path) {
		rows, err := tx.Query(`SELECT DISTINCT COALESCE(sessionId, '') FROM messages WHERE sourcePath = ?`, source)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var oldSession string
			if err := rows.Scan(&oldSession); err != nil {
				rows.Close()
				return 0, err
			}
			if oldSession != "" {
				affectedSessions[oldSession] = struct{}{}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, err
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		if err := deleteTranscriptRows(tx, source); err != nil {
			return 0, err
		}
	}

	sessionMeta := parser.Session()
	if sessionMeta.ID == "" {
		sessionMeta.ID = sessionName(path)
	}
	if _, err := tx.Exec(`
		INSERT INTO sessions (sourcePath, sessionId, parentSession, cwd, visibility)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(sourcePath) DO UPDATE SET
			sessionId = excluded.sessionId,
			parentSession = excluded.parentSession,
			cwd = excluded.cwd,
			visibility = excluded.visibility`,
		path, sessionMeta.ID, sessionMeta.ParentSession, sessionMeta.CWD, sessionMeta.Visibility); err != nil {
		return 0, err
	}

	activities := aggregateActivities(path, sessionMeta.ID, parser.ActivityEvents())
	for _, activity := range activities {
		if activity.ChildSessionPath != "" {
			if _, err := tx.Exec(`DELETE FROM activities WHERE childSessionPath = ? AND activityId != ?`, activity.ChildSessionPath, activity.ID); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(`
			INSERT INTO activities (
				activityId, recordSourcePath, parentSourcePath, parentSessionId, parentActivityId,
				childSessionPath, status, startedAt, completedAt, kind, namespace,
				title, description, model, effort, resultSummary, toolUses,
				startEntryId, startParentId, linkedEntryId, terminalEntryId, terminalParentId)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(activityId) DO UPDATE SET
				recordSourcePath = excluded.recordSourcePath,
				parentSourcePath = excluded.parentSourcePath,
				parentSessionId = excluded.parentSessionId,
				parentActivityId = excluded.parentActivityId,
				childSessionPath = excluded.childSessionPath,
				status = excluded.status,
				startedAt = excluded.startedAt,
				completedAt = excluded.completedAt,
				kind = excluded.kind,
				namespace = excluded.namespace,
				title = excluded.title,
				description = excluded.description,
				model = excluded.model,
				effort = excluded.effort,
				resultSummary = excluded.resultSummary,
				toolUses = excluded.toolUses,
				startEntryId = excluded.startEntryId,
				startParentId = excluded.startParentId,
				linkedEntryId = excluded.linkedEntryId,
				terminalEntryId = excluded.terminalEntryId,
				terminalParentId = excluded.terminalParentId`,
			activity.ID, activity.RecordSourcePath, activity.ParentSourcePath, activity.ParentSessionID, activity.ParentActivityID,
			activity.ChildSessionPath, activity.Status, activity.StartedAt, activity.CompletedAt,
			activity.Kind, activity.Namespace, activity.Title, activity.Description, activity.Model,
			activity.Effort, activity.ResultSummary, activity.ToolUses, activity.StartEntryID,
			activity.StartParentID, activity.LinkedEntryID, activity.TerminalEntryID, activity.TerminalParentID); err != nil {
			return 0, err
		}
	}

	insert, err := tx.Prepare(`
		INSERT INTO messages (id, entryId, sourcePath, sessionId, timestamp, type, content, prose, charCount, activityId, activityRole, toolCalls, toolResults)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			entryId      = excluded.entryId,
			sourcePath   = excluded.sourcePath,
			sessionId    = excluded.sessionId,
			timestamp    = excluded.timestamp,
			type         = excluded.type,
			content      = excluded.content,
			prose        = excluded.prose,
			charCount    = excluded.charCount,
			activityId   = excluded.activityId,
			activityRole = excluded.activityRole,
			toolCalls    = excluded.toolCalls,
			toolResults  = excluded.toolResults`)
	if err != nil {
		return 0, err
	}
	defer insert.Close()

	for _, msg := range messages {
		calls, err := json.Marshal(msg.ToolCalls)
		if err != nil {
			return 0, err
		}
		results, err := json.Marshal(msg.ToolResults)
		if err != nil {
			return 0, err
		}
		if _, err := insert.Exec(msg.ID, msg.EntryID, path, msg.SessionID, msg.Timestamp, msg.Type,
			msg.Content, msg.Prose, msg.CharCount, msg.ActivityID, msg.ActivityRole,
			string(calls), string(results)); err != nil {
			return 0, err
		}
		if err := insertMessageProjection(tx, msg); err != nil {
			return 0, err
		}
		if err := insertToolRecords(tx, msg); err != nil {
			return 0, err
		}
		if msg.SessionID != "" {
			affectedSessions[msg.SessionID] = struct{}{}
		}
	}

	lineToMessage := make(map[int]string, len(messages))
	for i, msg := range messages {
		lineToMessage[messageLines[i]] = msg.ID
	}
	recordInsert, err := tx.Prepare(`INSERT INTO source_records
		(sourcePath, line, entryId, parentEntryId, parentKnown, recordType, recordSHA256, messageID)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	for i, record := range sourceRecords {
		var entryID, parentID, messageID any
		if record.EntryID != "" {
			entryID = record.EntryID
		}
		if record.ParentKnown {
			parentID = record.ParentEntryID
		}
		if id := lineToMessage[i+1]; id != "" {
			messageID = id
		}
		if _, err := recordInsert.Exec(path, i+1, entryID, parentID, record.ParentKnown, record.RecordType, record.RecordSHA256, messageID); err != nil {
			recordInsert.Close()
			return 0, err
		}
	}
	if err := recordInsert.Close(); err != nil {
		return 0, err
	}
	platform := parser.Platform()
	if platform == "" {
		for _, record := range sourceRecords {
			if record.Platform != "" {
				platform = record.Platform
				break
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO file_evidence(path, sourceSHA256, platform, coverage)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET sourceSHA256=excluded.sourceSHA256,
			platform=excluded.platform, coverage=excluded.coverage`, path, sourceSHA256, platform, transcript.ProvenanceCoverage); err != nil {
		return 0, err
	}

	if err := refreshSourceProjection(tx, path); err != nil {
		return 0, err
	}
	for _, affectedSession := range readDistinct(affectedSessions) {
		if err := rebuildToolLinks(tx, affectedSession); err != nil {
			return 0, err
		}
	}

	if _, err := tx.Exec(`
		INSERT INTO files (path, mtime, size) VALUES (?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET mtime = excluded.mtime, size = excluded.size`,
		path, info.ModTime().UnixMilli(), info.Size()); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(messages), nil
}

// ensureUniqueMessageIDs protects the global messages primary key from
// transcripts whose record ids are absent or only unique within a rollout.
// Keep the ordinary id unchanged whenever possible; collisions get a stable
// source-path suffix so reindexing produces the same public id.
func (d *DB) ensureUniqueMessageIDs(messages []transcript.Message, path string) error {
	seen := make(map[string]struct{}, len(messages))
	replacedPaths := make(map[string]struct{}, len(transcriptSiblings(path)))
	for _, sibling := range transcriptSiblings(path) {
		replacedPaths[sibling] = struct{}{}
	}
	for i := range messages {
		base := messages[i].ID
		if base == "" {
			base = "message"
		}
		candidate := base
		for n := 0; ; n++ {
			if n > 0 {
				candidate = base + ":" + messagePathSuffix(path)
				if n > 1 {
					candidate += ":" + fmt.Sprint(n)
				}
			}
			if _, exists := seen[candidate]; exists {
				continue
			}
			var source string
			err := d.sql.QueryRow(`SELECT sourcePath FROM messages WHERE id = ?`, candidate).Scan(&source)
			if err == nil {
				if _, replaced := replacedPaths[source]; !replaced {
					continue
				}
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("check message id collision: %w", err)
			}
			break
		}
		messages[i].ID = candidate
		seen[candidate] = struct{}{}
	}
	return nil
}

func messagePathSuffix(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])[:12]
}

func deleteTranscriptRows(tx *sql.Tx, path string) error {
	for _, statement := range []string{
		`DELETE FROM source_records WHERE sourcePath = ?`,
		`DELETE FROM file_evidence WHERE path = ?`,
		`UPDATE tool_results SET invocationId = NULL WHERE invocationId IN
			(SELECT invocationId FROM tool_invocations WHERE messageId IN (SELECT id FROM messages WHERE sourcePath = ?))`,
		`DELETE FROM tool_results WHERE messageId IN (SELECT id FROM messages WHERE sourcePath = ?)`,
		`DELETE FROM tool_invocations WHERE messageId IN (SELECT id FROM messages WHERE sourcePath = ?)`,
		`DELETE FROM message_projections WHERE messageId IN (SELECT id FROM messages WHERE sourcePath = ?)`,
		`DELETE FROM source_projections WHERE sourcePath = ?`,
		`DELETE FROM messages WHERE sourcePath = ?`,
		`DELETE FROM sessions WHERE sourcePath = ?`,
		`DELETE FROM activities WHERE recordSourcePath = ?`,
		`DELETE FROM files WHERE path = ?`,
	} {
		if _, err := tx.Exec(statement, path); err != nil {
			return err
		}
	}
	return nil
}

func transcriptSiblings(path string) []string {
	if strings.HasSuffix(path, ".jsonl.zst") {
		return []string{path, strings.TrimSuffix(path, ".zst")}
	}
	if strings.HasSuffix(path, ".jsonl") {
		return []string{path, path + ".zst"}
	}
	return []string{path}
}

func openTranscript(path string) (io.ReadCloser, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(path, ".jsonl.zst") {
		return file, nil
	}
	decoder, err := zstd.NewReader(file)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("open zstd transcript %s: %w", path, err)
	}
	return &compressedTranscript{decoder: decoder, file: file}, nil
}

type compressedTranscript struct {
	decoder *zstd.Decoder
	file    *os.File
}

func (r *compressedTranscript) Read(p []byte) (int, error) {
	return r.decoder.Read(p)
}

func (r *compressedTranscript) Close() error {
	r.decoder.Close()
	return r.file.Close()
}

func sessionName(path string) string {
	return transcriptSessionName(filepath.Base(path))
}

type indexedActivity struct {
	ID               string
	RecordSourcePath string
	ParentSourcePath string
	ParentSessionID  string
	ParentActivityID string
	ChildSessionPath string
	Status           string
	StartedAt        int64
	CompletedAt      int64
	Kind             string
	Namespace        string
	Title            string
	Description      string
	Model            string
	Effort           string
	ResultSummary    string
	ToolUses         int
	StartEntryID     string
	StartParentID    string
	LinkedEntryID    string
	TerminalEntryID  string
	TerminalParentID string
}

func aggregateActivities(path, parentSessionID string, events []transcript.ActivityEvent) []indexedActivity {
	byID := make(map[string]*indexedActivity)
	for _, event := range events {
		activity := byID[event.ActivityID]
		if activity == nil {
			activity = &indexedActivity{ID: event.ActivityID, RecordSourcePath: path, ParentSourcePath: path, ParentSessionID: parentSessionID}
			byID[event.ActivityID] = activity
		}
		if event.ParentActivityID != "" {
			activity.ParentActivityID = event.ParentActivityID
		}
		switch event.Kind {
		case "started":
			activity.StartEntryID = event.EntryID
			activity.StartParentID = event.ParentID
			activity.Status = event.Status
			activity.StartedAt = event.StartedAt
			activity.Kind = event.ActivityKind
			activity.Namespace = event.Namespace
			activity.Title = event.Title
			activity.Description = event.Description
			activity.Model = event.Model
			activity.Effort = event.Effort
		case "linked":
			activity.LinkedEntryID = event.EntryID
			if event.SessionFile != "" {
				if childPath, err := filepath.Abs(event.SessionFile); err == nil {
					activity.ChildSessionPath = childPath
				} else {
					activity.ChildSessionPath = event.SessionFile
				}
			}
		case "terminal":
			activity.TerminalEntryID = event.EntryID
			activity.TerminalParentID = event.ParentID
			activity.Status = event.Status
			activity.CompletedAt = event.CompletedAt
			activity.ResultSummary = event.ResultSummary
			activity.ToolUses = event.ToolUses
		case "task-notification":
			if activity.StartedAt == 0 {
				activity.StartedAt = event.StartedAt
			}
			activity.Status = event.Status
			if event.CompletedAt != 0 {
				activity.CompletedAt = event.CompletedAt
			}
			if event.Title != "" {
				activity.Title = event.Title
			}
			if event.Description != "" {
				activity.Description = event.Description
			}
			activity.Kind = event.ActivityKind
			activity.Namespace = event.Namespace
			activity.ResultSummary = event.ResultSummary
		}
	}

	out := make([]indexedActivity, 0, len(byID))
	for _, activity := range byID {
		out = append(out, *activity)
	}
	slices.SortFunc(out, func(a, b indexedActivity) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func linkActivityParents(messages []transcript.Message, events []transcript.ActivityEvent) {
	byEntry := make(map[string]int, len(messages))
	for i := range messages {
		byEntry[messages[i].EntryID] = i
	}
	for _, event := range events {
		idx, ok := byEntry[event.ParentID]
		if !ok || event.ActivityID == "" {
			continue
		}
		role := event.Kind
		if role == "started" {
			role = "start"
		}
		if messages[idx].ActivityID == "" || messages[idx].ActivityRole == "" {
			messages[idx].ActivityID = event.ActivityID
			messages[idx].ActivityRole = role
		}
	}
}

func selectColumns(alias string, compact bool) string {
	content, prose, charCount, proseCharCount, calls, results := alias+".content", alias+".prose", alias+".charCount", "p.proseCharCount", alias+".toolCalls", alias+".toolResults"
	if compact {
		content, prose, charCount, calls, results = "p.contentPrefix", "p.prosePrefix", "p.contentCharCount", "''", "''"
	}
	return strings.Join([]string{
		alias + ".id",
		alias + ".entryId",
		alias + ".sessionId",
		alias + ".timestamp",
		alias + ".type",
		content,
		prose,
		charCount,
		proseCharCount,
		calls,
		results,
		"COALESCE(NULLIF(" + alias + ".activityId, ''), childActivity.activityId, '')",
		"COALESCE(NULLIF(" + alias + ".activityRole, ''), CASE WHEN childActivity.activityId IS NOT NULL THEN 'child' ELSE '' END)",
		"COALESCE(NULLIF(directActivity.parentActivityId, ''), childActivity.parentActivityId, '')",
		"COALESCE(NULLIF(directActivity.parentSessionId, ''), directParentSession.sessionId, NULLIF(childActivity.parentSessionId, ''), childParentSession.sessionId, '')",
		"COALESCE(directChildSession.sessionId, childSession.sessionId, '')",
	}, ", ")
}

func activityJoins(alias string) string {
	return " LEFT JOIN activities childActivity ON childActivity.childSessionPath = " + alias + ".sourcePath" +
		" LEFT JOIN activities directActivity ON directActivity.activityId = " + alias + ".activityId" +
		" LEFT JOIN sessions childSession ON childSession.sourcePath = childActivity.childSessionPath" +
		" LEFT JOIN sessions directChildSession ON directChildSession.sourcePath = directActivity.childSessionPath" +
		" LEFT JOIN sessions childParentSession ON childParentSession.sourcePath = childActivity.parentSourcePath" +
		" LEFT JOIN sessions directParentSession ON directParentSession.sourcePath = directActivity.parentSourcePath"
}

// Last returns the most recent messages, newest first.
func (d *DB) Last(opts LastOptions) ([]transcript.Message, error) {
	scope, err := d.prepareScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	compact := opts.PreviewLength > 0 && opts.PreviewLength <= maxCompactPreviewLength
	query := `SELECT ` + selectColumns("m", compact) + ` FROM messages m
		LEFT JOIN message_projections p ON p.messageId = m.id` + activityJoins("m") + ` WHERE 1 = 1`
	var args []any

	if opts.SessionID != "" {
		query += ` AND m.sessionId = ?`
		args = append(args, opts.SessionID)
	}
	if opts.CWD != "" {
		query += ` AND EXISTS (SELECT 1 FROM sessions cwdSession WHERE cwdSession.sourcePath = m.sourcePath AND cwdSession.cwd = ?)`
		args = append(args, opts.CWD)
	}
	if opts.Type != "" {
		query += ` AND m.type = ?`
		args = append(args, opts.Type)
	}
	if opts.ProseOnly {
		query += ` AND m.prose != ''`
	}
	scopeSQL, scopeArgs := scope.predicate("m")
	query += scopeSQL
	args = append(args, scopeArgs...)
	if opts.Hours > 0 {
		query += ` AND m.timestamp >= ?`
		args = append(args, since(opts.Hours))
	}
	query += ` ORDER BY m.timestamp DESC`
	if opts.N > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.N)
	}

	return d.collect(query, compact, args...)
}

// Search returns messages matching opts.Query, most relevant first.
func (d *DB) Search(opts SearchOptions) ([]transcript.Message, error) {
	if opts.PerSession < 0 {
		return nil, errors.New("per-session limit must be non-negative")
	}
	scope, err := d.prepareScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	match := ftsQuery(opts.Query, opts.Any)
	if opts.Raw {
		match = strings.TrimSpace(opts.Query)
	}
	if match == "" {
		return nil, nil
	}
	if opts.ProseOnly {
		match = "{prose} : (" + match + ")"
	}
	excludedSessions, err := sessionExclusions(d, opts.SessionID, opts.ExcludeSessionFamilyID, opts.ExcludeSessionID)
	if err != nil {
		return nil, err
	}

	compact := opts.PreviewLength > 0 && opts.PreviewLength <= maxCompactPreviewLength
	candidateJoins := `FROM messages_fts f JOIN messages m ON m.rowid = f.rowid
		LEFT JOIN message_projections p ON p.messageId = m.id`
	candidateWhere := ` WHERE f.messages_fts MATCH ?`
	args := []any{match}

	// Restrict the FTS candidates to the latest N rows only when the caller
	// actually asks for a message-count history window. CWD is applied inside
	// that window selection, before its timestamp ordering and limit.
	if opts.WindowMessages > 0 {
		window := `SELECT rowid FROM messages WHERE 1 = 1`
		if opts.SessionID != "" {
			window += ` AND sessionId = ?`
			args = append(args, opts.SessionID)
		} else {
			clause, excludedArgs := sessionExclusionClause("sessionId", excludedSessions)
			window += clause
			args = append(args, excludedArgs...)
		}
		if opts.CWD != "" {
			window += ` AND EXISTS (SELECT 1 FROM sessions cwdSession WHERE cwdSession.sourcePath = messages.sourcePath AND cwdSession.cwd = ?)`
			args = append(args, opts.CWD)
		}
		if opts.WindowHours > 0 {
			window += ` AND timestamp >= ?`
			args = append(args, since(opts.WindowHours))
		}
		windowScopeSQL, windowScopeArgs := scope.predicate("messages")
		window += windowScopeSQL
		args = append(args, windowScopeArgs...)
		window += ` ORDER BY timestamp DESC LIMIT ?`
		args = append(args, opts.WindowMessages)
		candidateWhere += ` AND m.rowid IN (` + window + `)`
	} else {
		if opts.SessionID != "" {
			candidateWhere += ` AND m.sessionId = ?`
			args = append(args, opts.SessionID)
		} else {
			clause, excludedArgs := sessionExclusionClause("m.sessionId", excludedSessions)
			candidateWhere += clause
			args = append(args, excludedArgs...)
		}
		if opts.CWD != "" {
			candidateWhere += ` AND EXISTS (SELECT 1 FROM sessions cwdSession WHERE cwdSession.sourcePath = m.sourcePath AND cwdSession.cwd = ?)`
			args = append(args, opts.CWD)
		}
		if opts.WindowHours > 0 {
			candidateWhere += ` AND m.timestamp >= ?`
			args = append(args, since(opts.WindowHours))
		}
	}
	if opts.Type != "" {
		candidateWhere += ` AND m.type = ?`
		args = append(args, opts.Type)
	}
	scopeSQL, scopeArgs := scope.predicate("m")
	candidateWhere += scopeSQL
	args = append(args, scopeArgs...)

	noise := "0"
	if opts.ReduceNoise {
		noise = searchNoiseCase("p.contentPrefix", "p.prosePrefix")
	}
	var query string
	if opts.PerSession > 0 {
		// FTS5's bm25() cannot be evaluated in a window expression. Materialize
		// one score per candidate, then apply the per-session rank without an
		// arbitrary overfetch cutoff that could hide quieter sessions.
		query = `WITH candidates AS MATERIALIZED (
				SELECT m.rowid AS rowid, m.sessionId AS sessionId, m.timestamp AS timestamp,
				       bm25(f.messages_fts) AS score, ` + noise + ` AS noise
				` + candidateJoins + candidateWhere + `
			), ranked AS (
				SELECT candidates.*,
				       ROW_NUMBER() OVER (PARTITION BY sessionId ORDER BY ` + sessionSearchOrder(opts.ReduceNoise, "noise", "score", "timestamp", "rowid") + `) AS session_rank
				FROM candidates
			)
			SELECT ` + selectColumns("m", compact) + `
			FROM ranked r
			JOIN messages m ON m.rowid = r.rowid
			LEFT JOIN message_projections p ON p.messageId = m.id` + activityJoins("m") + `
			WHERE r.session_rank <= ?
			ORDER BY ` + sessionSearchOrder(opts.ReduceNoise, "r.noise", "r.score", "r.timestamp", "r.rowid")
		args = append(args, opts.PerSession)
	} else {
		tieBreak := ""
		if opts.ReduceNoise {
			tieBreak = "m.rowid"
		}
		query = `SELECT ` + selectColumns("m", compact) + `
			` + candidateJoins + activityJoins("m") + candidateWhere + `
			ORDER BY ` + sessionSearchOrder(opts.ReduceNoise, noise, "bm25(f.messages_fts)", "m.timestamp", tieBreak)
	}
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	msgs, err := d.collect(query, compact, args...)
	if err != nil {
		if opts.Raw {
			// The caller wrote this expression, so a failure here is theirs.
			return nil, fmt.Errorf("%w: %w", ErrBadQuery, err)
		}
		return nil, err
	}
	if err := d.fillSearchPreviews(match, opts.ProseOnly, opts.PreviewLength, msgs); err != nil {
		if opts.Raw {
			return nil, fmt.Errorf("%w: %w", ErrBadQuery, err)
		}
		return nil, err
	}
	if opts.MatchOffsets {
		if err := d.fillMatchOffsets(match, opts.ProseOnly, msgs); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

func (d *DB) collect(query string, compact bool, args ...any) ([]transcript.Message, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := []transcript.Message{}
	for rows.Next() {
		var m transcript.Message
		var calls, results string
		if err := rows.Scan(&m.ID, &m.EntryID, &m.SessionID, &m.Timestamp, &m.Type,
			&m.Content, &m.Prose, &m.CharCount, &m.ProseCharCount, &calls, &results, &m.ActivityID, &m.ActivityRole,
			&m.ParentActivityID, &m.ParentSessionID, &m.ChildSessionID); err != nil {
			return nil, err
		}
		if !compact && calls != "" {
			_ = json.Unmarshal([]byte(calls), &m.ToolCalls)
		}
		if !compact && results != "" {
			_ = json.Unmarshal([]byte(results), &m.ToolResults)
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func since(hours int) int64 {
	return time.Now().Add(-time.Duration(hours) * time.Hour).UnixMilli()
}

// ftsQuery turns a user pattern into an FTS5 MATCH expression. Each whitespace
// separated term becomes a quoted prefix term, so punctuation-heavy patterns
// like "display.cpp" are matched literally instead of parsed as FTS syntax.
// Terms are ANDed unless any is set.
func ftsQuery(pattern string, any bool) string {
	var terms []string
	for _, field := range strings.Fields(pattern) {
		escaped := strings.ReplaceAll(field, `"`, `""`)
		terms = append(terms, `"`+escaped+`"*`)
	}
	join := " "
	if any {
		join = " OR "
	}
	return strings.Join(terms, join)
}

// commandFTSQuery creates invocation-scoped FTS expressions. In both mode each
// term independently matches either column, while FTS applies all clauses to
// the same invocation row.
func commandFTSQuery(pattern, match string) string {
	if match != "both" {
		return "{" + match + "} : (" + ftsQuery(pattern, false) + ")"
	}
	var clauses []string
	for _, term := range strings.Fields(pattern) {
		quoted := ftsQuery(term, false)
		clauses = append(clauses, "({arguments} : ("+quoted+") OR {output} : ("+quoted+"))")
	}
	return strings.Join(clauses, " AND ")
}

// TermCount reports how many terms a pattern will search for.
func TermCount(pattern string) int { return len(strings.Fields(pattern)) }

// SessionOptions selects session summaries. Query matches indexed prose and
// CWD is an exact working-directory filter.
type SessionOptions struct {
	Query            string
	Limit            int
	CWD              string
	Any              bool
	ExcludeSessionID string
}

// SessionSummary is the compact row returned by the sessions command.
type SessionSummary struct {
	SessionID       string
	CWD             string
	Visibility      string
	ParentSessionID string
	LastTimestamp   int64
	LastPreview     string
	MessageCount    int
}

// Sessions returns one summary per indexed transcript session, newest first.
func (d *DB) Sessions(opts SessionOptions) ([]SessionSummary, error) {
	query := `
		SELECT COALESCE(s.sessionId, ''), COALESCE(s.cwd, ''), COALESCE(s.visibility, ''),
		       COALESCE(parent.sessionId, NULLIF(s.parentSession, ''), ''),
		       p.latestTimestamp,
		       CASE WHEN p.latestProsePrefix != '' THEN p.latestProsePrefix ELSE p.latestContentPrefix END,
		       p.messageCount
		FROM sessions s
		JOIN source_projections p ON p.sourcePath = s.sourcePath
		LEFT JOIN sessions parent ON parent.sourcePath = s.parentSession
		WHERE 1 = 1`
	args := []any{}
	if opts.CWD != "" {
		query += ` AND s.cwd = ?`
		args = append(args, opts.CWD)
	}
	if opts.ExcludeSessionID != "" {
		query += ` AND s.sessionId != ?`
		args = append(args, opts.ExcludeSessionID)
	}
	if opts.Query != "" {
		match := "{prose} : (" + ftsQuery(opts.Query, opts.Any) + ")"
		query += ` AND s.sourcePath IN (
			SELECT matched.sourcePath FROM messages_fts f
			JOIN messages matched ON matched.rowid = f.rowid
			WHERE f.messages_fts MATCH ?)`
		args = append(args, match)
	}
	query += ` ORDER BY p.latestTimestamp DESC, s.sessionId`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionSummary{}
	for rows.Next() {
		var summary SessionSummary
		if err := rows.Scan(&summary.SessionID, &summary.CWD, &summary.Visibility,
			&summary.ParentSessionID, &summary.LastTimestamp, &summary.LastPreview,
			&summary.MessageCount); err != nil {
			return nil, err
		}
		out = append(out, summary)
	}
	return out, rows.Err()
}

// ActivityOptions selects recorded Pi subagent activities.
type ActivityOptions struct {
	SessionID string
	Status    string
	Limit     int
}

// ActivityRecord is the normalized activity metadata stored in the index.
type ActivityRecord struct {
	ActivityID       string
	Status           string
	Title            string
	Description      string
	Model            string
	Effort           string
	ToolUses         int
	StartedAt        int64
	CompletedAt      int64
	ParentSessionID  string
	ChildSessionID   string
	ParentActivityID string
	Kind             string
	Namespace        string
	ResultSummary    string
	StartEntryID     string
	StartParentID    string
	LinkedEntryID    string
	TerminalEntryID  string
	TerminalParentID string
}

const activityColumns = `COALESCE(a.activityId, ''), COALESCE(a.status, ''), COALESCE(a.title, ''),
	COALESCE(a.description, ''), COALESCE(a.model, ''), COALESCE(a.effort, ''),
	COALESCE(a.toolUses, 0), COALESCE(a.startedAt, 0), COALESCE(a.completedAt, 0),
	COALESCE(NULLIF(a.parentSessionId, ''), parent.sessionId, NULLIF(a.parentSourcePath, ''), ''),
	COALESCE(child.sessionId, ''), COALESCE(a.parentActivityId, ''), COALESCE(a.kind, ''),
	COALESCE(a.namespace, ''), COALESCE(a.resultSummary, ''), COALESCE(a.startEntryId, ''),
	COALESCE(a.startParentId, ''), COALESCE(a.linkedEntryId, ''),
	COALESCE(a.terminalEntryId, ''), COALESCE(a.terminalParentId, '')`

func (d *DB) Activities(opts ActivityOptions) ([]ActivityRecord, error) {
	query := `SELECT ` + activityColumns + `
		FROM activities a
		LEFT JOIN sessions parent ON parent.sourcePath = a.parentSourcePath
		LEFT JOIN sessions child ON child.sourcePath = a.childSessionPath
		WHERE 1 = 1`
	args := []any{}
	if opts.SessionID != "" {
		query += ` AND (COALESCE(NULLIF(a.parentSessionId, ''), parent.sessionId) = ? OR child.sessionId = ?)`
		args = append(args, opts.SessionID, opts.SessionID)
	}
	if opts.Status != "" {
		query += ` AND lower(a.status) = lower(?)`
		args = append(args, opts.Status)
	}
	query += ` ORDER BY COALESCE(NULLIF(a.startedAt, 0), a.completedAt) DESC, a.activityId`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	return d.collectActivities(query, args...)
}

var (
	ErrNoSuchActivity    = errors.New("no activity with that id")
	ErrAmbiguousActivity = errors.New("ambiguous activity id")
)

// Activity resolves an exact activity id or a unique prefix.
func (d *DB) Activity(id string) (ActivityRecord, error) {
	query := `SELECT ` + activityColumns + `
		FROM activities a
		LEFT JOIN sessions parent ON parent.sourcePath = a.parentSourcePath
		LEFT JOIN sessions child ON child.sourcePath = a.childSessionPath
		WHERE a.activityId = ?`
	rows, err := d.collectActivities(query, id)
	if err != nil {
		return ActivityRecord{}, err
	}
	if len(rows) == 0 {
		rows, err = d.collectActivities(`SELECT `+activityColumns+`
			FROM activities a
			LEFT JOIN sessions parent ON parent.sourcePath = a.parentSourcePath
			LEFT JOIN sessions child ON child.sourcePath = a.childSessionPath
			WHERE a.activityId LIKE ? ESCAPE '\\' ORDER BY a.activityId LIMIT 2`, escapeLike(id)+"%")
		if err != nil {
			return ActivityRecord{}, err
		}
		switch len(rows) {
		case 0:
			return ActivityRecord{}, fmt.Errorf("%w: %q", ErrNoSuchActivity, id)
		case 1:
		default:
			return ActivityRecord{}, fmt.Errorf("%w: %q matches at least %q and %q",
				ErrAmbiguousActivity, id, rows[0].ActivityID, rows[1].ActivityID)
		}
	}
	return rows[0], nil
}

func (d *DB) collectActivities(query string, args ...any) ([]ActivityRecord, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActivityRecord{}
	for rows.Next() {
		var activity ActivityRecord
		if err := rows.Scan(&activity.ActivityID, &activity.Status, &activity.Title,
			&activity.Description, &activity.Model, &activity.Effort, &activity.ToolUses,
			&activity.StartedAt, &activity.CompletedAt, &activity.ParentSessionID,
			&activity.ChildSessionID, &activity.ParentActivityID, &activity.Kind,
			&activity.Namespace, &activity.ResultSummary, &activity.StartEntryID,
			&activity.StartParentID, &activity.LinkedEntryID, &activity.TerminalEntryID,
			&activity.TerminalParentID); err != nil {
			return nil, err
		}
		out = append(out, activity)
	}
	return out, rows.Err()
}

// CommandOptions selects exact tool invocations. Query is matched against the
// invocation's indexed arguments and/or paired output, never sibling calls or
// surrounding message prose.
type CommandOptions struct {
	Query         string
	Tool          string
	SessionID     string
	Limit         int
	IncludeOutput bool
	Match         string // empty or "both", "arguments", or "output"
	CWD           string
	Hours         int
	Scope         QueryScope
	// ExcludeSessionID removes one session unless SessionID explicitly selects it.
	ExcludeSessionID string
	// ExcludeSessionFamilyID removes the recorded connected family unless selected explicitly.
	ExcludeSessionFamilyID string
}

// CommandRecord is a normalized historical tool invocation.
type CommandRecord struct {
	Tool      string
	Arguments string
	SessionID string
	MessageID string
	Timestamp int64
	Output    string
}

// Commands returns indexed tool invocations newest first. Full output is read
// only for selected invocations when IncludeOutput is requested.
func (d *DB) Commands(opts CommandOptions) ([]CommandRecord, error) {
	scope, err := d.prepareScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	match := opts.Match
	if match == "" {
		match = "both"
	}
	if match != "both" && match != "arguments" && match != "output" {
		return nil, fmt.Errorf("invalid command match mode %q (want both, arguments, or output)", opts.Match)
	}
	if opts.Query != "" && ftsQuery(opts.Query, false) == "" {
		return []CommandRecord{}, nil
	}
	query := `SELECT i.invocationId, i.toolName, i.arguments, i.sessionId, i.messageId, i.timestamp
		FROM tool_invocations i
		JOIN messages m ON m.id = i.messageId
		JOIN sessions s ON s.sourcePath = m.sourcePath
		WHERE 1 = 1`
	args := []any{}
	if opts.Query != "" {
		query = `SELECT i.invocationId, i.toolName, i.arguments, i.sessionId, i.messageId, i.timestamp
			FROM command_fts f
			JOIN tool_invocations i ON i.invocationId = f.rowid
			JOIN messages m ON m.id = i.messageId
			JOIN sessions s ON s.sourcePath = m.sourcePath
			WHERE command_fts MATCH ?`
		args = append(args, commandFTSQuery(opts.Query, match))
	}
	excludedSessions, err := sessionExclusions(d, opts.SessionID, opts.ExcludeSessionFamilyID, opts.ExcludeSessionID)
	if err != nil {
		return nil, err
	}
	if opts.SessionID != "" {
		query += ` AND i.sessionId = ?`
		args = append(args, opts.SessionID)
	} else {
		clause, excludedArgs := sessionExclusionClause("i.sessionId", excludedSessions)
		query += clause
		args = append(args, excludedArgs...)
	}
	if opts.Tool != "" {
		query += ` AND lower(i.toolName) = lower(?)`
		args = append(args, opts.Tool)
	}
	if opts.CWD != "" {
		query += ` AND s.cwd = ?`
		args = append(args, opts.CWD)
	}
	if opts.Hours > 0 {
		query += ` AND i.timestamp >= ?`
		args = append(args, since(opts.Hours))
	}
	scopeSQL, scopeArgs := scope.predicate("m")
	query += scopeSQL
	args = append(args, scopeArgs...)
	query += ` ORDER BY i.timestamp DESC, i.messageId, i.invocationId`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	type selectedCall struct {
		id     int64
		record CommandRecord
	}
	selected := []selectedCall{}
	for rows.Next() {
		var item selectedCall
		if err := rows.Scan(&item.id, &item.record.Tool, &item.record.Arguments,
			&item.record.SessionID, &item.record.MessageID, &item.record.Timestamp); err != nil {
			rows.Close()
			return nil, err
		}
		selected = append(selected, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if !opts.IncludeOutput || len(selected) == 0 {
		out := make([]CommandRecord, 0, len(selected))
		for _, item := range selected {
			out = append(out, item.record)
		}
		return out, nil
	}

	outputQuery, err := d.sql.Prepare(`SELECT content FROM tool_results
		WHERE invocationId = ? ORDER BY timestamp, resultId`)
	if err != nil {
		return nil, err
	}
	defer outputQuery.Close()
	out := make([]CommandRecord, 0, len(selected))
	for _, item := range selected {
		resultRows, err := outputQuery.Query(item.id)
		if err != nil {
			return nil, err
		}
		for resultRows.Next() {
			var content string
			if err := resultRows.Scan(&content); err != nil {
				resultRows.Close()
				return nil, err
			}
			appendToolOutput(&item.record, content)
		}
		if err := resultRows.Err(); err != nil {
			resultRows.Close()
			return nil, err
		}
		if err := resultRows.Close(); err != nil {
			return nil, err
		}
		out = append(out, item.record)
	}
	return out, nil
}

func appendToolOutput(record *CommandRecord, content string) {
	if content == "" {
		return
	}
	if record.Output != "" {
		record.Output += "\n"
	}
	record.Output += content
}

func messageKey(msg transcript.Message) string { return msg.SessionID + "\x00" + msg.ID }

// ContextMessage is a deduplicated message plus the search hits whose windows
// caused it to be included.
type ContextMessage struct {
	Message transcript.Message
	HitIDs  []string
}

// ExpandContext expands selected hits and deduplicates overlapping windows.
func (d *DB) ExpandContext(hits []transcript.Message, before, after int, proseOnly bool) ([]ContextMessage, error) {
	return d.expandContext(hits, before, after, proseOnly, nil)
}

// ExpandContextScoped expands hits without reintroducing excluded messages or
// rows outside the effective absolute/relative time scope. Filtered expansion
// can contain fewer neighbors than requested.
func (d *DB) ExpandContextScoped(hits []transcript.Message, before, after int, proseOnly bool, scope QueryScope, hours int) ([]ContextMessage, error) {
	if hours == 0 && scope.empty() {
		return d.ExpandContext(hits, before, after, proseOnly)
	}
	if hours < 0 {
		return nil, errors.New("hours must be non-negative")
	}
	prepared, err := d.prepareScope(scope)
	if err != nil {
		return nil, err
	}
	if hours > 0 {
		hourSince := since(hours)
		if prepared.Since == nil || hourSince > *prepared.Since {
			prepared.Since = &hourSince
		}
	}
	return d.expandContext(hits, before, after, proseOnly, &prepared)
}

func (d *DB) expandContext(hits []transcript.Message, before, after int, proseOnly bool, scope *preparedScope) ([]ContextMessage, error) {
	byKey := map[string]*ContextMessage{}
	for _, hit := range hits {
		var messages []transcript.Message
		var err error
		if scope == nil {
			messages, err = d.Around(hit.ID, before, after, proseOnly)
		} else {
			messages, err = d.aroundScoped(hit.ID, before, after, proseOnly, *scope)
		}
		if err != nil {
			return nil, err
		}
		for _, message := range messages {
			key := messageKey(message)
			item := byKey[key]
			if item == nil {
				item = &ContextMessage{Message: message}
				byKey[key] = item
			}
			if !slices.Contains(item.HitIDs, hit.ID) {
				item.HitIDs = append(item.HitIDs, hit.ID)
			}
		}
	}
	out := make([]ContextMessage, 0, len(byKey))
	for _, item := range byKey {
		out = append(out, *item)
	}
	slices.SortStableFunc(out, func(a, b ContextMessage) int {
		if a.Message.SessionID != b.Message.SessionID {
			return strings.Compare(a.Message.SessionID, b.Message.SessionID)
		}
		if a.Message.Timestamp != b.Message.Timestamp {
			if a.Message.Timestamp < b.Message.Timestamp {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Message.ID, b.Message.ID)
	})
	return out, nil
}

// ExpandContextExcludingSessionFamily prevents excluded family messages from
// entering the context bundle even if callers pass an unfiltered hit set.
func (d *DB) ExpandContextExcludingSessionFamily(hits []transcript.Message, before, after int, proseOnly bool, familySessionID string) ([]ContextMessage, error) {
	if familySessionID == "" {
		return d.ExpandContext(hits, before, after, proseOnly)
	}
	family, err := d.sessionFamilyIDs(familySessionID)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]struct{}, len(family))
	for _, id := range family {
		excluded[id] = struct{}{}
	}
	filteredHits := make([]transcript.Message, 0, len(hits))
	for _, hit := range hits {
		if _, skip := excluded[hit.SessionID]; !skip {
			filteredHits = append(filteredHits, hit)
		}
	}
	expanded, err := d.ExpandContext(filteredHits, before, after, proseOnly)
	if err != nil {
		return nil, err
	}
	filtered := expanded[:0]
	for _, item := range expanded {
		if _, skip := excluded[item.Message.SessionID]; !skip {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func (d *DB) aroundScoped(id string, before, after int, proseOnly bool, scope preparedScope) ([]transcript.Message, error) {
	target, rowid, err := d.resolve(id)
	if err != nil {
		return nil, err
	}
	targetScopeSQL, targetScopeArgs := scope.predicate("messages")
	var allowed int
	if err := d.sql.QueryRow(`SELECT 1 FROM messages WHERE id = ?`+targetScopeSQL, append([]any{id}, targetScopeArgs...)...).Scan(&allowed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	filter := ""
	if proseOnly {
		filter = ` AND m.prose != ''`
	}
	addScope := func(query string, args []any) (string, []any) {
		scopeSQL, scopeArgs := scope.predicate("m")
		return query + scopeSQL, append(args, scopeArgs...)
	}
	earlierQuery := `SELECT ` + selectColumns("m", false) + ` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id` + activityJoins("m") + `
		WHERE m.sessionId = ? AND (m.timestamp < ? OR (m.timestamp = ? AND m.rowid < ?))` + filter
	earlierArgs := []any{target.SessionID, target.Timestamp, target.Timestamp, rowid}
	earlierQuery, earlierArgs = addScope(earlierQuery, earlierArgs)
	earlier, err := d.collect(earlierQuery+` ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`, false, append(earlierArgs, before)...)
	if err != nil {
		return nil, err
	}
	slices.Reverse(earlier)

	laterQuery := `SELECT ` + selectColumns("m", false) + ` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id` + activityJoins("m") + `
		WHERE m.sessionId = ? AND (m.timestamp > ? OR (m.timestamp = ? AND m.rowid > ?))` + filter
	laterArgs := []any{target.SessionID, target.Timestamp, target.Timestamp, rowid}
	laterQuery, laterArgs = addScope(laterQuery, laterArgs)
	later, err := d.collect(laterQuery+` ORDER BY m.timestamp ASC, m.rowid ASC LIMIT ?`, false, append(laterArgs, after)...)
	if err != nil {
		return nil, err
	}
	out := make([]transcript.Message, 0, len(earlier)+1+len(later))
	out = append(out, earlier...)
	out = append(out, target)
	return append(out, later...), nil
}

// IndexInfo reports derived-index counts and, when requested, transcript files.
type IndexInfo struct {
	IndexPath     string
	SchemaVersion int
	MessageCount  int
	SessionCount  int
	ActivityCount int
	FileCount     int
	Sources       []SourceInfo
	IndexHealthy  bool
}

type SourceInfo struct {
	Path         string
	MessageCount int
	SessionCount int
}

// Info returns counts and source paths from the index.
func (d *DB) Info() (IndexInfo, error) {
	info, err := d.InfoSummary()
	if err != nil {
		return info, err
	}
	info.Sources, err = d.InfoSources()
	return info, err
}

// InfoSummary returns index counts without grouping every message by source.
func (d *DB) InfoSummary() (IndexInfo, error) {
	info := IndexInfo{IndexPath: d.path}
	if err := d.sql.QueryRow(`PRAGMA user_version`).Scan(&info.SchemaVersion); err != nil {
		return info, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&info.MessageCount); err != nil {
		return info, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&info.SessionCount); err != nil {
		return info, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM activities`).Scan(&info.ActivityCount); err != nil {
		return info, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&info.FileCount); err != nil {
		return info, err
	}
	// Opening the database and completing the count queries above provide a
	// cheap operational check. The full integrity scan belongs to `doctor`.
	info.IndexHealthy = true
	return info, nil
}

// InfoSources returns per-file counts for callers that need source details.
func (d *DB) InfoSources() ([]SourceInfo, error) {
	rows, err := d.sql.Query(`SELECT f.path, COUNT(m.id),
			(SELECT COUNT(*) FROM sessions s WHERE s.sourcePath = f.path)
		FROM files f LEFT JOIN messages m ON m.sourcePath = f.path
		GROUP BY f.path ORDER BY f.path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []SourceInfo
	for rows.Next() {
		var source SourceInfo
		if err := rows.Scan(&source.Path, &source.MessageCount, &source.SessionCount); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sources, nil
}

// Check runs SQLite's lightweight integrity check.
func (d *DB) Check() error {
	var result string
	if err := d.sql.QueryRow(`PRAGMA quick_check`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("index integrity check: %s", result)
	}
	return nil
}

// ErrNoSuchID and ErrAmbiguousID report why a message address did not resolve.
var (
	ErrNoSuchID    = errors.New("no message with that id")
	ErrAmbiguousID = errors.New("ambiguous id prefix")
)

// ErrBadQuery reports that a raw query is not valid FTS5 syntax.
var ErrBadQuery = errors.New("invalid query")

// Around returns the message addressed by id together with its neighbours in
// the same session, oldest first. id may be a unique prefix. When proseOnly is
// set the neighbours are limited to messages that said something, but the
// addressed message is always included.
func (d *DB) Around(id string, before, after int, proseOnly bool) ([]transcript.Message, error) {
	target, rowid, err := d.resolve(id)
	if err != nil {
		return nil, err
	}

	filter := ""
	if proseOnly {
		filter = ` AND m.prose != ''`
	}

	// Ties on timestamp are broken by rowid, which follows transcript order.
	earlier, err := d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id`+activityJoins("m")+`
		WHERE m.sessionId = ?
		  AND (m.timestamp < ? OR (m.timestamp = ? AND m.rowid < ?))`+filter+`
		ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`, false,
		target.SessionID, target.Timestamp, target.Timestamp, rowid, before)
	if err != nil {
		return nil, err
	}
	slices.Reverse(earlier)

	later, err := d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id`+activityJoins("m")+`
		WHERE m.sessionId = ?
		  AND (m.timestamp > ? OR (m.timestamp = ? AND m.rowid > ?))`+filter+`
		ORDER BY m.timestamp ASC, m.rowid ASC LIMIT ?`, false,
		target.SessionID, target.Timestamp, target.Timestamp, rowid, after)
	if err != nil {
		return nil, err
	}

	out := make([]transcript.Message, 0, len(earlier)+1+len(later))
	out = append(out, earlier...)
	out = append(out, target)
	return append(out, later...), nil
}

// resolve turns an exact id or a unique prefix into one message.
func (d *DB) resolve(id string) (transcript.Message, int64, error) {
	var rowid int64
	msgs, err := d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id`+activityJoins("m")+` WHERE m.id = ?`, false, id)
	if err != nil {
		return transcript.Message{}, 0, err
	}
	if len(msgs) == 0 {
		// Fall back to prefix matching, fetching two rows to spot ambiguity.
		msgs, err = d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId = m.id`+activityJoins("m")+`
			WHERE m.id LIKE ? ESCAPE '\' ORDER BY m.id LIMIT 2`, false, escapeLike(id)+"%")
		if err != nil {
			return transcript.Message{}, 0, err
		}
		switch len(msgs) {
		case 0:
			return transcript.Message{}, 0, fmt.Errorf("%w: %q", ErrNoSuchID, id)
		case 1:
		default:
			return transcript.Message{}, 0, fmt.Errorf("%w: %q matches at least %q and %q",
				ErrAmbiguousID, id, msgs[0].ID, msgs[1].ID)
		}
	}
	if err := d.sql.QueryRow(`SELECT rowid FROM messages WHERE id = ?`, msgs[0].ID).
		Scan(&rowid); err != nil {
		return transcript.Message{}, 0, err
	}
	return msgs[0], rowid, nil
}

// escapeLike neutralises LIKE wildcards so an id prefix matches literally.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
