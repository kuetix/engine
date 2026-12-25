package workflow

import "sync/atomic"

// DebugHook observes (and may block) workflow execution. It is a Go-only
// extension: it adds no WSL syntax and no transition ABI. The session is only
// safe to read or write from the goroutine that made the call.
type DebugHook interface {
	// Enter is called when a flow (top-level or sub-workflow) starts running;
	// the returned func is called when it stops.
	Enter(session *WorkerSessionContext) (leave func())
	// BeforeStep is called before a state executes. An error aborts the run.
	BeforeStep(session *WorkerSessionContext) error
	// AfterStep is called after a state executed. An error aborts the run.
	AfterStep(session *WorkerSessionContext, ok bool) error
}

var debugHook atomic.Pointer[DebugHook]

// SetDebugHook installs the process-wide debug hook; nil removes it.
func SetDebugHook(h DebugHook) {
	if h == nil {
		debugHook.Store(nil)
		return
	}
	debugHook.Store(&h)
}

func currentDebugHook() DebugHook {
	if h := debugHook.Load(); h != nil {
		return *h
	}
	return nil
}

// EvalDebugExpr evaluates a WSL expression against a paused session.
func EvalDebugExpr(session *WorkerSessionContext, raw string) (interface{}, error) {
	node, err := parseConditionExpr(raw)
	if err != nil {
		return nil, err
	}
	return EvalExpr(node, sessionScope{session})
}
