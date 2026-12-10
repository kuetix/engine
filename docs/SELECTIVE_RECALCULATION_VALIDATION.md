# Selective recalculation verification

Validated against the existing Kuetix engine checkout at commit `3f10f4a` in a writable copy, using Go 1.27.2 on macOS arm64. The original module declares Go 1.26.1. The copy is `/tmp/kuetix-wsl.YrqQZT`; the source checkout is `/Users/anare/Projects/kuetix/engine`. Source changes are supplied as a patch because that checkout is outside this session's writable roots.

## Actual demo output

The compiled command was exercised in separate processes, all sharing the same local snapshot store. [selective-demo-results.json](selective-demo-results.json) contains the exact argument vectors, zero exit codes, and complete JSON outputs.

| Operation | Revision | Current output | Actual invocation counts (quantity / price / total / render) |
| --- | ---: | --- | --- |
| Initialize | 1 | `Total cost: $1,000.00` / 100000 USD cents | 1 / 1 / 1 / 1 |
| Quantity fixture, expected revision 1 | 2 | `Total cost: $1,200.00` / 120000 USD cents | 2 / 1 / 2 / 2 |
| Same quantity, expected revision 2 | 2, no-op | unchanged | 2 / 1 / 2 / 2 |
| Fresh-process inspect/resume | 2, no-op | unchanged | 2 / 1 / 2 / 2 |
| Structured price fixture, expected revision 2 | 3 | `Total cost: $1,500.00` / 150000 USD cents | 2 / 2 / 3 / 3 |

History queried before the optional price correction contained both original and quantity-corrected outputs. Price reuse was verified by the same persisted result ID and an invocation counter incremented inside the actual transition method, not by comparing answers alone. The workflow passed the canonical parser/AST/schema conversion and executed through `workflow.Engine.Run` and reflective dispatch.

## Behavioral coverage

| Specification requirement | Evidence |
| --- | --- |
| Initial and corrected USD totals, exact answer strings, counts | `TestInitialCorrectionNoOpPriceHistoryAndRestart` |
| No-op has no revision, execution, or disk write | Same test compares state bytes before/after |
| Price correction reuses quantity | Same test and recorded structured-file CLI run |
| Negative/fractional/null/wrong-type/unknown-field/overflow rejection | `TestInvalidAndStaleCorrectionsAreAtomic` compares persisted bytes |
| Zero allowed; int64 values retained across result reuse | `TestZeroQuantityAndExactLargeIntegerReuse`, including MaxInt64 cents |
| Stale base revision conflicts without writes | `TestInvalidAndStaleCorrectionsAreAtomic` and `TestProposalBaseCannotBeOverwrittenByCLIFlag` |
| Immutable historical successes | Original revision/result comparisons and separate-process history |
| Accepted correction followed by action failure publishes no old/current answer | `TestFailureNeverPublishesOldAnswerAndCanResume` |
| Close/reopen and independent processes | Store restart test plus `TestNewProcessInitialCorrectionHistoryAndResume` |
| Real process crash leaves running action incomplete | `TestInterruptedProcessCannotPublishRunningAttempt`: deliberate exit 86, fresh-process recovery, then resume |
| Orphan interrupted attempts do not rewrite published successes | `TestRecoveryDoesNotRewritePublishedSuccessForOrphanAttempt` |
| Action implementation version participates in key and downstream invalidation | `TestImplementationVersionInvalidatesOnlyAffectedSubgraph` |
| Bounded context, schema, source resolution, unrelated-message exclusion | `TestBoundedContextAndFixtureAdapter` |
| Only static pure acyclic scenario accepted | `TestSelectiveModeRejectsUnsupportedGraphsAndEffects` and valid-WSL loop rejection |
| Writes serialize within a process | `TestConcurrentCorrectionsSerializeWithinProcess`, writer/alias lease tests, race detector |
| Persistence I/O errors fail closed | `TestStoreIOFailureCannotExposeStaleInMemorySuccess` |
| Payload schemas enforced | `TestActionPayloadSchemasAreEnforced` |
| Real action suppression and ordinary execution preserved | `TestStepInterceptorRestoresWithoutActionAndNormalModeStillCalls` and ordinary zero-argument dispatch regression |
| Explicit WSL terminals and action-bearing finals | Terminal outcome tests plus `TestActionBearingFinalStateStillExecutes` |

## Checks run

- `go test ./examples/selective ./cmd/selective-demo ./engine/workflow` — passed.
- `go test -race -count=1 ./...` — passed across all repository packages.
- `go vet ./...` — passed.
- `make ci` — formatting, vet, tests, and MCP server build passed. The Makefile's optional actionlint target was skipped because actionlint is not installed; no workflow YAML files were changed. A sandbox-restricted Go VCS stat-cache write produced a warning during the build, which still exited successfully. Building the demo with `-buildvcs=false` avoids that incidental cache write.
- All authored Go files were formatted with gofmt. The example metadata/catalog was regenerated using the existing Kuetix generator, not edited by hand.

Checks used `GOCACHE=/tmp/kuetix-go-cache`, `GOPROXY=off`, and `GOSUMDB=off` for the restricted environment and vendored dependencies. The demo itself uses no live LLM, network access, or external database.

## Limits

This is a single-writer local prototype, with no multiprocess coordination, distributed transactions, side-effect replay, dynamic dependencies, parallel scheduling, workflow-definition migration, or arbitrary natural-language understanding. Only the declared USD inputs and known fixture interpretation are supported. The context is specific to the quantity-correction operation. Source messages remain immutable separate records; structured state is not an irreversible conversation summary or a replacement for the model's KV cache.
