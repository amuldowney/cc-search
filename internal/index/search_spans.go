package index

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/transcript"
)

// fillMatchOffsets obtains exact positions in the rendered source view, not
// offsets into collapsed snippets. It runs only for already selected full-body
// hits when the caller explicitly needs bounded match-centred full context.
func (d *DB) fillMatchOffsets(match string, prose bool, messages []transcript.Message) error {
	if len(messages) == 0 {
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("create match markers: %w", err)
	}
	startMark := "\x01cc-start-" + hex.EncodeToString(nonce[:]) + "\x02"
	endMark := "\x01cc-end-" + hex.EncodeToString(nonce[:]) + "\x02"
	column := 0
	if prose {
		column = 1
	}
	for from := 0; from < len(messages); from += 200 {
		to := min(from+200, len(messages))
		positions := make(map[string]int, to-from)
		marks := make([]string, 0, to-from)
		args := []any{startMark, endMark, match}
		for i := from; i < to; i++ {
			positions[messages[i].ID] = i
			marks = append(marks, "?")
			args = append(args, messages[i].ID)
		}
		query := fmt.Sprintf(`SELECT m.id, highlight(messages_fts, %d, ?, ?) FROM messages_fts
   JOIN messages m ON m.rowid=messages_fts.rowid WHERE messages_fts MATCH ? AND m.id IN (%s)`, column, strings.Join(marks, ","))
		rows, err := d.sql.Query(query, args...)
		if err != nil {
			return fmt.Errorf("load match offsets: %w", err)
		}
		for rows.Next() {
			var id, highlighted string
			if err := rows.Scan(&id, &highlighted); err != nil {
				rows.Close()
				return err
			}
			i, ok := positions[id]
			if !ok {
				continue
			}
			first := strings.Index(highlighted, startMark)
			if first < 0 {
				continue
			}
			end := strings.Index(highlighted[first+len(startMark):], endMark)
			if end < 0 {
				continue
			}
			clean := strings.ReplaceAll(strings.ReplaceAll(highlighted, startMark, ""), endMark, "")
			body := messages[i].Content
			if prose {
				body = messages[i].Prose
			}
			// Never return fabricated coordinates if a marker collision or a different
			// FTS column/view prevents exact source correspondence.
			if clean != body {
				continue
			}
			lo := utf8.RuneCountInString(highlighted[:first])
			n := utf8.RuneCountInString(highlighted[first+len(startMark) : first+len(startMark)+end])
			messages[i].MatchSpan = &transcript.TextSpan{Start: lo, End: lo + n}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}
