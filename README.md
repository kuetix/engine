# Kuetix Engine

Kuetix Engine is the core runtime and modular workflow engine that powers Kuetix applications. It provides a lightweight bootstrap, dependency injection, configuration, and a workflow subsystem to orchestrate tasks and services.

## Features
- Modular architecture with pluggable transition modules
- Workflow runtime with `workflow`, `feature`, `solution` and `container` types
- Hierarchical execution: solutions orchestrate features; features orchestrate workflows
- Expressions, guards, `let` bindings, `foreach`, `while`, `retry` and parallel execution
- **SimplifiedWSL** (`.swsl`): concise workflow syntax with `->` chaining and `<-` error binding
- **Nested const blocks**: objects and arrays in `const` blocks with automatic type conversion
- **On success when**: conditional transitions based on step result expressions
- MCP server for parsing, validating, explaining and running workflows

## Persisted selective-recalculation example

`cmd/selective-demo` executes the real workflow in [examples/selective/cost.wsl](examples/selective/cost.wsl), using generated Kuetix transition metadata and the existing synchronous runtime. It needs no LLM, network service, or database server. Use Go 1.26.1 or newer, as declared in `go.mod`.

Run these commands from the engine repository root. Every invocation below is a new process using the same local store:

```sh
go build -buildvcs=false -o /tmp/kuetix-selective-demo ./cmd/selective-demo
store_dir=$(mktemp -d /tmp/kuetix-cost.XXXXXX)

/tmp/kuetix-selective-demo init --store "$store_dir"
/tmp/kuetix-selective-demo inspect --store "$store_dir" --json
/tmp/kuetix-selective-demo context --store "$store_dir" --json
/tmp/kuetix-selective-demo patch --store "$store_dir" --fixture quantity-12 --expected-revision 1
/tmp/kuetix-selective-demo history --store "$store_dir"
/tmp/kuetix-selective-demo resume --store "$store_dir" --json
```

Expected answers are exactly `Total cost: $1,000.00` at revision 1 and `Total cost: $1,200.00` at revision 2. After the correction, actual action invocation counts are:

| Step | Count | Revision 2 decision |
| --- | ---: | --- |
| AcquireQuantity | 2 | execute |
| AcquireUnitPrice | 1 | reuse |
| CalculateTotal | 2 | execute |
| RenderAnswer | 2 | execute |

Repeat `patch --store "$store_dir" --fixture quantity-12 --expected-revision 2 --json` to verify a no-op: neither the revision nor the counts change. A stale expected revision fails with a nonzero exit code and leaves persisted state unchanged. `--json` is available on every operation; the default view is human-readable.

A structured correction can also be supplied from a file:

```sh
/tmp/kuetix-selective-demo patch --store "$store_dir" --proposal examples/selective/fixtures/price-125.json --json
```

This example expects revision 2, updates the unit price to 12,500 USD cents, reuses quantity, and publishes `Total cost: $1,500.00`. Only `quantity` (`integer`), `unit_price_minor` (`minor_units`), and `currency` (`currency`, fixed to `USD`) are declared. Numeric values must be nonnegative int64 JSON integers, and the total must fit int64. Zero is accepted. Fractions, nulls, wrong types, unknown proposal fields, and overflow fail before a revision is accepted. A proposal's own base revision cannot be overwritten by a conflicting CLI flag.

State lives in `$store_dir/state.json`, with the canonical WSL definition copied to `$store_dir/definition.wsl`. Snapshots use same-directory temporary files, file synchronization, atomic rename, and directory synchronization. Successful historical revisions/results are immutable. An accepted correction records input revisions and invalidation atomically; a new answer is published only after every dependency succeeds. Failed or interrupted work has no current successful answer; `resume` retries incomplete pure work while restoring persisted successful results.

This is **single-writer mode**: operations serialize within a process, and a second store instance for the same absolute path is rejected there. Run only one process against a store at a time. After a persistence I/O error, close and reopen the store before further operations; the in-memory handle fails closed. There is no multiprocess/distributed locking guarantee. The wrapper accepts only this static, pure, acyclic scenario and rejects loops, parallel states, dynamic dependencies, retries, and unregistered/effectful actions. Purity is a trusted registry declaration, not a proof about arbitrary code. Workflow definitions are pinned; definition migration is outside this prototype.

