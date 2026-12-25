package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	di "github.com/kuetix/container"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/issues"
	"github.com/kuetix/engine/internal/wsl"
	"github.com/kuetix/logger"
)

// A container is a set of beans declared in a `container` workflow:
//
//	container api {
//	  bean Db singleton { action infra/db.Connect(dsn: $env.Config.db.dsn)  destroy infra/db.Close(handle: $self) }
//	  bean Routes       { action api/http/http.RegisterRoutes(db: $bean.Db) }
//	  bean Server go    { action api/http/http.Serve(routes: $bean.Routes) }
//	}
//
// Boot order is derived from `$bean.X` references (and explicit `needs`), laid
// out in waves by wsl.PlanBeans; the beans of one wave boot concurrently. Each
// bean's factory runs as its own tiny workflow on a fresh engine, so it gets
// the ordinary step semantics (argument resolution, `let`, `retry`, ...).
//
// Constants of the container module tune the runtime:
//
//	const { boot_limit: 4, bean_timeout: "30s", shutdown_timeout: "20s" }

const (
	defaultShutdownTimeout = 30 * time.Second
	beanKeyPrefix          = "bean:" // DI key prefix: bean:<container>:<Bean>
)

// ErrContainerClosed is the cancellation cause of a container that was closed.
var ErrContainerClosed = errors.New("container closed")

// ErrBeanTimeout is wrapped by the error of a bean whose build exceeded its
// timeout (`timeout "30s"` on the bean, or the container's bean_timeout).
var ErrBeanTimeout = errors.New("timed out")

// BeanError is the failure of one bean.
type BeanError struct {
	Bean string
	Err  error
}

func (e *BeanError) Error() string { return fmt.Sprintf("bean %s: %v", e.Bean, e.Err) }
func (e *BeanError) Unwrap() error { return e.Err }

// ContainerOptions configures a Container.
type ContainerOptions struct {
	Config domain.WorkflowConfigItem
	App    domain.Application
	// Context is copied into every bean run ($env, $args, ...).
	Context map[string]interface{}
	// Limit caps the beans booting concurrently within a wave (0 = constant
	// boot_limit, else unbounded).
	Limit int
	// BeanTimeout bounds one bean's build (0 = constant bean_timeout, else none).
	// A timed-out build stops being waited for; a transition already running
	// cannot be interrupted and finishes in the background.
	BeanTimeout time.Duration
	// ShutdownTimeout bounds how long Close waits for `go` beans to stop
	// (0 = constant shutdown_timeout, else 30s).
	ShutdownTimeout time.Duration
}

type beanState struct {
	mu    sync.Mutex
	built bool
	val   interface{}
	err   error
	stats beanCounters // lock-free; see container_stats.go
}

// Container is a booted (or bootable) set of beans.
type Container struct {
	name      string
	graph     *wsl.Graph
	plan      *wsl.BeanPlan
	constants map[string]interface{}
	opts      ContainerOptions

	ctx    context.Context
	cancel context.CancelCauseFunc

	mu        sync.RWMutex
	state     map[string]*beanState
	order     []string        // successful singleton builds, in completion order
	protos    []protoInstance // live prototype instances, in creation order
	detached  sync.WaitGroup  // `go` beans
	abandoned sync.WaitGroup  // builds that outlived their timeout
	hasGo     bool
	stats     containerCounters
	closed    bool
	closeErr  error
}

// protoInstance is one live prototype bean instance, kept so its destroy hook
// runs at Close (or at Release).
type protoInstance struct {
	name  string
	value interface{}
}

