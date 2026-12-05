// Package cli wires the cc-search subcommands to the index.
package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/amuldowney/cc-search/internal/index"
	"github.com/amuldowney/cc-search/internal/output"
	"github.com/amuldowney/cc-search/internal/reading"
	"github.com/amuldowney/cc-search/internal/redact"
	"github.com/amuldowney/cc-search/internal/server"
	"github.com/amuldowney/cc-search/internal/transcript"
)

// DefaultTranscriptDir is where Claude Code keeps transcripts, one folder per
// project. It is walked recursively, so every project is indexed.
const DefaultTranscriptDir = ".claude/projects"

// DefaultPiSessionsDir is where pi keeps session transcripts, one folder per
// working directory. It is indexed alongside the Claude Code transcripts.
const DefaultPiSessionsDir = ".pi/agent/sessions"

// DefaultCodexSessionsDir and DefaultCodexArchivedSessionsDir are the active
// and archived Codex rollout roots. Codex may nest rollout files several
// levels below either root, so the index walks them recursively.
const (
	DefaultCodexSessionsDir         = ".codex/sessions"
	DefaultCodexArchivedSessionsDir = ".codex/archived_sessions"
)

// DefaultIndexPath is where the search index lives.
const DefaultIndexPath = ".claude/search-index.db"

// defaultLastCount is how many messages `last` returns without an argument.
const defaultLastCount = 10

// defaultReadContext is how many messages `read` shows on each side.
const defaultReadContext = 5

// DefaultBudget caps output characters when no --budget is given. It is large
// enough that ordinary queries never reach it, and small enough that --full on
// a huge tool result cannot flood a context window.
const DefaultBudget = 60000

const usage = `usage: cc-search <command> [options]

commands:
  last [N] [--hours H] [--session ID] [--type TYPE]
                                        most recent messages (default N=10)
  search PATTERN [options]              full-text search across transcripts
  read ID [--before N] [--after N] [--branch]
                                        one message plus chronological or parent context
  sessions [QUERY] [options]             browse sessions to resume
  activities [options]                   inspect subagent activity records
  activity ID [--full]                  inspect one subagent activity
  context PATTERN [options]             search hits with surrounding context
  commands PATTERN [options]            retrieve exact historical tool calls
  info [--sources]                     show index and installation details
  doctor [--secrets]                    check index, installation, and optional secrets scan
  redact [--hours H] [--apply]          scan or redact recent transcript secrets
  refresh                              synchronously index changed transcripts
  rebuild [--session ID]                discard and rebuild the index
  serve [--host 127.0.0.1] [--port N]  serve the local OpenAPI HTTP API
       [--index PATH] [--transcripts DIR]

search options:
  --limit N             maximum results returned (default 20; 0 = unlimited)
  --window-messages M   only search the newest M messages
  --window-hours H      only search the last H hours (--hours is an alias)
  --since TIME          inclusive RFC3339Nano timestamp with explicit offset/Z
  --until TIME          exclusive RFC3339Nano timestamp with explicit offset/Z
  --exclude-id ID       exclude an exact full message ID (repeatable)
  --exclude-range A,B   exclude inclusive chronological IDs in one source/session
  --cwd PATH            exact recorded session working directory
  --per-session N       cap hits per session before total limit (0 = no cap)
  --reduce-noise        demote copied skills and echoed search JSON
  --session ID          restrict to one session
  --include-current     include the recorded conversation family in results
  --type TYPE           restrict to user, assistant, system, ...
  --any                 match any term (default: every term must appear)
  --raw                 treat the pattern as an FTS5 boolean expression
                        (OR, NOT, NEAR, parens, "quoted phrases")
  --explain             include actionable query scope diagnostics

read options:
  --before N            messages before it (default 5; ancestors in branch mode)
  --after N             messages after it (default 5; branch mode defaults to 0)
  --branch               follow recorded parents, never timestamp neighbors
  --page-size N          exact single-message rune pages (1–100000; default 2000)
  --cursor TOKEN         resume a versioned page, using the same --all view
  --id ID                additional explicit message (repeatable; 32 total)
  --through ID           inclusive chronological end in one source/session
  --limit N              range cap (1–1000; default 100; requires --through)
  --source-version HASH  expected source/view version for range continuation
  Positive --after is invalid in branch mode; descendants are not recorded.
  Copy the full ID from search (Pi session prefixes alone are ambiguous).

sessions options:
  --limit N             maximum sessions returned (default 20)
  --cwd PATH            exact working-directory filter
  --any                match any query term instead of all terms

activities options:
  --session ID          parent or child session
  --status STATUS       running, completed, failed, ...
  --limit N             maximum activities returned (default 20)
  --full                include diagnostic linkage fields

context options:
  --hits N              number of search hits to expand (default 3)
  Supports search time windows, --since/--until, exclusions, --cwd,
  --per-session, --reduce-noise and the recorded metadata filters below.
  --explain adds scope diagnostics.
  Filtered expansion can contain fewer neighbors than requested.
  --before N            messages before each hit (default 3)
  --after N             messages after each hit (default 8)

doctor secrets options:
  --secrets             scan recent transcripts for likely secrets
  --hours H             inspect the last H hours (default 48)
  --secret-file FILE    read exact values from a dotenv file (repeatable)

redact options:
  --hours H             inspect the last H hours (default 48)
  --apply               rewrite matching transcripts and rebuild affected sessions
  --secret-file FILE    read exact values from a dotenv file (repeatable)

commands options:
  --match MODE          arguments, output, or both (default); one invocation
  --cwd PATH            exact recorded session working directory
  --hours H             only the last H hours
  --since TIME          inclusive RFC3339Nano timestamp with explicit offset/Z
  --until TIME          exclusive RFC3339Nano timestamp with explicit offset/Z
  --exclude-id ID       exclude an exact full message ID (repeatable)
  --exclude-range A,B   exclude inclusive chronological IDs in one source/session
  --include-current     include the recorded conversation family
  --tool NAME           restrict to one tool (for example Bash)
  --session ID          restrict to one session
  --limit N             maximum commands returned (default 20; 0 = unlimited)
  --full                include paired tool output
  --include-output      include paired tool output (same as --full)

last options:
  --limit N             alias for positional N (explicit 0 = unlimited)
  --cwd PATH            exact recorded session working directory
  --since TIME          inclusive RFC3339Nano timestamp with explicit offset/Z
  --until TIME          exclusive RFC3339Nano timestamp with explicit offset/Z
  --exclude-id ID       exclude an exact full message ID (repeatable)
  --exclude-range A,B   exclude inclusive chronological IDs in one source/session

recorded metadata filters (search/context/last/commands):
  --platform KIND       recorded claude, pi or codex platform
  --activity ID         effective recorded activity ID
  --activity-role ROLE  start, response, terminal or child (not authorship/trust)

output options:
  --format json|text    JSON by default; readable blocks with full IDs in text
  Message body options (last, search, read and context):
  --all                 include tool calls and their output (default: only
                        what was actually said)
  --preview-length N    preview size in characters (default 100)
  --full                include the complete message content
  --provenance           include indexed source locators (last/search/read/context)
  --verify-source        hash source files and verify locators (implies --provenance)
  --budget N            cap total output characters (default 60000, 0 = off)
  --index PATH          index database to use
  --transcripts DIR     transcript directory to index
  --refresh             wait for fresh transcripts before reading the snapshot
`

