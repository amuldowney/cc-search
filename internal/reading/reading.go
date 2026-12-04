// Package reading shares bounded evidence-read rendering between CLI and HTTP.
package reading

import (
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
	"github.com/amuldowney/cc-search/internal/transcript"
)

// Format keeps focus evidence before context, describes omissions exactly, and
// supplies versioned continuations for clipped full bodies. Metadata-only
// annotation is cheap and never checks source files unless verification is asked.
func Format(db *index.DB, msgs []transcript.Message, opts output.Options, focus []string, provenance, verify bool) (output.Response, error) {
	if provenance || verify || (opts.Full && opts.Budget > 0) {
		if err := db.AnnotateProvenance(msgs, verify); err != nil {
			return output.Response{}, err
		}
	}
	return FromAnnotated(msgs, opts, focus, provenance || verify), nil
}

// FromAnnotated renders an already annotated pinned snapshot after its reader
// closes. It performs no database or filesystem access.
func FromAnnotated(msgs []transcript.Message, opts output.Options, focus []string, provenance bool) output.Response {
	resp := output.FormatFocused(msgs, opts, focus)
	originals := make(map[string]transcript.Message, len(msgs))
	retained := map[string]bool{}
	for _, m := range msgs {
		originals[m.ID] = m
	}
	for i := range resp.Results {
		r := &resp.Results[i]
		retained[r.ID] = true
		m := originals[r.ID]
		if opts.Full {
			body := m.Content
			if opts.UseProse {
				body = m.Prose
			}
			total, end := utf8.RuneCountInString(body), utf8.RuneCountInString(r.Content)
			if end < total {
				resp.Truncated = true
				offset := 0
				if span := m.MatchSpan; span != nil && span.Start >= 0 && span.End > span.Start && span.End <= total {
					before := max(0, (end-(span.End-span.Start))/2)
					offset = min(max(0, span.Start-before), total-end)
					r.Content = runeSlice(body, offset, offset+end)
				}
				end += offset
				r.BodyRange = &output.BodyRange{Offset: offset, NextOffset: end, Total: total, Unit: "runes", Complete: false}
				if end < total {
					if cursor, err := index.MakeReadCursor(m, end, opts.UseProse); err == nil {
						r.Cursor = cursor
					} else {
						r.ContinuationError = err.Error()
					}
				}
				if offset > 0 {
					if cursor, err := index.MakeReadCursor(m, 0, opts.UseProse); err == nil {
						r.RestartCursor = cursor
					} else {
						r.ContinuationError = err.Error()
					}
				}
			}
		}
		if !provenance {
			r.Provenance = nil
		}
	}
	for _, m := range msgs {
		if !retained[m.ID] {
			resp.OmittedIDs = append(resp.OmittedIDs, m.ID)
		}
	}
	return resp
}

// runeSlice keeps exact UTF-8 bytes without a whole-message rune allocation.
func runeSlice(body string, from, to int) string {
	lo, hi, n := len(body), len(body), 0
	for pos := range body {
		if n == from {
			lo = pos
		}
		if n == to {
			hi = pos
			break
		}
		n++
	}
	return body[lo:hi]
}

func Page(db *index.DB, id, cursor string, size int, opts output.Options, provenance bool) (output.Response, error) {
	requested := size
	if opts.Budget > 0 && size > opts.Budget {
		size = opts.Budget
	}
	page, err := db.ReadPage(id, cursor, size, opts.UseProse)
	if err != nil {
		return output.Response{}, err
	}
	opts.Full = true
	resp := output.Format([]transcript.Message{page.Message}, opts)
	bounds := output.BodyRange{Offset: page.Offset, NextOffset: page.NextOffset, Total: page.Total, Unit: "runes", Complete: page.Complete}
	resp.Page = &output.ReadPage{BodyRange: bounds, Cursor: page.Cursor, SourceVersion: page.SourceVersion}
	resp.Truncated = !page.Complete
	resp.Budget.Shrunk = opts.Budget > 0 && requested > opts.Budget && page.Total-page.Offset > opts.Budget
	if len(resp.Results) > 0 {
		resultBounds := bounds
		resultBounds.Complete = page.Offset == 0 && page.Complete
		resp.Results[0].BodyRange = &resultBounds
		if !provenance {
			resp.Results[0].Provenance = nil
		}
	}
	return resp, nil
}

func Many(db *index.DB, ids []string, opts output.Options, provenance, verify bool) (output.Response, error) {
	msgs, err := db.ReadMany(ids)
	if err != nil {
		return output.Response{}, err
	}
	return Format(db, msgs, opts, nil, provenance, verify)
}

func Range(db *index.DB, start, end string, limit int, version string, opts output.Options, provenance, verify bool) (output.Response, error) {
	span, err := db.ReadRange(start, end, limit, version, opts.UseProse)
	if err != nil {
		return output.Response{}, err
	}
	resp, err := Format(db, span.Messages, opts, nil, provenance, verify)
	if err != nil {
		return output.Response{}, err
	}
	next := span.NextID
	if len(resp.OmittedIDs) > 0 {
		next = resp.OmittedIDs[0]
	}
	resp.Range = &output.ReadRange{StartID: span.StartID, EndID: span.EndID, NextID: next, SourceVersion: span.SourceVersion, Mode: "chronological"}
	resp.Truncated = resp.Truncated || next != ""
	return resp, nil
}