// NewContainer builds a container from the graph of a `container` workflow.
func NewContainer(ctx context.Context, name string, g *wsl.Graph, constants map[string]interface{}, opts ContainerOptions) (*Container, error) {
	if g == nil || g.WorkflowType != wsl.ContainerType {
		return nil, fmt.Errorf("container %q: not a container graph", name)
	}
	plan, err := g.Plan()
	if err != nil {
		return nil, fmt.Errorf("container %q: %w", name, err)
	}
	// The caller goes on writing its variables while `go` beans run, so keep our
	// own snapshot: beans see them as they were when the container was created.
	opts.Context = isolatedContext(opts.Context)
	if constants == nil {
		constants = map[string]interface{}{}
	}
	for k, v := range g.Constants {
		if _, ok := constants[k]; !ok {
			constants[k] = v
		}
	}
	if opts.Limit == 0 {
		opts.Limit = constInt(constants, "boot_limit")
	}
	if opts.BeanTimeout == 0 {
		opts.BeanTimeout = constDuration(constants, "bean_timeout")
	}
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = constDuration(constants, "shutdown_timeout")
	}
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = defaultShutdownTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithCancelCause(ctx)
	c := &Container{name: name, graph: g, plan: plan, constants: constants, opts: opts, ctx: cctx, cancel: cancel, state: map[string]*beanState{}}
	c.stats.waveNanos = make([]atomic.Int64, len(plan.Waves))
	for n, node := range g.Nodes {
		c.state[n] = &beanState{}
		if node.Bean != nil && node.Bean.Go {
			c.hasGo = true
		}
	}
	return c, nil
}

// Name returns the container's name.
func (c *Container) Name() string { return c.name }

// Plan returns the boot plan (waves and deferred beans).
func (c *Container) Plan() *wsl.BeanPlan { return c.plan }

// Context is cancelled when the container closes or a `go` bean fails; the
// cause (context.Cause) says which. `go` beans observe it through the engine's
// ApplicationContext() to know when to stop.
func (c *Container) Context() context.Context { return c.ctx }

// HasDetached reports whether the container has `go` beans.
func (c *Container) HasDetached() bool { return c.hasGo }

// Boot builds every bean of the plan wave by wave. Beans of a wave boot
// concurrently (at most Limit at once). On the first failure the remaining
// beans of the wave are skipped, everything already built is torn down in
// reverse order and the aggregated error is returned.
func (c *Container) Boot() error {
	logger.Debugf("[container] %s: booting %d wave(s)", c.name, len(c.plan.Waves))
	bootStart := time.Now()
	c.stats.bootStart.Store(bootStart.UnixNano())
	defer func() { c.stats.bootNanos.Store(time.Since(bootStart).Nanoseconds()) }()
	for i, wave := range c.plan.Waves {
		waveStart := time.Now()
		err := c.bootWave(i, wave)
		c.stats.waveNanos[i].Store(time.Since(waveStart).Nanoseconds())
		if err != nil {
			cerr := c.Close()
			return errors.Join(err, cerr)
		}
	}
	return nil
}

func (c *Container) bootWave(index int, wave []string) error {
	limit := c.opts.Limit
	if limit <= 0 || limit > len(wave) {
		limit = len(wave)
	}
	sem := make(chan struct{}, limit)
	waveCtx, stop := context.WithCancel(c.ctx)
	defer stop()

	var (
		wg   sync.WaitGroup
		emu  sync.Mutex
		errs []error
	)
	fail := func(bean string, err error) {
		emu.Lock()
		errs = append(errs, &BeanError{Bean: bean, Err: err})
		emu.Unlock()
		stop()
	}
	logger.Debugf("[container] %s: wave %d: %s", c.name, index+1, strings.Join(wave, ", "))
	for _, name := range wave {
		name := name
		node := c.graph.Nodes[name]
		if node.Bean.Go {
			c.startDetached(name)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-waveCtx.Done():
				return
			}
			if waveCtx.Err() != nil {
				return // a sibling failed: do not start
			}
			if _, err := c.ensure(waveCtx, name); err != nil {
				fail(name, err)
			}
		}()
	}
	wg.Wait()
	if len(errs) == 0 {
		if cause := context.Cause(c.ctx); cause != nil && c.ctx.Err() != nil {
			return cause
		}
		return nil
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].(*BeanError).Bean < errs[j].(*BeanError).Bean })
	return errors.Join(errs...)
}