// Config supplies the paths the commands operate on. Empty fields fall back to
// the user's default locations.
type Config struct {
	IndexPath      string
	TranscriptDirs []string
	Refresh        bool
	// StartRefresh is supplied by the executable, not library/test callers.
	// It must detach refresh work without inheriting request stdio.
	StartRefresh func(string, []string) error
}

func (c Config) withDefaults() Config {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	if c.IndexPath == "" {
		c.IndexPath = filepath.Join(home, DefaultIndexPath)
	}
	if len(c.TranscriptDirs) == 0 {
		codexHome := os.Getenv("CODEX_HOME")
		codexSessionsDir := filepath.Join(home, DefaultCodexSessionsDir)
		codexArchivedDir := filepath.Join(home, DefaultCodexArchivedSessionsDir)
		if codexHome != "" {
			codexSessionsDir = filepath.Join(codexHome, "sessions")
			codexArchivedDir = filepath.Join(codexHome, "archived_sessions")
		}
		c.TranscriptDirs = []string{
			filepath.Join(home, DefaultTranscriptDir),
			filepath.Join(home, DefaultPiSessionsDir),
			codexSessionsDir,
			codexArchivedDir,
		}
	}
	return c
}

// Run executes one cc-search invocation and returns the process exit code.
func Run(args []string, cfg Config, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	command, rest := args[0], args[1:]
	var err error
	switch command {
	case "last":
		err = runLast(rest, cfg, stdout, stderr)
	case "search":
		err = runSearch(rest, cfg, stdout, stderr)
	case "read":
		err = runRead(rest, cfg, stdout, stderr)
	case "sessions":
		err = runSessions(rest, cfg, stdout, stderr)
	case "activities":
		err = runActivities(rest, cfg, stdout, stderr)
	case "activity":
		err = runActivity(rest, cfg, stdout, stderr)
	case "context":
		err = runContext(rest, cfg, stdout, stderr)
	case "commands":
		err = runCommands(rest, cfg, stdout, stderr)
	case "info":
		err = runInfo(rest, cfg, stdout, stderr)
	case "doctor":
		err = runDoctor(rest, cfg, stdout, stderr)
	case "redact":
		err = runRedact(rest, cfg, stdout, stderr)
	case "refresh":
		err = runRefresh(rest, cfg, stdout, stderr)
	case "rebuild":
		err = runRebuild(rest, cfg, stdout, stderr)
	case "serve":
		err = runServe(rest, cfg, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "cc-search: unknown command %q\n\n%s", command, usage)
		return 2
	}

	if err != nil {
		fmt.Fprintf(stderr, "cc-search: %v\n", err)
		if errors.Is(err, errUsage) || errors.Is(err, flag.ErrHelp) {
			return 2
		}
		return 1
	}
	return 0
}

// errUsage marks errors caused by how the command was invoked, which exit 2.
var errUsage = errors.New("usage")

var closeIndex = func(db *index.DB) error {
	return db.Close()
}

func closeIndexWithError(db *index.DB, operationErr error) error {
	return errors.Join(operationErr, closeIndex(db))
}

// commonFlags are shared by every command that reads or writes the index.
type commonFlags struct {
	set           *flag.FlagSet
	format        string
	session       string
	previewLength int
	full          bool
	all           bool
	budget        int
	indexPath     string
	transcriptDir string
	refresh       bool
}

func newFlagSet(name string, stderr io.Writer) *commonFlags {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(stderr)
	f := &commonFlags{set: set}
	set.StringVar(&f.format, "format", "json", "output format: json or text")
	set.StringVar(&f.session, "session", "", "restrict to one session")
	set.IntVar(&f.previewLength, "preview-length", output.DefaultPreviewLength, "preview size in characters")
	set.BoolVar(&f.full, "full", false, "include the complete message content")
	set.StringVar(&f.indexPath, "index", "", "index database to use")
	set.StringVar(&f.transcriptDir, "transcripts", "", "transcript directory to index")
	set.BoolVar(&f.all, "all", false, "include tool calls and their output")
	set.BoolVar(&f.refresh, "refresh", false, "wait for fresh transcripts before reading")
	set.IntVar(&f.budget, "budget", DefaultBudget, "cap total output characters (0 = unlimited)")
	return f
}

