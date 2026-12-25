// Package debugger is a remote, step-level debugger for WSL workflows. Each run
// is a "thread"; each workflow (and sub-workflow) it is executing is a frame.
package debugger

import (
	"errors"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kuetix/engine/engine/workflow"
)

// Commands accepted by a paused (or, for Pause and Kill, running) thread.
const (
	Continue = "continue"
	Next     = "next" // step over sub-workflows
	StepIn   = "step"
	StepOut  = "out"
	Pause    = "pause"
	Kill     = "kill"
)

const (
	statusRunning = "running"
	statusPaused  = "paused"
)

var errKilled = errors.New("run killed by debugger")

// Breakpoint stops a thread before a state executes. Empty Workflow matches any
// workflow. State matches the state name or the action it calls.
type Breakpoint struct {
	ID        int    `json:"id"`
	File      string `json:"file,omitempty"` // source path, without extension
	Workflow  string `json:"workflow,omitempty"`
	State     string `json:"state"`
	Condition string `json:"condition,omitempty"`
}

// Frame is one workflow on a thread's call stack.
type Frame struct {
	Workflow string            `json:"workflow"`
	State    string            `json:"state,omitempty"`
	File     string            `json:"file,omitempty"` // as the engine loaded it
	Line     int               `json:"line,omitempty"`
	Action   string            `json:"action,omitempty"`
	Args     map[string]string `json:"args,omitempty"`
}

// StepResult is what the workflow holds after the most recently executed step.
type StepResult struct {
	StatusCode int         `json:"statusCode,omitempty"`
	Response   interface{} `json:"response,omitempty"`
	Error      string      `json:"error,omitempty"`
}

// Thread is the externally visible state of one run.
type Thread struct {
	ID     int         `json:"id"`
	Status string      `json:"status"`
	Stops  int         `json:"stops"` // how many times it has paused
	Reason string      `json:"reason,omitempty"`
	Error  string      `json:"error,omitempty"` // breakpoint condition failure
	Stack  []Frame     `json:"stack"`
	Last   *StepResult `json:"last,omitempty"`
}

type thread struct {
	Thread
	key      interface{}
	mode     string // the command being carried out
	depth    int    // stack depth when that command was given
	inbox    chan func(*workflow.WorkerSessionContext) (resume bool)
	killed   bool
	pauseReq bool
}

// Options configure a Debugger.
type Options struct {
	StopOnEntry  bool          // pause every new run at its first state
	BreakOnError bool          // pause after a state that failed
	ShowSecrets  bool          // do not redact values under secret-looking keys
	IdleTimeout  time.Duration // resume everything if no client is heard from; 0 = 10m
}

// Debugger implements workflow.DebugHook.
type Debugger struct {
	mu          sync.Mutex
	opts        Options
	threads     map[interface{}]*thread
	breakpoints map[int]Breakpoint
	nextThread  int
	nextBP      int
	seq         int
	changed     chan struct{}
	lastSeen    time.Time
	closed      bool
}

// New creates a debugger. Install it with workflow.SetDebugHook or Start.
func New(opts Options) *Debugger {
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 10 * time.Minute
	}
	return &Debugger{
		opts:        opts,
		threads:     map[interface{}]*thread{},
		breakpoints: map[int]Breakpoint{},
		changed:     make(chan struct{}),
		lastSeen:    time.Now(),
	}
}

// notify must be called with mu held.
func (d *Debugger) notify() {
	d.seq++
	close(d.changed)
	d.changed = make(chan struct{})
}

