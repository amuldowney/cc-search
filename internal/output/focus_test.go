package output

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/transcript"
)

func TestFormatFocusedKeepsEvidenceBeforeNeighboursAndRestoresOrder(t *testing.T) {
	msgs := []transcript.Message{
		{ID: "a", SessionID: "s", Content: "opening"},
		{ID: "b", SessionID: "s", Content: strings.Repeat("large ", 100)},
		{ID: "c", SessionID: "s", Content: "do not deploy"},
		{ID: "d", SessionID: "s", Content: "correction"},
	}
	got := FormatFocused(msgs, Options{Full: true, Budget: 40}, []string{"c"})
	var ids []string
	for _, r := range got.Results {
		ids = append(ids, r.ID)
	}
	if !reflect.DeepEqual(ids, []string{"a", "c", "d"}) || got.Budget.Dropped != 1 || got.Budget.Spent > 40 {
		t.Fatalf("unexpected focus result: %+v", got)
	}
	unlimited := FormatFocused(msgs, Options{Full: true}, []string{"c"})
	if !reflect.DeepEqual(unlimited, Format(msgs, Options{Full: true})) {
		t.Fatal("unlimited output changed")
	}
}

func TestFormatFocusedPreservesHitRankWhenNotAllFit(t *testing.T) {
	msgs := []transcript.Message{{ID: "old", Content: strings.Repeat("x", 80)}, {ID: "best", Content: strings.Repeat("y", 80)}}
	got := FormatFocused(msgs, Options{Full: true, Budget: 60}, []string{"best", "old", "best"})
	if len(got.Results) != 1 || got.Results[0].ID != "best" || got.Budget.Spent != 60 || !got.Budget.Shrunk || got.Budget.Dropped != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestFormatFocusedPreviewBudgetsAndPrefix(t *testing.T) {
	msgs := []transcript.Message{{ID: "earlier", SessionID: "s", Prose: strings.Repeat("猫", 400)}, {ID: "chosen-long-id", SessionID: "s", Prose: strings.Repeat("犬", 400)}}
	for budget := 1; budget <= 250; budget++ {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			got := FormatFocused(msgs, Options{Budget: budget, UseProse: true}, []string{"chosen-long"})
			found := false
			spent := 0
			for _, r := range got.Results {
				if r.ID == "chosen-long-id" {
					found = true
				}
				spent += utf8.RuneCountInString(r.Preview)
			}
			if !found || spent > budget || got.Budget.Spent != spent {
				t.Fatalf("budget=%d: %+v", budget, got)
			}
		})
	}
}

func TestFormatFocusedUsesMatchCentredPreview(t *testing.T) {
	msgs := []transcript.Message{{ID: "hit", Content: strings.Repeat("intro ", 100), SearchPreview: "late correction: do not deploy"}}
	got := FormatFocused(msgs, Options{Budget: 50}, []string{"hit"})
	if len(got.Results) != 1 || !strings.Contains(got.Results[0].Preview, "do not deploy") {
		t.Fatalf("lost matching preview: %+v", got)
	}
}