// resolve merges path overrides from flags into the config.
func (f *commonFlags) resolve(cfg Config) Config {
	cfg.Refresh = cfg.Refresh || f.refresh
	if f.indexPath != "" {
		cfg.IndexPath = f.indexPath
	}
	if f.transcriptDir != "" {
		cfg.TranscriptDirs = []string{f.transcriptDir}
	}
	return cfg.withDefaults()
}

func (f *commonFlags) indexPreviewLength() int {
	if f.full {
		return 0
	}
	if f.previewLength <= 0 {
		return output.DefaultPreviewLength
	}
	return f.previewLength
}

func (f *commonFlags) outputOptions(truncated bool) output.Options {
	return output.Options{
		PreviewLength: f.previewLength,
		Full:          f.full,
		Truncated:     truncated,
		UseProse:      !f.all,
		Budget:        f.budget,
	}
}

// openIndex retains the writable, synchronized opener for mutation commands.
// Read commands use openReadIndex instead; a writer callback must never receive
// a pinned read-only connection (for example per-session maintenance/rebuild).
func openIndex(cfg Config, stderr io.Writer) (*index.DB, error) {
	db, err := index.Open(cfg.IndexPath)
	if err != nil {
		return nil, err
	}
	for _, root := range cfg.TranscriptDirs {
		if _, err := db.Sync(root); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, closeIndexWithError(db, err)
		}
	}
	if err := db.ReleaseLifecycleLock(); err != nil {
		return nil, closeIndexWithError(db, err)
	}
	return db, nil
}

// openReadIndex reads the established snapshot without waiting on a writer.
// Missing indexes/root profiles bootstrap once; --refresh explicitly waits.
func openReadIndex(cfg Config, stderr io.Writer) (*index.DB, error) {
	return openIndexMode(cfg, stderr, false)
}

// openIndexMode is the shared opener used by normal commands and doctor.
// reportMissing lets doctor surface absent roots without polluting every query.
func openIndexMode(cfg Config, stderr io.Writer, reportMissing bool) (*index.DB, error) {
	db, err := index.OpenSnapshot(cfg.IndexPath, cfg.TranscriptDirs, cfg.Refresh)
	if err != nil {
		return nil, err
	}
	if reportMissing {
		for _, dir := range cfg.TranscriptDirs {
			if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintf(stderr, "cc-search: warning: %v\n", err)
			}
		}
	}
	status, err := db.Freshness(cfg.TranscriptDirs)
	if err != nil {
		return nil, closeIndexWithError(db, err)
	}
	if cfg.StartRefresh != nil && status.Stale && time.Since(time.UnixMilli(status.LastAttempt)) >= index.RefreshInterval {
		if err := cfg.StartRefresh(cfg.IndexPath, cfg.TranscriptDirs); err != nil {
			fmt.Fprintln(stderr, "cc-search: background refresh could not start; run cc-search refresh")
		}
	}
	return db, nil
}

func runLast(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("last", stderr)
	q := newRetrievalFlags(f, false)
	provenance := newProvenanceFlags(f)
	limit := f.set.Int("limit", 0, "maximum messages (alias for positional N; 0 = unlimited)")
	msgType := f.set.String("type", "", "restrict to a message type")

	// A bare count may precede the flags: `cc-search last 10 --session X`.
	count := 0
	positionalCount := false
	if len(args) > 0 {
		if n, err := strconv.Atoi(args[0]); err == nil {
			count, args = n, args[1:]
			positionalCount = true
		}
	}
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if err := q.resolve(f); err != nil {
		return err
	}
	if count < 0 {
		return fmt.Errorf("%w: N must be non-negative", errUsage)
	}
	if positionalCount && f.visited("limit") && count != *limit {
		return fmt.Errorf("%w: N and --limit disagree", errUsage)
	}
	if f.visited("limit") {
		count = *limit
	}
	if !positionalCount && !f.visited("limit") && q.hours == 0 {
		count = defaultLastCount
	}

	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()

	msgs, err := db.Last(index.LastOptions{
		N: count, Hours: q.hours, CWD: q.cwd, SessionID: f.session, Type: *msgType, Scope: q.scope, ProseOnly: !f.all, PreviewLength: f.indexPreviewLength()})
	if err != nil {
		return scopeUsageError(err)
	}
	if err := provenance.annotate(db, msgs); err != nil {
		return err
	}
	return f.emit(stdout, stderr, msgs, f.outputOptions(false))
}

