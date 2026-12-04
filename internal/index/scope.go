package index

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// MaxScopeSelectors caps exclusion selectors so callers cannot create
	// oversized requests or SQLite statements. The combined count applies to
	// explicit IDs and chronological ranges.
	MaxScopeSelectors = 128
	maxScopeIDLength  = 512
)

// ErrInvalidScope reports malformed or contradictory caller-selected scope.
var ErrInvalidScope = errors.New("invalid query scope")

// IDRange excludes an inclusive chronological interval between two messages.
// Bounds may be exact message IDs or unique prefixes resolved by the index.
type IDRange struct {
	StartID string
	EndID   string
}

// QueryScope is a caller-controlled, reusable retrieval scope. Millisecond
// timestamps are half-open [Since, Until); pointers distinguish absent bounds
// from the valid Unix epoch value zero. Exclusions are not privacy filtering
// and are never persisted as global visited state.
type QueryScope struct {
	Since          *int64
	Until          *int64
	ExcludedIDs    []string
	ExcludedRanges []IDRange
	Platform       string
	ActivityID     string
	ActivityRole   string
	// A valid sub-millisecond interval may contain no stored millisecond.
	emptyMillis bool
}

func (scope QueryScope) empty() bool {
	return scope.Since == nil && scope.Until == nil && len(scope.ExcludedIDs) == 0 && len(scope.ExcludedRanges) == 0 && scope.Platform == "" && scope.ActivityID == "" && scope.ActivityRole == ""
}

// ParseQueryScope parses optional RFC3339Nano date strings and repeatable
// selectors. A nil date means absent; a pointer to an empty string is invalid.
func ParseQueryScope(sinceText, untilText *string, excludedIDs, excludedRanges []string) (QueryScope, error) {
	var scope QueryScope
	var err error
	if sinceText != nil {
		scope.Since, err = parseScopeTime("since", *sinceText)
		if err != nil {
			return QueryScope{}, err
		}
	}
	if untilText != nil {
		scope.Until, err = parseScopeTime("until", *untilText)
		if err != nil {
			return QueryScope{}, err
		}
	}
	if len(excludedIDs)+len(excludedRanges) > MaxScopeSelectors {
		return QueryScope{}, fmt.Errorf("%w: at most %d exclusion selectors are allowed", ErrInvalidScope, MaxScopeSelectors)
	}
	for _, id := range excludedIDs {
		if strings.TrimSpace(id) == "" || len(id) > maxScopeIDLength {
			return QueryScope{}, fmt.Errorf("%w: excluded IDs must be non-empty and at most %d bytes", ErrInvalidScope, maxScopeIDLength)
		}
	}
	for _, selector := range excludedRanges {
		if len(selector) > maxScopeIDLength*2+1 {
			return QueryScope{}, fmt.Errorf("%w: excluded range selector is too long", ErrInvalidScope)
		}
		parts := strings.Split(selector, ",")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return QueryScope{}, fmt.Errorf("%w: --exclude-range must be START_ID,END_ID", ErrInvalidScope)
		}
		start, end := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if len(start) > maxScopeIDLength || len(end) > maxScopeIDLength {
			return QueryScope{}, fmt.Errorf("%w: range IDs must be at most %d bytes", ErrInvalidScope, maxScopeIDLength)
		}
		scope.ExcludedRanges = append(scope.ExcludedRanges, IDRange{StartID: start, EndID: end})
	}
	if sinceText != nil && untilText != nil {
		start, _ := time.Parse(time.RFC3339Nano, *sinceText)
		end, _ := time.Parse(time.RFC3339Nano, *untilText)
		if !start.Before(end) {
			return QueryScope{}, fmt.Errorf("%w: since must be earlier than until (until is exclusive)", ErrInvalidScope)
		}
		scope.emptyMillis = *scope.Since == *scope.Until
	}
	scope.ExcludedIDs = append([]string(nil), excludedIDs...)
	if err := validateQueryScope(scope); err != nil {
		return QueryScope{}, err
	}
	return scope, nil
}

