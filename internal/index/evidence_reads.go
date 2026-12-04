package index

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/transcript"
)

const MaxReadIDs = 32
const MaxReadRange = 1000
const MaxReadPage = 100000
const DefaultReadPage = 2000

var ErrReadCursor = errors.New("invalid read cursor")
var ErrReadChanged = errors.New("read source changed or unavailable")
var ErrReadBounds = errors.New("invalid read bounds")

type readCursor struct {
	Version int    `json:"v"`
	ID      string `json:"id"`
	Source  string `json:"source"`
	Body    string `json:"body"`
	Prose   bool   `json:"prose"`
	Offset  int    `json:"offset"`
}

func readBody(m transcript.Message, prose bool) string {
	if prose {
		return m.Prose
	}
	return m.Content
}
func bodyDigest(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func validDigest(s string) bool  { b, err := hex.DecodeString(s); return err == nil && len(b) == 32 }

func decodeReadCursor(token string) (readCursor, error) {
	var c readCursor
	if len(token) == 0 || len(token) > 8192 {
		return c, ErrReadCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return c, ErrReadCursor
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&c); err != nil || c.Version != 1 || c.ID == "" || len(c.ID) > 2048 || c.Offset < 0 || !validDigest(c.Source) || !validDigest(c.Body) {
		return c, ErrReadCursor
	}
	// A second JSON value is not part of the cursor protocol.
	if dec.More() {
		return c, ErrReadCursor
	}
	var extra any
	if err = dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return c, ErrReadCursor
	}
	return c, nil
}

// ValidateReadCursor checks untrusted token syntax without opening an index.
func ValidateReadCursor(token string) error { _, err := decodeReadCursor(token); return err }

// MakeReadCursor addresses the next rune of an indexed body, not a trusted
// filesystem path or SQL instruction. Continuation verifies the actual source.
func MakeReadCursor(m transcript.Message, offset int, prose bool) (string, error) {
	if m.Provenance == nil || !validDigest(m.Provenance.SourceSHA256) {
		return "", fmt.Errorf("%w: source version missing; refresh index", ErrReadChanged)
	}
	body := readBody(m, prose)
	if offset < 0 || offset > utf8.RuneCountInString(body) {
		return "", ErrReadBounds
	}
	c := readCursor{Version: 1, ID: m.ID, Source: m.Provenance.SourceSHA256, Body: bodyDigest(body), Prose: prose, Offset: offset}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	if err := ValidateReadCursor(token); err != nil {
		return "", err
	}
	return token, nil
}

type MessagePage struct {
	Message                   transcript.Message
	Offset, NextOffset, Total int
	Cursor, SourceVersion     string
	Complete                  bool
}

func (d *DB) ReadPage(id, token string, size int, prose bool) (MessagePage, error) {
	var page MessagePage
	if size <= 0 || size > MaxReadPage {
		return page, ErrReadBounds
	}
	var c readCursor
	if token != "" {
		var err error
		c, err = decodeReadCursor(token)
		if err != nil {
			return page, err
		}
	}
	m, _, err := d.resolve(id)
	if err != nil {
		return page, err
	}
	msgs := []transcript.Message{m}
	if err = d.AnnotateProvenance(msgs, true); err != nil {
		return page, err
	}
	m = msgs[0]
	if m.Provenance == nil || m.Provenance.Status != "verified" || !validDigest(m.Provenance.SourceSHA256) {
		return page, ErrReadChanged
	}
	body := readBody(m, prose)
	total := utf8.RuneCountInString(body)
	offset := 0
	if token != "" {
		if c.ID != m.ID || c.Prose != prose {
			return page, ErrReadCursor
		}
		if c.Source != m.Provenance.SourceSHA256 || c.Body != bodyDigest(body) {
			return page, ErrReadChanged
		}
		offset = c.Offset
	}
	if offset > total {
		return page, ErrReadCursor
	}
	end := offset + size
	if end > total {
		end = total
	}
	page = MessagePage{Message: m, Offset: offset, NextOffset: end, Total: total, SourceVersion: m.Provenance.SourceSHA256, Complete: end == total}
	if !page.Complete {
		page.Cursor, err = MakeReadCursor(m, end, prose)
		if err != nil {
			return MessagePage{}, err
		}
	}
	// Both display views contain the exact selected page; original byte counts
	// remain available separately on the normalized message.
	page.Message.Content = runeSlice(body, offset, end)
	page.Message.Prose = page.Message.Content
	page.Message.SearchPreview = ""
	return page, nil
}

