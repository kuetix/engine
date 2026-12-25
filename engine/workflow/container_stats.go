package workflow

import (
	"errors"
	"sort"
	"sync/atomic"
	"time"
)

// Container statistics.
//
// Collection is always on and costs a few atomic operations per bean build or
// lookup; none of it takes st.mu, so reading stats never blocks on a bean that
// is still building. Stats() returns a plain, JSON-tagged snapshot.
//
// Memory is deliberately not measured per bean: Go has no cheap, accurate
// per-object size, and a heap delta around a build is wrong while the beans of
// a wave build concurrently. Process-level memory is exposed by the
// std-core transitions instead.

// Bean states reported by BeanStats.Status.
const (
	BeanPending   = "pending"   // not built yet (booting, or a lazy bean nobody asked for)
	BeanBuilding  = "building"  // factory running
	BeanBuilt     = "built"     // singleton built, value cached
	BeanFailed    = "failed"    // factory (or a dependency) failed
	BeanRunning   = "running"   // `go` bean running
	BeanStopped   = "stopped"   // `go` bean returned
	BeanPrototype = "prototype" // prototype: built per Get, see Live/Builds
)

const (
	stPending int32 = iota
	stBuilding
	stBuilt
	stFailed
	stRunning
	stStopped
)

// beanCounters are the lock-free statistics of one bean.
type beanCounters struct {
	status      atomic.Int32
	builds      atomic.Int64 // build attempts (a singleton: 1; a prototype: one per Get)
	failures    atomic.Int64
	timeouts    atomic.Int64
	lookups     atomic.Int64 // Get calls, including dependency resolution
	buildNanos  atomic.Int64 // total time spent in builds
	lastNanos   atomic.Int64 // duration of the most recent build
	builtAt     atomic.Int64 // unix nanos of the last successful build
	destroys    atomic.Int64
	destroyErrs atomic.Int64
	destroyNs   atomic.Int64
	lastErr     atomic.Value // string
}

// containerCounters are the container-wide statistics.
type containerCounters struct {
	bootStart  atomic.Int64
	bootNanos  atomic.Int64
	waveNanos  []atomic.Int64
	building   atomic.Int64 // builds in flight
	peak       atomic.Int64 // max builds in flight
	abandonedN atomic.Int64 // timed-out builds still running
	abandonedT atomic.Int64 // timed-out builds ever
}

func (c *Container) counters(name string) *beanCounters {
	if st, ok := c.state[name]; ok {
		return &st.stats
	}
	return &beanCounters{} // unknown bean: harmless sink
}

// trackBuild records the start of a build and returns the function that
// records its end. isGo beans are tracked by trackDetached instead.
func (c *Container) trackBuild(name string) func(err error) {
	bc := c.counters(name)
	bc.builds.Add(1)
	if bc.status.Load() != stBuilt { // a prototype keeps showing its last state
		bc.status.Store(stBuilding)
	}
	n := c.stats.building.Add(1)
	for {
		p := c.stats.peak.Load()
		if n <= p || c.stats.peak.CompareAndSwap(p, n) {
			break
		}
	}
	start := time.Now()
	return func(err error) {
		c.stats.building.Add(-1)
		d := time.Since(start).Nanoseconds()
		bc.buildNanos.Add(d)
		bc.lastNanos.Store(d)
		if err != nil {
			bc.failures.Add(1)
			bc.lastErr.Store(err.Error())
			if errors.Is(err, ErrBeanTimeout) {
				bc.timeouts.Add(1)
			}
			bc.status.Store(stFailed)
			return
		}
		bc.builtAt.Store(time.Now().UnixNano())
		bc.status.Store(stBuilt)
	}
}

// markFailed records a failure that happened without a build (a dependency
// failed before the bean could start).
func (c *Container) markFailed(name string, err error) {
	bc := c.counters(name)
	bc.failures.Add(1)
	bc.lastErr.Store(err.Error())
	bc.status.Store(stFailed)
}

