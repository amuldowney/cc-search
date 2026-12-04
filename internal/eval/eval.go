// Package eval implements the deterministic, retrieval-only synthetic seed.
package eval

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/transcript"
)

const minimumCases = 60

// Manifest describes the immutable synthetic corpus and its authored judgments.
type Manifest struct {
	SchemaVersion             int    `json:"schema_version"`
	DatasetVersion            string `json:"dataset_version"`
	AsOfCutoff                string `json:"as_of_cutoff"`
	Provenance                string `json:"provenance"`
	IndexSchemaVersion        int    `json:"index_schema_version"`
	Files                     Files  `json:"files"`
	CaseCount                 int    `json:"case_count"`
	AnswerableCaseCount       int    `json:"answerable_case_count"`
	HeldOutSyntheticCaseCount int    `json:"held_out_synthetic_case_count"`
	DevelopmentCaseCount      int    `json:"development_case_count"`
}

// Files names the dataset inputs and their frozen SHA-256 checksums.
type Files struct {
	CasesFile    string `json:"cases_file"`
	CasesSHA256  string `json:"cases_sha256"`
	CorpusFile   string `json:"corpus_file"`
	CorpusSHA256 string `json:"corpus_sha256"`
}

// Evidence is a judged relevant message span.
type Evidence struct {
	ID   string `json:"id"`
	Span string `json:"span"`
	Role string `json:"role,omitempty"`
}

// CounterEvidence describes a known conflicting or superseded message.
type CounterEvidence struct {
	ID     string `json:"id"`
	Span   string `json:"span"`
	Reason string `json:"reason"`
}

// NegativeEvidence is a known plausible-but-irrelevant candidate for a query.
type NegativeEvidence struct {
	ID     string `json:"id"`
	Span   string `json:"span"`
	Reason string `json:"reason"`
}

// Case is one named retrieval judgment. Answer elements are annotations, never
// appended to or used to construct the query.
type Case struct {
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Split            string             `json:"split"`
	Kind             string             `json:"kind"`
	Category         string             `json:"category"`
	Query            string             `json:"query"`
	Limit            int                `json:"limit,omitempty"`
	Match            string             `json:"match,omitempty"`
	IncludeOutput    bool               `json:"include_output,omitempty"`
	PairedOutputSpan string             `json:"paired_output_span,omitempty"`
	ReduceNoise      bool               `json:"reduce_noise,omitempty"`
	Answerable       bool               `json:"answerable"`
	ControlType      string             `json:"control_type,omitempty"`
	RelevantEvidence []Evidence         `json:"relevant_evidence"`
	CounterEvidence  []CounterEvidence  `json:"counter_evidence,omitempty"`
	NegativeEvidence []NegativeEvidence `json:"negative_evidence,omitempty"`
	AnswerElements   []string           `json:"answer_elements"`
	KnownLimit       string             `json:"known_limit,omitempty"`
	ControlNote      string             `json:"control_note,omitempty"`
}

// Dataset is a verified view of the frozen files.
type Dataset struct {
	Root           string
	CorpusPath     string
	Manifest       Manifest
	ManifestSHA256 string
	Cases          []Case
}