func runSearch(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("search", stderr)
	provenance := newProvenanceFlags(f)
	limit := f.set.Int("limit", index.DefaultSearchLimit, "maximum results returned (0 = unlimited)")
	q := newRetrievalFlags(f, true)
	msgType := f.set.String("type", "", "restrict to a message type")
	any := f.set.Bool("any", false, "match any term rather than all of them")
	raw := f.set.Bool("raw", false, "pass the pattern to FTS5 as a boolean expression")
	includeCurrent := f.set.Bool("include-current", false, "include the current session in search results")
	explain := f.set.Bool("explain", false, "include actionable query scope diagnostics")

	if len(args) == 0 {
		return fmt.Errorf("%w: search needs a pattern", errUsage)
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: the search pattern must come before the flags, "+
			"got %q in the pattern position", errUsage, args[0])
	}
	pattern, args := args[0], args[1:]
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q — quote multi-word patterns",
			errUsage, f.set.Arg(0))
	}

	if *raw && *any {
		return fmt.Errorf("%w: --any has no meaning for a --raw query; write OR yourself", errUsage)
	}

	if err := q.resolve(f); err != nil {
		return err
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()

	// Ask for one more than requested so we can tell whether the limit cut
	// results off, then drop the extra before rendering.
	queryLimit := *limit
	if queryLimit > 0 {
		queryLimit++
	}

	excludeSessionFamily := ""
	if f.session == "" && !*includeCurrent {
		excludeSessionFamily = currentSessionID()
	}
	search := index.SearchOptions{
		Query:          pattern,
		PreviewLength:  f.indexPreviewLength(),
		Limit:          queryLimit,
		WindowMessages: q.windowMessages,
		WindowHours:    q.hours,
		Scope:          q.scope,
		CWD:            q.cwd, PerSession: q.perSession, ReduceNoise: q.reduceNoise,
		SessionID:              f.session,
		ExcludeSessionFamilyID: excludeSessionFamily,
		Type:                   *msgType,
		ProseOnly:              !f.all,
		Any:                    *any,
		Raw:                    *raw,
	}
	msgs, err := db.Search(search)
	if err != nil {
		if errors.Is(err, index.ErrBadQuery) {
			return fmt.Errorf("%w: %w\n  quote punctuation in a raw query, "+
				`e.g. "display.cpp" NOT proxy`, errUsage, err)
		}
		return scopeUsageError(err)
	}

	// A multi-term query that matches nothing is usually over-constrained
	// rather than genuinely absent, so fall back to matching any term and say
	// so rather than reporting the topic was never discussed.
	relaxed := false
	// A raw query says exactly what was meant, so it is never rewritten.
	if len(msgs) == 0 && !*any && !*raw && index.TermCount(pattern) > 1 {
		search.Any = true
		if msgs, err = db.Search(search); err != nil {
			return err
		}
		relaxed = len(msgs) > 0
	}

	truncated := *limit > 0 && len(msgs) > *limit
	if truncated {
		msgs = msgs[:*limit]
	}
	if relaxed {
		fmt.Fprintf(stderr, "cc-search: no message contained every term; relaxed to any "+
			"term (%d results). These are related, not exact.\n", len(msgs))
	}
	if err := provenance.annotate(db, msgs); err != nil {
		return err
	}

	opts := f.outputOptions(truncated)
	opts.Relaxed = relaxed
	if *explain {
		opts.Explanation = searchExplanation(pattern, *raw, *any, relaxed, q.cwd, f.session, excludeSessionFamily, q.scope, q.hours, q.windowMessages, q.perSession)
	}
	return f.emit(stdout, stderr, msgs, opts)
}

const (
	defaultSessionLimit  = 20
	defaultActivityLimit = 20
	defaultContextHits   = 3
	defaultCommandLimit  = 20
)

func runSessions(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("sessions", stderr)
	limit := f.set.Int("limit", defaultSessionLimit, "maximum sessions returned")
	cwd := f.set.String("cwd", "", "exact working-directory filter")
	any := f.set.Bool("any", false, "match any query term")
	pattern := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		pattern, args = args[0], args[1:]
	}
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if *limit < 0 {
		return fmt.Errorf("%w: --limit must be non-negative", errUsage)
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()

	rows, err := db.Sessions(index.SessionOptions{Query: pattern, Limit: *limit, CWD: *cwd, Any: *any})
	if err != nil {
		return err
	}
	if len(rows) == 0 && pattern != "" && !*any && index.TermCount(pattern) > 1 {
		rows, err = db.Sessions(index.SessionOptions{Query: pattern, Limit: *limit, CWD: *cwd, Any: true})
		if err != nil {
			return err
		}
	}
	response := output.SessionsResponse{Sessions: make([]output.Session, 0, len(rows)), Total: len(rows)}
	for _, row := range rows {
		response.Sessions = append(response.Sessions, output.Session{
			SessionID: row.SessionID, CWD: row.CWD, Visibility: row.Visibility,
			ParentSessionID: row.ParentSessionID, LastTimestamp: formatTimestamp(row.LastTimestamp),
			LastPreview: compactPreview(row.LastPreview), MessageCount: row.MessageCount,
		})
	}
	return f.writeResponse(stdout, response)
}

