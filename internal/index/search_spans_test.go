package index

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/amuldowney/cc-search/internal/transcript"
)

func TestMatchOffsetsReferToExactUnicodeBody(t *testing.T) {
	prefix := strings.Repeat("雪🙂 unrelated ", 500)
	db, _ := newIndex(t, []msg{{"assistant", prefix + "do not DEPLOY config.name", 1}})
	for _, tc := range []struct {
		query      string
		raw, prose bool
		want       string
	}{
		{"deployed", false, true, "DEPLOY"}, {`"config.name"`, true, true, "config.name"}, {"deploy", false, false, "DEPLOY"},
	} {
		hits, err := db.Search(SearchOptions{Query: tc.query, Raw: tc.raw, ProseOnly: tc.prose, MatchOffsets: true})
		if err != nil || len(hits) != 1 || hits[0].MatchSpan == nil {
			t.Fatalf("%+v: %v %+v", tc, err, hits)
		}
		body := hits[0].Content
		if tc.prose {
			body = hits[0].Prose
		}
		span := hits[0].MatchSpan
		if got := runeSlice(body, span.Start, span.End); got != tc.want {
			t.Fatalf("offsets are not in original Unicode body: %+v %q want %q", span, got, tc.want)
		}
	}
}

func TestReadCursorSyntaxRejectsTrailingDataAndUnknownFields(t *testing.T) {
	// Use the actual encoder for the valid control, but no source file is opened.
	m := transcript.Message{ID: "message", Content: "雪🙂test", Provenance: &transcript.Provenance{SourceSHA256: strings.Repeat("a", 64)}}
	token, err := MakeReadCursor(m, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateReadCursor(token); err != nil {
		t.Fatal(err)
	}
	c, err := decodeReadCursor(token)
	if err != nil || c.Offset != 2 || c.ID != "message" {
		t.Fatalf("bad valid control: %+v %v", c, err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	invalid := []string{"", token + "=", strings.Repeat("a", 8193), "not-a-cursor"}
	for _, body := range []string{string(raw) + " {}", string(raw) + " trailing", strings.TrimSuffix(string(raw), "}") + `,"extra":true}`, "[]"} {
		invalid = append(invalid, base64.RawURLEncoding.EncodeToString([]byte(body)))
	}
	for _, bad := range invalid {
		if ValidateReadCursor(bad) == nil {
			t.Fatalf("accepted invalid cursor: %.40s", bad)
		}
	}
}