// LoadDataset verifies file hashes, split/case counts, as-of dates, and every
// referenced evidence ID/span before an evaluation can touch an index.
func LoadDataset(root string) (Dataset, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return Dataset{}, err
	}
	manifestPath := filepath.Join(root, "manifest.json")
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return Dataset{}, fmt.Errorf("read eval manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return Dataset{}, fmt.Errorf("decode eval manifest: %w", err)
	}
	if manifest.SchemaVersion != 1 || manifest.DatasetVersion == "" || manifest.Provenance == "" {
		return Dataset{}, errors.New("unsupported or incomplete eval manifest")
	}
	if manifest.IndexSchemaVersion <= 0 {
		return Dataset{}, errors.New("fixture must identify its baseline index schema")
	}
	cutoff, err := time.Parse(time.RFC3339, manifest.AsOfCutoff)
	if err != nil {
		return Dataset{}, fmt.Errorf("invalid as-of cutoff: %w", err)
	}
	casesPath, err := fixturePath(root, manifest.Files.CasesFile)
	if err != nil {
		return Dataset{}, err
	}
	corpusPath, err := fixturePath(root, manifest.Files.CorpusFile)
	if err != nil {
		return Dataset{}, err
	}
	casesBytes, err := os.ReadFile(casesPath)
	if err != nil {
		return Dataset{}, fmt.Errorf("read eval cases: %w", err)
	}
	corpusBytes, err := os.ReadFile(corpusPath)
	if err != nil {
		return Dataset{}, fmt.Errorf("read eval corpus: %w", err)
	}
	if got := digest(casesBytes); got != manifest.Files.CasesSHA256 {
		return Dataset{}, fmt.Errorf("case checksum mismatch: got %s", got)
	}
	if got := digest(corpusBytes); got != manifest.Files.CorpusSHA256 {
		return Dataset{}, fmt.Errorf("corpus checksum mismatch: got %s", got)
	}
	var cases []Case
	if err := json.Unmarshal(casesBytes, &cases); err != nil {
		return Dataset{}, fmt.Errorf("decode eval cases: %w", err)
	}
	if err := validateDataset(manifest, cases, corpusBytes, cutoff); err != nil {
		return Dataset{}, err
	}
	return Dataset{
		Root: root, CorpusPath: corpusPath, Manifest: manifest,
		ManifestSHA256: digest(manifestBytes), Cases: cases,
	}, nil
}

func fixturePath(root, name string) (string, error) {
	if name == "" || filepath.IsAbs(name) || filepath.Clean(name) != name || name == "." || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid fixture path %q", name)
	}
	return filepath.Join(root, name), nil
}

func validateDataset(manifest Manifest, cases []Case, corpus []byte, cutoff time.Time) error {
	if len(cases) < minimumCases || len(cases) != manifest.CaseCount {
		return fmt.Errorf("eval case count is %d (manifest %d); want at least %d", len(cases), manifest.CaseCount, minimumCases)
	}
	ids, names := map[string]bool{}, map[string]bool{}
	corpusMessages, err := messageLines(corpus, manifest.Files.CorpusFile)
	if err != nil {
		return err
	}
	splits := map[string]int{}
	answerable := 0
	for _, c := range cases {
		if c.ID == "" || c.Name == "" || c.Query == "" || ids[c.ID] || names[c.Name] {
			return fmt.Errorf("case has missing/duplicate id, name, or query: %q", c.ID)
		}
		ids[c.ID], names[c.Name] = true, true
		if c.Split != "development" && c.Split != "held_out_synthetic" {
			return fmt.Errorf("case %s has invalid split %q", c.ID, c.Split)
		}
		splits[c.Split]++
		if c.Kind != "search" && c.Kind != "command" {
			return fmt.Errorf("case %s has invalid query kind %q", c.ID, c.Kind)
		}
		if c.Answerable {
			answerable++
			if len(c.RelevantEvidence) == 0 || len(c.AnswerElements) == 0 {
				return fmt.Errorf("answerable case %s needs judged evidence and answer elements", c.ID)
			}
		} else if len(c.RelevantEvidence) != 0 || len(c.AnswerElements) != 0 || c.ControlType == "" {
			return fmt.Errorf("unanswerable control %s must have no target evidence/answer and declare a control type", c.ID)
		}
		for _, answer := range c.AnswerElements {
			if answer == "" || strings.Contains(strings.ToLower(c.Query), strings.ToLower(answer)) {
				return fmt.Errorf("case %s leaks an answer element into its query", c.ID)
			}
		}
		for _, evidence := range c.RelevantEvidence {
			if err := validateEvidence(c.ID, evidence.ID, evidence.Span, corpusMessages); err != nil {
				return err
			}
		}
		for _, evidence := range c.CounterEvidence {
			if err := validateEvidence(c.ID, evidence.ID, evidence.Span, corpusMessages); err != nil {
				return err
			}
		}
		for _, evidence := range c.NegativeEvidence {
			if err := validateEvidence(c.ID, evidence.ID, evidence.Span, corpusMessages); err != nil {
				return err
			}
		}
		if c.PairedOutputSpan != "" && !strings.Contains(string(corpus), c.PairedOutputSpan) {
			return fmt.Errorf("case %s paired output span is absent from corpus", c.ID)
		}
		if c.Kind == "command" && c.PairedOutputSpan == "" {
			return fmt.Errorf("command case %s needs an expected paired output span", c.ID)
		}
	}
	if splits["development"] == 0 || splits["held_out_synthetic"] == 0 || splits["development"] != manifest.DevelopmentCaseCount || splits["held_out_synthetic"] != manifest.HeldOutSyntheticCaseCount || answerable != manifest.AnswerableCaseCount {
		return fmt.Errorf("manifest split/answerable counts do not match the case file")
	}
	if err := validateCorpusTimes(corpus, cutoff); err != nil {
		return err
	}
	return nil
}

