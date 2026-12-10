package workflow

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	di "github.com/kuetix/container"
	"github.com/kuetix/engine/boot"
	"github.com/kuetix/engine/engine/defines"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/interfaces"
	"github.com/kuetix/engine/internal/wsl"
)

// probeRec records what the probe transitions observed.
type probeRec struct {
	mu        sync.Mutex
	started   []string
	destroyed []string
	inflight  int64
	peak      int64
	delay     time.Duration
	failName  string
	served    int64
	serveErr  error
	serveStop chan struct{}
	block     chan struct{} // when set, Make waits for it to be closed
	numbered  bool          // Make returns made-<name>#<n> so instances differ
	counts    map[string]int
	deps      map[string]string // bean name -> dep value it received
}

type probeT struct {
	BaseServiceTransition
	rec *probeRec
}

func (p *probeT) Make(name string, dep string) domain.FlowStepResult {
	r := p.rec
	cur := atomic.AddInt64(&r.inflight, 1)
	defer atomic.AddInt64(&r.inflight, -1)
	for {
		old := atomic.LoadInt64(&r.peak)
		if cur <= old || atomic.CompareAndSwapInt64(&r.peak, old, cur) {
			break
		}
	}
	r.mu.Lock()
	r.started = append(r.started, name)
	r.deps[name] = dep
	r.counts[name]++
	n := r.counts[name]
	r.mu.Unlock()
	if r.block != nil {
		<-r.block
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if name == r.failName {
		return domain.FlowStepResult{Success: false, Error: errors.New("boom " + name)}
	}
	if r.numbered {
		return domain.FlowStepResult{Success: true, Response: fmt.Sprintf("made-%s#%d", name, n)}
	}
	return domain.FlowStepResult{Success: true, Response: "made-" + name}
}

func (p *probeT) Close(handle string) domain.FlowStepResult {
	p.rec.mu.Lock()
	p.rec.destroyed = append(p.rec.destroyed, handle)
	p.rec.mu.Unlock()
	return domain.FlowStepResult{Success: true, Response: "closed"}
}

// Serve blocks until the container context ends (like a server would).
func (p *probeT) Serve(dep string) domain.FlowStepResult {
	atomic.AddInt64(&p.rec.served, 1)
	if p.rec.serveErr != nil {
		return domain.FlowStepResult{Success: false, Error: p.rec.serveErr}
	}
	<-p.GetSession().Engine.ApplicationContext().Done()
	if p.rec.serveStop != nil {
		close(p.rec.serveStop)
	}
	return domain.FlowStepResult{Success: true, Response: "stopped"}
}

func meta(name string, args ...string) interfaces.FunctionMetadata {
	types := make([]string, len(args))
	for i := range types {
		types[i] = "string"
	}
	return interfaces.FunctionMetadata{
		Namespace: "tests/probe", Class: "probeT", Name: name,
		NumIn: len(args), NumOut: 1, ArgTypes: types, ArgNames: args,
		ReturnTypes: []string{"domain.FlowStepResult"},
	}
}

func newProbe(t *testing.T) *probeRec {
	t.Helper()
	rec := &probeRec{deps: map[string]string{}, counts: map[string]int{}}
	boot.MetaFunctionCache["tests"] = map[string]map[string]interfaces.FunctionMetadata{
		"probe": {"Make": meta("Make", "name", "dep"), "Close": meta("Close", "handle"), "Serve": meta("Serve", "dep")},
	}
	di.ToResolve(defines.TransitionPrefix+"tests/probe", func() interface{} {
		return ServiceTransitionMapping{ServiceName: "tests", Name: "probe", Impl: &probeT{rec: rec}}
	})
	t.Cleanup(func() { delete(boot.MetaFunctionCache, "tests") })
	return rec
}

func testApp() domain.Application {
	return domain.Application{
		EngineName: "tests",
		Env:        &domain.Environment{Config: &domain.Config{}},
	}
}

func newTestContainer(t *testing.T, src string, opts ContainerOptions) *Container {
	t.Helper()
	_, graphs, err := wsl.ParseAll(src, "app")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts.App = testApp()
	c, err := NewContainer(context.Background(), "app", graphs["app"], map[string]interface{}{}, opts)
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

const diamondSrc = `
module app
container app {
  bean Cors { action tests/probe.Make(name: "Cors", dep: "none") }
  bean Db {
    action tests/probe.Make(name: "Db", dep: "none")
    destroy tests/probe.Close(handle: $self)
  }
  bean Routes {
    action tests/probe.Make(name: "Routes", dep: $bean.Db)
    destroy tests/probe.Close(handle: $self)
  }
  bean Cache {
    action tests/probe.Make(name: "Cache", dep: $bean.Cors)
    destroy tests/probe.Close(handle: $self)
  }
}`

func TestContainer_BootPassesBeanValuesAndPlansWaves(t *testing.T) {
	rec := newProbe(t)
	c := newTestContainer(t, diamondSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if got := rec.deps["Routes"]; got != "made-Db" {
		t.Errorf("Routes received dep %q, want the Db bean value made-Db", got)
	}
	if got := rec.deps["Cache"]; got != "made-Cors" {
		t.Errorf("Cache received dep %q, want made-Cors", got)
	}
	if v, err := c.Get("Db"); err != nil || v != "made-Db" {
		t.Errorf("Get(Db) = %v, %v", v, err)
	}
	if v, ok := di.Fetch("bean:app:Db").(string); !ok || v != "made-Db" {
		t.Errorf("DI bean:app:Db = %v", di.Fetch("bean:app:Db"))
	}
	// dependencies finish before dependents start
	idx := map[string]int{}
	for i, n := range rec.started {
		idx[n] = i
	}
	if idx["Db"] > idx["Routes"] || idx["Cors"] > idx["Cache"] {
		t.Errorf("start order violates dependencies: %v", rec.started)
	}
}

func TestContainer_WaveRunsConcurrentlyAndLimitCaps(t *testing.T) {
	src := `
module app
container app {
  bean A { action tests/probe.Make(name: "A", dep: "x") }
  bean B { action tests/probe.Make(name: "B", dep: "x") }
  bean C { action tests/probe.Make(name: "C", dep: "x") }
  bean D { action tests/probe.Make(name: "D", dep: "x") }
}`
	rec := newProbe(t)
	rec.delay = 80 * time.Millisecond
	c := newTestContainer(t, src, ContainerOptions{})
	start := time.Now()
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Errorf("4 independent beans took %s, want concurrent (~80ms)", took)
	}
	if rec.peak < 2 {
		t.Errorf("peak concurrency = %d, want >= 2", rec.peak)
	}

	rec2 := newProbe(t)
	rec2.delay = 40 * time.Millisecond
	c2 := newTestContainer(t, src, ContainerOptions{Limit: 2})
	if err := c2.Boot(); err != nil {
		t.Fatal(err)
	}
	if rec2.peak > 2 {
		t.Errorf("peak concurrency = %d with Limit 2", rec2.peak)
	}
}

func TestContainer_FailureRollsBackInReverseOrder(t *testing.T) {
	rec := newProbe(t)
	rec.failName = "Routes"
	c := newTestContainer(t, diamondSrc, ContainerOptions{})
	err := c.Boot()
	if err == nil {
		t.Fatal("Boot succeeded, want failure of Routes")
	}
	var be *BeanError
	if !errors.As(err, &be) || be.Bean != "Routes" {
		t.Errorf("error = %v, want a BeanError for Routes", err)
	}
	if !strings.Contains(err.Error(), "boom Routes") {
		t.Errorf("error %q lacks the cause", err)
	}
	// Db was built before Routes failed, so its destroy hook must have run.
	found := false
	for _, d := range rec.destroyed {
		if d == "made-Db" {
			found = true
		}
		if d == "made-Routes" {
			t.Errorf("destroy ran for the bean that failed to build")
		}
	}
	if !found {
		t.Errorf("rollback did not destroy Db: destroyed=%v", rec.destroyed)
	}
}

func TestContainer_DestroyRunsInReverseBuildOrder(t *testing.T) {
	rec := newProbe(t)
	c := newTestContainer(t, diamondSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pos := map[string]int{}
	for i, d := range rec.destroyed {
		pos[d] = i
	}
	if len(rec.destroyed) != 3 {
		t.Fatalf("destroyed = %v, want Db, Routes, Cache hooks", rec.destroyed)
	}
	if pos["made-Routes"] > pos["made-Db"] {
		t.Errorf("Routes must be destroyed before Db it depends on: %v", rec.destroyed)
	}
	if err := c.Close(); err != nil { // idempotent
		t.Errorf("second Close: %v", err)
	}
	if len(rec.destroyed) != 3 {
		t.Errorf("second Close ran hooks again: %v", rec.destroyed)
	}
}

func TestContainer_SingletonBuiltOnceUnderConcurrentGet(t *testing.T) {
	rec := newProbe(t)
	rec.delay = 30 * time.Millisecond
	src := `
module app
container app {
  bean Lazy lazy { action tests/probe.Make(name: "Lazy", dep: "x") }
}`
	c := newTestContainer(t, src, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	if len(rec.started) != 0 {
		t.Fatalf("lazy bean built at boot: %v", rec.started)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := c.Get("Lazy"); err != nil || v != "made-Lazy" {
				t.Errorf("Get = %v, %v", v, err)
			}
		}()
	}
	wg.Wait()
	if n := len(rec.started); n != 1 {
		t.Errorf("lazy singleton built %d times, want 1", n)
	}
}

func TestContainer_PrototypeBuiltOnEveryGet(t *testing.T) {
	rec := newProbe(t)
	src := `
module app
container app {
  bean Db { action tests/probe.Make(name: "Db", dep: "x") }
  bean Req prototype { action tests/probe.Make(name: "Req", dep: $bean.Db) }
}`
	c := newTestContainer(t, src, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.Get("Req"); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	for _, s := range rec.started {
		if s == "Req" {
			n++
		}
	}
	if n != 3 {
		t.Errorf("prototype built %d times, want 3 (started=%v)", n, rec.started)
	}
	if rec.deps["Req"] != "made-Db" {
		t.Errorf("prototype dep = %q", rec.deps["Req"])
	}
}

const goSrc = `
module app
container app {
  bean Db {
    action tests/probe.Make(name: "Db", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
  bean Server go {
    action tests/probe.Serve(dep: $bean.Db)
  }
}`

func TestContainer_GoBeanIsDetachedAndStopsOnClose(t *testing.T) {
	rec := newProbe(t)
	rec.serveStop = make(chan struct{})
	c := newTestContainer(t, goSrc, ContainerOptions{})
	done := make(chan error, 1)
	go func() { done <- c.Boot() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Boot: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Boot blocked on a go bean: it must be detached")
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt64(&rec.served) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt64(&rec.served) != 1 {
		t.Fatalf("go bean never started")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-rec.serveStop:
	default:
		t.Error("Close returned before the go bean observed cancellation")
	}
	if len(rec.destroyed) != 1 || rec.destroyed[0] != "made-Db" {
		t.Errorf("destroy after go bean stopped: %v", rec.destroyed)
	}
}

func TestContainer_GoBeanFailureCancelsContainer(t *testing.T) {
	rec := newProbe(t)
	rec.serveErr = errors.New("listen: address already in use")
	c := newTestContainer(t, goSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- c.Wait() }()
	select {
	case err := <-waited:
		var be *BeanError
		if !errors.As(err, &be) || be.Bean != "Server" || !strings.Contains(err.Error(), "address already in use") {
			t.Errorf("Wait = %v, want BeanError(Server) carrying the cause", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a failed go bean did not cancel the container")
	}
	_ = c.Close()
}

func TestContainer_BeanTimeout(t *testing.T) {
	rec := newProbe(t)
	rec.block = make(chan struct{})
	src := `
module app
container app {
  bean Slow { action tests/probe.Make(name: "Slow", dep: "x") }
}`
	c := newTestContainer(t, src, ContainerOptions{BeanTimeout: 50 * time.Millisecond, ShutdownTimeout: 50 * time.Millisecond})
	err := c.Boot()
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("Boot = %v, want timeout", err)
	}
	// The running transition cannot be interrupted: release it and wait for it
	// to finish so it does not outlive the test.
	close(rec.block)
	for i := 0; i < 200 && atomic.LoadInt64(&rec.inflight) != 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestContainer_ConstantsConfigureRuntime(t *testing.T) {
	_ = newProbe(t)
	_, graphs, err := wsl.ParseAll(diamondSrc, "app")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewContainer(context.Background(), "app", graphs["app"],
		map[string]interface{}{"boot_limit": int64(3), "bean_timeout": "5s", "shutdown_timeout": "2s"},
		ContainerOptions{App: testApp()})
	if err != nil {
		t.Fatal(err)
	}
	if c.opts.Limit != 3 || c.opts.BeanTimeout != 5*time.Second || c.opts.ShutdownTimeout != 2*time.Second {
		t.Errorf("opts = %+v", c.opts)
	}
}

// runContainerFile writes a container workflow to a temp dir and runs it the
// way `kue run` does: through ExecuteWorkflowRoutine and Engine.Process.
func runContainerFile(t *testing.T, src string) map[string]*WorkerResponse {
	return runContainerFiles(t, map[string]string{"app.wsl": src})
}

// runContainerFiles runs app.wsl from a directory holding all the given files.
func runContainerFiles(t *testing.T, files map[string]string) map[string]*WorkerResponse {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	app := domain.Application{
		EngineName: "tests",
		Env: &domain.Environment{Config: &domain.Config{
			Application: domain.ApplicationConfig{WorkflowsPath: dir},
		}},
		EmbedFS: os.DirFS(dir).(fs.ReadFileFS),
	}
	ctx := map[string]interface{}{}
	return ExecuteWorkflowRoutine(domain.WorkflowConfigItem{Name: "app"}, app, "app", &ctx, []string{})
}

func TestContainer_RunsAsTopLevelWorkflowFile(t *testing.T) {
	rec := newProbe(t)
	responses := runContainerFile(t, diamondSrc)
	resp := responses["app"]
	if resp == nil || resp.IsError() {
		t.Fatalf("response = %+v", resp)
	}
	out, _ := resp.Response.(map[string]interface{})
	if out["container"] != "app" {
		t.Errorf("response = %v", resp.Response)
	}
	if rec.deps["Routes"] != "made-Db" {
		t.Errorf("Routes received %q: $bean did not flow through the file-based run", rec.deps["Routes"])
	}
	// a top-level run boots, then shuts down: every destroy hook ran
	if len(rec.destroyed) != 3 {
		t.Errorf("destroyed = %v, want 3 hooks after the run", rec.destroyed)
	}
}

func TestContainer_TopLevelFailureIsAnErrorResponse(t *testing.T) {
	rec := newProbe(t)
	rec.failName = "Routes"
	resp := runContainerFile(t, diamondSrc)["app"]
	if resp == nil || !resp.IsError() {
		t.Fatalf("response = %+v, want an error", resp)
	}
	if !strings.Contains(resp.GetError().Error(), "boom Routes") {
		t.Errorf("error = %v", resp.GetError())
	}
}

// ---- prototype / lazy ---------------------------------------------------------

const protoSrc = `
module app
container app {
  bean Db {
    action tests/probe.Make(name: "Db", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
  bean Req prototype {
    action tests/probe.Make(name: "Req", dep: $bean.Db)
    destroy tests/probe.Close(handle: $self)
  }
  bean Handler prototype {
    action tests/probe.Make(name: "Handler", dep: $bean.Req)
    destroy tests/probe.Close(handle: $self)
  }
  bean Cache lazy {
    action tests/probe.Make(name: "Cache", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
  bean Reports lazy needs Cache {
    action tests/probe.Make(name: "Reports", dep: $bean.Cache)
  }
}`

func TestContainer_PrototypeDependencyIsFreshPerDependent(t *testing.T) {
	rec := newProbe(t)
	rec.numbered = true
	c := newTestContainer(t, protoSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	h1, err := c.Get("Handler")
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := c.Get("Handler")
	if h1 == h2 {
		t.Fatalf("prototype returned the same instance twice: %v", h1)
	}
	// each Handler received its own, freshly built Req as $bean.Req
	if rec.counts["Req"] != 2 || rec.counts["Handler"] != 2 {
		t.Errorf("builds Req=%d Handler=%d, want 2 and 2", rec.counts["Req"], rec.counts["Handler"])
	}
	if rec.counts["Db"] != 1 {
		t.Errorf("singleton Db built %d times", rec.counts["Db"])
	}
}

func TestContainer_PrototypeInstancesAreDestroyedAndReleasable(t *testing.T) {
	rec := newProbe(t)
	rec.numbered = true
	c := newTestContainer(t, protoSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	r1, _ := c.Get("Req")
	r2, _ := c.Get("Req")
	if err := c.Release("Req", r1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if len(rec.destroyed) != 1 || rec.destroyed[0] != r1 {
		t.Fatalf("after Release destroyed = %v, want [%v]", rec.destroyed, r1)
	}
	if err := c.Release("Req", r1); err == nil {
		t.Error("releasing the same instance twice succeeded")
	}
	if err := c.Release("Db", "x"); err == nil {
		t.Error("Release accepted a singleton")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Close destroys the live prototype (r2) before the singleton Db
	want := []interface{}{r1, r2, "made-Db#1"}
	if len(rec.destroyed) != len(want) {
		t.Fatalf("destroyed = %v, want %v", rec.destroyed, want)
	}
	for i, w := range want {
		if rec.destroyed[i] != w {
			t.Errorf("destroyed[%d] = %v, want %v (all: %v)", i, rec.destroyed[i], w, rec.destroyed)
		}
	}
	if _, err := c.Get("Req"); !errors.Is(err, ErrContainerClosed) {
		t.Errorf("Get after Close = %v, want ErrContainerClosed", err)
	}
}

func TestContainer_LazyChainBuildsDependenciesOnce(t *testing.T) {
	rec := newProbe(t)
	c := newTestContainer(t, protoSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	if rec.counts["Cache"] != 0 || rec.counts["Reports"] != 0 {
		t.Fatalf("lazy beans built at boot: %v", rec.counts)
	}
	if _, err := c.Get("Reports"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get("Reports"); err != nil {
		t.Fatal(err)
	}
	if rec.deps["Reports"] != "made-Cache" {
		t.Errorf("Reports received %q", rec.deps["Reports"])
	}
	if rec.counts["Cache"] != 1 || rec.counts["Reports"] != 1 {
		t.Errorf("lazy builds = %v, want one each", rec.counts)
	}
	_ = c.Close()
	// the lazy Cache was built, so Close destroys it
	found := false
	for _, d := range rec.destroyed {
		if d == "made-Cache" {
			found = true
		}
	}
	if !found {
		t.Errorf("lazy singleton not destroyed at Close: %v", rec.destroyed)
	}
}

func TestContainer_BeanReferencesFromAnotherWorkflowContext(t *testing.T) {
	rec := newProbe(t)
	rec.numbered = true
	c := newTestContainer(t, protoSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	ctx := map[string]interface{}{"bean": c.Beans()}
	wc := NewWorkflowContext(&ctx)
	addSessionContainer(wc, c)
	session := &WorkerSessionContext{WorkflowContext: wc, Parser: NewParser(), Flow: &domain.Flow{}}

	if v := session.Property("bean.Db"); v != "made-Db#1" {
		t.Errorf("$bean.Db = %v", v)
	}
	// lazy: not built until first read
	if rec.counts["Cache"] != 0 {
		t.Fatal("lazy built before first use")
	}
	if v := session.Property("bean.Cache"); v != "made-Cache#1" {
		t.Errorf("$bean.Cache = %v", v)
	}
	_ = session.Property("bean.Cache")
	if rec.counts["Cache"] != 1 {
		t.Errorf("lazy singleton read twice was built %d times", rec.counts["Cache"])
	}
	// prototype: a new instance per read
	a, b := session.Property("bean.Req"), session.Property("bean.Req")
	if a == b || a == nil {
		t.Errorf("prototype reads = %v, %v, want two distinct instances", a, b)
	}
	// not a bean this container declares: falls through to the ordinary lookup
	if v := session.Property("bean.Nope"); v != nil {
		t.Errorf("unknown bean = %v", v)
	}
	// the same path through the `<<...>>` form the engine turns `$bean.Db` into for action args
	if _, v, err := session.ParseProperty("<<bean.Db>>"); err != nil || v != "made-Db#1" {
		t.Errorf("ParseProperty(<<bean.Db>>) = %v, %v", v, err)
	}
}

// ---- timeouts ----------------------------------------------------------------

func TestContainer_PerBeanTimeoutOverridesContainerDefault(t *testing.T) {
	rec := newProbe(t)
	rec.block = make(chan struct{})
	src := `
module app
container app {
  bean Slow timeout "40ms" {
    action tests/probe.Make(name: "Slow", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
}`
	// container default is generous; the bean's own timeout wins
	c := newTestContainer(t, src, ContainerOptions{BeanTimeout: time.Minute, ShutdownTimeout: 50 * time.Millisecond})
	start := time.Now()
	err := c.Boot()
	if !errors.Is(err, ErrBeanTimeout) {
		t.Fatalf("Boot = %v, want ErrBeanTimeout", err)
	}
	var be *BeanError
	if !errors.As(err, &be) || be.Bean != "Slow" {
		t.Errorf("error = %v, want a BeanError for Slow", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("boot took %s, the bean timeout did not apply", time.Since(start))
	}

	// the abandoned build finally succeeds: its value must be destroyed, not leaked
	close(rec.block)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		n := len(rec.destroyed)
		rec.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.abandoned.Wait()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.destroyed) != 1 || rec.destroyed[0] != "made-Slow" {
		t.Errorf("late success was not destroyed: %v", rec.destroyed)
	}
}

func TestContainer_TimeoutCancelsABeanThatWatchesItsContext(t *testing.T) {
	rec := newProbe(t)
	rec.serveStop = make(chan struct{})
	src := `
module app
container app {
  bean Coop timeout "40ms" { action tests/probe.Serve(dep: "x") }
}`
	c := newTestContainer(t, src, ContainerOptions{})
	start := time.Now()
	err := c.Boot()
	if !errors.Is(err, ErrBeanTimeout) {
		t.Fatalf("Boot = %v, want ErrBeanTimeout", err)
	}
	select {
	case <-rec.serveStop:
	case <-time.After(2 * time.Second):
		t.Fatal("the timed-out bean's context was not cancelled")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("boot + rollback took %s: Close waited on a bean that had already stopped", time.Since(start))
	}
}

func TestContainer_CloseReportsBuildsThatNeverStop(t *testing.T) {
	rec := newProbe(t)
	rec.block = make(chan struct{})
	var c *Container
	// registered after newProbe's cleanup, so it runs first: release the stuck
	// transition and wait for it before the shared meta cache is torn down
	t.Cleanup(func() {
		close(rec.block)
		for i := 0; i < 400 && atomic.LoadInt64(&rec.inflight) != 0; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		c.abandoned.Wait() // the engine run behind it still reads package globals
	})
	src := `
module app
container app {
  bean Stuck timeout "20ms" { action tests/probe.Make(name: "Stuck", dep: "x") }
}`
	c = newTestContainer(t, src, ContainerOptions{ShutdownTimeout: 80 * time.Millisecond})
	err := c.Boot()
	if err == nil || !strings.Contains(err.Error(), "did not stop within") {
		t.Errorf("Boot = %v, want the stuck build reported", err)
	}
}

func TestContainer_ActionCatalogueIncludesDestroyHooks(t *testing.T) {
	mod, graphs, err := wsl.ParseAll(diamondSrc, "app")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range ExtractActionsFromGraphs(mod, graphs) {
		seen[a.State+"="+a.Module+"."+a.Name] = true
	}
	for _, want := range []string{"Db=tests/probe.Make", "Db.destroy=tests/probe.Close", "Routes.destroy=tests/probe.Close"} {
		if !seen[want] {
			t.Errorf("catalogue lacks %s: %v", want, seen)
		}
	}
}

// ---- container and workflow in one file ---------------------------------------

const mixedSrc = `
module app
container app {
  bean Db {
    action tests/probe.Make(name: "Db", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
  bean Cache lazy {
    action tests/probe.Make(name: "Cache", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
}
workflow main {
  start: Use
  state Use {
    action tests/probe.Make(name: "Use", dep: $bean.Db) as r
    on success -> Lazy
    on fail -> Failed
  }
  state Lazy {
    action tests/probe.Make(name: "UseLazy", dep: $bean.Cache) as r2
    end ok
  }
  state Failed { end fail }
}`

func TestContainer_WorkflowInSameFileSeesBeansThenContainerShutsDown(t *testing.T) {
	rec := newProbe(t)
	responses := runContainerFile(t, mixedSrc)
	if resp := responses["main"]; resp == nil || resp.IsError() {
		t.Fatalf("main = %+v", resp)
	}
	if _, shown := responses["app"]; shown {
		t.Errorf("a healthy container must not compete with the workflow's result: %v", responses["app"])
	}
	if rec.deps["Use"] != "made-Db" {
		t.Errorf("workflow read $bean.Db = %q, want made-Db", rec.deps["Use"])
	}
	if rec.deps["UseLazy"] != "made-Cache" {
		t.Errorf("workflow read lazy $bean.Cache = %q, want made-Cache", rec.deps["UseLazy"])
	}
	// the container lives for the workflow, then every destroy hook ran
	if len(rec.destroyed) != 2 {
		t.Errorf("destroyed = %v, want Db and Cache", rec.destroyed)
	}
}

func TestContainer_WorkflowDoesNotRunWhenItsContainerCannotBoot(t *testing.T) {
	rec := newProbe(t)
	rec.failName = "Db"
	responses := runContainerFile(t, mixedSrc)
	if resp := responses["app"]; resp == nil || !resp.IsError() {
		t.Fatalf("app = %+v, want a boot error", resp)
	}
	if _, ran := responses["main"]; ran {
		t.Error("the workflow ran although its container failed to boot")
	}
	if _, used := rec.deps["Use"]; used {
		t.Error("the workflow's action executed")
	}
}

// ---- reading a bean nobody booted ---------------------------------------------

const noContainerSrc = `
module app
workflow main {
  start: Use
  state Use {
    action tests/probe.Make(name: "Use", dep: $bean.Db) as r
    end ok
  }
}`

func TestBeanRead_WithoutAContainerFailsTheStep(t *testing.T) {
	rec := newProbe(t)
	resp := runContainerFile(t, noContainerSrc)["main"]
	if resp == nil || !resp.IsError() {
		t.Fatalf("main = %+v, want an error: a $bean read with no container must not run on nil", resp)
	}
	msg := resp.GetError().Error()
	if !strings.Contains(msg, "$bean.Db") || !strings.Contains(msg, "no booted container") {
		t.Errorf("error does not name the bean and the cause: %s", msg)
	}
	if _, ran := rec.deps["Use"]; ran {
		t.Error("the action executed despite the missing bean")
	}
}

func TestBeanRead_DefaultStillWorksWithoutAContainer(t *testing.T) {
	rec := newProbe(t)
	src := strings.Replace(noContainerSrc, `$bean.Db`, `$bean.Db??"fallback"`, 1)
	resp := runContainerFile(t, src)["main"]
	if resp == nil || resp.IsError() {
		t.Fatalf("main = %+v, a ?? default must keep working", resp)
	}
	if rec.deps["Use"] != "fallback" {
		t.Errorf("dep = %q, want fallback", rec.deps["Use"])
	}
}

// ---- composing containers from workflows ---------------------------------------

const infraSrc = `
module infra
container infra {
  bean Db {
    action tests/probe.Make(name: "Db", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
}`

const composedSrc = `
module app
container app {
  bean Cfg {
    action tests/probe.Make(name: "Cfg", dep: "x")
    destroy tests/probe.Close(handle: $self)
  }
}
workflow main {
  start: Boot
  state Boot {
    action container infra
    on success -> Use
    on fail -> Failed
  }
  state Use {
    action tests/probe.Make(name: "Use", dep: $bean.Db) as r
    on success -> UseOwn
    on fail -> Failed
  }
  state UseOwn {
    action tests/probe.Make(name: "UseOwn", dep: $bean.Cfg) as r2
    end ok
  }
  state Failed { end fail }
}`

func TestContainer_WorkflowBootsAnotherContainerAndItEndsWithTheWorkflow(t *testing.T) {
	rec := newProbe(t)
	responses := runContainerFiles(t, map[string]string{"app.wsl": composedSrc, "infra.wsl": infraSrc})
	if resp := responses["main"]; resp == nil || resp.IsError() {
		t.Fatalf("main = %+v", resp)
	}
	if rec.deps["Use"] != "made-Db" {
		t.Errorf("a bean of the container booted by the workflow = %q, want made-Db", rec.deps["Use"])
	}
	if rec.deps["UseOwn"] != "made-Cfg" {
		t.Errorf("a bean of the file's own container = %q, want made-Cfg", rec.deps["UseOwn"])
	}
	// both containers are shut down when the run ends: no leaked beans
	if len(rec.destroyed) != 2 {
		t.Errorf("destroyed = %v, want Db and Cfg", rec.destroyed)
	}
	if c, live := LookupContainer("infra"); live {
		t.Errorf("container infra is still live after the run: %v", c)
	}
}
