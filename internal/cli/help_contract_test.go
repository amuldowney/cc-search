package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpDescribesConversationFamilyAndSharedMetadataScopes(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(root, "not-created", "index.db")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"help"}, Config{IndexPath: indexPath, TranscriptDirs: []string{filepath.Join(root, "absent-transcripts")}}, &stdout, &stderr); code != 0 {
		t.Fatalf("help code=%d stderr=%s", code, stderr.String())
	}
	for _, want := range []string{
		"include the recorded conversation family",
		"recorded metadata filters (search/context/last/commands):",
		"--platform KIND", "--activity ID", "--activity-role ROLE",
		"--page-size N", "--source-version HASH", "--verify-source",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("help is missing %q", want)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("help wrote stderr: %s", stderr.String())
	}
	if _, err := os.Stat(filepath.Dir(indexPath)); !os.IsNotExist(err) {
		t.Fatalf("help must not open or migrate an index: %v", err)
	}
}
