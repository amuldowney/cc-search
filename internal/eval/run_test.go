package eval

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/amuldowney/cc-search/internal/index"
)

func TestRunBuildsLocalFixtureIndexAndKeepsRetrievalControlsHonest(t *testing.T) {
	dataset, err := LoadDataset("fixtures")
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "fixture.db")
	writer, err := index.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	stats, syncErr := writer.Sync(filepath.Dir(dataset.CorpusPath))
	closeErr := writer.Close()
	if syncErr != nil || closeErr != nil {
		t.Fatalf("index fixture corpus: sync=%v close=%v", syncErr, closeErr)
	}
	reader, err := index.OpenReader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	report := Run(dataset, reader, stats, "test-head", "test-branch")
	badCommand := dataset.Cases[12]
	badCommand.Match = "not-a-command-match-mode"
	errorDataset := dataset
	errorDataset.Cases = []Case{badCommand, dataset.Cases[0]}
	errorReport := Run(errorDataset, reader, stats, "test-head", "test-branch")
	if err := ValidateReport(errorReport); err != nil {
		t.Fatalf("query-level failure invalidated the report: %v", err)
	}
	if errorReport.QueryCalls != 2 || errorReport.Cases[0].QueryError == "" || errorReport.Cases[0].FailureTaxonomy[0] != "query_error" || errorReport.Cases[1].ResultCount == 0 {
		t.Fatalf("query error did not remain a case result while later query ran: %+v", errorReport.Cases)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateReport(report); err != nil {
		t.Fatal(err)
	}
	if report.QueryCalls != 70 || report.Metrics.CaseCount != 70 || report.Metrics.AnswerableCaseCount != 62 || report.Metrics.UnanswerableControlCount != 8 {
		t.Fatalf("seed run counts = calls:%d metrics:%+v", report.QueryCalls, report.Metrics)
	}
	if report.Metrics.RelevantEvidenceRetrieved == 0 || report.Metrics.ReadBytes == 0 || report.Metrics.Calls != report.QueryCalls {
		t.Fatalf("retrieval run did not produce meaningful retrieval/read metrics: %+v", report.Metrics)
	}
	for _, result := range report.Cases {
		if result.Kind == "command" && !result.PairedOutputFound {
			t.Errorf("command case %s did not retrieve its expected paired output", result.ID)
		}
	}
	invalidReport := report
	invalidReport.Metrics.ReadBytes++
	if err := ValidateReport(invalidReport); err == nil {
		t.Fatal("accepted an aggregate read-byte metric that disagrees with per-case measurements")
	}
	if report.Metrics.ModelTokens != nil || report.Metrics.ModelCostUSD != nil || report.Metrics.EndToEndAnswerAccuracy != nil {
		t.Fatalf("model-side measures must stay unavailable: %+v", report.Metrics)
	}
	encoded, err := json.Marshal(report.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"model_tokens", "model_cost_usd", "end_to_end_answer_accuracy"} {
		if value, exists := fields[key]; !exists || value != nil {
			t.Fatalf("%s JSON value = %#v; want unavailable/null", key, value)
		}
	}
}
