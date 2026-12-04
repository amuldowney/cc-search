package cli

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
	"github.com/amuldowney/cc-search/internal/reading"
)

type readIDs []string

func (ids *readIDs) String() string { return strings.Join(*ids, ",") }
func (ids *readIDs) Set(s string) error {
	if s == "" || len(s) > 2048 {
		return fmt.Errorf("read ID must contain 1–2048 bytes")
	}
	*ids = append(*ids, s)
	return nil
}

type readModes struct {
	ids                            readIDs
	through, cursor, sourceVersion string
	size, limit                    int
	page                           bool
}

func newReadModes(f *commonFlags) *readModes {
	m := &readModes{}
	f.set.Var(&m.ids, "id", "additional message ID (repeatable; at most 32 total)")
	f.set.StringVar(&m.through, "through", "", "inclusive last ID of a chronological source/session range")
	f.set.IntVar(&m.limit, "limit", 100, "maximum range messages (1–1000)")
	f.set.IntVar(&m.size, "page-size", index.DefaultReadPage, "exact single-message page length in runes (1–100000)")
	f.set.StringVar(&m.cursor, "cursor", "", "versioned single-message continuation")
	f.set.StringVar(&m.sourceVersion, "source-version", "", "expected range source SHA256 from a prior response")
	return m
}

func flagBool(f *commonFlags, name string) bool {
	v := f.set.Lookup(name)
	return v != nil && v.Value.String() == "true"
}

func (m *readModes) validate(f *commonFlags) error {
	m.page = f.visited("page-size") || f.visited("cursor")
	if m.size <= 0 || m.size > index.MaxReadPage {
		return fmt.Errorf("%w: --page-size must be 1–100000", errUsage)
	}
	if len(m.ids)+1 > index.MaxReadIDs {
		return fmt.Errorf("%w: at most 32 read IDs", errUsage)
	}
	modes := 0
	if m.page {
		modes++
	}
	if m.through != "" {
		modes++
	}
	if len(m.ids) > 0 {
		modes++
	}
	if modes > 1 {
		return fmt.Errorf("%w: page, multiple-ID and range read modes cannot be combined", errUsage)
	}
	if modes > 0 && (flagBool(f, "branch") || (f.visited("before") && f.set.Lookup("before").Value.String() != "0") || (f.visited("after") && f.set.Lookup("after").Value.String() != "0")) {
		return fmt.Errorf("%w: bounded read modes do not accept branch or neighbouring context", errUsage)
	}
	if m.page && f.visited("preview-length") {
		return fmt.Errorf("%w: pages return exact text, not previews", errUsage)
	}
	if f.visited("cursor") {
		if err := index.ValidateReadCursor(m.cursor); err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
	}
	if f.visited("limit") && (m.through == "" || m.limit <= 0 || m.limit > index.MaxReadRange) {
		return fmt.Errorf("%w: --limit is 1–1000 and requires --through", errUsage)
	}
	if f.visited("through") && m.through == "" {
		return fmt.Errorf("%w: --through requires an ID", errUsage)
	}
	if f.visited("source-version") {
		raw, err := hex.DecodeString(m.sourceVersion)
		if m.through == "" || err != nil || len(raw) != 32 {
			return fmt.Errorf("%w: --source-version requires a range and a SHA256", errUsage)
		}
	}
	return nil
}

func (m *readModes) execute(db *index.DB, id string, f *commonFlags) (bool, output.Response, error) {
	opts := f.outputOptions(false)
	provenance, verify := flagBool(f, "provenance"), flagBool(f, "verify-source")
	if m.page {
		r, e := reading.Page(db, id, m.cursor, m.size, opts, provenance || verify)
		return true, r, e
	}
	if m.through != "" {
		r, e := reading.Range(db, id, m.through, m.limit, m.sourceVersion, opts, provenance, verify)
		return true, r, e
	}
	if len(m.ids) > 0 {
		r, e := reading.Many(db, append([]string{id}, m.ids...), opts, provenance, verify)
		return true, r, e
	}
	return false, output.Response{}, nil
}