// Enter implements workflow.DebugHook. Sub-workflows share their caller's
// context map, which is what ties them to the same thread.
func (d *Debugger) Enter(s *workflow.WorkerSessionContext) func() {
	key := s.WorkflowContext.Context()
	d.mu.Lock()
	t := d.threads[key]
	if t == nil {
		d.nextThread++
		t = &thread{key: key, inbox: make(chan func(*workflow.WorkerSessionContext) bool)}
		t.ID, t.Status, t.mode = d.nextThread, statusRunning, Continue
		if d.opts.StopOnEntry {
			t.mode = StepIn
		}
		d.threads[key] = t
	}
	t.Stack = append(t.Stack, Frame{Workflow: s.Flow.Name, File: s.Flow.ConfigName})
	d.notify()
	d.mu.Unlock()

	return func() {
		// Stepping pauses once more when the run ends, so that the last
		// state's result can still be inspected.
		d.mu.Lock()
		last := len(t.Stack) == 1 && t.mode != Continue && !t.killed
		d.mu.Unlock()
		if last {
			d.pause(t, s, "exit", "")
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		t.Stack = t.Stack[:len(t.Stack)-1]
		if len(t.Stack) == 0 {
			delete(d.threads, key)
		}
		d.notify()
	}
}

// BeforeStep implements workflow.DebugHook.
func (d *Debugger) BeforeStep(s *workflow.WorkerSessionContext) error {
	d.mu.Lock()
	t := d.threads[s.WorkflowContext.Context()]
	if t == nil {
		d.mu.Unlock()
		return nil
	}
	frame := describe(s)
	t.Stack[len(t.Stack)-1] = frame
	depth := len(t.Stack)
	reason := ""
	switch {
	case t.pauseReq:
		reason = "pause"
	case t.mode == StepIn,
		t.mode == Next && depth <= t.depth,
		t.mode == StepOut && depth < t.depth:
		reason = "step"
	}
	var candidates []Breakpoint
	for _, bp := range d.breakpoints {
		if bp.matches(frame) {
			candidates = append(candidates, bp)
		}
	}
	d.mu.Unlock()

	condErr := ""
	for _, bp := range candidates {
		if bp.Condition != "" {
			v, err := workflow.EvalDebugExpr(s, bp.Condition)
			if err != nil {
				// stop rather than silently skip a broken condition
				condErr = "breakpoint condition: " + err.Error()
			} else if !truthy(v) {
				continue
			}
		}
		reason = "breakpoint"
		break
	}
	if reason != "" {
		d.pause(t, s, reason, condErr)
	}
	return d.killedErr(t)
}

// AfterStep implements workflow.DebugHook.
func (d *Debugger) AfterStep(s *workflow.WorkerSessionContext, ok bool) error {
	d.mu.Lock()
	t := d.threads[s.WorkflowContext.Context()]
	if t == nil {
		d.mu.Unlock()
		return nil
	}
	t.Last = d.stepResult(s)
	stop := d.opts.BreakOnError && (!ok || t.Last.Error != "")
	d.mu.Unlock()
	if stop {
		d.pause(t, s, "error", "")
	}
	return d.killedErr(t)
}

func (d *Debugger) killedErr(t *thread) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t.killed {
		return errKilled
	}
	return nil
}

// pause blocks the workflow goroutine, serving inspection requests on it (so
// they never race with execution) until one of them resumes the thread.
func (d *Debugger) pause(t *thread, s *workflow.WorkerSessionContext, reason, condErr string) {
	d.mu.Lock()
	if d.closed || t.killed {
		d.mu.Unlock()
		return
	}
	t.Status, t.Reason, t.Error, t.pauseReq = statusPaused, reason, condErr, false
	t.Stops++
	d.lastSeen = time.Now()
	d.notify()
	d.mu.Unlock()

	tick := time.NewTicker(min(time.Second, d.opts.IdleTimeout))
	defer tick.Stop()
	for {
		select {
		case fn := <-t.inbox:
			if fn(s) {
				return
			}
		case <-tick.C:
			d.mu.Lock()
			idle := time.Since(d.lastSeen) >= d.opts.IdleTimeout
			d.mu.Unlock()
			if idle {
				d.Detach()
			}
			d.mu.Lock()
			resumed := t.Status == statusRunning
			d.mu.Unlock()
			if resumed {
				return
			}
		}
	}
}

// resume must be called with mu held.
func (d *Debugger) resume(t *thread, mode string) {
	t.Status, t.Reason, t.Error = statusRunning, "", ""
	t.mode, t.depth = mode, len(t.Stack)
	d.notify()
}

// do runs fn on a paused thread's own goroutine.
func (d *Debugger) do(id int, fn func(t *thread, s *workflow.WorkerSessionContext) (resume bool)) error {
	d.mu.Lock()
	t := d.byID(id)
	paused := t != nil && t.Status == statusPaused
	d.mu.Unlock()
	if !paused {
		return errors.New("no paused thread with that id")
	}
	done := make(chan struct{})
	select {
	case t.inbox <- func(s *workflow.WorkerSessionContext) bool {
		defer close(done)
		return fn(t, s)
	}:
		<-done
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("thread did not answer; is it still paused?")
	}
}

func (d *Debugger) byID(id int) *thread {
	for _, t := range d.threads {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// Command steps, resumes, pauses or kills a thread.
func (d *Debugger) Command(id int, cmd string) error {
	switch cmd {
	case Continue, Next, StepIn, StepOut:
		return d.do(id, func(t *thread, _ *workflow.WorkerSessionContext) bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.resume(t, cmd)
			return true
		})
	case Pause, Kill:
		d.mu.Lock()
		t := d.byID(id)
		if t == nil {
			d.mu.Unlock()
			return errors.New("no such thread")
		}
		if cmd == Pause {
			t.pauseReq = t.Status == statusRunning
			d.mu.Unlock()
			return nil
		}
		t.killed = true
		paused := t.Status == statusPaused
		d.mu.Unlock()
		if paused {
			return d.do(id, func(t *thread, _ *workflow.WorkerSessionContext) bool {
				d.mu.Lock()
				defer d.mu.Unlock()
				d.resume(t, Continue)
				return true
			})
		}
		return nil
	}
	return errors.New("unknown command " + cmd)
}

// Threads returns a snapshot of all runs, and the change sequence number.
func (d *Debugger) Threads() (int, []Thread) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Thread, 0, len(d.threads))
	for _, t := range d.threads {
		c := t.Thread
		c.Stack = append([]Frame(nil), t.Stack...)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return d.seq, out
}