func parseScopeTime(name, value string) (*int64, error) {
	if value == "" || strings.TrimSpace(value) != value {
		return nil, fmt.Errorf("%w: --%s must be an RFC3339Nano timestamp with an explicit offset or Z", ErrInvalidScope, name)
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, fmt.Errorf("%w: --%s must be an RFC3339Nano timestamp with an explicit offset or Z: %v", ErrInvalidScope, name, err)
	}
	// Stored timestamps are integer milliseconds. Both half-open thresholds
	// need ceil, not truncation, including instants before the Unix epoch.
	millis := parsed.UnixMilli()
	if parsed.Nanosecond()%int(time.Millisecond) != 0 {
		millis++
	}
	return &millis, nil
}

// WithSourceFilters adds recorded-metadata selectors, never authorship/trust
// inference. Unknown platform/activity metadata does not match a requested filter.
func (scope QueryScope) WithSourceFilters(platform, activityID, role string) (QueryScope, error) {
	scope.Platform, scope.ActivityID, scope.ActivityRole = platform, activityID, role
	if err := validateQueryScope(scope); err != nil {
		return QueryScope{}, err
	}
	return scope, nil
}

func validateQueryScope(scope QueryScope) error {
	switch scope.Platform {
	case "", "claude", "pi", "codex":
	default:
		return fmt.Errorf("%w: platform must be claude, pi or codex", ErrInvalidScope)
	}
	switch scope.ActivityRole {
	case "", "start", "response", "terminal", "child":
	default:
		return fmt.Errorf("%w: activity role must be start, response, terminal or child", ErrInvalidScope)
	}
	if len(scope.ActivityID) > maxScopeIDLength || (scope.ActivityID != "" && strings.TrimSpace(scope.ActivityID) == "") {
		return fmt.Errorf("%w: invalid activity ID", ErrInvalidScope)
	}
	if len(scope.ExcludedIDs)+len(scope.ExcludedRanges) > MaxScopeSelectors {
		return fmt.Errorf("%w: at most %d exclusion selectors are allowed", ErrInvalidScope, MaxScopeSelectors)
	}
	for _, id := range scope.ExcludedIDs {
		if strings.TrimSpace(id) == "" || len(id) > maxScopeIDLength {
			return fmt.Errorf("%w: excluded IDs must be non-empty and at most %d bytes", ErrInvalidScope, maxScopeIDLength)
		}
	}
	for _, r := range scope.ExcludedRanges {
		if strings.TrimSpace(r.StartID) == "" || strings.TrimSpace(r.EndID) == "" || len(r.StartID) > maxScopeIDLength || len(r.EndID) > maxScopeIDLength {
			return fmt.Errorf("%w: range bounds must be non-empty IDs of at most %d bytes", ErrInvalidScope, maxScopeIDLength)
		}
	}
	if scope.Since != nil && scope.Until != nil && (*scope.Since > *scope.Until || (*scope.Since == *scope.Until && !scope.emptyMillis)) {
		return fmt.Errorf("%w: since must be earlier than until (until is exclusive)", ErrInvalidScope)
	}
	return nil
}

type preparedScope struct {
	QueryScope
	ranges []resolvedRange
}

type resolvedRange struct {
	sourcePath     string
	sessionID      string
	startTimestamp int64
	endTimestamp   int64
	startRowID     int64
	endRowID       int64
}

