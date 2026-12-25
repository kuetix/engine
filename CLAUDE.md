# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Platform-wide context and architectural constraints are in `../CLAUDE.md`. This file covers the engine module (`github.com/kuetix/engine`, Go 1.26.1) only.

## Commands

```bash
make build                # builds ./mcp-server (the only binary this repo releases)
make test                 # go test ./...
make ci                   # fmt-check, vet, test, build, actionlint
make lint                 # golangci-lint, silently skipped if not installed
go test ./engine/workflow -run TestName -v          # single test
go test ./internal/wsl -run TestName -v
go test -race -count=1 ./...                        # what GitHub CI runs
go generate ./examples/selective                    # regenerate the example's meta.go/di.go/modules.json
```

`vendor/` is gitignored but present locally, so local builds use it while CI downloads modules. After changing dependencies run `go mod vendor`.

The `kue` CLI lives in the sibling `../kue` repo. The `make kue`, `cmd/kue` and `kue ...` instructions in `README.md` are out of date for this repo.

`deploy.sh` ships the ARM64 MCP server to the production host and restarts its services. Run it only when asked.

## Architecture

### From source file to execution

1. **Parse** (`internal/wsl`). There are two front ends:
   - WSL: `lexer.go` → `cst.go`/`parser.go` → `build_ast.go`.
   - SWSL: `simplified_wsl.go` produces the AST directly.

   Both end in `BuildGraphs` (`ir.go`). Expressions are parsed in `expr.go`. A syntax change usually needs both front ends, plus the `wsl_syntax_reference` text in `cmd/mcp-server/syntax.go`.
2. **Lower** (`engine/workflow/wsl_integration.go`). A graph becomes a map-based schema matching `domain.Flow.FromMap`. Hand-written JSON flows load into the same schema, so a new node attribute must be carried through here to reach the runtime.
3. **Load** (`engine/workflow/engine.go`). `GetWorkflowFilePath` resolves a name against `EmbedFS` and the filesystem, with `.wsl`, `.swsl` and `.json` candidates. An `@` prefix selects module-namespaced lookup. `CorrectFlow` then fixes up transitions such as `_` targets.
4. **Run**. `engine.go` drives the state loop, bounded by `MaxSteps` and `MaxStateVisits`. `worker.go` `ProcessState` handles one state: `let`, gating, `foreach`/`while`/`retry`/parallel fork-join, then the action.
5. **Dispatch** (`engine/workflow/call_function.go`). The method is called by reflection, with arguments bound by name from `boot.MetaFunctionCache`.

Entry points: `engine.RunWorkflow` → `engine/manager` → `workflow.RunBatch`/`RunOne`.

`engine/workflow/parser.go` is not the WSL parser. It does runtime template substitution (`<<token>>`, `??`, `||`). Expression evaluation is in `expr_eval.go`.

### Flow types

`runner_factory.go` picks a runner by the declared type: `workflow`, `feature`, `solution` or `container`. Unknown types run as `workflow`. Sub-flows share one `WorkerSessionContext`.

`container` (`container.go`, `internal/wsl/container.go`) declares dependency-wired "beans" that boot in parallel waves and are destroyed in reverse order. Read `docs/RFC_CONTAINER.md` before changing it.

### Code generation

`engine/services/caches` parses transition source and writes `di.go`, `meta.go` and `modules.json`. `kue update` uses it, as does `tests/bootstrap.go`. The root `modules/` package is a near-empty stub whose `.dist` files are scaffolding templates.

### Extension point

`StepInterceptor` (`step_interceptor.go`) is an opt-in, Go-only hook around action calls. `examples/selective` uses it for persisted selective recalculation, with `cmd/selective-demo` as its CLI. It adds no WSL syntax and no transition ABI.

### Remote debugger

`engine/debugger` implements `workflow.DebugHook` (`debug_hook.go`), called around each state in `Engine.Run`. It serves HTTP/JSON. Its clients are `cmd/wsl-debug` (terminal), `cmd/wsl-dap` (`engine/debugger/dap`, used by the plugins in `../ide-plugins`) and `../studio/src/components/debug`, so update them together when the protocol changes. A thread is identified by the workflow context map that sub-workflows share with their caller. All inspection runs as closures on the paused goroutine; keep it that way to avoid races.

### MCP server

`cmd/mcp-server` exposes parsing, validation, explanation, running and transition scaffolding as MCP tools (stdio by default, `-http` for SSE or streamable HTTP). Tools are registered in `tools.go`. Logs go to stderr because stdout is the protocol channel.

## Design docs

`docs/ENGINE_EVOLUTION_PLAN.md` records the agreed design for expressions, control flow and concurrency. Its "where the engine is today" section describes the state before that work, so check the source. Durable execution is out of scope for the core engine (`docs/RFC_DURABLE_EXECUTION.md` is seed material only).
