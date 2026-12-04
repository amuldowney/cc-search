package index

import (
	"database/sql"
	"errors"
	"fmt"
)

// messageReference resolves routing metadata without fetching message bodies,
// cached snippets, structured tools or activity joins.
type messageReference struct {
	ID, SessionID, SourcePath string
	Timestamp, RowID          int64
}

func (d *DB) resolveReference(id string) (messageReference, error) {
	const columns = `id, COALESCE(sessionId, ''), sourcePath, timestamp, rowid`
	var ref messageReference
	err := d.sql.QueryRow(`SELECT `+columns+` FROM messages WHERE id=?`, id).Scan(&ref.ID, &ref.SessionID, &ref.SourcePath, &ref.Timestamp, &ref.RowID)
	if err == nil {
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	rows, err := d.sql.Query(`SELECT `+columns+` FROM messages WHERE id LIKE ? ESCAPE '\' ORDER BY id LIMIT 2`, escapeLike(id)+"%")
	if err != nil {
		return ref, err
	}
	defer rows.Close()
	var found []messageReference
	for rows.Next() {
		var r messageReference
		if err := rows.Scan(&r.ID, &r.SessionID, &r.SourcePath, &r.Timestamp, &r.RowID); err != nil {
			return ref, err
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return ref, err
	}
	switch len(found) {
	case 0:
		return ref, fmt.Errorf("%w: %q", ErrNoSuchID, id)
	case 1:
		return found[0], nil
	default:
		return ref, fmt.Errorf("%w: %q matches at least %q and %q", ErrAmbiguousID, id, found[0].ID, found[1].ID)
	}
}