func runActivities(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("activities", stderr)
	status := f.set.String("status", "", "activity status")
	limit := f.set.Int("limit", defaultActivityLimit, "maximum activities returned")
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if *limit < 0 {
		return fmt.Errorf("%w: --limit must be non-negative", errUsage)
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	rows, err := db.Activities(index.ActivityOptions{SessionID: f.session, Status: *status, Limit: *limit})
	if err != nil {
		return err
	}
	activities := make([]output.Activity, 0, len(rows))
	for _, row := range rows {
		activities = append(activities, activityOutput(row, f.full))
	}
	return f.writeResponse(stdout, output.ActivitiesResponse{Activities: activities, Total: len(activities)})
}

func runActivity(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("activity", stderr)
	if len(args) == 0 {
		return fmt.Errorf("%w: activity needs an activity id", errUsage)
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: the activity id must come before the flags, got %q", errUsage, args[0])
	}
	id, args := args[0], args[1:]
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	row, err := db.Activity(id)
	if err != nil {
		return err
	}
	return f.writeResponse(stdout, activityOutput(row, f.full))
}

func runContext(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("context", stderr)
	q := newRetrievalFlags(f, true)
	provenance := newProvenanceFlags(f)
	hits := f.set.Int("hits", defaultContextHits, "number of search hits to expand")
	before := f.set.Int("before", 3, "messages before each hit")
	after := f.set.Int("after", 8, "messages after each hit")
	any := f.set.Bool("any", false, "match any term")
	raw := f.set.Bool("raw", false, "pass the pattern to FTS5 as a boolean expression")
	msgType := f.set.String("type", "", "restrict to a message type")
	includeCurrent := f.set.Bool("include-current", false, "include the current session")
	explain := f.set.Bool("explain", false, "include actionable query scope diagnostics")
	if len(args) == 0 {
		return fmt.Errorf("%w: context needs a pattern", errUsage)
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: the context pattern must come before the flags, got %q", errUsage, args[0])
	}
	pattern, args := args[0], args[1:]
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if *hits < 0 || *before < 0 || *after < 0 {
		return fmt.Errorf("%w: --hits, --before and --after must be non-negative", errUsage)
	}
	if *raw && *any {
		return fmt.Errorf("%w: --any has no meaning for a --raw query; write OR yourself", errUsage)
	}
	if err := q.resolve(f); err != nil {
		return err
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()

	queryLimit := *hits
	if queryLimit > 0 {
		queryLimit++
	}
	excludeSessionFamily := ""
	if f.session == "" && !*includeCurrent {
		excludeSessionFamily = currentSessionID()
	}
	search := index.SearchOptions{Query: pattern, Limit: queryLimit, SessionID: f.session,
		CWD: q.cwd, WindowHours: q.hours, WindowMessages: q.windowMessages, Scope: q.scope, PerSession: q.perSession, ReduceNoise: q.reduceNoise,
		ExcludeSessionFamilyID: excludeSessionFamily, Type: *msgType,
		ProseOnly: !f.all, Any: *any, Raw: *raw, PreviewLength: f.indexPreviewLength(), MatchOffsets: f.full}
	selected, err := db.Search(search)
	if err != nil {
		if errors.Is(err, index.ErrBadQuery) {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		return scopeUsageError(err)
	}
	relaxed := false
	if len(selected) == 0 && !*any && !*raw && index.TermCount(pattern) > 1 {
		search.Any = true
		selected, err = db.Search(search)
		if err != nil {
			return scopeUsageError(err)
		}
		relaxed = len(selected) > 0
	}
	truncated := *hits > 0 && len(selected) > *hits
	if truncated {
		selected = selected[:*hits]
	}
	if relaxed {
		fmt.Fprintf(stderr, "cc-search: no message contained every term; relaxed to any term (%d results). These are related, not exact.\n", len(selected))
	}

	expanded, err := db.ExpandContextScopedExcludingSessionFamily(selected, *before, *after, !f.all, q.scope, q.hours, search.ExcludeSessionFamilyID)
	if err != nil {
		return scopeUsageError(err)
	}
	contextMessages := make([]transcript.Message, 0, len(expanded))
	links := make(map[string][]string, len(expanded))
	previews := make(map[string]string, len(selected))
	spans := make(map[string]*transcript.TextSpan, len(selected))
	focus := make([]string, 0, len(selected))
	for _, hit := range selected {
		focus = append(focus, hit.ID)
		previews[hit.ID] = hit.SearchPreview
		spans[hit.ID] = hit.MatchSpan
	}
	for _, item := range expanded {
		item.Message.SearchPreview = previews[item.Message.ID]
		item.Message.MatchSpan = spans[item.Message.ID]
		contextMessages = append(contextMessages, item.Message)
		links[item.Message.ID] = item.HitIDs
	}
	if err := provenance.annotate(db, selected); err != nil {
		return err
	}
	contextOptions := f.outputOptions(truncated)
	contextOptions.Relaxed = relaxed
	if *explain {
		contextOptions.Explanation = searchExplanation(pattern, *raw, *any, relaxed, q.cwd, f.session, excludeSessionFamily, q.scope, q.hours, q.windowMessages, q.perSession)
	}
	contextResponse, err := reading.Format(db, contextMessages, contextOptions, focus, flagBool(f, "provenance"), flagBool(f, "verify-source"))
	if err != nil {
		return err
	}
	hitResponse := output.HitReferences(selected)
	results := make([]output.ContextResult, 0, len(contextResponse.Results))
	for _, result := range contextResponse.Results {
		results = append(results, output.ContextResult{Result: result, HitIDs: links[result.ID]})
	}
	response := output.ContextResponse{Query: pattern, Hits: hitResponse.Results, Results: results, Explain: contextResponse.Explain,
		TotalHits: len(selected), Total: len(results), Truncated: contextResponse.Truncated,
		Relaxed: relaxed, Budget: contextResponse.Budget, OmittedIDs: contextResponse.OmittedIDs}
	if response.Budget.Dropped > 0 {
		fmt.Fprintf(stderr, "cc-search: warning: the %d character budget dropped %d context messages (%d spent); raise or disable it with --budget\n", response.Budget.Limit, response.Budget.Dropped, response.Budget.Spent)
	} else if response.Budget.Shrunk {
		fmt.Fprintf(stderr, "cc-search: warning: context previews were shortened to fit the %d character budget (%d spent); raise or disable it with --budget\n", response.Budget.Limit, response.Budget.Spent)
	}
	return f.writeResponse(stdout, response)
}

func runCommands(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("commands", stderr)
	q := newRetrievalFlags(f, false)
	match := f.set.String("match", "both", "match arguments, output, or both for each invocation")
	includeCurrent := f.set.Bool("include-current", false, "include the current session")
	tool := f.set.String("tool", "", "restrict to one tool")
	limit := f.set.Int("limit", defaultCommandLimit, "maximum commands returned (0 = unlimited)")
	includeOutput := f.set.Bool("include-output", false, "include paired tool output")
	outputFlag := f.set.Bool("output", false, "include paired tool output (alias)")
	if len(args) == 0 {
		return fmt.Errorf("%w: commands needs a pattern", errUsage)
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: the command pattern must come before the flags, got %q", errUsage, args[0])
	}
	pattern, args := args[0], args[1:]
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if *limit < 0 {
		return fmt.Errorf("%w: --limit must be non-negative", errUsage)
	}
	if *match != "both" && *match != "arguments" && *match != "output" {
		return fmt.Errorf("%w: --match must be arguments, output, or both", errUsage)
	}
	if err := q.resolve(f); err != nil {
		return err
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	queryLimit := *limit
	if queryLimit > 0 {
		queryLimit++
	}
	excludeSessionFamily := ""
	if f.session == "" && !*includeCurrent {
		excludeSessionFamily = currentSessionID()
	}
	rows, err := db.Commands(index.CommandOptions{Query: pattern, Tool: *tool, Match: *match, CWD: q.cwd, Hours: q.hours, Scope: q.scope, ExcludeSessionFamilyID: excludeSessionFamily, SessionID: f.session, Limit: queryLimit, IncludeOutput: f.full || *includeOutput || *outputFlag})
	if err != nil {
		return scopeUsageError(err)
	}
	truncated := *limit > 0 && len(rows) > *limit
	if truncated {
		rows = rows[:*limit]
	}
	commands := make([]output.Command, 0, len(rows))
	for _, row := range rows {
		commands = append(commands, output.Command{Tool: row.Tool, Arguments: commandArguments(row.Arguments), SessionID: row.SessionID, MessageID: row.MessageID, Timestamp: formatTimestamp(row.Timestamp), Output: row.Output})
	}
	return f.writeResponse(stdout, output.CommandsResponse{Commands: commands, Total: len(commands), Truncated: truncated})
}

func runInfo(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("info", stderr)
	sources := f.set.Bool("sources", false, "include per-file source counts")
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	cfg = f.resolve(cfg)
	info, err := diagnosticInfo(cfg, stderr, false, *sources)
	if err != nil {
		return err
	}
	return f.writeResponse(stdout, info)
}

func runDoctor(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("doctor", stderr)
	secrets := f.set.Bool("secrets", false, "scan recent transcripts for likely secrets")
	hours := f.set.Int("hours", 48, "inspect the last H hours when --secrets is set")
	var secretFiles []string
	f.set.Func("secret-file", "read exact values from a dotenv file (repeatable)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("secret-file cannot be empty")
		}
		secretFiles = append(secretFiles, value)
		return nil
	})
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if *hours <= 0 {
		return fmt.Errorf("%w: --hours must be positive", errUsage)
	}
	if len(secretFiles) > 0 && !*secrets {
		return fmt.Errorf("%w: --secret-file requires --secrets", errUsage)
	}
	cfg = f.resolve(cfg)
	info, err := diagnosticInfo(cfg, stderr, true, false)
	if err != nil {
		return err
	}
	checks := []output.DoctorCheck{
		{Name: "index", OK: info.IndexHealthy, Detail: info.IndexPath},
		{Name: "schema", OK: info.SchemaVersion == index.SchemaVersion, Detail: fmt.Sprintf("version %d", info.SchemaVersion)},
		{Name: "lock", OK: info.LockHealthy, Detail: "snapshot opened without acquiring writer lock"},
	}
	if *secrets {
		values, err := loadSecretValues(secretFiles)
		if err != nil {
			return err
		}
		since := time.Now().UTC().Add(-time.Duration(*hours) * time.Hour)
		report, err := redact.Scan(cfg.TranscriptDirs, redact.Options{
			Since:        since,
			SecretValues: values,
		})
		if err != nil {
			return err
		}
		indexMatches, err := countIndexMatches(cfg, since, values, stderr)
		if err != nil {
			return err
		}
		checks = append(checks, output.DoctorCheck{
			Name: reportCheckName,
			OK:   report.Matches == 0 && indexMatches == 0,
			Detail: fmt.Sprintf("%d source matches in %d files; %d SQLite matches over the last %d hours",
				report.Matches, len(report.Findings), indexMatches, *hours),
		})
	}
	ok := true
	for _, check := range checks {
		ok = ok && check.OK
	}
	if err := f.writeResponse(stdout, output.DoctorResponse{InfoResponse: info, OK: ok, Checks: checks}); err != nil {
		return err
	}
	if !ok {
		return errors.New("doctor found an unhealthy index")
	}
	return nil
}

const reportCheckName = "secrets"

func loadSecretValues(paths []string) ([]string, error) {
	values := redact.SecretValuesFromEnvironment()
	if len(paths) == 0 {
		return values, nil
	}
	fromFiles, err := redact.SecretValuesFromFiles(paths)
	if err != nil {
		return nil, err
	}
	return append(values, fromFiles...), nil
}

func countIndexMatches(cfg Config, since time.Time, values []string, stderr io.Writer) (int, error) {
	db, err := openIndex(cfg, stderr)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	return db.CountContentMatches(since, values)
}

func runRedact(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	set := flag.NewFlagSet("redact", flag.ContinueOnError)
	set.SetOutput(stderr)
	hours := set.Int("hours", 48, "inspect the last H hours")
	apply := set.Bool("apply", false, "rewrite matching transcripts and rebuild affected sessions")
	indexPath := set.String("index", "", "index database to use")
	transcriptDir := set.String("transcripts", "", "transcript directory to scan")
	var secretFiles []string
	set.Func("secret-file", "read exact values from a dotenv file (repeatable)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("secret-file cannot be empty")
		}
		secretFiles = append(secretFiles, value)
		return nil
	})
	if err := set.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, set.Arg(0))
	}
	if *hours <= 0 {
		return fmt.Errorf("%w: --hours must be positive", errUsage)
	}
	if *indexPath != "" {
		cfg.IndexPath = *indexPath
	}
	if *transcriptDir != "" {
		cfg.TranscriptDirs = []string{*transcriptDir}
	}
	cfg = cfg.withDefaults()
	values, err := loadSecretValues(secretFiles)
	if err != nil {
		return err
	}
	since := time.Now().UTC().Add(-time.Duration(*hours) * time.Hour)
	opts := redact.Options{Since: since, SecretValues: values}
	if !*apply {
		report, err := redact.Scan(cfg.TranscriptDirs, opts)
		if err != nil {
			return err
		}
		response := redactOutput(report, since, *hours, false)
		response.IndexMatches, err = countIndexMatches(cfg, since, values, stderr)
		if err != nil {
			return err
		}
		return writeJSONLine(stdout, response)
	}

	// Sync first so the database reflects the pre-redaction source, then hold
	// the lifecycle lock across source replacement and per-session rebuilds.
	db, err := openIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	response := output.RedactResponse{
		Since: since.Format(time.RFC3339Nano), Hours: *hours, Applied: true,
	}
	if err := db.WithLifecycleLock(func() error {
		report, err := redact.Scan(cfg.TranscriptDirs, opts)
		if err != nil {
			return err
		}
		response.FilesScanned = report.FilesScanned
		response.RecordsScanned = report.RecordsScanned
		response.FilesWithMatches = len(report.Findings)
		response.Matches = report.Matches
		for _, finding := range report.Findings {
			result, err := redact.RedactFile(finding.Path, finding.Root, opts, true)
			if err != nil {
				return err
			}
			if result.Matches == 0 {
				continue
			}
			response.FilesRedacted++
			stats, err := db.Rebuild(finding.Root, finding.Session)
			if err != nil {
				return err
			}
			response.SessionsRebuilt += stats.SessionsIndexed
			response.MessagesReindexed += stats.MessagesIndexed
		}
		remaining, err := redact.Scan(cfg.TranscriptDirs, opts)
		if err != nil {
			return err
		}
		response.RemainingMatches = remaining.Matches
		response.IndexMatches, err = db.CountContentMatches(since, values)
		return err
	}); err != nil {
		return err
	}
	return writeJSONLine(stdout, response)
}

