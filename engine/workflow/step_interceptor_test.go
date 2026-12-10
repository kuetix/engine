package workflow

import (
	"errors"
	"github.com/kuetix/engine/boot"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/internal/wsl"
	"sync/atomic"
	"testing"
)

type testInterceptor func(StepInvocation, func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error)

func (h testInterceptor) InvokeStep(call StepInvocation, invoke func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error) {
	return h(call, invoke)
}
func TestStepInterceptorRestoresWithoutActionAndNormalModeStillCalls(t *testing.T) {
	var count int64
	worker := newParallelTestWorker(t, &parallelTestTransition{calls: &count})
	flow := guardRoutingFlow()
	flow.CurrentTransition.Guards = nil
	worker.WorkflowContext.SetValue(StepInterceptorKey, testInterceptor(func(call StepInvocation, invoke func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error) {
		if call.Action != "tests/parallel/Do" || call.StepID != "Check" {
			t.Fatalf("wrong invocation: %+v", call)
		}
		return domain.FlowStepResult{Success: true, Response: "restored"}, nil
	}))
	if ok, _ := worker.ProcessState(nil, flow); !ok {
		t.Fatalf("restore failed: %v", worker.GetError())
	}
	if atomic.LoadInt64(&count) != 0 {
		t.Fatal("action invoked on cache hit")
	}
	delete(*worker.Context(), StepInterceptorKey)
	if ok, _ := worker.ProcessState(nil, flow); !ok {
		t.Fatalf("ordinary action failed: %v", worker.GetError())
	}
	if atomic.LoadInt64(&count) != 1 {
		t.Fatal("ordinary action execution changed")
	}
}
func TestStepInterceptorErrorsAreNotSuccessfulResults(t *testing.T) {
	var count int64
	worker := newParallelTestWorker(t, &parallelTestTransition{calls: &count})
	flow := guardRoutingFlow()
	flow.CurrentTransition.Guards = nil
	flow.CurrentTransition.False = "Failed#1"
	worker.WorkflowContext.SetValue(StepInterceptorKey, testInterceptor(func(StepInvocation, func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error) {
		return domain.FlowStepResult{}, errors.New("store unavailable")
	}))
	_, next := worker.ProcessState(nil, flow)
	if count != 0 || worker.GetWorkerResponse().Error == nil || next != "Failed#1" {
		t.Fatalf("interceptor error was hidden: next=%s count=%d response=%+v", next, count, worker.GetWorkerResponse())
	}
}
func TestExplicitWSLTerminalNodesDoNotDispatchMethods(t *testing.T) {
	for _, kind := range []string{"ok", "fail"} {
		t.Run(kind, func(t *testing.T) {
			worker := NewWorkflowWorker(NewWorkflowContext(nil), nil)
			flow := &domain.Flow{CurrentState: &domain.FlowState{State: "End#1", Type: domain.StateFinal}, CurrentTransition: &domain.FlowTransition{Node: &wsl.Node{Terminal: true, TerminalKind: kind}}}
			ok, _ := worker.ProcessState(nil, flow)
			if ok != (kind == "ok") {
				t.Fatalf("end %s returned success=%t", kind, ok)
			}
			if kind == "fail" && worker.GetWorkerResponse().Error == nil {
				t.Fatal("end fail did not record failure")
			}
		})
	}
}
func TestActionBearingFinalStateStillExecutes(t *testing.T) {
	var count int64
	worker := newParallelTestWorker(t, &parallelTestTransition{calls: &count})
	flow := guardRoutingFlow()
	flow.CurrentState.Type = domain.StateFinal
	flow.CurrentTransition.Type = domain.StateFinal
	flow.CurrentTransition.FinalKind = "ok"
	flow.CurrentTransition.Guards = nil
	if ok, _ := worker.ProcessState(nil, flow); !ok {
		t.Fatalf("final action failed: %v", worker.GetError())
	}
	if count != 1 {
		t.Fatal("final action was skipped")
	}
}

func TestOrdinaryZeroArgumentCallNeedsNoInterceptorContext(t *testing.T) {
	var count int64
	worker := newParallelTestWorker(t, &parallelTestTransition{calls: &count})
	results, err := CallTransitionByName("tests/parallel/Do", &WorkerSessionContext{}, worker.TransitionsResolved["tests/parallel"], boot.MetaFunctionCache)
	if err != nil || count != 1 {
		t.Fatalf("ordinary zero-argument dispatch changed: calls=%d err=%v", count, err)
	}
	result, ok := extractStepResult(results)
	if !ok || !result.Success {
		t.Fatal("ordinary result was lost")
	}
}
