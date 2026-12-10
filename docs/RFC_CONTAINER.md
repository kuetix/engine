# RFC: `container` workflows (beans, wiring, parallel boot)

Status: implemented 2026-12-10. Design notes: `docs/extend/plan.wsl`.
User guide: `docs.kuetix.com/docs/wsl/containers.md`.

## Problem

Wiring an application (connect the database, register routes, then start the
server) was a hand-ordered chain of states. Order was written by hand, nothing
ran concurrently, nothing outlived the run (no singleton), and nothing tore
down in reverse order.

## Decision

A new workflow type, `container`, declares **beans**. A bean is the named,
scoped result of running a factory action. Boot order is derived from
`$bean.X` references; independent beans boot concurrently.

```wsl
container app {
  bean Db       { action infra/db.Connect(dsn: $env.Config.db.dsn)
                  destroy infra/db.Close(handle: $self) }
  bean Routes   { action api/http/http.RegisterRoutes(db: $bean.Db) }
  bean Listener { action api/http/http.Listen(port: $args.port ?? "9999") }
  bean Server go needs Routes { action api/http/http.Serve(listener: $bean.Listener) }
}
```

No new top-level grammar: the parser already accepts any identifier as a
workflow type. `bean`, `needs`, `destroy`, `go`, `singleton`, `prototype`,
`lazy` are *contextual* keywords and stay ordinary identifiers elsewhere.

## Semantics

| | |
|---|---|
| `singleton` (default) | built once; value (or error) cached; published to DI as `bean:<container>:<Bean>` |
| `prototype` | built anew on every `Container.Get` |
| `lazy` | singleton built on first `Get`; forced eager if a booted bean depends on it |
| `go` | started in its own goroutine under the container context; never joined |
| `needs A, B` | explicit ordering with no data dependency |
| `destroy` | teardown hook; runs in reverse build order |

Each factory runs as a tiny single-state workflow on a fresh engine, with the
container's `$env`/`$args` and a `$bean` map of the singletons built so far.
It therefore has ordinary step semantics (`??`, `let`, `retry`) and no second
execution model exists.

### Validation (`wsl_validate`)

Errors: duplicate bean; unknown bean; self reference; **cycle** (reported as
`A -> B -> A`); **singleton depending on a prototype** (it would capture one
instance); **depending on a `go` bean**; `go` with `prototype` or `lazy`;
both scopes; a bean with no action; transitions/end/if/foreach/while/parallel
in a bean; a non-bean state in a container; a bean outside a container.

### Boot

`wsl.PlanBeans` layers the DAG by longest path into waves. A wave boots
concurrently, at most `boot_limit` at once, each bean bounded by
`bean_timeout`. On the first failure the rest of the wave is skipped, built
beans are destroyed in reverse order and the joined error is returned.

### `go` beans

* Failure while the container is live cancels the container context with the
  failure as cause (errgroup semantics). It is never swallowed and never
  restarted silently.
* **Readiness**: a `go` bean has none. Depend on its synchronous half instead
  (`Listen` binds the socket and returns; `Serve` blocks). Hence nothing may
  depend on a `go` bean.
* A `go` transition stops by watching `Engine.ApplicationContext()`, which is
  the container context.

### Shutdown

`Close()` cancels the context, waits up to `shutdown_timeout` for `go` beans,
then runs `destroy` hooks in reverse build order. All hooks run; errors are
joined. Idempotent. A top-level run (`kue run`, `ExecuteWorkflow`) boots, then
if there are `go` beans waits for SIGINT/SIGTERM, a failed `go` bean or parent
cancellation, then closes. From a solution (`action container <name>`) the
container stays live and registered (`LookupContainer`, `ShutdownContainers`).

### Configuration

Constants of the container module: `boot_limit`, `bean_timeout`,
`shutdown_timeout`. Values come from the existing `$env.Config`, `$args` and
`extends`; profiles are the environment name that selects the config file.
No new config layer.

## The handle model (ABI)

A bean value is the factory's response. A non-data object (a DB pool) is kept
by the factory transition, which returns a *handle* (a name or address); users
pass the handle. The transition protocol is **unchanged**. For non-Go workers
this means a bean value is always plain data.

## Rejected

* Spring-style setter injection, autowiring by type, circular-dependency
  support: all hide the graph.
* A `container` block with new top-level grammar: unnecessary.
* A ready-signal protocol for `go` beans: use the synchronous half.
* Restarting failed `go` beans: hides failures; a supervisor policy can be
  added later as an explicit option.

## Limitations

* A timed-out bean's context is cancelled, but a transition that ignores its
  context cannot be interrupted: it finishes in the background. Its late value
  is destroyed, and `Close` waits for it up to `shutdown_timeout`.
* Prototype instances are tracked and destroyed at `Close`; `Container.Release`
  destroys one earlier.
* Lazy/prototype beans are read with `$bean.X` from workflows run under the
  container (a prototype read builds a new instance each time) or `Container.Get`.
* A bean may carry `timeout "30s"` (not on `go` beans); it overrides `bean_timeout`.
* SWSL: `bean Name [singleton|prototype|lazy|go] [needs A,B] [timeout "30s"] = mod/class.Method(args) [destroy mod/class.Method(args)]`.