// startDetached runs a `go` bean in its own goroutine under the container
// context. It is never joined by boot. If it fails while the container is
// still live, the container's context is cancelled with the failure as cause
// (errgroup semantics): the failure is never swallowed.
func (c *Container) startDetached(name string) {
	c.detached.Add(1)
	go func() {
		defer c.detached.Done()
		defer func() {
			if r := recover(); r != nil {
				c.cancel(&BeanError{Bean: name, Err: fmt.Errorf("panic: %v", r)})
			}
		}()
		node := c.graph.Nodes[name]
		deps, err := c.resolveDeps(c.ctx, node)
		end := c.trackDetached(name)
		if err == nil {
			_, err = c.run(c.ctx, name, node.Action, node, c.withDeps(deps), nil)
		}
		if err != nil && c.ctx.Err() != nil {
			end(nil) // stopped by the container, not a failure of the bean
		} else {
			end(err)
		}
		if err != nil && c.ctx.Err() == nil {
			logger.Errorf("[container] %s: go bean %s failed: %v", c.name, name, err)
			c.cancel(&BeanError{Bean: name, Err: err})
			return
		}
		logger.Debugf("[container] %s: go bean %s stopped", c.name, name)
	}()
}

// Get returns a bean. Booted singletons return their value; a lazy singleton
// is built on first Get (once, concurrent callers share the result); a
// prototype is built anew on every call and tracked until Release or Close so
// its destroy hook runs.
func (c *Container) Get(name string) (interface{}, error) {
	return c.get(c.ctx, name)
}

func (c *Container) get(ctx context.Context, name string) (interface{}, error) {
	if c.isClosed() {
		return nil, ErrContainerClosed
	}
	node, ok := c.graph.Nodes[name]
	if !ok || node.Bean == nil {
		return nil, fmt.Errorf("container %s: unknown bean %q", c.name, name)
	}
	if node.Bean.Go {
		return nil, fmt.Errorf("container %s: bean %q is a detached 'go' bean and has no value", c.name, name)
	}
	c.counters(name).lookups.Add(1)
	if node.Bean.Scope == wsl.ScopePrototype {
		deps, err := c.resolveDeps(ctx, node)
		if err != nil {
			return nil, &BeanError{Bean: name, Err: err}
		}
		v, err := c.build(ctx, name, node, deps)
		if err != nil {
			return nil, &BeanError{Bean: name, Err: err}
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			_ = c.destroyValue(name, node, v) // closed while building: do not leak it
			return nil, ErrContainerClosed
		}
		c.protos = append(c.protos, protoInstance{name: name, value: v})
		c.mu.Unlock()
		return v, nil
	}
	return c.ensure(ctx, name)
}

// Release runs the destroy hook of a prototype instance obtained from Get and
// stops tracking it. A long-lived container that creates many prototypes (for
// example one per request) should Release each when done; otherwise they are
// destroyed at Close.
func (c *Container) Release(name string, value interface{}) error {
	node, ok := c.graph.Nodes[name]
	if !ok || node.Bean == nil || node.Bean.Scope != wsl.ScopePrototype {
		return fmt.Errorf("container %s: %q is not a prototype bean", c.name, name)
	}
	c.mu.Lock()
	idx := -1
	for i, p := range c.protos {
		if p.name == name && reflect.DeepEqual(p.value, value) {
			idx = i
			break
		}
	}
	if idx < 0 {
		c.mu.Unlock()
		return fmt.Errorf("container %s: no live %q instance to release", c.name, name)
	}
	c.protos = append(c.protos[:idx], c.protos[idx+1:]...)
	c.mu.Unlock()
	return c.destroyValue(name, node, value)
}

func (c *Container) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// resolveDeps returns the values of a bean's dependencies. Singletons are built
// once (lazy ones on demand); a prototype dependency is built fresh for this
// dependent, so its value reaches the factory as $bean.X.
func (c *Container) resolveDeps(ctx context.Context, node *wsl.Node) (map[string]interface{}, error) {
	deps := map[string]interface{}{}
	for _, d := range node.Bean.Deps() {
		v, err := c.get(ctx, d)
		if err != nil {
			return nil, err
		}
		deps[d] = v
	}
	return deps, nil
}