// Wait blocks until the state differs from seq or the timeout passes.
func (d *Debugger) Wait(seq int, timeout time.Duration) {
	d.mu.Lock()
	ch, same := d.changed, d.seq == seq
	d.mu.Unlock()
	if same {
		select {
		case <-ch:
		case <-time.After(timeout):
		}
	}
}

// AddBreakpoint registers a breakpoint and returns it with its ID.
func (d *Debugger) AddBreakpoint(bp Breakpoint) (Breakpoint, error) {
	if bp.State == "" {
		return bp, errors.New("state is required")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextBP++
	bp.ID = d.nextBP
	d.breakpoints[bp.ID] = bp
	return bp, nil
}

// RemoveBreakpoint deletes a breakpoint by ID.
func (d *Debugger) RemoveBreakpoint(id int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.breakpoints, id)
}

// Breakpoints lists the breakpoints in ID order.
func (d *Debugger) Breakpoints() []Breakpoint {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Breakpoint, 0, len(d.breakpoints))
	for _, bp := range d.breakpoints {
		out = append(out, bp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SetStopOnEntry toggles pausing new runs at their first state.
func (d *Debugger) SetStopOnEntry(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opts.StopOnEntry = on
}

// SetBreakOnError toggles pausing after a failed state.
func (d *Debugger) SetBreakOnError(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opts.BreakOnError = on
}

// Detach removes all breakpoints and lets every run continue.
func (d *Debugger) Detach() {
	d.mu.Lock()
	d.breakpoints = map[int]Breakpoint{}
	d.opts.StopOnEntry, d.opts.BreakOnError = false, false
	for _, t := range d.threads {
		t.mode, t.pauseReq = Continue, false
		if t.Status == statusPaused {
			// The pause loop notices the status change on its next tick.
			d.resume(t, Continue)
		}
	}
	d.mu.Unlock()
}

// Close detaches and stops pausing for good.
func (d *Debugger) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.Detach()
}

func (d *Debugger) touch() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastSeen = time.Now()
}

func (bp Breakpoint) matches(f Frame) bool {
	if bp.Workflow != "" && bp.Workflow != f.Workflow {
		return false
	}
	if bp.File != "" && !SameFile(bp.File, f.File) {
		return false
	}
	return bp.State == f.State || bp.State == f.Action
}

// SameFile reports whether the client's source path (without extension) is the
// workflow the engine loaded under name, which may be relative, "@module/x"
// (stored as module/workflow/x) or an absolute path on another machine.
func SameFile(clientPath, name string) bool {
	name = filepath.ToSlash(name)
	switch ext := path.Ext(name); strings.ToLower(ext) {
	case ".wsl", ".swsl", ".json":
		name = strings.TrimSuffix(name, ext)
	}
	clientPath = "/" + strings.TrimPrefix(filepath.ToSlash(clientPath), "/")
	names := []string{name}
	if rest, ok := strings.CutPrefix(name, "@"); ok {
		module, file, _ := strings.Cut(rest, "/")
		names = []string{rest, module + "/workflow/" + file}
	} else if path.IsAbs(name) {
		names = []string{path.Base(name)}
	}
	for _, n := range names {
		if strings.HasSuffix(clientPath, "/"+path.Clean(n)) {
			return true
		}
	}
	return false
}

func describe(s *workflow.WorkerSessionContext) Frame {
	f := Frame{Workflow: s.Flow.Name, File: s.Flow.ConfigName}
	tr := s.Flow.CurrentTransition
	if tr == nil {
		return f
	}
	f.State, _, _ = strings.Cut(tr.Name, "#")
	if st := s.Flow.CurrentState; st != nil {
		f.Action, _, _ = strings.Cut(st.State, "#")
	}
	if n := tr.Node; n != nil {
		f.State, f.Line = n.Name, n.Line
		if n.Action == nil {
			f.Action = "" // end states call nothing
		}
		if n.Action != nil && len(n.Action.Args) > 0 {
			f.Args = map[string]string{}
			for _, a := range n.Action.Args {
				name, value, found := strings.Cut(a.Raw, ":")
				if !found {
					name, value = a.Raw, ""
				}
				f.Args[strings.TrimSpace(name)] = strings.TrimSpace(value)
			}
		}
	}
	return f
}

func truthy(v interface{}) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []interface{}:
		return len(x) > 0
	case map[string]interface{}:
		return len(x) > 0
	}
	return true
}
