package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
	"github.com/amuldowney/cc-search/internal/transcript"
)

// parse validates common output and count options before opening an index.
func (f *commonFlags) parse(args []string) error {
	if err := f.set.Parse(args); err != nil {
		return err
	}
	if f.format != "json" && f.format != "text" {
		return fmt.Errorf("--format must be json or text")
	}
	for _, name := range []string{"limit", "hours", "window-hours", "window-messages", "hits", "before", "after", "per-session", "preview-length", "budget"} {
		if opt := f.set.Lookup(name); opt != nil {
			if value, ok := opt.Value.(flag.Getter); ok {
				if n, ok := value.Get().(int); ok && n < 0 {
					return fmt.Errorf("--%s must be non-negative", name)
				}
			}
		}
	}
	return nil
}

func (f *commonFlags) visited(name string) bool {
	found := false
	f.set.Visit(func(v *flag.Flag) {
		if v.Name == name {
			found = true
		}
	})
	return found
}

func (f *commonFlags) writeResponse(w io.Writer, value any) error {
	if f.format == "text" {
		return output.WriteText(w, value)
	}
	return writeJSONLine(w, value)
}

type provenanceFlags struct {
	provenance   bool
	verifySource bool
}

func newProvenanceFlags(f *commonFlags) *provenanceFlags {
	p := &provenanceFlags{}
	f.set.BoolVar(&p.provenance, "provenance", false, "include indexed source locators")
	f.set.BoolVar(&p.verifySource, "verify-source", false, "hash source files to verify provenance (implies --provenance)")
	return p
}

func (p *provenanceFlags) annotate(db provenanceAnnotator, messages []transcript.Message) error {
	if !p.provenance && !p.verifySource {
		return nil
	}
	return db.AnnotateProvenance(messages, p.verifySource)
}

type provenanceAnnotator interface {
	AnnotateProvenance([]transcript.Message, bool) error
}

type retrievalFlags struct {
	cwd                                            string
	hours, windowHours, windowMessages, perSession int
	reduceNoise                                    bool
	platform, activityID, activityRole             string
	sinceText, untilText                           string
	sinceSet, untilSet                             bool
	excludedIDs, excludedRanges                    []string
	scope                                          index.QueryScope
}

func newRetrievalFlags(f *commonFlags, relevance bool) *retrievalFlags {
	q := &retrievalFlags{}
	f.set.StringVar(&q.cwd, "cwd", "", "exact session working-directory filter")
	sourceFlag := func(name, usage string, target *string) {
		f.set.Func(name, usage, func(value string) error {
			if f.visited(name) {
				return fmt.Errorf("--%s may be specified only once", name)
			}
			*target = value
			return nil
		})
	}
	sourceFlag("platform", "recorded platform: claude, pi or codex", &q.platform)
	sourceFlag("activity", "effective recorded activity ID", &q.activityID)
	sourceFlag("activity-role", "effective recorded activity role: start, response, terminal or child", &q.activityRole)
	f.set.Func("since", "inclusive RFC3339Nano lower timestamp with explicit offset/Z", func(value string) error {
		if q.sinceSet {
			return fmt.Errorf("--since may be specified only once")
		}
		q.sinceText, q.sinceSet = value, true
		return nil
	})
	f.set.Func("until", "exclusive RFC3339Nano upper timestamp with explicit offset/Z", func(value string) error {
		if q.untilSet {
			return fmt.Errorf("--until may be specified only once")
		}
		q.untilText, q.untilSet = value, true
		return nil
	})
	f.set.Func("exclude-id", "exclude one exact full message ID (repeatable)", func(value string) error {
		if len(q.excludedIDs)+len(q.excludedRanges) >= index.MaxScopeSelectors {
			return fmt.Errorf("at most %d exclusion selectors are allowed", index.MaxScopeSelectors)
		}
		q.excludedIDs = append(q.excludedIDs, value)
		return nil
	})
	f.set.Func("exclude-range", "exclude inclusive chronological START_ID,END_ID bounds (repeatable)", func(value string) error {
		if len(q.excludedIDs)+len(q.excludedRanges) >= index.MaxScopeSelectors {
			return fmt.Errorf("at most %d exclusion selectors are allowed", index.MaxScopeSelectors)
		}
		q.excludedRanges = append(q.excludedRanges, value)
		return nil
	})
	f.set.IntVar(&q.hours, "hours", 0, "only the last H hours (alias for --window-hours)")
	f.set.IntVar(&q.windowHours, "window-hours", 0, "only the last H hours")
	if relevance {
		f.set.IntVar(&q.windowMessages, "window-messages", 0, "only search the newest M messages in the selected scope")
		f.set.IntVar(&q.perSession, "per-session", 0, "maximum hits per session before the overall limit (0 = unlimited)")
		f.set.BoolVar(&q.reduceNoise, "reduce-noise", false, "demote copied skill documents and echoed search-result JSON")
	}
	return q
}

func (q *retrievalFlags) resolve(f *commonFlags) error {
	if f.visited("hours") && f.visited("window-hours") && q.hours != q.windowHours {
		return fmt.Errorf("%w: --hours and --window-hours disagree", errUsage)
	}
	if !f.visited("hours") {
		q.hours = q.windowHours
	}
	var sinceText, untilText *string
	if q.sinceSet {
		sinceText = &q.sinceText
	}
	if q.untilSet {
		untilText = &q.untilText
	}
	scope, err := index.ParseQueryScope(sinceText, untilText, q.excludedIDs, q.excludedRanges)
	if err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	for _, option := range []struct{ name, value string }{{"platform", q.platform}, {"activity", q.activityID}, {"activity-role", q.activityRole}} {
		if f.visited(option.name) && option.value == "" {
			return fmt.Errorf("%w: --%s requires a value", errUsage, option.name)
		}
	}
	q.scope, err = scope.WithSourceFilters(q.platform, q.activityID, q.activityRole)
	if err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	return nil
}

func scopeUsageError(err error) error {
	if errors.Is(err, index.ErrInvalidScope) {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	return err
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