// ensure builds a singleton once (dependencies first) and caches value or error.
func (c *Container) ensure(ctx context.Context, name string) (interface{}, error) {
	st := c.state[name]
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.built {
		return st.val, st.err
	}
	node := c.graph.Nodes[name]
	deps, err := c.resolveDeps(ctx, node)
	if err != nil {
		st.built, st.err = true, err
		c.markFailed(name, err)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err // cancelled before it started: not cached, may be retried
	}
	v, err := c.build(ctx, name, node, deps)
	st.built, st.val, st.err = true, v, err
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.order = append(c.order, name)
	c.mu.Unlock()
	di.ToFetch(c.diKey(name), v)
	return v, nil
}

func (c *Container) diKey(name string) string { return beanKeyPrefix + c.name + ":" + name }

// timeoutFor returns the build timeout of a bean: its own `timeout`, else the
// container's bean_timeout, else none.
func (c *Container) timeoutFor(node *wsl.Node) time.Duration {
	if node.Bean != nil && node.Bean.Timeout > 0 {
		return node.Bean.Timeout
	}
	return c.opts.BeanTimeout
}

// build runs a bean's factory, bounded by its timeout.
//
// The bean's context is cancelled when the timeout fires, so a transition that
// watches Engine.ApplicationContext() stops. One that does not cannot be
// interrupted: it is abandoned, and when it finally returns a value the value
// is destroyed at once (its destroy hook runs) so a late success does not leak
// a resource. Close waits for abandoned builds up to shutdown_timeout.
func (c *Container) build(ctx context.Context, name string, node *wsl.Node, deps map[string]interface{}) (interface{}, error) {
	end := c.trackBuild(name)
	v, err := c.buildBounded(ctx, name, node, deps)
	end(err)
	return v, err
}

func (c *Container) buildBounded(ctx context.Context, name string, node *wsl.Node, deps map[string]interface{}) (interface{}, error) {
	timeout := c.timeoutFor(node)
	if timeout <= 0 {
		return c.run(ctx, name, node.Action, node, c.withDeps(deps), nil)
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ch := make(chan buildResult, 1)
	go func() {
		v, err := c.run(tctx, name, node.Action, node, c.withDeps(deps), nil)
		ch <- buildResult{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-tctx.Done():
		c.abandon(name, node, ch)
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w after %s", ErrBeanTimeout, timeout)
		}
		return nil, tctx.Err()
	}
}

type buildResult struct {
	v   interface{}
	err error
}

// abandon waits in the background for a build that stopped being waited for
// and destroys whatever it eventually produced.
func (c *Container) abandon(name string, node *wsl.Node, ch <-chan buildResult) {
	c.abandoned.Add(1)
	c.stats.abandonedN.Add(1)
	c.stats.abandonedT.Add(1)
	go func() {
		defer c.abandoned.Done()
		defer c.stats.abandonedN.Add(-1)
		r := <-ch
		if r.err != nil {
			return
		}
		if err := c.destroyValue(name, node, r.v); err != nil {
			logger.Errorf("[container] %s: destroying late %s failed: %v", c.name, name, err)
		}
	}()
}

// withDeps snapshots the singletons built so far (what `$bean.X` reads inside a
// factory) and overlays the resolved dependency values, so a prototype
// dependency is visible too.
func (c *Container) withDeps(deps map[string]interface{}) map[string]interface{} {
	out := c.beans()
	for k, v := range deps {
		out[k] = v
	}
	return out
}

// destroyValue runs a bean's destroy hook (if any) on value, on a live context.
func (c *Container) destroyValue(name string, node *wsl.Node, value interface{}) error {
	if node.Bean == nil || node.Bean.Destroy == nil {
		return nil
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), c.opts.ShutdownTimeout)
	defer cancel()
	start := time.Now()
	_, err := c.run(dctx, name+".destroy", node.Bean.Destroy, &wsl.Node{}, c.beans(), value)
	bc := c.counters(name)
	bc.destroys.Add(1)
	bc.destroyNs.Add(time.Since(start).Nanoseconds())
	if err != nil {
		bc.destroyErrs.Add(1)
		return &BeanError{Bean: name + " (destroy)", Err: err}
	}
	return nil
}

