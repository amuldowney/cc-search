// cc-search-eval runs the frozen local synthetic retrieval scoreboard.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/amuldowney/cc-search/internal/eval"
	"github.com/amuldowney/cc-search/internal/index"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cc-search-eval:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("cc-search-eval", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	fixtures := flags.String("fixtures", "internal/eval/fixtures", "frozen synthetic dataset directory")
	output := flags.String("out", "", "write JSON report to this path (default: stdout)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}

	root, err := gitValue("rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve source Git root: %w", err)
	}
	head, err := gitValue("rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read source Git HEAD: %w", err)
	}
	branch, err := gitValue("branch", "--show-current")
	if err != nil {
		return fmt.Errorf("read source Git branch: %w", err)
	}
	workingChanges, err := gitValue("status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("read source Git status: %w", err)
	}
	fixtureRoot := *fixtures
	if !filepath.IsAbs(fixtureRoot) {
		fixtureRoot = filepath.Join(root, fixtureRoot)
	}
	dataset, err := eval.LoadDataset(fixtureRoot)
	if err != nil {
		return err
	}

	// SQLite indexes and transient files stay on local TMPDIR, never on NFS.
	tmp, err := os.MkdirTemp("", "cc-search-eval-")
	if err != nil {
		return fmt.Errorf("create local temporary index directory: %w", err)
	}
	defer os.RemoveAll(tmp)
	dbPath := filepath.Join(tmp, "fixture-index.db")
	writer, err := index.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open local fixture index: %w", err)
	}
	stats, syncErr := writer.Sync(filepath.Dir(dataset.CorpusPath))
	closeErr := writer.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return fmt.Errorf("index synthetic fixture corpus: %w", err)
	}
	reader, err := index.OpenReader(dbPath)
	if err != nil {
		return fmt.Errorf("open fixture index snapshot: %w", err)
	}
	report := eval.Run(dataset, reader, stats, head, branch)
	report.SourceGitDirty = workingChanges != ""
	if err := reader.Close(); err != nil {
		return fmt.Errorf("close fixture index snapshot: %w", err)
	}
	if err := eval.ValidateReport(report); err != nil {
		return fmt.Errorf("validate retrieval metrics: %w", err)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	encoded = append(encoded, '\n')
	if *output == "" {
		_, err = os.Stdout.Write(encoded)
		return err
	}
	outPath := *output
	if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(root, outPath)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create report directory: %w", err)
	}
	if err := os.WriteFile(outPath, encoded, 0o644); err != nil {
		return fmt.Errorf("write report %s: %w", outPath, err)
	}
	fmt.Fprintf(os.Stdout, "wrote retrieval-only report %s (source %s, %d cases, %d calls)\n", outPath, head, len(report.Cases), report.QueryCalls)
	return nil
}

func gitValue(args ...string) (string, error) {
	command := exec.Command("git", args...)
	out, err := command.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