`FixtureAdapter` recognizes exactly `There were 12 parts.` and proposes a typed correction without a store reference. It is not general natural-language understanding. `context` includes the goal, base revision, allowed quantity-correction schema, relevant inputs/results/freshness, resolvable original/correction sources, and prior diagnostics. Unrelated messages are excluded; this bounded context is specific to the agreed scenario and does not replace a model's KV cache.

Regenerate action metadata with the engine's existing generator after editing example transitions:

```sh
go generate ./examples/selective
```

The example ships generated `meta.go`, `di.go`, and `modules.json` so a clean checkout builds offline with the vendored dependencies. No new WSL cache/resume keywords or transition ABI are introduced. The only dispatch extension is the opt-in Go `StepInterceptor`. An explicit WSL terminal-node handling fix is covered by ordinary-action regression tests.

```sh
go test ./examples/selective ./cmd/selective-demo ./engine/workflow
go test -race -count=1 ./...
make ci
```

The CLI integration suite deliberately kills a process after a running action is journaled, then inspects and resumes the same store in fresh processes. `KUETIX_DEMO_CRASH_AFTER_START=CalculateTotal` exposes that test-only fault-injection point; ordinary demo use does not set it. See the [integration design](docs/SELECTIVE_RECALCULATION_DESIGN.md) and [verification record](docs/SELECTIVE_RECALCULATION_VALIDATION.md).

## Getting Started

### Prerequisites
- Go 1.26.1+
- Make (optional, for convenience)

### Build and test
```bash
git clone https://github.com/kuetix/engine.git
cd engine
make build   # builds the MCP server: ./mcp-server
make test
```

Run `make help` for all targets.

### Embed the engine
```bash
go get github.com/kuetix/engine
```

The entry point is `engine.RunWorkflow(env string, options *domain.Options)`, where `env` selects the configuration profile.