// beans snapshots the values of the singletons built so far.
func (c *Container) beans() map[string]interface{} {
	out := map[string]interface{}{}
	for name, st := range c.state {
		if st.mu.TryLock() {
			if st.built && st.err == nil {
				out[name] = st.val
			}
			st.mu.Unlock()
		}
	}
	return out
}

// Beans returns a snapshot of the booted singleton values by name.
func (c *Container) Beans() map[string]interface{} { return c.beans() }

// run executes one action as a tiny workflow on a fresh engine and returns the
// response of the step.
func (c *Container) run(ctx context.Context, label string, action *wsl.Action, node *wsl.Node, beans map[string]interface{}, self interface{}) (interface{}, error) {
	runNode := &wsl.Node{
		Name:           "Run",
		Start:          true,
		Action:         copyAction(action),
		Lets:           node.Lets,
		Retry:          node.Retry,
		ContinueOnFail: node.ContinueOnFail,
		Edges: []wsl.Edge{
			{Condition: wsl.Condition{Kind: wsl.CondSuccess}, To: "Ok"},
			{Condition: wsl.Condition{Kind: wsl.CondError}, To: "Failed"},
		},
	}
	flowName := c.name + "." + label
	g := &wsl.Graph{
		WorkflowName: flowName,
		WorkflowType: "workflow",
		Start:        "Run",
		Constants:    c.constants,
		Nodes: map[string]*wsl.Node{
			"Run":    runNode,
			"Ok":     {Name: "Ok", Terminal: true, TerminalKind: "ok"},
			"Failed": {Name: "Failed", Terminal: true, TerminalKind: "fail"},
		},
	}
	schema := wslGraphToSchema(g)
	engine := NewWorkflowEngine(c.opts.App.EngineName, c.opts.App).(*Engine)
	schemas := engine.updateSchemas(map[string]interface{}{flowName: schema}, nil, c.constants)

	bctx := isolatedContext(c.opts.Context)
	bctx["bean"] = beans
	if self != nil {
		bctx["self"] = self
	}
	hw := NewHandleWorkflow(c.opts.Config, c.opts.App, flowName, []string{}, map[string]interface{}{"debug": false})
	responses := hw.(*handleWorkflow).processSchemas(ctx, flowName, schemas, &bctx)
	resp := responses[flowName]
	if resp == nil {
		return nil, fmt.Errorf("no response")
	}
	if resp.IsError() {
		return nil, resp.GetError()
	}
	return resp.Response, nil
}

// isolatedContext copies a workflow context far enough that a run on the copy
// cannot write into the original. "values" is the map a run writes its step
// results to, so it is copied too.
func isolatedContext(src map[string]interface{}) map[string]interface{} {
	out := maps.Clone(src)
	if out == nil {
		out = map[string]interface{}{}
	}
	if values, ok := out["values"].(map[string]interface{}); ok {
		out["values"] = maps.Clone(values)
	}
	return out
}

func copyAction(a *wsl.Action) *wsl.Action {
	if a == nil {
		return nil
	}
	cp := *a
	return &cp
}

// Wait blocks until the container's context is cancelled (Close, a failed
// `go` bean, or the parent context) or, when there is no `go` bean, returns
// at once. It returns the cancellation cause unless it is ErrContainerClosed.
func (c *Container) Wait() error {
	if !c.hasGo {
		return nil
	}
	<-c.ctx.Done()
	return c.failure()
}

// failure returns why the container's context ended, or nil when it is still
// live or ended by an ordinary close / parent cancellation.
func (c *Container) failure() error {
	if c.ctx.Err() == nil {
		return nil
	}
	cause := context.Cause(c.ctx)
	if cause == nil || errors.Is(cause, ErrContainerClosed) || errors.Is(cause, context.Canceled) {
		return nil
	}
	return cause
}

