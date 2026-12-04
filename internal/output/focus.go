package output

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/transcript"
)

// HitReferences returns compact metadata-only handles. Context bodies live in
// Results once, so Hits cannot bypass the caller's total evidence-body budget.
func HitReferences(msgs []transcript.Message) Response {
	refs := append([]transcript.Message(nil), msgs...)
	for i := range refs {
		refs[i].Content, refs[i].Prose, refs[i].SearchPreview = "", "", ""
	}
	return Format(refs, Options{})
}

// FormatFocused spends a bounded context budget on the addressed evidence
// before its neighbours, then restores the input's display order. Oversized
// incidental full bodies are skipped, not allowed to hide subsequent evidence.
// IDs may be exact or unambiguous prefixes (the read layer resolves ambiguity).
// Ordinary ranked search/last output still uses Format unchanged.
func FormatFocused(msgs []transcript.Message, opts Options, ids []string) Response {
	if opts.Budget <= 0 || len(ids) == 0 {
		return Format(msgs, opts)
	}
	positions := make(map[string]int, len(msgs))
	for i, m := range msgs {
		positions[m.ID] = i
	}
	var anchors []transcript.Message
	chosen := map[int]bool{}
	for _, id := range ids {
		pos, ok := positions[id]
		if !ok {
			pos = -1
			for i, m := range msgs {
				if strings.HasPrefix(m.ID, id) {
					if pos >= 0 {
						pos = -1
						break
					}
					pos = i
				}
			}
			ok = pos >= 0
		}
		if ok && !chosen[pos] {
			chosen[pos] = true
			anchors = append(anchors, msgs[pos])
		}
	}
	if len(anchors) == 0 {
		return Format(msgs, opts)
	}
	out := Format(anchors, opts)
	remaining := opts.Budget - out.Budget.Spent
	if remaining > 0 {
		near := make(map[string][]int)
		for i, m := range msgs {
			if chosen[i] {
				near[m.SessionID] = append(near[m.SessionID], i)
			}
		}
		distance := func(i int) int {
			ps := near[msgs[i].SessionID]
			if len(ps) == 0 {
				return len(msgs) + 1
			}
			k := sort.SearchInts(ps, i)
			d := len(msgs) + 1
			if k < len(ps) {
				d = ps[k] - i
			}
			if k > 0 && i-ps[k-1] < d {
				d = i - ps[k-1]
			}
			return d
		}
		var order []int
		for i := range msgs {
			if !chosen[i] {
				order = append(order, i)
			}
		}
		sort.SliceStable(order, func(i, j int) bool { return distance(order[i]) < distance(order[j]) })
		var extras []transcript.Message
		for _, i := range order {
			if opts.Full {
				body := msgs[i].Content
				if opts.UseProse {
					body = msgs[i].Prose
				}
				n := utf8.RuneCountInString(body)
				if n > remaining {
					continue
				}
				remaining -= n
			}
			extras = append(extras, msgs[i])
		}
		moreOpts := opts
		moreOpts.Budget = opts.Budget - out.Budget.Spent
		more := Format(extras, moreOpts)
		out.Results = append(out.Results, more.Results...)
		out.Budget.Spent += more.Budget.Spent
		out.Budget.Shrunk = out.Budget.Shrunk || more.Budget.Shrunk
	}
	sort.SliceStable(out.Results, func(i, j int) bool { return positions[out.Results[i].ID] < positions[out.Results[j].ID] })
	out.Total = len(out.Results)
	out.Budget.Dropped = len(msgs) - out.Total
	out.Truncated = opts.Truncated || out.Budget.Dropped > 0
	return out
}