func (d *DB) prepareScope(scope QueryScope) (preparedScope, error) {
	if err := validateQueryScope(scope); err != nil {
		return preparedScope{}, err
	}
	prepared := preparedScope{QueryScope: scope}
	for _, selector := range scope.ExcludedRanges {
		start, startRow, err := d.resolve(selector.StartID)
		if err != nil {
			return preparedScope{}, fmt.Errorf("%w: resolve range start %q: %w", ErrInvalidScope, selector.StartID, err)
		}
		end, endRow, err := d.resolve(selector.EndID)
		if err != nil {
			return preparedScope{}, fmt.Errorf("%w: resolve range end %q: %w", ErrInvalidScope, selector.EndID, err)
		}
		var startSource, endSource string
		if err := d.sql.QueryRow(`SELECT sourcePath FROM messages WHERE rowid = ?`, startRow).Scan(&startSource); err != nil {
			return preparedScope{}, err
		}
		if err := d.sql.QueryRow(`SELECT sourcePath FROM messages WHERE rowid = ?`, endRow).Scan(&endSource); err != nil {
			return preparedScope{}, err
		}
		if startSource != endSource || start.SessionID != end.SessionID {
			return preparedScope{}, fmt.Errorf("%w: range bounds must be in the same indexed source and session", ErrInvalidScope)
		}
		if start.Timestamp > end.Timestamp || (start.Timestamp == end.Timestamp && startRow > endRow) {
			return preparedScope{}, fmt.Errorf("%w: excluded range must run forward chronologically", ErrInvalidScope)
		}
		prepared.ranges = append(prepared.ranges, resolvedRange{
			sourcePath: startSource, sessionID: start.SessionID,
			startTimestamp: start.Timestamp, endTimestamp: end.Timestamp,
			startRowID: startRow, endRowID: endRow,
		})
	}
	return prepared, nil
}

// predicate returns SQL conditions for an aliased messages row. A resolved
// chronological range is tied to both its indexed source and session.
func (scope preparedScope) predicate(alias string) (string, []any) {
	var conditions []string
	var args []any
	if scope.Since != nil {
		conditions = append(conditions, alias+`.timestamp >= ?`)
		args = append(args, *scope.Since)
	}
	if scope.Until != nil {
		conditions = append(conditions, alias+`.timestamp < ?`)
		args = append(args, *scope.Until)
	}
	if scope.Platform != "" {
		conditions = append(conditions, `EXISTS (SELECT 1 FROM file_evidence scopedFile WHERE scopedFile.path = `+alias+`.sourcePath AND scopedFile.platform = ?)`)
		args = append(args, scope.Platform)
	}
	if scope.ActivityID != "" {
		conditions = append(conditions, `(`+alias+`.activityId = ? OR (COALESCE(`+alias+`.activityId, '') = '' AND EXISTS (SELECT 1 FROM activities scopedActivity WHERE scopedActivity.childSessionPath = `+alias+`.sourcePath AND scopedActivity.activityId = ?)))`)
		args = append(args, scope.ActivityID, scope.ActivityID)
	}
	if scope.ActivityRole != "" {
		conditions = append(conditions, `COALESCE(NULLIF(`+alias+`.activityRole, ''), CASE WHEN EXISTS (SELECT 1 FROM activities scopedRole WHERE scopedRole.childSessionPath = `+alias+`.sourcePath) THEN 'child' ELSE '' END) = ?`)
		args = append(args, scope.ActivityRole)
	}
	if len(scope.ExcludedIDs) > 0 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(scope.ExcludedIDs)), ",")
		conditions = append(conditions, alias+`.id NOT IN (`+placeholders+`)`)
		for _, id := range scope.ExcludedIDs {
			args = append(args, id)
		}
	}
	for _, r := range scope.ranges {
		conditions = append(conditions, `NOT (`+alias+`.sourcePath = ? AND `+alias+`.sessionId = ? AND
			(`+alias+`.timestamp > ? OR (`+alias+`.timestamp = ? AND `+alias+`.rowid >= ?)) AND
			(`+alias+`.timestamp < ? OR (`+alias+`.timestamp = ? AND `+alias+`.rowid <= ?)))`)
		args = append(args, r.sourcePath, r.sessionID,
			r.startTimestamp, r.startTimestamp, r.startRowID,
			r.endTimestamp, r.endTimestamp, r.endRowID)
	}
	if len(conditions) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(conditions, " AND "), args
}
