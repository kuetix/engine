package workflow

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"
)

func TestContainerStats_BootSingletonsAndPrototypes(t *testing.T) {
	rec := newProbe(t)
	rec.delay = 20 * time.Millisecond
	src := `
module app
container app {
  bean Cors { action tests/probe.Make(name: "Cors", dep: "none") }
  bean Db {
    action tests/probe.Make(name: "Db", dep: "none")
    destroy tests/probe.Close(handle: $self)
  }
  bean Routes { action tests/probe.Make(name: "Routes", dep: $bean.Db) }
  bean Req prototype { action tests/probe.Make(name: "Req", dep: $bean.Db) }
}`
	c := newTestContainer(t, src, ContainerOptions{})

	if s := c.Stats(); s.Built != 0 || s.Pending != 4 {
		t.Fatalf("before boot: built=%d pending=%d, want 0/4", s.Built, s.Pending)
	}
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	r1, _ := c.Get("Req")
	if _, err := c.Get("Req"); err != nil {
		t.Fatal(err)
	}
	_ = r1

	s := c.Stats()
	if s.State != "running" || s.Beans != 4 || s.Singletons != 3 || s.Prototypes != 1 {
		t.Errorf("shape = %+v", s)
	}
	if s.Built != 3 || s.Failed != 0 {
		t.Errorf("built=%d failed=%d, want 3/0", s.Built, s.Failed)
	}
	if s.LivePrototypes != 2 {
		t.Errorf("live prototypes = %d, want 2", s.LivePrototypes)
	}
	if s.Waves != 2 || len(s.WaveMs) != 2 || s.WaveMs[0] <= 0 || s.BootMs <= 0 {
		t.Errorf("waves/boot = %d %v %v", s.Waves, s.WaveMs, s.BootMs)
	}
	if s.PeakConcurrent < 2 {
		t.Errorf("peak concurrency = %d, want >= 2 (Cors and Db share wave 1)", s.PeakConcurrent)
	}
	if s.Building != 0 {
		t.Errorf("building = %d after boot, want 0", s.Building)
	}

	db, ok := c.BeanStat("Db")
	if !ok {
		t.Fatal("no stats for Db")
	}
	if db.Status != BeanBuilt || db.Builds != 1 || db.Wave != 1 || !db.HasDestroy {
		t.Errorf("Db = %+v", db)
	}
	if db.LastBuildMs < 15 {
		t.Errorf("Db last build = %vms, want >= ~20", db.LastBuildMs)
	}
	if len(db.Dependents) != 2 || db.Dependents[0] != "Req" || db.Dependents[1] != "Routes" {
		t.Errorf("Db dependents = %v", db.Dependents)
	}
	if db.Lookups != 3 { // Routes + 2 x Req resolve it
		t.Errorf("Db lookups = %d, want 3", db.Lookups)
	}
	req, _ := c.BeanStat("Req")
	if req.Scope != "prototype" || req.Builds != 2 || req.Live != 2 || req.Status != BeanPrototype {
		t.Errorf("Req = %+v", req)
	}

	// the snapshot must be JSON-serialisable for the WSL transitions
	if _, err := json.Marshal(s); err != nil {
		t.Errorf("marshal: %v", err)
	}

	if err := c.Release("Req", r1); err != nil {
		t.Fatal(err)
	}
	if got := c.Stats().LivePrototypes; got != 1 {
		t.Errorf("live prototypes after Release = %d, want 1", got)
	}

	_ = c.Close()
	closed := c.Stats()
	if closed.State != "closed" {
		t.Errorf("state after Close = %q", closed.State)
	}
	if db, _ := c.BeanStat("Db"); db.Destroys != 1 {
		t.Errorf("Db destroys = %d, want 1", db.Destroys)
	}
}

func TestContainerStats_FailureAndTimeout(t *testing.T) {
	rec := newProbe(t)
	rec.block = make(chan struct{})
	src := `
module app
container app {
  bean Slow { action tests/probe.Make(name: "Slow", dep: "x") }
  bean After { action tests/probe.Make(name: "After", dep: $bean.Slow) }
}`
	c := newTestContainer(t, src, ContainerOptions{BeanTimeout: 40 * time.Millisecond, ShutdownTimeout: 50 * time.Millisecond})
	if err := c.Boot(); err == nil {
		t.Fatal("Boot should fail on timeout")
	}
	slow, _ := c.BeanStat("Slow")
	if slow.Status != BeanFailed || slow.Timeouts != 1 || slow.Failures != 1 || slow.LastError == "" {
		t.Errorf("Slow = %+v", slow)
	}
	if slow.TimeoutMs != 40 {
		t.Errorf("Slow timeout_ms = %d, want 40", slow.TimeoutMs)
	}
	if got := c.Stats().AbandonedTotal; got != 1 {
		t.Errorf("abandoned total = %d, want 1", got)
	}
	close(rec.block)
	for i := 0; i < 200 && atomic.LoadInt64(&rec.inflight) != 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 200 && c.Stats().Abandoned != 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if got := c.Stats().Abandoned; got != 0 {
		t.Errorf("abandoned (still running) = %d after the build returned, want 0", got)
	}
}

func TestContainerStats_DetachedBean(t *testing.T) {
	rec := newProbe(t)
	rec.serveStop = make(chan struct{})
	c := newTestContainer(t, goSrc, ContainerOptions{})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	var srv BeanStats
	for i := 0; i < 200; i++ {
		srv, _ = c.BeanStat("Server")
		if srv.Status == BeanRunning {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if srv.Status != BeanRunning || !srv.Detached {
		t.Errorf("Server = %+v, want running detached", srv)
	}
	if s := c.Stats(); s.Detached != 1 {
		t.Errorf("detached = %d, want 1", s.Detached)
	}
	_ = c.Close()
	for i := 0; i < 200; i++ {
		srv, _ = c.BeanStat("Server")
		if srv.Status == BeanStopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if srv.Status != BeanStopped || srv.Failures != 0 {
		t.Errorf("Server after Close = %+v, want stopped without failures", srv)
	}
}
