package server

import (
	"fmt"
	"net/url"

	"github.com/amuldowney/cc-search/internal/transcript"
	"time"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
)

func aliasedInt(q url.Values, name, alias string, fallback int) (int, error) {
	value, err := nonNegativeInt(q, name, fallback)
	if err != nil {
		return 0, err
	}
	other, err := nonNegativeInt(q, alias, fallback)
	if err != nil {
		return 0, err
	}
	if q.Get(name) != "" && q.Get(alias) != "" && value != other {
		return 0, fmt.Errorf("%s and %s disagree", name, alias)
	}
	if q.Get(alias) != "" {
		return other, nil
	}
	return value, nil
}

type provenanceOptions struct {
	provenance   bool
	verifySource bool
}

func parseProvenance(q url.Values) (provenanceOptions, error) {
	var opts provenanceOptions
	var err error
	opts.provenance, err = boolParam(q, "provenance")
	if err != nil {
		return opts, err
	}
	opts.verifySource, err = boolParam(q, "verify_source")
	if err != nil {
		return opts, err
	}
	if opts.verifySource {
		opts.provenance = true
	}
	return opts, nil
}

func (opts provenanceOptions) annotate(db provenanceAnnotator, messages []transcript.Message) error {
	if !opts.provenance {
		return nil
	}
	return db.AnnotateProvenance(messages, opts.verifySource)
}

type provenanceAnnotator interface {
	AnnotateProvenance([]transcript.Message, bool) error
}

type retrievalOptions struct {
	hours, windowMessages, perSession int
	reduceNoise                       bool
}

func parseQueryScope(q url.Values) (index.QueryScope, error) {
	date := func(name string) (*string, error) {
		values, present := q[name]
		if !present {
			return nil, nil
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("%s may be specified only once", name)
		}
		return &values[0], nil
	}
	sinceText, err := date("since")
	if err != nil {
		return index.QueryScope{}, err
	}
	untilText, err := date("until")
	if err != nil {
		return index.QueryScope{}, err
	}
	excludedIDs := q["exclude_id"]
	excludedRanges := q["exclude_range"]
	if len(excludedIDs)+len(excludedRanges) > index.MaxScopeSelectors {
		return index.QueryScope{}, fmt.Errorf("at most %d exclusion selectors are allowed", index.MaxScopeSelectors)
	}
	scope, err := index.ParseQueryScope(sinceText, untilText, excludedIDs, excludedRanges)
	if err != nil {
		return index.QueryScope{}, err
	}
	for _, name := range []string{"platform", "activity", "activity_role"} {
		if values, present := q[name]; present && (len(values) != 1 || values[0] == "") {
			return index.QueryScope{}, fmt.Errorf("%s requires exactly one nonempty value", name)
		}
	}
	return scope.WithSourceFilters(q.Get("platform"), q.Get("activity"), q.Get("activity_role"))
}

func searchExplanation(query string, raw, any, relaxed bool, cwd, session, excludedSession string, scope index.QueryScope, windowHours, windowMessages, perSession int) *output.SearchExplanation {
	mode, effectiveMode := "literal", "AND"
	if raw {
		mode, effectiveMode = "raw", "RAW"
	} else if any {
		mode, effectiveMode = "any", "OR"
	} else if relaxed {
		effectiveMode = "OR"
	}
	formatMillis := func(value *int64) string {
		if value == nil {
			return ""
		}
		return time.UnixMilli(*value).UTC().Format(time.RFC3339Nano)
	}
	ranges := make([]string, 0, len(scope.ExcludedRanges))
	for _, excluded := range scope.ExcludedRanges {
		ranges = append(ranges, excluded.StartID+","+excluded.EndID)
	}
	return &output.SearchExplanation{
		Query: query, Mode: mode, Any: any, EffectiveMode: effectiveMode, Relaxed: relaxed,
		SourceCWD: cwd, SessionID: session, ExcludedSessionFamilyID: excludedSession,
		Platform: scope.Platform, ActivityID: scope.ActivityID, ActivityRole: scope.ActivityRole,
		Since: formatMillis(scope.Since), Until: formatMillis(scope.Until),
		ExcludedIDs: append([]string(nil), scope.ExcludedIDs...), ExcludedRanges: ranges,
		WindowHours: windowHours, WindowMessages: windowMessages, PerSession: perSession,
	}
}

func parseRetrieval(q url.Values) (retrievalOptions, error) {
	var opts retrievalOptions
	var err error
	opts.hours, err = aliasedInt(q, "window_hours", "hours", 0)
	if err != nil {
		return opts, err
	}
	opts.windowMessages, err = nonNegativeInt(q, "window_messages", 0)
	if err != nil {
		return opts, err
	}
	opts.perSession, err = nonNegativeInt(q, "per_session", 0)
	if err != nil {
		return opts, err
	}
	opts.reduceNoise, err = boolParam(q, "reduce_noise")
	return opts, err
}
