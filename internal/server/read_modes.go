package server

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
	"github.com/amuldowney/cc-search/internal/reading"
)

type readMode struct {
	ids                      []string
	through, cursor, version string
	size, limit              int
	page, provenance, verify bool
}

func parseReadMode(q url.Values) (readMode, error) {
	m := readMode{through: q.Get("through"), cursor: q.Get("cursor"), version: q.Get("source_version")}
	var err error
	m.size, err = nonNegativeInt(q, "page_size", index.DefaultReadPage)
	if err != nil {
		return m, err
	}
	m.limit, err = nonNegativeInt(q, "limit", 100)
	if err != nil {
		return m, err
	}
	if len(q["id"]) > 1 {
		m.ids = append(m.ids, q["id"][1:]...)
	}
	m.ids = append(m.ids, q["ids"]...)
	for i, id := range m.ids {
		m.ids[i] = strings.TrimSpace(id)
		if m.ids[i] == "" || len(id) > 2048 {
			return m, fmt.Errorf("invalid additional read ID")
		}
	}
	if len(m.ids)+1 > index.MaxReadIDs {
		return m, fmt.Errorf("at most 32 read IDs")
	}
	m.provenance, err = boolParam(q, "provenance")
	if err != nil {
		return m, err
	}
	m.verify, err = boolParam(q, "verify_source")
	if err != nil {
		return m, err
	}
	m.page = q.Has("page_size") || q.Has("cursor")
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
		return m, fmt.Errorf("page, multiple-ID and range modes cannot be combined")
	}
	branch, err := boolParam(q, "branch")
	if err != nil {
		return m, err
	}
	if modes > 0 {
		before, err := nonNegativeInt(q, "before", 0)
		if err != nil {
			return m, err
		}
		after, err := nonNegativeInt(q, "after", 0)
		if err != nil {
			return m, err
		}
		if branch || before > 0 || after > 0 {
			return m, fmt.Errorf("bounded read modes do not accept branch or neighbouring context")
		}
	}
	if m.size <= 0 || m.size > index.MaxReadPage {
		return m, fmt.Errorf("page_size must be 1–100000")
	}
	if m.page && q.Has("preview_length") {
		return m, fmt.Errorf("pages return exact text, not previews")
	}
	if q.Has("cursor") {
		if err := index.ValidateReadCursor(m.cursor); err != nil {
			return m, err
		}
	}
	if q.Has("limit") && (m.through == "" || m.limit <= 0 || m.limit > index.MaxReadRange) {
		return m, fmt.Errorf("limit is 1–1000 and requires through")
	}
	if q.Has("through") && m.through == "" {
		return m, fmt.Errorf("through requires an ID")
	}
	if q.Has("source_version") {
		b, err := hex.DecodeString(m.version)
		if m.through == "" || err != nil || len(b) != 32 {
			return m, fmt.Errorf("source_version requires a range and a SHA256")
		}
	}
	return m, nil
}

func (m readMode) execute(db *index.DB, id string, opts output.Options) (bool, output.Response, error) {
	var r output.Response
	var err error
	handled := true
	switch {
	case m.page:
		r, err = reading.Page(db, id, m.cursor, m.size, opts, m.provenance || m.verify)
	case m.through != "":
		r, err = reading.Range(db, id, m.through, m.limit, m.version, opts, m.provenance, m.verify)
	case len(m.ids) > 0:
		r, err = reading.Many(db, append([]string{id}, m.ids...), opts, m.provenance, m.verify)
	default:
		handled = false
	}
	if errors.Is(err, index.ErrReadCursor) || errors.Is(err, index.ErrReadBounds) {
		err = apiError{status: http.StatusBadRequest, code: "invalid_input", message: err.Error()}
	}
	if errors.Is(err, index.ErrReadChanged) {
		err = apiError{status: http.StatusConflict, code: "source_changed", message: err.Error()}
	}
	if errors.Is(err, index.ErrNoSuchID) {
		err = apiError{status: http.StatusNotFound, code: "not_found", message: err.Error()}
	}
	if errors.Is(err, index.ErrAmbiguousID) {
		err = apiError{status: http.StatusConflict, code: "ambiguous_id", message: err.Error()}
	}
	return handled, r, err
}
