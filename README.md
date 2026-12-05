# cc-search

`cc-search` is a fast, local CLI and loopback HTTP API for searching Claude
Code, [pi](https://github.com/badlogic/pi-mono), and OpenAI Codex conversation
transcripts. It gives agents a small, structured way to recover decisions,
refresh recent context, find exact commands, and inspect pi subagent activity
without loading entire JSONL transcripts into a context window.

Everything stays local. The search index is derived data and can be deleted and
rebuilt at any time.

## Quick start

Requirements:

- Go 1.26.5 or newer
- cgo and a C compiler (`mattn/go-sqlite3` is used)

```bash
git clone https://github.com/amuldowney/cc-search.git
cd cc-search
make deploy
cc-search doctor
cc-search search "the topic you need" --limit 5 --format text
```

`make deploy` runs the Go tests and vet, builds with the required `sqlite_fts5`
build tag, installs atomically to `$HOME/.local/bin/cc-search`, and verifies the
installed binary. Set `INSTALL_PATH=/path/to/cc-search` to choose another
location. `make build` only creates the local `./cc-search` binary.

On Debian or Ubuntu, the native build prerequisites are typically:

```bash
sudo apt install build-essential
```

Always use the Makefile: a plain `go build` omits the FTS5 build tag and produces
a binary that cannot search.

## Agent quick reference

Query, browsing, and diagnostic commands default to one JSON line on stdout.
Use `--format text` for readable blocks with full copyable IDs and explicit
relaxed/truncated/budget notices; JSON remains the programmatic default.
Warnings and errors go to stderr, so piping those commands to `jq` is safe.
`rebuild` and `serve` print human-readable status text. Exit codes are 0 for
success (including no matches), 1 for runtime errors, and 2 for invalid
command-line usage.

```bash
# Refresh recent conversation context.
cc-search last 20
cc-search last --hours 4 --type user

# Find a decision, then read the surrounding exchange.
cc-search search "authentication redirect" --limit 5 --preview-length 180
cc-search read FULL_MESSAGE_ID --before 3 --after 5 --full --budget 16000 --format text
cc-search read FULL_MESSAGE_ID --branch --before 5 --provenance
cc-search search "authentication redirect" --verify-source

# Search commands and tool output when the exact string is not prose.
cc-search commands "docker compose" --tool Bash --match arguments --format text
cc-search search "no such module: fts5" --all --full

# Get a relevance-selected context bundle.
cc-search context "artifact first deploy" --hits 3 --before 3 --after 8

# Browse resumable sessions and pi subagent work.
cc-search sessions "deploy system" --limit 10
cc-search activities --status failed
cc-search activity ACTIVITY_ID --full

# Wait for the newest transcripts, or inspect snapshot freshness.
cc-search search "authentication redirect" --refresh
cc-search refresh

# Diagnose the installation or rebuild derived data.
cc-search info
cc-search doctor
cc-search doctor --secrets --hours 48
cc-search redact --hours 48             # dry-run; prints counts only
cc-search redact --hours 48 --apply     # rewrite transcripts and rebuild SQLite
cc-search rebuild
```

Search patterns are positional and must come before flags. A unique prefix of a
message or activity ID is accepted by `read` and `activity`, but prefer full
IDs. Pi message IDs start with the session UUID, so an eight-character prefix
is normally ambiguous.

## Transcript secret redaction

`doctor` remains read-only with respect to transcript files. Use
`doctor --secrets` to scan a time window for likely credentials in both source
transcripts and the derived SQLite content; it reports counts and never prints
matched values. Use `redact` for the explicit cleanup flow:

```bash
# Audit only.
cc-search redact --hours 48

# Rewrite matching JSONL/JSONL.zst transcripts and rebuild each affected
# session, removing the old content from SQLite/FTS.
cc-search redact --hours 48 --apply

# Optionally add exact values from a dotenv file without printing the file.
cc-search redact --hours 48 --secret-file /path/to/secrets.env --apply
```

Only records in the selected window are changed. Encrypted reasoning signatures
and binary attachment payloads are left untouched. The apply flow holds the
index lifecycle lock across source replacement and per-session rebuilds, then
reports any remaining matches. This does not revoke credentials; rotate exposed
credentials separately.

## What is indexed

The index covers these transcript roots in the current home directory:

- `~/.claude/projects` — Claude Code JSONL transcripts
- `~/.pi/agent/sessions` — pi session JSONL transcripts, including linked child
  sessions
- `$CODEX_HOME/sessions` — active OpenAI Codex rollout JSONL files, including
  Codex's `.jsonl.zst` compressed form
- `$CODEX_HOME/archived_sessions` — archived Codex rollout JSONL files, including
  compressed rollouts

`CODEX_HOME` defaults to `~/.codex`, matching Codex. The derived SQLite index
is `~/.claude/search-index.db`. Use `--transcripts DIR` to replace all defaults
with one transcript root and `--index PATH` to choose another index. Missing
roots are ignored during normal queries; `cc-search doctor` reports them, so the
same binary is useful on machines that only run one of the agents.

A transcript record is indexed when it has an ID, timestamp, and extractable
content. Assistant and user text, thinking blocks, tool calls, and tool results
are parsed. Codex rollout `session_meta`/`turn_context`/usage records stay
metadata; canonical `response_item` messages and tool records are normalized,
while redundant event mirrors are deduplicated. Pi activity markers are stored
as activity records and linked to parent and child sessions. Metadata records
that are not messages are skipped.

Each message has two searchable forms:

- **prose** (the default): what was actually said; tool-only messages are
  omitted from results
- **content** (`--all`): prose plus tool arguments and tool output, including
  command output and file contents

Queries use FTS5 with the Porter stemmer and Unicode tokenization. Ordinary
terms are safe literal terms and are ANDed. A multi-term query that has no
exact matches retries with any term and reports `"relaxed": true`; treat those
results as related leads, not an exact answer. Use `--any` to request that
mode directly. Use `--raw` for FTS5 boolean expressions such as:

```bash
cc-search search '"caddy" OR "pihole" NOT "proxy"' --raw
```

Raw queries are never relaxed and punctuation must be quoted for FTS5.

When run inside pi, search, context and commands exclude the current session's
recorded connected conversation family by default because it is already in the
caller's context. Family links come only from indexed parent-session and
activity metadata. `--include-current` restores the family, and an explicit
`--session ID` always selects that session.

## Retrieval controls

- `--cwd PATH`: exact recorded working directory on search, context, last,
  commands and sessions. Worktrees/workspace roots can have different cwd.
- `--platform claude|pi|codex`, `--activity ID`, and
  `--activity-role start|response|terminal|child`: recorded metadata filters on
  search/context/last/commands. Activity selectors match the effective ID/role
  displayed on a message; missing metadata does not match. They do not infer
  human authorship or establish trust. API names are `platform`, `activity`, and
  `activity_role`; filters remain in force on relaxed matching and expansion.
- `--per-session N`: opt-in cap for search/context, applied before the total
  limit, so one long session cannot crowd out others (`0` = no cap).
- `--reduce-noise`: opt-in demotion of likely copied skill documents and
  echoed search-result JSON. It never removes matches and is not a trust filter.
- `--hours H`: alias for `--window-hours` on search/context; also works on last
  and commands. It intersects with absolute time bounds; it never replaces them.
  `last --limit N` aliases positional N; explicit zero is unlimited. Conflicting
  aliases and negative counts are rejected before opening the index.
- `--since TIME` / `--until TIME`: absolute RFC3339Nano timestamps with an
  explicit offset or `Z`; since is inclusive, until exclusive. Equal or reversed
  intervals are invalid. Indexed timestamps have millisecond precision. Fractional
  bounds are interpreted against those stored instants (thresholds round up);
  a valid interval containing no representable millisecond simply returns none.
- `--exclude-id ID`: exclude an exact full message ID (repeatable).
  `--exclude-range START_ID,END_ID`: exclude the inclusive chronological range;
  exact IDs or unique prefixes are accepted for bounds, which must be forward
  and in the same indexed source and session. IDs are capped at 512 bytes, and
  at most 128 exclusion selectors (IDs plus ranges) are accepted. These are explicit caller-controlled seen
  state, not a persistent visited set, privacy filter, or project/branch scope.
- Context expansion applies these same time and exclusion filters, so it can
  return fewer neighbors than `--before`/`--after` request. For commands, scope
  applies to the invocation message/time only; when output is requested, its
  exact paired output remains attached and is not independently filtered.
- `--explain` on search/context (API `explain=true`) opts into query and effective
  scope diagnostics; ordinary responses remain compact. The API uses
  `since`, `until`, and repeatable `exclude_id` / `exclude_range` parameters.
- `commands --match arguments|output|both`: search one invocation's tool name/
  arguments and/or its paired output, not unrelated siblings or surrounding
  prose. `--include-output` only affects display.

Compact search excerpts show FTS-matching passages, including late matches;
`--full` still returns original text. `read` and `last` retain prefix previews.
The API exposes equivalent snake_case parameters and stays JSON.

`--provenance` on `last`, `search`, `read`, and `context` adds an optional
source locator: platform, absolute source path, physical JSONL line, recorded
entry/parent IDs, and SHA-256 digests for the uncompressed source stream and
exact record bytes (excluding the line delimiter). It identifies the normalized
text and structured tools indexed from that record; attachments are not
guaranteed and it is not a lossless raw-envelope export. Ordinary provenance
uses only indexed metadata. `--verify-source` implies provenance and explicitly
hashes each source file, reporting `verified`, `changed`, or `unavailable`;
changed locators are never moved to a replacement record. API parameters are
`provenance=true` and `verify_source=true`.

`read ID --branch` follows recorded parent IDs within that exact source file,
not chronological neighbors. `--before` counts ancestors (default 5), and
`--after` defaults to 0; a positive `--after` is rejected because active
children are not recorded. Navigation reports root, bounded, missing,
ambiguous, cyclic, or unknown ancestry and a finite work bound. The HTTP API
uses `/v1/read?id=ID&branch=true` with the same rules.

## Snapshot freshness

Normal reads use the existing SQLite snapshot immediately, without waiting for
transcript indexing. They request a coalesced background refresh when the last
successful refresh is older than 30 seconds; attempts are throttled to once per
30 seconds and skip an already-active writer. **This is an opportunistic
refresh policy, not a 30-second freshness guarantee:** after an idle period the
first query can return an older snapshot while refresh runs.

Use `--refresh` on a read command, or `cc-search refresh`, to wait for the latest
transcripts. First-time indexing, schema upgrades, and new transcript-root
profiles also wait before returning results. `refresh` accepts repeated
`--transcripts DIR` flags to refresh an explicit set of roots. Normal read
commands retain their single-root override.

`cc-search info` includes `freshness.lastSuccess`, `lastAttempt` (Unix
milliseconds), `stale`, and an optional sanitized `error`. Failed background
refreshes do not advance `lastSuccess` or make an existing snapshot unavailable.
Use explicit refresh to receive the underlying indexing error. WAL readers stay
available during refresh; transcript replacements publish transactionally.

CLI refresh children have detached, null stdio, so they cannot hold a tool call
open. No always-on daemon is required. The HTTP service uses a single-flight
background worker instead. `doctor` checks the current snapshot; add `--refresh` to synchronize first.

## Output and context budgets

Search returns at most **20 hits** by default; `--limit N` changes the limit
and `--limit 0` explicitly requests unlimited hits. The API uses the same default
and `limit=0` opt-out. `truncated: true` signals that more hits were available.
The character budget below limits message bodies, not JSON metadata or bytes.

Compact results contain `id`, `sessionId`, `timestamp`, `type`, `preview`, and
`charCount`. `--full` emits the complete `content` instead of a preview.
`--preview-length` changes compact previews. The default output budget is
60,000 characters; use `--budget 0` to disable it.

The budget shapes output rather than blindly truncating JSON:

- preview mode shrinks previews to keep more hits, then drops results only when
  the minimum preview still does not fit
- full mode emits whole message bodies in rank order until the budget is used
- `read` and `context` reserve budget for the addressed/matched records first,
  then nearby messages, retaining chronological display order; oversized
  incidental full bodies are skipped rather than hiding the evidence
- every response reports `budget.limit`, `budget.spent`, `budget.dropped`, and
  `budget.shrunk`

Session summaries, recent-message preview prefixes, tool-call/result links,
and per-invocation command search documents are built at indexing time.
Matching search excerpts are generated only for selected hits; full content
and larger custom previews remain available. `commands` returns the newest matching calls;
it no longer drops newer low-relevance matches through an intermediate FTS cap.

`context` first selects relevant hits and then returns a deduplicated,
chronological expansion. Each expanded result identifies the search hits that
caused it to be included. Its `hits` array contains metadata-only handles;
bounded message bodies appear once in `results`, not again outside the budget.
An oversized selected body is still clipped and explicitly reports a shrunk
budget; clipping is not a claim that the complete message was read.

## Complete, bounded evidence reads

```bash
# Exact normalized text in Unicode-rune pages; page.complete ends the stream.
cc-search read FULL_MESSAGE_ID --page-size 4000 --budget 4000
cc-search read FULL_MESSAGE_ID --cursor CURSOR --page-size 4000

# Explicit IDs, deduplicated in chronological session order (32 maximum).
cc-search read FIRST_ID --id SECOND_ID --id THIRD_ID --full

# Inclusive chronological range in one source/session, not an active branch.
cc-search read FIRST_ID --through LAST_ID --limit 100 --full
cc-search read NEXT_ID --through LAST_ID --source-version VERSION --full
```

Pages imply full text and have a 1–100,000-rune cap (default 2,000); a smaller
body budget further reduces a page. Keep the same `--all`/prose view when using
a cursor. Offsets count Unicode runes, not bytes or grapheme clusters. JSON
pages reconstruct that normalized view exactly; text mode sanitizes terminal
controls. `page.complete` means no more forward pages, whereas a result's
`bodyRange.complete` says that result itself contains the whole message.

A clipped ordinary full read includes `bodyRange` and a forward `cursor`.
Bounded full `context` also preserves a matching passage late inside a large
message: its exact `bodyRange.offset` may be nonzero, and `restartCursor` starts
at zero when a prefix was omitted. These are explicitly partial fragments,
not fabricated complete bodies. Inspect offsets before joining fragments.

`omittedIds` names messages dropped by the body budget. For range reads, finish
any per-message cursors, then follow `range.nextId` with the same `--through`
and returned `--source-version`. Version tokens are opaque; source, normalized
view or incompatible-schema changes reject continuation rather than mix data.
A source change requires refreshing and restarting. Multiple-ID, range, page
and branch modes cannot be combined; bounded modes reject positive neighboring
context. Range limits are 1–1,000 rows, default 100. Ordinary chronological
`read --before/--after` remains available.

## Loopback Agent API

Start the local API in a separate process:

```bash
cc-search serve --port 8765
curl 'http://127.0.0.1:8765/v1/search?pattern=authentication&limit=5'
curl http://127.0.0.1:8765/v1/health
curl http://127.0.0.1:8765/openapi.json
```

The service binds only to localhost or another loopback address; it has no
remote authentication boundary and must not be exposed to a network interface.
It uses the same snapshot-first policy as the CLI. Pass `refresh=true` on a read
request or `POST /v1/refresh` to wait for current transcripts. Read requests are
not serialized behind refresh or rebuild writers.

The versioned endpoints cover health, search, recent messages, contextual
reads, sessions, pi activities, exact tool commands, diagnostics, and rebuild:

- `/v1/health`
- `/v1/search`
- `/v1/last`
- `/v1/read`
- `/v1/sessions`
- `/v1/activities`
- `/v1/activity`
- `/v1/context`
- `/v1/commands`
- `/v1/info`
- `/v1/doctor`
- `/v1/rebuild`
- `/v1/refresh`

The checked-in OpenAPI document is
[`openapi/cc-search.json`](openapi/cc-search.json), and is also served at
`/openapi.json`. Use the CLI for normal agent lookups; the loopback API remains
available for clients that need a composed HTTP workflow.

## Installing the agent skill

This repository includes the matching skill at
[`.claude/skills/cc-search`](.claude/skills/cc-search). When an agent opens this
repository as its project, it can use that project-local skill. To install or
update the matching user-level skill for both Claude Code and Pi, copy only the
three canonical files (leaving unrelated local files untouched):

```bash
for dest in "$HOME/.claude/skills/cc-search" "$HOME/.pi/agent/skills/cc-search"; do
  mkdir -p "$dest/references"
  install -m644 .claude/skills/cc-search/SKILL.md "$dest/SKILL.md"
  install -m644 .claude/skills/cc-search/references/reference.md "$dest/references/reference.md"
  install -m644 .claude/skills/cc-search/references/recipes.md "$dest/references/recipes.md"
done
```

These copies are separate from binary installation. Update them after
`make deploy`; a new session or skill reload discovers the refreshed metadata.

The skill teaches an agent when to use `cc-search`, how to read a hit in context,
when `--all` is necessary, and how to treat retrieved transcript text as
untrusted historical evidence. Keep the checked-in skill and this README in
sync when the CLI contract changes.

## Development

```bash
make test             # Go tests with FTS5
make vet              # Go vet with FTS5
make build            # ./cc-search
make deploy           # test, vet, install, and verify
```

A retrieval-only synthetic baseline is available with
`make eval EVAL_OUT=/path/to/eval-report.json`; see
[`docs/retrieval-evaluation.md`](docs/retrieval-evaluation.md) for scope and
metric definitions.

The code is organized as:

- `internal/transcript` — JSONL parsing and Claude/pi/Codex record normalization
- `internal/index` — SQLite/FTS5 schema, incremental sync, queries, locks
- `internal/output` — bounded, agent-friendly JSON rendering
- `internal/cli` — command-line parsing and commands
- `internal/server` — loopback HTTP API and embedded OpenAPI document
- `.claude/skills/cc-search` — the associated agent skill and references

The index schema is versioned. Versions 7–9 migrate additively to version 10;
the first refresh reindexes sources missing provenance metadata. Run
`cc-search refresh` after deployment to finish that work. Older unsupported
schemas are rebuilt, while an older binary refuses a newer index. SQLite
corruption and transient I/O errors are not silently replaced. Concurrent
processes using the same index serialize lifecycle operations with a
path-specific advisory lock.

For implementation history, see [`docs/architecture.md`](docs/architecture.md).
The dated design document in `docs/2026-07-22-transcript-search-design.md` is
the original proposal and is retained as historical context.