### Kue CLI
The `kue` CLI (project scaffolding, module cache generation, running workflows, the registry) lives in its own repository: [kuetix/kue](https://github.com/kuetix/kue).

```bash
curl -fsSL https://raw.githubusercontent.com/kuetix/kue/main/scripts/install.sh | sh
kue run ./flow.wsl
```

See the [CLI reference](https://docs.kuetix.com/docs/reference/cli/).

## MCP server

`cmd/mcp-server` exposes the WSL/SWSL parser and workflow tooling over the Model Context Protocol (stdio by default, `-http` for SSE or streamable HTTP). See [its README](cmd/mcp-server/README.md).

## Remote debugging

The engine has a step debugger: breakpoints (optionally conditional), continue, step over, step into sub-workflows, step out, pause, kill, break on error, and reading or changing variables while a run is paused.

It is off unless `KUETIX_DEBUG_ADDR` is set for a program that starts through `engine.RunWorkflow`:

```bash
KUETIX_DEBUG_ADDR=127.0.0.1:2345 KUETIX_DEBUG_TOKEN=change-me KUETIX_DEBUG_STOP=1 ./your-app
```

From another terminal, or from another machine through `ssh -L 2345:127.0.0.1:2345 host`:

```bash
go run ./cmd/wsl-debug -addr 127.0.0.1:2345 -token change-me
```

```
(wsl) b Pay if $amount > 100   # breakpoint on a state name or module.Method
(wsl) c                        # continue
(wsl) v                        # all variables
(wsl) p $order.total           # evaluate an expression
(wsl) s                        # step into; n = step over, o = step out
(wsl) help
```

| Variable | Meaning |
| --- | --- |
| `KUETIX_DEBUG_ADDR` | listen address; enables the debugger |
| `KUETIX_DEBUG_TOKEN` | bearer token; generated and printed to stderr if empty |
| `KUETIX_DEBUG_STOP` | pause every new run at its first state |
| `KUETIX_DEBUG_ON_ERROR` | pause after a state that fails |
| `KUETIX_DEBUG_CERT`, `KUETIX_DEBUG_KEY` | serve HTTPS |
| `KUETIX_DEBUG_ORIGIN` | web origins allowed to connect from a browser, comma-separated |

### Editors and Studio

- **VS Code and JetBrains** use the Debug Adapter Protocol adapter: `go install ./cmd/wsl-dap`, then see the debugging section of each plugin in [kuetix/ide-plugins](https://github.com/kuetix/ide-plugins). Line breakpoints are mapped to states using your local copy of the workflow.
- **Studio** has a Debug panel that connects from the browser. Set `KUETIX_DEBUG_ORIGIN` to the address Studio is served from, for example `http://localhost:5173`.

Programs that do not use `RunWorkflow` can call `debugger.Start`. The HTTP/JSON protocol is documented on `Debugger.Handler` in `engine/debugger/server.go`.

**Security:** anyone with the token can read and change everything in a paused run. Values under secret-looking keys (password, token, api key, ...) are redacted and the process environment is left out of `v`, but `p` expressions can still reach them. Keep it on loopback, and do not leave it enabled in production.

Limits: it pauses between states, not inside a transition, so `foreach` iterations, retries and parallel branches run as one step. Timeouts (HTTP requests, container beans) keep counting while paused. If no client is heard from for 10 minutes, the debugger drops its breakpoints and resumes everything.

## Workflow Language (WSL)

### Regular WSL

Workflows are defined in `.wsl` files using the Workflow Specification Language:

```wsl
module example

const {
    event: "greet",
    version: "1.0.0",
    cfg: {
        timeout: 30000,
        headers: [
            { key: "Content-Type", value: "application/json" }
        ]
    }
}

workflow main {
    start: Execute

    state Execute {
        action myModule.DoSomething(
            timeout: $constants.cfg.timeout
        ) as result
        on success when $result.ok == true -> Done
        on success -> Done
    }

    state Done {
        end ok
    }
}
```

**Const blocks** support nested objects and arrays with automatic type conversion (string, int64, float64, bool, null).

**`on success when`** allows conditional transitions based on the step result.

See [expressions and loops](https://docs.kuetix.com/docs/wsl/expressions-and-loops/) for `let`, `foreach`, `while` and `retry`.

### SimplifiedWSL

SimplifiedWSL (`.swsl`) provides a concise syntax without workflow wrappers:

```swsl
module example

feature  # Declare workflow type (feature, solution, workflow, or custom)

const {
    msg: "Hello"
}

def errors.OnAnyError() as errorHandler -> .

speak.Say(on: "message", v: $constants.msg) <- errorHandler -> common.Response(message: "Done") -> .
```

See the [SimplifiedWSL documentation](https://docs.kuetix.com/docs/wsl/simplified-syntax/).

### Hierarchical Execution

Workflows can be organized into three levels that share a single `WorkerSessionContext`:

```
Solution  →  can call features, workflows, and actions
  Feature →  can call workflows and actions
    Workflow → can call actions
```

```wsl
module example

feature payment_gateway {
    start: Step1

    state Step1 {
        action workflow validate_payment   # loads validate_payment.wsl
        on success -> Step2
    }

    state Step2 {
        action workflow process_payment    # loads process_payment.wsl
        on success -> Done
    }

    state Done {
        end ok
    }
}
```

See the [hierarchical execution documentation](https://docs.kuetix.com/docs/wsl/hierarchical-execution/).

### Containers

A `container` workflow declares dependency-wired beans that boot in parallel and shut down in reverse order. See the [container documentation](https://docs.kuetix.com/docs/wsl/containers/).

## Project Layout
```
boot/          # Bootstrapping helpers and metadata cache
cmd/           # mcp-server and selective-demo entrypoints
docs/          # Design documents and RFCs
engine/        # Runtime: domain types, manager, services, workflow execution
event/         # Event bus
examples/      # Runnable examples
internal/wsl/  # WSL and SimplifiedWSL parsers
modules/       # Module registration stubs and templates
tests/         # Test bootstrap and fixtures
```

## License
This project is licensed under the terms of the LICENSE file included in this repository. See `LICENSE` and `NOTICE` for details.

## Trademark
See `TRADEMARK.md` for the trademark policy.

---

Kuetix™ is an unregistered trademark of Anar Alishov. All rights reserved.
The Kuetix™ name and logo are not covered by this license.
