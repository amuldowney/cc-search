package transcript

import "testing"

func TestClaudeMessageRoleDoesNotBecomePiProvenance(t *testing.T) {
	record := ExtractRecordEvidence([]byte(`{"type":"assistant","uuid":"claude-message","sessionId":"claude-session","parentUuid":null,"timestamp":"2026-10-01T00:00:00Z","message":{"role":"assistant","content":"source evidence"}}`))
	if record.Platform != "claude" || record.EntryID != "claude-message" || !record.ParentKnown || record.ParentEntryID != "" {
		t.Fatalf("Claude envelope misclassified by its ordinary role field: %+v", record)
	}
}
