package index

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/amuldowney/cc-search/internal/transcript"
)

// sessionFamilyIDs follows only recorded parent/child metadata and returns the
// connected conversation family containing sessionID. Parent references may be
// session IDs or source paths; unresolved references remain opaque graph nodes
// so they can still connect known siblings without guessing at relationships.
func (d *DB) sessionFamilyIDs(sessionID string) ([]string, error) {
	if sessionID == "" {
		return nil, nil
	}

	type sessionRow struct {
		path, id, parent string
	}
	rows, err := d.sql.Query(`SELECT sourcePath, sessionId, COALESCE(parentSession, '') FROM sessions`)
	if err != nil {
		return nil, err
	}
	sessions := []sessionRow{}
	idNodes := map[string]string{}
	pathNodes := map[string]string{}
	for rows.Next() {
		var row sessionRow
		if err := rows.Scan(&row.path, &row.id, &row.parent); err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, row)
		if row.id != "" {
			idNodes[row.id] = sessionNode(row.id)
		}
		if row.path != "" {
			node := sessionNode(row.id)
			if node == "" {
				node = pathNode(row.path)
			}
			for _, representation := range transcriptSiblings(row.path) {
				pathNodes[representation] = node
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	adjacent := map[string]map[string]struct{}{}
	addEdge := func(a, b string) {
		if a == "" || b == "" {
			return
		}
		if adjacent[a] == nil {
			adjacent[a] = map[string]struct{}{}
		}
		if adjacent[b] == nil {
			adjacent[b] = map[string]struct{}{}
		}
		adjacent[a][b] = struct{}{}
		adjacent[b][a] = struct{}{}
	}
	resolveSessionReference := func(value string) string {
		if value == "" {
			return ""
		}
		if node := pathNodes[value]; node != "" {
			return node
		}
		if node := idNodes[value]; node != "" {
			return node
		}
		if filepath.IsAbs(value) || strings.Contains(value, string(filepath.Separator)) ||
			strings.Contains(value, `\`) || strings.HasSuffix(value, ".jsonl") {
			return pathNode(value)
		}
		// An unresolved non-path parentSession value is still a recorded ID.
		return sessionNode(value)
	}
	resolveActivityParentID := func(value string) string {
		if node := idNodes[value]; node != "" {
			return node
		}
		if value == "" {
			return ""
		}
		return sessionNode(value)
	}
	resolveSourcePath := func(value string) string {
		if node := pathNodes[value]; node != "" {
			return node
		}
		if node := idNodes[value]; node != "" {
			return node
		}
		if value == "" {
			return ""
		}
		return pathNode(value)
	}
	for _, row := range sessions {
		node := sessionNode(row.id)
		if node == "" {
			node = pathNode(row.path)
		}
		addEdge(node, resolveSessionReference(row.parent))
	}

	activityRows, err := d.sql.Query(`SELECT COALESCE(parentSessionId, ''), COALESCE(parentSourcePath, ''), COALESCE(childSessionPath, '') FROM activities`)
	if err != nil {
		return nil, err
	}
	for activityRows.Next() {
		var parentID, parentPath, childPath string
		if err := activityRows.Scan(&parentID, &parentPath, &childPath); err != nil {
			activityRows.Close()
			return nil, err
		}
		parent := resolveActivityParentID(parentID)
		if parentID == "" {
			parent = resolveSourcePath(parentPath)
		} else if parentPath != "" {
			// Both values are persisted evidence for the same parent. Join them
			// when present so either form can connect to other recorded links.
			addEdge(parent, resolveSourcePath(parentPath))
		}
		child := resolveSourcePath(childPath)
		addEdge(parent, child)
	}
	if err := activityRows.Err(); err != nil {
		activityRows.Close()
		return nil, err
	}
	if err := activityRows.Close(); err != nil {
		return nil, err
	}

	start := sessionNode(sessionID)
	seen := map[string]struct{}{start: {}}
	queue := []string{start}
	for head := 0; head < len(queue); head++ {
		node := queue[head]
		for next := range adjacent[node] {
			if _, ok := seen[next]; ok {
				continue
			}
			seen[next] = struct{}{}
			queue = append(queue, next)
		}
	}

	ids := make([]string, 0, len(seen))
	for node := range seen {
		if strings.HasPrefix(node, "session:") {
			id := strings.TrimPrefix(node, "session:")
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func sessionNode(id string) string {
	if id == "" {
		return ""
	}
	return "session:" + id
}
func pathNode(path string) string { return "path:" + path }

func sessionExclusions(d *DB, selectedSession, familySession, directSession string) ([]string, error) {
	if selectedSession != "" {
		return nil, nil
	}
	ids := []string{}
	if familySession != "" {
		family, err := d.sessionFamilyIDs(familySession)
		if err != nil {
			return nil, err
		}
		ids = append(ids, family...)
	}
	if directSession != "" {
		found := false
		for _, id := range ids {
			if id == directSession {
				found = true
				break
			}
		}
		if !found {
			ids = append(ids, directSession)
		}
	}
	return ids, nil
}

// ExpandContextScopedExcludingSessionFamily composes caller-selected seen/time
// scopes with the recorded execution-family boundary before exposing context.
func (d *DB) ExpandContextScopedExcludingSessionFamily(hits []transcript.Message, before, after int, proseOnly bool, scope QueryScope, hours int, familyID string) ([]ContextMessage, error) {
	if familyID == "" {
		return d.ExpandContextScoped(hits, before, after, proseOnly, scope, hours)
	}
	family, err := d.sessionFamilyIDs(familyID)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool, len(family))
	for _, id := range family {
		excluded[id] = true
	}
	filteredHits := make([]transcript.Message, 0, len(hits))
	for _, hit := range hits {
		if !excluded[hit.SessionID] {
			filteredHits = append(filteredHits, hit)
		}
	}
	expanded, err := d.ExpandContextScoped(filteredHits, before, after, proseOnly, scope, hours)
	if err != nil {
		return nil, err
	}
	out := expanded[:0]
	for _, item := range expanded {
		if !excluded[item.Message.SessionID] {
			out = append(out, item)
		}
	}
	return out, nil
}

func sessionExclusionClause(column string, excluded []string) (string, []any) {
	if len(excluded) == 0 {
		return "", nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(excluded)), ",")
	args := make([]any, 0, len(excluded))
	for _, id := range excluded {
		args = append(args, id)
	}
	return " AND " + column + " NOT IN (" + placeholders + ")", args
}