func messageLines(data []byte, corpusFile string) (map[string]string, error) {
	messages := map[string]string{}
	fileSession := strings.TrimSuffix(filepath.Base(corpusFile), ".jsonl")
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	parser := new(transcript.Parser)
	for line := 1; scanner.Scan(); line++ {
		if !json.Valid(scanner.Bytes()) {
			return nil, fmt.Errorf("corpus line %d is invalid JSON", line)
		}
		message, ok := parser.ParseLine(scanner.Bytes())
		if !ok {
			continue
		}
		id := message.ID
		if message.SessionID != "" && message.SessionID != fileSession && !parser.IsCodex() {
			id = message.SessionID + ":" + id
		}
		if _, duplicate := messages[id]; duplicate {
			return nil, fmt.Errorf("corpus has duplicate evidence ID %s", id)
		}
		messages[id] = message.Content
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return messages, nil
}

func validateEvidence(caseID, id, span string, messages map[string]string) error {
	if id == "" || span == "" {
		return fmt.Errorf("case %s has empty evidence id/span", caseID)
	}
	message, ok := messages[id]
	if !ok {
		return fmt.Errorf("case %s references unknown evidence id %s", caseID, id)
	}
	if !strings.Contains(message, span) {
		return fmt.Errorf("case %s evidence span for %s is absent from that message", caseID, id)
	}
	return nil
}

func validateCorpusTimes(data []byte, cutoff time.Time) error {
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		var record struct {
			Timestamp string `json:"timestamp"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("corpus line %d is invalid JSON: %w", line, err)
		}
		if record.Timestamp == "" {
			continue
		}
		timestamp, err := time.Parse(time.RFC3339Nano, record.Timestamp)
		if err != nil {
			return fmt.Errorf("corpus line %d has invalid timestamp: %w", line, err)
		}
		if timestamp.After(cutoff) {
			return fmt.Errorf("corpus line %d is after as-of cutoff %s", line, cutoff.Format(time.RFC3339))
		}
	}
	return scanner.Err()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// CaseResult records retrieval only. No generated answer is produced or scored.
type CaseResult struct {
	ID                     string   `json:"id"`
	Name                   string   `json:"name"`
	Split                  string   `json:"split"`
	Category               string   `json:"category"`
	Kind                   string   `json:"kind"`
	Query                  string   `json:"query"`
	PairedOutputFound      bool     `json:"paired_output_found,omitempty"`
	Answerable             bool     `json:"answerable"`
	ControlType            string   `json:"control_type,omitempty"`
	ExpectedRelevantIDs    []string `json:"expected_relevant_ids"`
	CounterEvidenceIDs     []string `json:"counter_evidence_ids,omitempty"`
	KnownNegativeIDs       []string `json:"known_negative_ids,omitempty"`
	RankedIDs              []string `json:"ranked_ids"`
	RelevantRetrievedIDs   []string `json:"relevant_retrieved_ids"`
	CounterRetrievedIDs    []string `json:"counter_retrieved_ids,omitempty"`
	KnownNegativeRetrieved []string `json:"known_negative_retrieved_ids,omitempty"`
	FirstRelevantRank      int      `json:"first_relevant_rank,omitempty"`
	ResultCount            int      `json:"result_count"`
	ReadBytes              int64    `json:"read_bytes"`
	ReadCharacters         int64    `json:"read_characters"`
	CallCount              int      `json:"call_count"`
	DurationNS             int64    `json:"duration_ns"`
	QueryError             string   `json:"query_error,omitempty"`
	FailureTaxonomy        []string `json:"failure_taxonomy"`
}

// Metrics reports only retrieval quantities; model-side measures remain null.
type Metrics struct {
	CaseCount                         int      `json:"case_count"`
	AnswerableCaseCount               int      `json:"answerable_case_count"`
	UnanswerableControlCount          int      `json:"unanswerable_control_count"`
	RelevantEvidenceExpected          int      `json:"relevant_evidence_expected"`
	RelevantEvidenceRetrieved         int      `json:"relevant_evidence_retrieved"`
	RelevantEvidenceCoverage          *float64 `json:"relevant_evidence_coverage"`
	AnswerableCasesWithRelevantHit    int      `json:"answerable_cases_with_relevant_hit"`
	AnswerableFirstRelevantMRR        *float64 `json:"answerable_first_relevant_mrr"`
	UnanswerableControlsWithCandidate int      `json:"unanswerable_controls_with_candidate"`
	ExplicitNegativeEvidenceExpected  int      `json:"explicit_negative_evidence_expected"`
	ExplicitNegativeEvidenceRetrieved int      `json:"explicit_negative_evidence_retrieved"`
	Calls                             int      `json:"calls"`
	Results                           int      `json:"results"`
	ReadBytes                         int64    `json:"read_bytes"`
	ReadCharacters                    int64    `json:"read_characters"`
	ObservedTotalNS                   int64    `json:"observed_total_ns"`
	MeanObservedCallNS                int64    `json:"mean_observed_call_ns"`
	P50ObservedCallNS                 int64    `json:"p50_observed_call_ns"`
	P95ObservedCallNS                 int64    `json:"p95_observed_call_ns"`
	ModelTokens                       *int64   `json:"model_tokens"`
	ModelCostUSD                      *float64 `json:"model_cost_usd"`
	EndToEndAnswerAccuracy            *float64 `json:"end_to_end_answer_accuracy"`
}

// RunReport is a versioned, reproducible retrieval-only run record.
type RunReport struct {
	ReportSchemaVersion        int                `json:"report_schema_version"`
	DatasetVersion             string             `json:"dataset_version"`
	Provenance                 string             `json:"provenance"`
	AsOfCutoff                 string             `json:"as_of_cutoff"`
	SourceGitHead              string             `json:"source_git_head"`
	SourceGitBranch            string             `json:"source_git_branch"`
	SourceGitDirty             bool               `json:"source_git_dirty"`
	BaselineIndexSchemaVersion int                `json:"baseline_index_schema_version"`
	StartedAt                  string             `json:"started_at"`
	FinishedAt                 string             `json:"finished_at"`
	CorpusSHA256               string             `json:"corpus_sha256"`
	CasesSHA256                string             `json:"cases_sha256"`
	ManifestSHA256             string             `json:"manifest_sha256"`
	IndexSchemaVersion         int                `json:"index_schema_version"`
	SQLiteBuildTag             string             `json:"sqlite_build_tag"`
	SearchLimit                int                `json:"search_limit"`
	QueryCalls                 int                `json:"query_calls"`
	IndexingStats              index.SyncStats    `json:"indexing_stats"`
	Metrics                    Metrics            `json:"metrics"`
	MetricsBySplit             map[string]Metrics `json:"metrics_by_split"`
	FailureCounts              map[string]int     `json:"failure_counts_by_taxonomy"`
	Cases                      []CaseResult       `json:"cases"`
	Notes                      []string           `json:"notes"`
}

// Run executes every fixed query exactly once. Query-level errors are retained
// as case failures and do not abort the remaining deterministic run.
func Run(dataset Dataset, reader *index.DB, stats index.SyncStats, head, branch string) RunReport {
	started := time.Now()
	report := RunReport{
		ReportSchemaVersion:        1,
		DatasetVersion:             dataset.Manifest.DatasetVersion,
		Provenance:                 dataset.Manifest.Provenance,
		AsOfCutoff:                 dataset.Manifest.AsOfCutoff,
		SourceGitHead:              head,
		SourceGitBranch:            branch,
		StartedAt:                  started.UTC().Format(time.RFC3339Nano),
		CorpusSHA256:               dataset.Manifest.Files.CorpusSHA256,
		CasesSHA256:                dataset.Manifest.Files.CasesSHA256,
		ManifestSHA256:             dataset.ManifestSHA256,
		IndexSchemaVersion:         index.SchemaVersion,
		BaselineIndexSchemaVersion: dataset.Manifest.IndexSchemaVersion,
		SQLiteBuildTag:             "sqlite_fts5",
		SearchLimit:                20,
		IndexingStats:              stats,
		MetricsBySplit:             map[string]Metrics{},
		FailureCounts:              map[string]int{},
		Notes: []string{
			"Retrieval-only evidence coverage and ranking; no answering model was run.",
			"held_out_synthetic is authored synthetic holdout, not blind or real-world evaluation.",
			"Unanswerable controls measure candidate retrieval only, not abstention or hallucination.",
			"Model token, cost, and end-to-end answer-accuracy fields are unavailable (null).",
		},
	}
	results := make([]CaseResult, 0, len(dataset.Cases))
	for _, c := range dataset.Cases {
		cr := CaseResult{
			ID: c.ID, Name: c.Name, Split: c.Split, Category: c.Category,
			Kind: c.Kind, Query: c.Query, Answerable: c.Answerable,
			ControlType: c.ControlType, CallCount: 1,
			ExpectedRelevantIDs: make([]string, 0, len(c.RelevantEvidence)),
			RankedIDs:           []string{}, RelevantRetrievedIDs: []string{},
		}
		for _, evidence := range c.RelevantEvidence {
			cr.ExpectedRelevantIDs = append(cr.ExpectedRelevantIDs, evidence.ID)
		}
		for _, evidence := range c.CounterEvidence {
			cr.CounterEvidenceIDs = append(cr.CounterEvidenceIDs, evidence.ID)
		}
		for _, evidence := range c.NegativeEvidence {
			cr.KnownNegativeIDs = append(cr.KnownNegativeIDs, evidence.ID)
		}
		start := time.Now()
		if c.Kind == "command" {
			limit := c.Limit
			if limit <= 0 {
				limit = 20
			}
			commands, err := reader.Commands(index.CommandOptions{
				Query: c.Query, Match: c.Match, Limit: limit, IncludeOutput: c.IncludeOutput,
			})
			if err != nil {
				cr.QueryError = err.Error()
			} else {
				cr.ResultCount = len(commands)
				for _, command := range commands {
					cr.RankedIDs = append(cr.RankedIDs, command.MessageID)
					bytes, characters := readUnits(command.Arguments, command.Output)
					cr.ReadBytes += bytes
					cr.ReadCharacters += characters
					if slices.Contains(cr.ExpectedRelevantIDs, command.MessageID) && strings.Contains(command.Output, c.PairedOutputSpan) {
						cr.PairedOutputFound = true
					}
				}
			}
		} else {
			limit := c.Limit
			if limit <= 0 {
				limit = 20
			}
			messages, err := reader.Search(index.SearchOptions{
				Query: c.Query, Limit: limit, ProseOnly: true, ReduceNoise: c.ReduceNoise,
			})
			if err != nil {
				cr.QueryError = err.Error()
			} else {
				cr.ResultCount = len(messages)
				for _, message := range messages {
					cr.RankedIDs = append(cr.RankedIDs, message.ID)
					bytes, characters := readUnits(message.Content)
					cr.ReadBytes += bytes
					cr.ReadCharacters += characters
				}
			}
		}
		cr.DurationNS = time.Since(start).Nanoseconds()
		if cr.QueryError != "" {
			cr.FailureTaxonomy = append(cr.FailureTaxonomy, "query_error")
		} else {
			cr.FirstRelevantRank = firstRank(cr.RankedIDs, cr.ExpectedRelevantIDs)
			cr.RelevantRetrievedIDs = intersectionInRankOrder(cr.RankedIDs, cr.ExpectedRelevantIDs)
			cr.CounterRetrievedIDs = intersectionInRankOrder(cr.RankedIDs, cr.CounterEvidenceIDs)
			cr.KnownNegativeRetrieved = intersectionInRankOrder(cr.RankedIDs, cr.KnownNegativeIDs)
			if c.Answerable {
				if len(cr.RelevantRetrievedIDs) == 0 {
					if c.KnownLimit != "" {
						cr.FailureTaxonomy = append(cr.FailureTaxonomy, "known_lexical_gap")
					} else {
						cr.FailureTaxonomy = append(cr.FailureTaxonomy, "missed_all_relevant_evidence")
					}
				} else if len(cr.RelevantRetrievedIDs) < len(cr.ExpectedRelevantIDs) {
					cr.FailureTaxonomy = append(cr.FailureTaxonomy, "partial_relevant_evidence")
				}
			} else if cr.ResultCount > 0 {
				cr.FailureTaxonomy = append(cr.FailureTaxonomy, "unanswerable_control_candidate_retrieved")
			}
			if len(cr.KnownNegativeRetrieved) > 0 {
				cr.FailureTaxonomy = append(cr.FailureTaxonomy, "known_negative_candidate_retrieved")
			}
			if c.Kind == "command" && c.Answerable && !cr.PairedOutputFound {
				cr.FailureTaxonomy = append(cr.FailureTaxonomy, "paired_output_not_retrieved")
			}
			if len(cr.CounterRetrievedIDs) > 0 && cr.FirstRelevantRank > 0 {
				firstCounter := firstRank(cr.RankedIDs, cr.CounterEvidenceIDs)
				if firstCounter > 0 && firstCounter < cr.FirstRelevantRank {
					cr.FailureTaxonomy = append(cr.FailureTaxonomy, "counter_evidence_ranked_before_current_support")
				}
			}
		}
		if len(cr.FailureTaxonomy) == 0 {
			cr.FailureTaxonomy = []string{"none"}
		}
		for _, failure := range cr.FailureTaxonomy {
			report.FailureCounts[failure]++
		}
		results = append(results, cr)
	}
	report.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	report.Cases = results
	report.QueryCalls = len(results)
	report.Metrics = summarize(results)
	for _, split := range []string{"development", "held_out_synthetic"} {
		var selected []CaseResult
		for _, result := range results {
			if result.Split == split {
				selected = append(selected, result)
			}
		}
		report.MetricsBySplit[split] = summarize(selected)
	}
	return report
}

func readUnits(parts ...string) (bytes, characters int64) {
	for _, part := range parts {
		bytes += int64(len(part))
		characters += int64(utf8.RuneCountInString(part))
	}
	return bytes, characters
}

func firstRank(ranked, expected []string) int {
	set := make(map[string]bool, len(expected))
	for _, id := range expected {
		set[id] = true
	}
	for i, id := range ranked {
		if set[id] {
			return i + 1
		}
	}
	return 0
}

func intersectionInRankOrder(ranked, expected []string) []string {
	set := make(map[string]bool, len(expected))
	for _, id := range expected {
		set[id] = true
	}
	var found []string
	for _, id := range ranked {
		if set[id] && !slices.Contains(found, id) {
			found = append(found, id)
		}
	}
	return found
}

func summarize(results []CaseResult) Metrics {
	m := Metrics{CaseCount: len(results)}
	var reciprocal float64
	var reciprocalCases int
	var durations []int64
	for _, result := range results {
		if result.CallCount > 0 {
			durations = append(durations, result.DurationNS)
		}
		m.Calls += result.CallCount
		m.Results += result.ResultCount
		m.ReadBytes += result.ReadBytes
		m.ReadCharacters += result.ReadCharacters
		m.ObservedTotalNS += result.DurationNS
		if result.Answerable {
			m.AnswerableCaseCount++
			m.RelevantEvidenceExpected += len(result.ExpectedRelevantIDs)
			m.RelevantEvidenceRetrieved += len(result.RelevantRetrievedIDs)
			if len(result.RelevantRetrievedIDs) > 0 {
				m.AnswerableCasesWithRelevantHit++
			}
			if result.FirstRelevantRank > 0 {
				reciprocal += 1 / float64(result.FirstRelevantRank)
			}
			reciprocalCases++
		} else {
			m.UnanswerableControlCount++
			if result.ResultCount > 0 {
				m.UnanswerableControlsWithCandidate++
			}
		}
		m.ExplicitNegativeEvidenceExpected += len(result.KnownNegativeIDs)
		m.ExplicitNegativeEvidenceRetrieved += len(result.KnownNegativeRetrieved)
	}
	if m.RelevantEvidenceExpected > 0 {
		coverage := float64(m.RelevantEvidenceRetrieved) / float64(m.RelevantEvidenceExpected)
		m.RelevantEvidenceCoverage = &coverage
	}
	if reciprocalCases > 0 {
		mrr := reciprocal / float64(reciprocalCases)
		m.AnswerableFirstRelevantMRR = &mrr
	}
	if len(durations) > 0 {
		slices.Sort(durations)
		m.P50ObservedCallNS = durations[(len(durations)*50+99)/100-1]
		m.P95ObservedCallNS = durations[(len(durations)*95+99)/100-1]
	}
	if m.Calls > 0 {
		m.MeanObservedCallNS = m.ObservedTotalNS / int64(m.Calls)
	}
	return m
}

// ValidateMetrics checks internal unit and denominator invariants before a
// report is serialized. These are integrity errors, not retrieval outcomes.
func ValidateMetrics(m Metrics) error {
	if m.RelevantEvidenceRetrieved > m.RelevantEvidenceExpected || m.Results < 0 || m.ReadBytes < 0 || m.ReadCharacters < 0 || m.Calls < 0 || m.ObservedTotalNS < 0 {
		return errors.New("invalid retrieval metric units or counts")
	}
	if m.RelevantEvidenceExpected == 0 && m.RelevantEvidenceCoverage != nil {
		return errors.New("coverage must be unavailable when there is no judged relevant evidence")
	}
	if m.RelevantEvidenceCoverage != nil && (*m.RelevantEvidenceCoverage < 0 || *m.RelevantEvidenceCoverage > 1) {
		return errors.New("evidence coverage is outside [0,1]")
	}
	if m.AnswerableFirstRelevantMRR != nil && (*m.AnswerableFirstRelevantMRR < 0 || *m.AnswerableFirstRelevantMRR > 1) {
		return errors.New("MRR is outside [0,1]")
	}
	if m.AnswerableCaseCount == 0 && m.AnswerableFirstRelevantMRR != nil {
		return errors.New("MRR must be unavailable when there are no answerable cases")
	}
	if m.P50ObservedCallNS < 0 || m.P95ObservedCallNS < m.P50ObservedCallNS || m.P95ObservedCallNS > m.ObservedTotalNS {
		return errors.New("invalid observed latency quantiles")
	}
	if m.Calls == 0 && (m.MeanObservedCallNS != 0 || m.ObservedTotalNS != 0 || m.P50ObservedCallNS != 0 || m.P95ObservedCallNS != 0) {
		return errors.New("observed call timings require a nonzero call count")
	}
	if m.Calls > 0 && m.MeanObservedCallNS != m.ObservedTotalNS/int64(m.Calls) {
		return errors.New("mean observed timing does not match total timing and call count")
	}
	return nil
}

// ValidateReport enforces report-wide metric consistency; query misses remain
// ordinary counted outcomes and do not invalidate the run.
func ValidateReport(report RunReport) error {
	if report.QueryCalls != report.Metrics.Calls || report.QueryCalls != len(report.Cases) {
		return errors.New("report call count does not match one-call-per-case contract")
	}
	if err := ValidateMetrics(report.Metrics); err != nil {
		return err
	}
	if report.Metrics.ModelTokens != nil || report.Metrics.ModelCostUSD != nil || report.Metrics.EndToEndAnswerAccuracy != nil {
		return errors.New("model-side metrics must remain unavailable")
	}
	var calls, results int
	var readBytes, readCharacters, durationNS int64
	for _, result := range report.Cases {
		if result.CallCount != 1 || result.ResultCount != len(result.RankedIDs) {
			return fmt.Errorf("case %s violates one-call/result-rank counts", result.ID)
		}
		if result.ReadBytes < result.ReadCharacters {
			return fmt.Errorf("case %s has fewer read bytes than Unicode characters", result.ID)
		}
		calls += result.CallCount
		results += result.ResultCount
		readBytes += result.ReadBytes
		readCharacters += result.ReadCharacters
		durationNS += result.DurationNS
	}
	if calls != report.Metrics.Calls || results != report.Metrics.Results || readBytes != report.Metrics.ReadBytes || readCharacters != report.Metrics.ReadCharacters || durationNS != report.Metrics.ObservedTotalNS {
		return errors.New("aggregate results/read/timing metrics do not match case measurements")
	}
	for split, metrics := range report.MetricsBySplit {
		if err := ValidateMetrics(metrics); err != nil {
			return fmt.Errorf("split %s: %w", split, err)
		}
	}
	return nil
}