// trackDetached records the life of a `go` bean and returns its end hook.
func (c *Container) trackDetached(name string) func(err error) {
	bc := c.counters(name)
	bc.builds.Add(1)
	bc.status.Store(stRunning)
	bc.builtAt.Store(time.Now().UnixNano())
	return func(err error) {
		if err != nil {
			bc.failures.Add(1)
			bc.lastErr.Store(err.Error())
			bc.status.Store(stFailed)
			return
		}
		bc.status.Store(stStopped)
	}
}

// ---- snapshot ----------------------------------------------------------------

// BeanStats is the statistics of one bean.
type BeanStats struct {
	Name        string   `json:"name"`
	Scope       string   `json:"scope"` // singleton | prototype
	Lazy        bool     `json:"lazy"`
	Detached    bool     `json:"detached"` // `go` bean
	Status      string   `json:"status"`
	Wave        int      `json:"wave"` // 1-based boot wave; 0 = deferred (built on demand)
	Needs       []string `json:"needs"`
	Dependents  []string `json:"dependents"`
	Builds      int64    `json:"builds"`
	Live        int      `json:"live"` // prototype instances not yet released
	Lookups     int64    `json:"lookups"`
	Failures    int64    `json:"failures"`
	Timeouts    int64    `json:"timeouts"`
	TimeoutMs   int64    `json:"timeout_ms"` // effective build timeout; 0 = none
	BuildMs     float64  `json:"build_ms"`   // total time in builds
	LastBuildMs float64  `json:"last_build_ms"`
	BuiltAt     string   `json:"built_at,omitempty"` // RFC3339
	UptimeMs    int64    `json:"uptime_ms"`          // since built_at, singletons and `go` beans
	HasDestroy  bool     `json:"has_destroy"`
	Destroys    int64    `json:"destroys"`
	DestroyErrs int64    `json:"destroy_errors"`
	DestroyMs   float64  `json:"destroy_ms"`
	LastError   string   `json:"last_error,omitempty"`
}

// ContainerStats is the statistics of a whole container.
type ContainerStats struct {
	Name           string    `json:"name"`
	State          string    `json:"state"` // booting | running | closed
	Beans          int       `json:"beans"`
	Singletons     int       `json:"singletons"`
	Prototypes     int       `json:"prototypes"`
	Detached       int       `json:"detached"`
	Built          int       `json:"built"`
	Pending        int       `json:"pending"`
	Failed         int       `json:"failed"`
	LivePrototypes int       `json:"live_prototypes"`
	Waves          int       `json:"waves"`
	BootLimit      int       `json:"boot_limit"`
	PeakConcurrent int64     `json:"peak_concurrent_builds"`
	Building       int64     `json:"building"`
	Abandoned      int64     `json:"abandoned_builds"`       // timed out and still running
	AbandonedTotal int64     `json:"abandoned_builds_total"` // timed out ever
	BootMs         float64   `json:"boot_ms"`
	WaveMs         []float64 `json:"wave_ms"`
	BuildMs        float64   `json:"build_ms"` // sum of bean build time (> boot_ms when waves parallelise)
	Lookups        int64     `json:"lookups"`
	Failures       int64     `json:"failures"`
	Timeouts       int64     `json:"timeouts"`
	UptimeMs       int64     `json:"uptime_ms"`
}

func ms(ns int64) float64 { return float64(ns) / 1e6 }