func redactOutput(report redact.Report, since time.Time, hours int, applied bool) output.RedactResponse {
	return output.RedactResponse{
		Since: since.Format(time.RFC3339Nano), Hours: hours, Applied: applied,
		FilesScanned: report.FilesScanned, RecordsScanned: report.RecordsScanned,
		FilesWithMatches: len(report.Findings), Matches: report.Matches,
		RemainingMatches: report.Matches,
	}
}

func diagnosticInfo(cfg Config, stderr io.Writer, verify, includeSources bool) (info output.InfoResponse, err error) {
	db, err := openIndexMode(cfg, stderr, verify)
	if err != nil {
		return info, err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	stats, err := db.InfoSummary()
	if err != nil {
		return info, err
	}
	var sources []index.SourceInfo
	if includeSources {
		sources, err = db.InfoSources()
		if err != nil {
			return info, err
		}
	}
	if verify {
		stats.IndexHealthy = db.Check() == nil
	}
	binaryPath, _ := os.Executable()
	if resolved, resolveErr := filepath.EvalSymlinks(binaryPath); resolveErr == nil {
		binaryPath = resolved
	}
	binaryVersion := "dev"
	if build, ok := debug.ReadBuildInfo(); ok && build.Main.Version != "" && build.Main.Version != "(devel)" {
		binaryVersion = build.Main.Version
	}
	info = output.InfoResponse{IndexPath: stats.IndexPath, SchemaVersion: stats.SchemaVersion,
		MessageCount: stats.MessageCount, SessionCount: stats.SessionCount, ActivityCount: stats.ActivityCount,
		FileCount: stats.FileCount, Sources: make([]output.Source, 0, len(sources)),
		BinaryPath: binaryPath, BinaryVersion: binaryVersion, CurrentSession: currentSessionID(),
		IndexHealthy: stats.IndexHealthy, LockHealthy: true}
	for _, source := range sources {
		info.Sources = append(info.Sources, output.Source{Path: source.Path, MessageCount: source.MessageCount, SessionCount: source.SessionCount})
	}
	status, err := db.Freshness(cfg.TranscriptDirs)
	if err != nil {
		return info, err
	}
	info.Freshness = &output.Freshness{LastSuccess: status.LastSuccess, LastAttempt: status.LastAttempt, Stale: status.Stale, Error: status.Error}
	return info, nil
}

func activityOutput(row index.ActivityRecord, full bool) output.Activity {
	activity := output.Activity{ActivityID: row.ActivityID, Status: row.Status, Title: row.Title, Model: row.Model,
		Effort: row.Effort, ToolUses: row.ToolUses, StartedAt: formatTimestamp(row.StartedAt), CompletedAt: formatTimestamp(row.CompletedAt),
		ParentSessionID: row.ParentSessionID, ChildSessionID: row.ChildSessionID, ParentActivityID: row.ParentActivityID, ResultSummary: row.ResultSummary}
	if full {
		activity.Description, activity.Kind, activity.Namespace = row.Description, row.Kind, row.Namespace
		activity.StartEntryID, activity.StartParentID = row.StartEntryID, row.StartParentID
		activity.LinkedEntryID, activity.TerminalEntryID, activity.TerminalParentID = row.LinkedEntryID, row.TerminalEntryID, row.TerminalParentID
	}
	return activity
}

func commandArguments(raw string) any {
	if raw == "" || raw == "null" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err == nil {
		return value
	}
	return raw
}

func compactPreview(content string) string {
	flat := strings.Join(strings.Fields(content), " ")
	runes := []rune(flat)
	if len(runes) > output.DefaultPreviewLength {
		return string(runes[:output.DefaultPreviewLength]) + "…"
	}
	return flat
}

func formatTimestamp(milliseconds int64) string {
	if milliseconds == 0 {
		return ""
	}
	return time.UnixMilli(milliseconds).UTC().Format(time.RFC3339)
}

func writeJSONLine(stdout io.Writer, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(encoded))
	return err
}

