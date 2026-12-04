package index

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/amuldowney/cc-search/internal/transcript"
)

const maxBranchWork = 256

// BranchNavigation describes the explicit recorded-parent traversal performed
// by ReadBranch. WorkBound is finite even if the transcript contains a cycle.
type BranchNavigation struct {
	Mode             string `json:"mode"`
	Status           string `json:"status"`
	Work             int    `json:"work"`
	WorkBound        int    `json:"workBound"`
	WorkLimitReached bool   `json:"workLimitReached,omitempty"`
}

type sourceEdge struct {
	line        int
	entryID     string
	parentEntry string
	parentKnown bool
	messageID   sql.NullString
}

// ReadBranch returns a target and its recorded same-source ancestors oldest
// first. It never infers ancestry from timestamps or crosses source files.
func (d *DB) ReadBranch(id string, before int, proseOnly bool) ([]transcript.Message, BranchNavigation, error) {
	navigation := BranchNavigation{Mode: "ancestry", Status: "unknown", WorkBound: maxBranchWork}
	if before < 0 {
		return nil, navigation, errors.New("before must be non-negative")
	}
	target, _, err := d.resolve(id)
	if err != nil {
		return nil, navigation, err
	}
	var sourcePath string
	if err := d.sql.QueryRow(`SELECT sourcePath FROM messages WHERE id = ?`, target.ID).Scan(&sourcePath); err != nil {
		return nil, navigation, err
	}
	current, err := d.edgeForMessage(target.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return []transcript.Message{target}, navigation, nil
	}
	if err != nil {
		return nil, navigation, fmt.Errorf("load target source edge: %w", err)
	}

	seen := map[int]struct{}{current.line: {}}
	ancestors := make([]transcript.Message, 0, min(before, 32))
	for len(ancestors) < before {
		if !current.parentKnown {
			navigation.Status = "unknown"
			break
		}
		if current.parentEntry == "" {
			navigation.Status = "root"
			break
		}
		if navigation.Work >= navigation.WorkBound {
			navigation.Status = "bounded"
			navigation.WorkLimitReached = true
			break
		}
		candidates, err := d.edgesForEntry(sourcePath, current.parentEntry)
		navigation.Work++
		if err != nil {
			return nil, navigation, fmt.Errorf("resolve parent entry: %w", err)
		}
		switch len(candidates) {
		case 0:
			navigation.Status = "missing-parent"
			break
		case 1:
			// Continue below.
		default:
			navigation.Status = "ambiguous-parent"
			break
		}
		if navigation.Status == "missing-parent" || navigation.Status == "ambiguous-parent" {
			break
		}
		next := candidates[0]
		if _, cycle := seen[next.line]; cycle {
			navigation.Status = "cycle"
			break
		}
		seen[next.line] = struct{}{}
		current = next
		if !current.messageID.Valid || current.messageID.String == "" {
			// Metadata-only entries bridge ancestry but are not returned.
			continue
		}
		messages, err := d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m
			LEFT JOIN message_projections p ON p.messageId = m.id`+activityJoins("m")+` WHERE m.id = ?`, false, current.messageID.String)
		if err != nil {
			return nil, navigation, err
		}
		if len(messages) == 0 {
			navigation.Status = "unknown"
			break
		}
		if !proseOnly || messages[0].Prose != "" {
			ancestors = append(ancestors, messages[0])
		}
	}

	if navigation.Status == "unknown" && current.parentKnown {
		if current.parentEntry == "" {
			navigation.Status = "root"
		} else if len(ancestors) >= before {
			navigation.Status = "bounded"
		} else if navigation.Work >= navigation.WorkBound {
			navigation.Status = "bounded"
			navigation.WorkLimitReached = true
		}
	}
	// A request for zero ancestors is bounded when the target has a recorded
	// parent, and complete only when the target is known to be a root.
	if before == 0 && navigation.Status == "unknown" && current.parentKnown {
		if current.parentEntry == "" {
			navigation.Status = "root"
		} else {
			navigation.Status = "bounded"
		}
	}
	slices.Reverse(ancestors)
	return append(ancestors, target), navigation, nil
}

func (d *DB) edgeForMessage(messageID string) (sourceEdge, error) {
	var edge sourceEdge
	var parent sql.NullString
	var known int
	err := d.sql.QueryRow(`SELECT line, COALESCE(entryId, ''), parentEntryId, parentKnown, messageID
		FROM source_records WHERE messageID = ?`, messageID).Scan(&edge.line, &edge.entryID, &parent, &known, &edge.messageID)
	if err != nil {
		return edge, err
	}
	edge.parentKnown = known != 0
	if parent.Valid {
		edge.parentEntry = parent.String
	}
	return edge, nil
}

func (d *DB) edgesForEntry(sourcePath, entryID string) ([]sourceEdge, error) {
	rows, err := d.sql.Query(`SELECT line, entryId, parentEntryId, parentKnown, messageID
		FROM source_records WHERE sourcePath = ? AND entryId = ? ORDER BY line LIMIT 2`, sourcePath, entryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]sourceEdge, 0, 2)
	for rows.Next() {
		var edge sourceEdge
		var entry, parent sql.NullString
		var known int
		if err := rows.Scan(&edge.line, &entry, &parent, &known, &edge.messageID); err != nil {
			return nil, err
		}
		if entry.Valid {
			edge.entryID = entry.String
		}
		if parent.Valid {
			edge.parentEntry = parent.String
		}
		edge.parentKnown = known != 0
		out = append(out, edge)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
