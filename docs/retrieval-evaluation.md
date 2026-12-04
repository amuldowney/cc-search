# Local synthetic retrieval evaluation

Run the frozen seed without consulting the live transcript index:

```sh
make eval EVAL_OUT=/mnt/nas-scratch/traces/cc-search/evidence-core-20261204/eval-20261204-initial.json
```

Use a fresh report filename for each run. The command builds a temporary SQLite
FTS5 index from `internal/eval/fixtures/corpus.jsonl` under local `TMPDIR`,
executes the fixed queries against that index, and writes only the JSON report
to `EVAL_OUT`. It does not open or write the live index. Go module resolution is
offline for this target (`GOPROXY=off`, `GOTOOLCHAIN=local`). The runner records
`git rev-parse HEAD`, active branch, and dirty-tree status from the source
checkout at runtime; it does not infer a revision from an installed binary.

## Dataset and interpretation

The versioned manifest freezes the case and corpus SHA-256 values, baseline
index schema version, and a synthetic as-of cutoff (`2026-11-30T23:59:59Z`). The corpus and
judgments are entirely authored synthetic text; no current transcript or
sanitized export is included. There are 70 named cases: 62 answerable judgments
and 8 unanswerable/ambiguous controls, with explicit `development` and
`held_out_synthetic` splits. The held-out split is authored synthetic holdout,
not blind evaluation and not evidence of real-world generalization. Cases cover
decision rationale, command invocation with paired output, paraphrase and
underspecification, multiple sessions, temporal reversals, child/echo
contamination, large messages, branches/changes, and known-negative evidence.
Two semantic paraphrase cases deliberately preserve expected evidence but are
expected to expose lexical-only retrieval misses; these are reported rather
than hidden or made runner-fatal. The baseline schema is descriptive: newer
derived-index schemas can run the same frozen corpus without rewriting its
judgments or manifest. Reports record both baseline and actual schema versions.
Evidence spans are checked against decoded normalized message bodies, not
record IDs, JSON metadata or a different message.

The harness uses the existing `internal/index` Search and Commands APIs with a
fixed result limit and no ranking modifications. Search returns full indexed
message bodies in this harness; this is not the default compact CLI workflow,
and its one API call per case is not an agent's search→read tool-call count.
Fixture categories such as source changes describe historical content; actual
mutation, family, branch, cursor and scope behavior has separate regression
tests. Each query runs once. Search
errors are retained as case failures so one bad query does not stop later
cases; corrupted files, checksum/count/span errors, and impossible metric units
are fatal integrity errors.

## Report metrics

- **Relevant evidence coverage** is retrieved judged-support evidence IDs divided
  by all judged-support evidence IDs, including misses.
- **First-relevant MRR** averages reciprocal rank of the first judged-support
  hit over answerable cases; misses contribute zero. The paired development
  and `held_out_synthetic` summaries use the same definitions.
- **Failure taxonomy** records query errors, all/partial evidence misses,
  documented lexical gaps, candidate retrieval on unanswerable controls,
  known-negative retrieval, missing paired command output, and counterevidence
  ranked ahead of current support.
  Unjudged candidates are not assumed irrelevant.
- **Read bytes/characters** count returned full message content or command
  arguments plus paired output; they are not prompt-token estimates. Calls,
  result counts, and observed per-call/total timings are also recorded, including
  nearest-rank p50/p95 across the one-call-per-case API measurements. These tiny
  synthetic index-call timings are not production CLI or agent-workflow latency.
- Unanswerable/ambiguous controls have no answering agent. Candidate retrieval
  is only a retrieval observation, **not** an abstention, hallucination, or
  answer-accuracy score. Model tokens, cost, and end-to-end answer accuracy are
  emitted as `null` (unavailable), never zero or estimated.

The generated report is intentionally not checked in. For retained runs, use
the approved NAS trace path shown above; the database and all transient SQLite
files remain local.