// Stats returns a snapshot of the container's statistics.
func (c *Container) Stats() ContainerStats {
	beans := c.BeanStats()
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()

	s := ContainerStats{
		Name:           c.name,
		Beans:          len(beans),
		Waves:          len(c.plan.Waves),
		BootLimit:      c.opts.Limit,
		PeakConcurrent: c.stats.peak.Load(),
		Building:       c.stats.building.Load(),
		Abandoned:      c.stats.abandonedN.Load(),
		AbandonedTotal: c.stats.abandonedT.Load(),
		BootMs:         ms(c.stats.bootNanos.Load()),
		WaveMs:         make([]float64, len(c.stats.waveNanos)),
	}
	for i := range c.stats.waveNanos {
		s.WaveMs[i] = ms(c.stats.waveNanos[i].Load())
	}
	if t := c.stats.bootStart.Load(); t > 0 && !closed {
		s.UptimeMs = (time.Now().UnixNano() - t) / 1e6
	}
	switch {
	case closed:
		s.State = "closed"
	case c.stats.bootStart.Load() > 0 && c.stats.bootNanos.Load() == 0:
		s.State = "booting"
	default:
		s.State = "running"
	}
	for _, b := range beans {
		switch {
		case b.Detached:
			s.Detached++
		case b.Scope == "prototype":
			s.Prototypes++
		default:
			s.Singletons++
		}
		switch b.Status {
		case BeanBuilt, BeanRunning:
			s.Built++
		case BeanFailed:
			s.Failed++
		case BeanPending:
			s.Pending++
		}
		s.LivePrototypes += b.Live
		s.Lookups += b.Lookups
		s.Failures += b.Failures
		s.Timeouts += b.Timeouts
		s.BuildMs += b.BuildMs
	}
	return s
}

// BeanStats returns the statistics of every bean, sorted by name.
func (c *Container) BeanStats() []BeanStats {
	wave := map[string]int{}
	for i, w := range c.plan.Waves {
		for _, n := range w {
			wave[n] = i + 1
		}
	}
	dependents := map[string][]string{}
	for name, node := range c.graph.Nodes {
		if node.Bean == nil {
			continue
		}
		for _, d := range node.Bean.Deps() {
			dependents[d] = append(dependents[d], name)
		}
	}
	live := map[string]int{}
	c.mu.RLock()
	for _, p := range c.protos {
		live[p.name]++
	}
	c.mu.RUnlock()

	now := time.Now().UnixNano()
	out := make([]BeanStats, 0, len(c.state))
	for name, node := range c.graph.Nodes {
		if node.Bean == nil {
			continue
		}
		bc := c.counters(name)
		b := BeanStats{
			Name:        name,
			Scope:       node.Bean.Scope,
			Lazy:        node.Bean.Lazy,
			Detached:    node.Bean.Go,
			Wave:        wave[name],
			Needs:       append([]string{}, node.Bean.Deps()...),
			Dependents:  append([]string{}, dependents[name]...),
			Builds:      bc.builds.Load(),
			Live:        live[name],
			Lookups:     bc.lookups.Load(),
			Failures:    bc.failures.Load(),
			Timeouts:    bc.timeouts.Load(),
			TimeoutMs:   c.timeoutFor(node).Milliseconds(),
			BuildMs:     ms(bc.buildNanos.Load()),
			LastBuildMs: ms(bc.lastNanos.Load()),
			HasDestroy:  node.Bean.Destroy != nil,
			Destroys:    bc.destroys.Load(),
			DestroyErrs: bc.destroyErrs.Load(),
			DestroyMs:   ms(bc.destroyNs.Load()),
		}
		sort.Strings(b.Dependents)
		switch bc.status.Load() {
		case stBuilding:
			b.Status = BeanBuilding
		case stBuilt:
			b.Status = BeanBuilt
		case stFailed:
			b.Status = BeanFailed
		case stRunning:
			b.Status = BeanRunning
		case stStopped:
			b.Status = BeanStopped
		default:
			b.Status = BeanPending
		}
		if b.Scope == "prototype" && b.Status == BeanBuilt {
			b.Status = BeanPrototype
		}
		if t := bc.builtAt.Load(); t > 0 {
			b.BuiltAt = time.Unix(0, t).Format(time.RFC3339)
			if b.Status == BeanBuilt || b.Status == BeanRunning {
				b.UptimeMs = (now - t) / 1e6
			}
		}
		if e, ok := bc.lastErr.Load().(string); ok {
			b.LastError = e
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// BeanStat returns the statistics of one bean.
func (c *Container) BeanStat(name string) (BeanStats, bool) {
	for _, b := range c.BeanStats() {
		if b.Name == name {
			return b, true
		}
	}
	return BeanStats{}, false
}

// ListContainers returns the names of the live containers, sorted.
func ListContainers() []string {
	containersMu.RLock()
	defer containersMu.RUnlock()
	out := make([]string, 0, len(containers))
	for n := range containers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