func runRebuild(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	set := flag.NewFlagSet("rebuild", flag.ContinueOnError)
	set.SetOutput(stderr)
	session := set.String("session", "", "rebuild a single session")
	indexPath := set.String("index", "", "index database to use")
	transcriptDir := set.String("transcripts", "", "transcript directory to index")
	if err := set.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if *indexPath != "" {
		cfg.IndexPath = *indexPath
	}
	if *transcriptDir != "" {
		cfg.TranscriptDirs = []string{*transcriptDir}
	}
	cfg = cfg.withDefaults()

	db, err := index.Open(cfg.IndexPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()

	var stats index.SyncStats
	for _, dir := range cfg.TranscriptDirs {
		s, err := db.Rebuild(dir, *session)
		if err != nil {
			return err
		}
		stats.SessionsIndexed += s.SessionsIndexed
		stats.MessagesIndexed += s.MessagesIndexed
	}
	if err := db.ReleaseLifecycleLock(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "indexed %d messages from %d sessions\n",
		stats.MessagesIndexed, stats.SessionsIndexed)
	return nil
}

func runServe(args []string, cfg Config, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("serve", flag.ContinueOnError)
	set.SetOutput(stderr)
	host := set.String("host", "127.0.0.1", "loopback host to bind")
	port := set.Int("port", 8765, "TCP port to bind (0 chooses an available port)")
	indexPath := set.String("index", "", "index database to use")
	transcriptDir := set.String("transcripts", "", "transcript directory to index")
	if err := set.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, set.Arg(0))
	}
	if !isLoopbackHost(*host) {
		return fmt.Errorf("%w: --host must be localhost or a loopback address", errUsage)
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("%w: --port must be between 0 and 65535", errUsage)
	}

	if *indexPath != "" {
		cfg.IndexPath = *indexPath
	}
	if *transcriptDir != "" {
		cfg.TranscriptDirs = []string{*transcriptDir}
	}
	resolved := cfg.withDefaults()
	api, err := server.New(server.Config{
		IndexPath:      resolved.IndexPath,
		TranscriptDirs: resolved.TranscriptDirs,
	})
	if err != nil {
		return err
	}
	defer api.Close()

	listener, err := net.Listen("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	address := listener.Addr().String()
	fmt.Fprintf(stdout, "cc-search API listening on http://%s\n", address)

	httpServer := &http.Server{Handler: api.Handler()}
	if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// currentSessionID identifies the pi conversation running this command. An
// unset ID means the caller is not running inside pi (or has not exposed its
// session), so search keeps its historical all-sessions behaviour.
func currentSessionID() string {
	if id := strings.TrimSpace(os.Getenv("PI_SESSION_ID")); id != "" {
		return id
	}
	path := strings.TrimSpace(os.Getenv("PI_SESSION_FILE"))
	if path == "" {
		return ""
	}
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if separator := strings.LastIndex(name, "_"); separator >= 0 {
		return name[separator+1:]
	}
	return name
}

func (f *commonFlags) emit(stdout, stderr io.Writer, msgs []transcript.Message, opts output.Options, navigation ...*output.Navigation) error {
	resp := output.Format(msgs, opts)
	if len(navigation) > 0 {
		resp.Navigation = navigation[0]
	}
	return f.emitResponse(stdout, stderr, resp, len(msgs))
}

func (f *commonFlags) emitResponse(stdout, stderr io.Writer, resp output.Response, count int) error {
	switch b := resp.Budget; {
	case b.Dropped > 0:
		fmt.Fprintf(stderr, "cc-search: warning: the %d character budget dropped %d of %d "+
			"messages (%d spent); raise or disable it with --budget\n",
			b.Limit, b.Dropped, count, b.Spent)
	case b.Shrunk:
		fmt.Fprintf(stderr, "cc-search: warning: previews were shortened to fit the %d "+
			"character budget (%d spent); raise or disable it with --budget\n",
			b.Limit, b.Spent)
	}
	return f.writeResponse(stdout, resp)
}

func runRead(args []string, cfg Config, stdout, stderr io.Writer) (err error) {
	f := newFlagSet("read", stderr)
	mode := newReadModes(f)
	before := f.set.Int("before", defaultReadContext, "messages of context before")
	after := f.set.Int("after", defaultReadContext, "messages of context after")
	branch := f.set.Bool("branch", false, "follow recorded parents instead of chronological neighbors")
	newProvenanceFlags(f)
	if len(args) == 0 {
		return fmt.Errorf("%w: read needs a message id", errUsage)
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: the message id must come before the flags, got %q", errUsage, args[0])
	}
	id, args := args[0], args[1:]
	if err := f.parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if f.set.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, f.set.Arg(0))
	}
	if err := mode.validate(f); err != nil {
		return err
	}
	if *branch && f.visited("after") && *after > 0 {
		return fmt.Errorf("%w: --after must be 0 in branch mode; no active descendant branch is recorded", errUsage)
	}
	if *branch {
		*after = 0
	}
	cfg = f.resolve(cfg)
	db, err := openReadIndex(cfg, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeIndex(db)) }()
	if handled, response, modeErr := mode.execute(db, id, f); handled {
		if modeErr != nil {
			return modeErr
		}
		return f.emitResponse(stdout, stderr, response, response.Total+response.Budget.Dropped)
	}
	var msgs []transcript.Message
	var navigation *output.Navigation
	if *branch {
		var nav index.BranchNavigation
		msgs, nav, err = db.ReadBranch(id, *before, !f.all)
		navigation = &output.Navigation{Mode: nav.Mode, Status: nav.Status, Work: nav.Work, WorkBound: nav.WorkBound, WorkLimitReached: nav.WorkLimitReached}
	} else {
		msgs, err = db.Around(id, *before, *after, !f.all)
	}
	if err != nil {
		return err
	}
	response, err := reading.Format(db, msgs, f.outputOptions(false), []string{id}, flagBool(f, "provenance"), flagBool(f, "verify-source"))
	if err != nil {
		return err
	}
	response.Navigation = navigation
	return f.emitResponse(stdout, stderr, response, len(msgs))
}