// Close cancels the container, waits (up to ShutdownTimeout) for `go` beans and
// for builds that outlived their timeout, then runs destroy hooks: live
// prototype instances first (newest first), then built singletons in reverse
// build order. All hooks run even if some fail; their errors are joined. Close
// is idempotent.
func (c *Container) Close() error {
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.closed = true
	c.mu.Unlock()

	c.cancel(ErrContainerClosed)
	done := make(chan struct{})
	go func() { c.detached.Wait(); c.abandoned.Wait(); close(done) }()
	var errs []error
	select {
	case <-done:
	case <-time.After(c.opts.ShutdownTimeout):
		errs = append(errs, fmt.Errorf("container %s: go beans or timed-out builds did not stop within %s", c.name, c.opts.ShutdownTimeout))
	}

	c.mu.Lock()
	protos := c.protos
	c.protos = nil
	order := append([]string(nil), c.order...)
	c.mu.Unlock()

	for i := len(protos) - 1; i >= 0; i-- {
		p := protos[i]
		if err := c.destroyValue(p.name, c.graph.Nodes[p.name], p.value); err != nil {
			logger.Errorf("[container] %s: destroy %s failed: %v", c.name, p.name, err)
			errs = append(errs, err)
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		name := order[i]
		if err := c.destroyValue(name, c.graph.Nodes[name], c.state[name].val); err != nil {
			logger.Errorf("[container] %s: destroy %s failed: %v", c.name, name, err)
			errs = append(errs, err)
		}
		di.ToFetch(c.diKey(name), nil)
	}
	unregisterContainer(c)
	c.mu.Lock()
	c.closeErr = errors.Join(errs...)
	err := c.closeErr
	c.mu.Unlock()
	return err
}

// ---- registry of live containers -----------------------------------------

var (
	containersMu sync.RWMutex
	containers   = map[string]*Container{}
)

func registerContainer(c *Container) {
	containersMu.Lock()
	containers[c.name] = c
	containersMu.Unlock()
}

func unregisterContainer(c *Container) {
	containersMu.Lock()
	if containers[c.name] == c {
		delete(containers, c.name)
	}
	containersMu.Unlock()
}

// LookupContainer returns a live (booted, not yet closed) container by name.
func LookupContainer(name string) (*Container, bool) {
	containersMu.RLock()
	defer containersMu.RUnlock()
	c, ok := containers[name]
	return c, ok
}

// ShutdownContainers closes every live container; call it on application exit
// for containers booted from a solution.
func ShutdownContainers() error {
	containersMu.RLock()
	list := make([]*Container, 0, len(containers))
	for _, c := range containers {
		list = append(list, c)
	}
	containersMu.RUnlock()
	var errs []error
	for _, c := range list {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// ---- engine integration --------------------------------------------------

// runContainer boots a loaded container schema as a top-level run: boot, then
// (if there are `go` beans) serve until the application context is cancelled,
// SIGINT/SIGTERM arrives or a `go` bean fails; then shut down in reverse order.
func (w *Engine) runContainer(name string, schema map[string]interface{}) *WorkerResponse {
	resp := &WorkerResponse{StatusCode: 200}
	g, _ := schema["graph"].(*wsl.Graph)
	constants, _ := schema["constants"].(map[string]interface{})

	var baseCtx map[string]interface{}
	if w.Worker != nil {
		if ctxp := w.Worker.GetWorkflowContext().Context(); ctxp != nil {
			baseCtx = *ctxp
		}
	}
	parent := w.AppContext
	if parent == nil {
		parent = context.Background()
	}
	c, err := NewContainer(parent, name, g, constants, ContainerOptions{Config: w.WorkflowConfig, App: w.Application, Context: baseCtx})
	if err != nil {
		resp.StatusCode = 500
		resp.RiseAnIssueFromError(err)
		return resp
	}
	registerContainer(c)
	if err := c.Boot(); err != nil {
		resp.StatusCode = 500
		resp.RiseAnIssueFromError(err, map[string]interface{}{"container": name})
		return resp
	}
	var waitErr error
	if c.HasDetached() {
		sigCtx, stop := signal.NotifyContext(c.ctx, os.Interrupt, syscall.SIGTERM)
		<-sigCtx.Done()
		stop()
		waitErr = c.failure()
	}
	closeErr := c.Close()
	if waitErr != nil || closeErr != nil {
		resp.StatusCode = 500
		if waitErr != nil {
			resp.RiseAnIssueFromError(waitErr, map[string]interface{}{"container": name})
		}
		if closeErr != nil {
			resp.RiseAnIssueFromError(closeErr, map[string]interface{}{"container": name})
		}
	}
	resp.Response = map[string]interface{}{"container": name, "booted": c.plan.Order()}
	return resp
}

// ContainerRunner is the runner of flow type "container": it boots the
// container and leaves it live (registered, see LookupContainer) so the
// workflows that follow in a solution can use its beans as `$bean.X`.
type ContainerRunner struct {
	config      domain.WorkflowConfigItem
	application domain.Application
}

// NewContainerRunner creates a container runner.
func NewContainerRunner(config domain.WorkflowConfigItem, app domain.Application) *ContainerRunner {
	return &ContainerRunner{config: config, application: app}
}

func init() {
	RegisterCustomRunner(wsl.ContainerType, func(c domain.WorkflowConfigItem, a domain.Application) Runner {
		return NewContainerRunner(c, a)
	})
}

// Run executes the container as a top-level run (boot, serve, shut down).
//
//goland:noinspection GoUnusedParameter
func (cr *ContainerRunner) Run(ctx context.Context, name string, workflowContext *map[string]interface{}, transitions []string, options ...map[string]interface{}) map[string]*WorkerResponse {
	return ExecuteWorkflowRoutine(cr.config, cr.application, name, workflowContext, transitions, options...)
}

// RunWithSharedContext boots the container referenced from a solution or
// feature (`action container <name>`) and publishes its singleton beans into
// the shared context under "bean". The container stays live until
// ShutdownContainers (or Container.Close) is called.
func (cr *ContainerRunner) RunWithSharedContext(workerSessionContext *WorkerSessionContext, name string) (map[string]*WorkerResponse, error) {
	engine := workerSessionContext.Engine
	app := engine.GetApplication()
	schemas, err := engine.LoadWorkflowByName(name)
	if err != nil {
		return nil, err
	}
	ctx := workerSessionContext.ServerContext
	if ctx == nil {
		ctx = engine.ApplicationContext()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wfContext := workerSessionContext.WorkflowContext.Context()
	responses := map[string]*WorkerResponse{}
	names := make([]string, 0, len(schemas))
	for n := range schemas {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		schema, ok := schemas[n].(map[string]interface{})
		if !ok || engine.(*Engine).extractFlowType(schema) != wsl.ContainerType {
			continue
		}
		g, _ := schema["graph"].(*wsl.Graph)
		constants, _ := schema["constants"].(map[string]interface{})
		resp := &WorkerResponse{StatusCode: 200}
		responses[n] = resp
		c, err := NewContainer(ctx, n, g, constants, ContainerOptions{Config: cr.config, App: app, Context: *wfContext})
		if err != nil {
			resp.StatusCode = 500
			resp.Error = issues.NewIssues(issues.NewIssue(err.Error(), err))
			continue
		}
		registerContainer(c)
		if err := c.Boot(); err != nil {
			resp.StatusCode = 500
			resp.RiseAnIssueFromError(err, map[string]interface{}{"container": n})
			continue
		}
		workerSessionContext.WorkflowContext.SetValue("bean", c.Beans())
		addSessionContainer(workerSessionContext.WorkflowContext, c)
		resp.Response = map[string]interface{}{"container": n, "booted": c.plan.Order()}
	}
	if len(responses) == 0 {
		return nil, fmt.Errorf("container runner: %q defines no container", name)
	}
	return responses, nil
}

// GetType returns the type this runner handles.
func (cr *ContainerRunner) GetType() string { return wsl.ContainerType }

// Validate satisfies Runner; a container needs no workflow config entry.
func (cr *ContainerRunner) Validate() error { return nil }

// ---- constants helpers -----------------------------------------------------

func constInt(m map[string]interface{}, key string) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

func constDuration(m map[string]interface{}, key string) time.Duration {
	switch v := m[key].(type) {
	case string:
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	case int:
		return time.Duration(v) * time.Second
	case int64:
		return time.Duration(v) * time.Second
	case float64:
		return time.Duration(v * float64(time.Second))
	}
	return 0
}

// ---- `$bean.X` from workflows that run after a container ------------------

// containersKey holds the live containers booted into a shared context
// (`action container <name>` in a solution). `$bean.X` consults them so that a
// lazy singleton is built on first use and a prototype is built anew on every
// read; plain singletons come from the same place.
const containersKey = "workflow.containers"

func addSessionContainer(wc WorkerContext, c *Container) {
	list, _ := wc.Value(containersKey).([]*Container)
	wc.SetValue(containersKey, append(append([]*Container(nil), list...), c))
}

// containerBean resolves a property path of the form "bean.<Name>[.sub.path]"
// against the containers on the session's context. ok is false when the path
// is not a bean reference or no live container declares that bean, so the
// ordinary lookup (the "bean" snapshot map) still applies.
func (p *WorkerSessionContext) containerBean(key string) (value interface{}, ok bool) {
	if !strings.HasPrefix(key, "bean.") || p.WorkflowContext == nil {
		return nil, false
	}
	list, _ := p.WorkflowContext.Value(containersKey).([]*Container)
	if len(list) == 0 {
		return nil, false
	}
	name, rest, _ := strings.Cut(strings.TrimPrefix(key, "bean."), ".")
	for _, c := range list {
		node, found := c.graph.Nodes[name]
		if !found || node.Bean == nil || node.Bean.Go {
			continue
		}
		v, err := c.Get(name)
		if err != nil {
			logger.Errorf("[container] $bean.%s: %v", name, err)
			return nil, true // declared but unavailable: do not fall back to a stale snapshot
		}
		if rest != "" {
			return p.recursiveGetValue(v, rest), true
		}
		return v, true
	}
	return nil, false
}

// noteBeanRead records a `$bean.X` read that resolved to nothing, unless some
// booted container (or the shared "bean" map) knows the bean: a bean whose
// value is nil is still a bean.
func (p *WorkerSessionContext) noteBeanRead(key string) {
	name, _, _ := strings.Cut(strings.TrimPrefix(key, "bean."), ".")
	if list, _ := p.WorkflowContext.Value(containersKey).([]*Container); len(list) > 0 {
		for _, c := range list {
			if n, ok := c.graph.Nodes[name]; ok && n.Bean != nil {
				return
			}
		}
	}
	if m, ok := p.WorkflowContext.Value("bean").(map[string]interface{}); ok {
		if _, ok := m[name]; ok {
			return
		}
	}
	for _, seen := range p.beanMisses {
		if seen == name {
			return
		}
	}
	p.beanMisses = append(p.beanMisses, name)
}

// resetBeanReads starts a step with no recorded misses.
func (p *WorkerSessionContext) resetBeanReads() { p.beanMisses = nil }

// checkBeanReads fails the step when it read a bean no booted container
// provides. Without it such a read is a silent null: the step runs on empty
// input and still reports success.
func (p *WorkerSessionContext) checkBeanReads() error {
	if len(p.beanMisses) == 0 {
		return nil
	}
	names := strings.Join(p.beanMisses, ", $bean.")
	p.beanMisses = nil
	return fmt.Errorf("$bean.%s: no booted container provides it "+
		"(a container declared in the same file is booted automatically; otherwise boot one first, "+
		"e.g. `action container <name>` in a solution)", names)
}

// closeBootedSince closes, newest first, the containers on wc that were not
// there before the flow started and are not in keep.
func closeBootedSince(wc WorkerContext, before, keep []*Container) {
	now, _ := wc.Value(containersKey).([]*Container)
	known := map[*Container]bool{}
	for _, c := range before {
		known[c] = true
	}
	for _, c := range keep {
		known[c] = true
	}
	for i := len(now) - 1; i >= 0; i-- {
		if known[now[i]] {
			continue
		}
		if err := now[i].Close(); err != nil {
			logger.Errorf("[container] %s: shutdown after the workflow: %v", now[i].name, err)
		}
	}
}
