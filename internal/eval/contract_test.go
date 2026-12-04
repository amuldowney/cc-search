package eval

import (
	"encoding/json"
	"testing"
)

func TestSeedHasMinimumNamedCasesAndBothSplits(t *testing.T) {
	dataset, err := LoadDataset("fixtures")
	if err != nil {
		t.Fatal(err)
	}
	if len(dataset.Cases) < minimumCases {
		t.Fatalf("seed has %d cases; want at least %d named, distinct cases", len(dataset.Cases), minimumCases)
	}
	ids, names, splits := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range dataset.Cases {
		if c.ID == "" || c.Name == "" {
			t.Fatalf("case must have a stable id and name: %+v", c)
		}
		if ids[c.ID] || names[c.Name] {
			t.Fatalf("case id/name is not unique: %+v", c)
		}
		ids[c.ID], names[c.Name], splits[c.Split] = true, true, true
	}
	if !splits["development"] || !splits["held_out_synthetic"] {
		t.Fatalf("seed must have explicit development and held_out_synthetic splits; got %v", splits)
	}
}

func TestMetricsUseEvidenceRecallMRRAndDistinctReadUnits(t *testing.T) {
	metrics := summarize([]CaseResult{
		{
			Answerable: true, ExpectedRelevantIDs: []string{"one", "two"},
			RelevantRetrievedIDs: []string{"two"}, FirstRelevantRank: 2,
			CallCount: 1, ResultCount: 2, ReadBytes: 5, ReadCharacters: 3, DurationNS: 10,
		},
		{
			Answerable: true, ExpectedRelevantIDs: []string{"three"},
			CallCount: 1, ResultCount: 0, ReadBytes: 0, ReadCharacters: 0, DurationNS: 20,
		},
		{
			Answerable: false, ResultCount: 1, CallCount: 1,
			ReadBytes: 4, ReadCharacters: 3, DurationNS: 30,
		},
	})
	if metrics.RelevantEvidenceExpected != 3 || metrics.RelevantEvidenceRetrieved != 1 || metrics.RelevantEvidenceCoverage == nil || *metrics.RelevantEvidenceCoverage != 1.0/3 {
		t.Fatalf("evidence coverage = %+v; want 1/3 (missed evidence counts in denominator)", metrics)
	}
	if metrics.AnswerableFirstRelevantMRR == nil || *metrics.AnswerableFirstRelevantMRR != 0.25 {
		t.Fatalf("answerable MRR = %+v; want (1/2 + 0)/2 = 0.25", metrics.AnswerableFirstRelevantMRR)
	}
	if metrics.ReadBytes != 9 || metrics.ReadCharacters != 6 {
		t.Fatalf("read bytes/chars = %d/%d; want 9 bytes and 6 Unicode characters", metrics.ReadBytes, metrics.ReadCharacters)
	}
	if metrics.UnanswerableControlCount != 1 || metrics.UnanswerableControlsWithCandidate != 1 {
		t.Fatalf("unanswerable retrieval controls = %+v; candidate retrieval must not become an abstention score", metrics)
	}
	if err := ValidateMetrics(metrics); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceSpanMustBelongToTheExpectedMessage(t *testing.T) {
	err := validateEvidence("case-one", "session-one:expected", "text from another message", map[string]string{"session-one:expected": `{"uuid":"expected","content":"different evidence"}`})
	if err == nil {
		t.Fatal("accepted an evidence span that exists only in a different message")
	}
}

func TestReadUnitsDistinguishUtf8BytesFromUnicodeCharacters(t *testing.T) {
	bytes, characters := readUnits("雪a")
	if bytes != 4 || characters != 2 {
		t.Fatalf("read units for 雪a = %d bytes / %d characters; want 4 / 2", bytes, characters)
	}
}

func TestMetricsRejectImpossibleCountsAndUndefinedDenominators(t *testing.T) {
	bad := Metrics{RelevantEvidenceExpected: 1, RelevantEvidenceRetrieved: 2}
	if err := ValidateMetrics(bad); err == nil {
		t.Fatal("accepted more retrieved evidence than expected")
	}
	bad = Metrics{RelevantEvidenceCoverage: floatPointer(0)}
	if err := ValidateMetrics(bad); err == nil {
		t.Fatal("accepted a numeric coverage with no judged evidence denominator")
	}
	bad = Metrics{Calls: 2, ObservedTotalNS: 10, MeanObservedCallNS: 4}
	if err := ValidateMetrics(bad); err == nil {
		t.Fatal("accepted mean timing inconsistent with the call count")
	}
}

func TestLatencyQuantilesUseObservedNearestRanks(t *testing.T) {
	m := summarize([]CaseResult{{CallCount: 1, DurationNS: 40}, {CallCount: 1, DurationNS: 10}, {CallCount: 1, DurationNS: 30}, {CallCount: 1, DurationNS: 20}})
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		P50 *int64 `json:"p50_observed_call_ns"`
		P95 *int64 `json:"p95_observed_call_ns"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.P50 == nil || got.P95 == nil || *got.P50 != 20 || *got.P95 != 40 {
		t.Fatalf("missing/incorrect nearest-rank latency quantiles: %s", b)
	}
}

func TestEvidenceSpanCannotBeSatisfiedOnlyByRecordMetadata(t *testing.T) {
	corpus := []byte(`{"uuid":"metadata-only-marker","sessionId":"session-a","type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"actual body evidence"}}` + "\n")
	messages, err := messageLines(corpus, "corpus.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateEvidence("test", "session-a:metadata-only-marker", "metadata-only-marker", messages); err == nil {
		t.Fatal("accepted metadata text as evidence in a message body")
	}
}

func floatPointer(value float64) *float64 { return &value }
