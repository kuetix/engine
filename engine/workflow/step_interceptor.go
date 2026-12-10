package workflow

import "github.com/kuetix/engine/engine/domain"

// StepInterceptorKey is a Go-only opt-in extension. It adds no WSL syntax or
// transition ABI and does not enable replay safety for ordinary workflows.
const StepInterceptorKey = "workflow.StepInterceptor"

type StepInvocation struct {
	StepID string
	Action string
	Inputs map[string]interface{}
}

// StepInterceptor may restore a pure result without calling invoke. A wrapper
// must validate its supported graph/effect policy before enabling this hook.
type StepInterceptor interface {
	InvokeStep(StepInvocation, func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error)
}