// runeSlice avoids allocating a whole-message []rune for a bounded page.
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

// ReadMany resolves explicit IDs and returns each message once in deterministic
// chronological session order; no hidden cross-message context is added.
func (d *DB) ReadMany(ids []string) ([]transcript.Message, error) {
	if len(ids) == 0 || len(ids) > MaxReadIDs {
		return nil, ErrReadBounds
	}
	seen := map[string]bool{}
	var args []any
	var marks []string
	for _, id := range ids {
		m, err := d.resolveReference(id)
		if err != nil {
			return nil, err
		}
		if !seen[m.ID] {
			seen[m.ID] = true
			args = append(args, m.ID)
			marks = append(marks, "?")
		}
	}
	return d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId=m.id`+activityJoins("m")+` WHERE m.id IN (`+strings.Join(marks, ",")+`) ORDER BY m.sessionId,m.timestamp,m.rowid`, false, args...)
}

type MessageRange struct {
	Messages                              []transcript.Message
	StartID, EndID, NextID, SourceVersion string
}

// ReadRange is an explicitly chronological range within one source/session,
// not a claim to reconstruct the active branch. NextID follows the row cap.
func (d *DB) ReadRange(start, end string, limit int, version string, prose bool) (MessageRange, error) {
	var result MessageRange
	if limit <= 0 || limit > MaxReadRange || (version != "" && !validDigest(version)) {
		return result, ErrReadBounds
	}
	aRef, err := d.resolveReference(start)
	if err != nil {
		return result, err
	}
	bRef, err := d.resolveReference(end)
	if err != nil {
		return result, err
	}
	a := transcript.Message{ID: aRef.ID, SessionID: aRef.SessionID, Timestamp: aRef.Timestamp}
	b := transcript.Message{ID: bRef.ID, SessionID: bRef.SessionID, Timestamp: bRef.Timestamp}
	ar, br := aRef.RowID, bRef.RowID
	if a.SessionID != b.SessionID || a.Timestamp > b.Timestamp || (a.Timestamp == b.Timestamp && ar > br) {
		return result, fmt.Errorf("%w: range must be forward within one session/source", ErrReadBounds)
	}
	endpoints := []transcript.Message{a, b}
	if err = d.AnnotateProvenance(endpoints, version != ""); err != nil {
		return result, err
	}
	a, b = endpoints[0], endpoints[1]
	if a.Provenance == nil || b.Provenance == nil || a.Provenance.SourcePath != b.Provenance.SourcePath {
		return result, fmt.Errorf("%w: range endpoints must share one source", ErrReadBounds)
	}
	if !validDigest(a.Provenance.SourceSHA256) {
		return result, ErrReadChanged
	}
	// Bind continuation to both source bytes and the normalized display view.
	// Incompatible projection changes must bump this protocol or schema version.
	rangeVersion := bodyDigest(fmt.Sprintf("range-v1:%d:%t:%s", SchemaVersion, prose, a.Provenance.SourceSHA256))
	if version != "" && (a.Provenance.Status != "verified" || rangeVersion != version) {
		return result, ErrReadChanged
	}
	filter := ""
	if prose {
		filter = ` AND (m.prose!='' OR m.id=? OR m.id=?)`
	}
	args := []any{a.SessionID, a.Provenance.SourcePath, a.Timestamp, a.Timestamp, ar, b.Timestamp, b.Timestamp, br}
	if prose {
		args = append(args, a.ID, b.ID)
	}
	args = append(args, limit+1)
	rows, err := d.collect(`SELECT `+selectColumns("m", false)+` FROM messages m LEFT JOIN message_projections p ON p.messageId=m.id`+activityJoins("m")+`
 WHERE m.sessionId=? AND m.sourcePath=?
 AND (m.timestamp>? OR (m.timestamp=? AND m.rowid>=?))
 AND (m.timestamp<? OR (m.timestamp=? AND m.rowid<=?))`+filter+` ORDER BY m.timestamp,m.rowid LIMIT ?`, false, args...)
	if err != nil {
		return result, err
	}
	result = MessageRange{Messages: rows, StartID: a.ID, EndID: b.ID, SourceVersion: rangeVersion}
	if len(rows) > limit {
		result.NextID = rows[limit].ID
		result.Messages = rows[:limit]
	}
	return result, nil
}
