package selective

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	di "github.com/kuetix/container"
	"github.com/kuetix/engine/engine/defines"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/interfaces"
	"github.com/kuetix/engine/engine/workflow"
	transitions "github.com/kuetix/engine/examples/selective/modules/selective/transitions"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

var runtimeMu sync.Mutex // Existing DI/metadata registries are process-global.

func decodedOutput(raw json.RawMessage) (map[string]interface{}, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out map[string]interface{}
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	for key, value := range out {
		if number, ok := value.(json.Number); ok {
			n, err := number.Int64()
			if err != nil {
				return nil, err
			}
			out[key] = n
		}
	}
	return out, nil
}
func typedArguments(inputs map[string]interface{}, schema map[string]string) (map[string]Value, error) {
	if len(inputs) != len(schema) {
		return nil, fmt.Errorf("action value shape does not match its declared schema")
	}
	out := map[string]Value{}
	for name, kind := range schema {
		value, ok := inputs[name]
		if !ok {
			return nil, fmt.Errorf("missing action value %s", name)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		typed := Value{Type: kind, Value: raw}
		if kind == "string" {
			if _, ok := value.(string); !ok {
				return nil, fmt.Errorf("%s must be a string", name)
			}
		} else {
			if _, err := valueData(typed); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		out[name] = typed
	}
	return out, nil
}

func (s *Store) InvokeStep(call workflow.StepInvocation, invoke func() (domain.FlowStepResult, error)) (domain.FlowStepResult, error) {
	step, ok := s.plan.Steps[call.StepID]
	if !ok || step.Action.Identity != call.Action {
		return domain.FlowStepResult{}, fmt.Errorf("unapproved step/action %s/%s", call.StepID, call.Action)
	}
	revision := s.current()
	inputVersions := map[string]int64{}
	dependencies := map[string]string{}
	sourceSet := map[string]bool{}
	for _, field := range step.InputFields {
		input := revision.Inputs[field]
		inputVersions[field] = input.Version
		sourceSet[input.SourceID] = true
	}
	for _, id := range step.Dependencies {
		state := revision.Steps[id]
		result, ok := s.data.Results[state.ResultID]
		if !ok || state.Freshness != "fresh" || state.Status != "succeeded" || result.Status != "succeeded" {
			return domain.FlowStepResult{}, fmt.Errorf("dependency %s is not current and successful", id)
		}
		dependencies[id] = result.ID
		for _, source := range result.Sources {
			sourceSet[source] = true
		}
	}
	args, err := typedArguments(call.Inputs, step.Action.Inputs)
	if err != nil {
		return domain.FlowStepResult{}, err
	}
	key := hash(struct {
		WorkflowID, WorkflowVersion, StepID, Action, Version string
		Inputs                                               map[string]Value
		InputVersions                                        map[string]int64
		Dependencies                                         map[string]string
		OutputSchema                                         int
	}{s.data.WorkflowID, s.data.WorkflowVersion, step.ID, step.Action.Identity, step.Action.Version, args, inputVersions, dependencies, step.Action.OutputSchemaVersion})
	ids := make([]string, 0, len(s.data.Results))
	for id := range s.data.Results {
		ids = append(ids, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	for _, id := range ids {
		result := s.data.Results[id]
		if result.ReuseKey == key && result.Status == "succeeded" {
			output, err := decodedOutput(result.Output)
			if err != nil {
				return domain.FlowStepResult{}, err
			}
			if _, err := typedArguments(output, step.Action.Outputs); err != nil {
				return domain.FlowStepResult{}, err
			}
			revision.Steps[step.ID] = StepState{Status: "succeeded", Freshness: "fresh", ResultID: result.ID, Decision: "reuse", Reason: "canonical inputs, individual input revisions, action version, and dependency result versions match"}
			if err := s.save(); err != nil {
				return domain.FlowStepResult{}, err
			}
			return domain.FlowStepResult{Success: true, Response: output}, nil
		}
	}
	previous := revision.Steps[step.ID]
	reason := previous.Reason
	if previous.Decision == "reuse_candidate" {
		reason = "no successful result matches the current reuse key"
	}
	sources := make([]string, 0, len(sourceSet))
	for id := range sourceSet {
		sources = append(sources, id)
	}
	sort.Strings(sources)
	s.data.NextResult++
	id := fmt.Sprintf("%020d", s.data.NextResult)
	result := Result{ID: id, StepID: step.ID, WorkflowID: s.data.WorkflowID, WorkflowVersion: s.data.WorkflowVersion, Action: step.Action.Identity, ImplementationVersion: step.Action.Version, Inputs: args, InputVersions: inputVersions, Dependencies: dependencies, Status: "running", OutputSchemaVersion: step.Action.OutputSchemaVersion, Sources: sources, Revision: revision.ID, ReuseKey: key, Reason: reason}
	s.data.Results[id] = result
	revision.Steps[step.ID] = StepState{Status: "running", Freshness: "stale", ResultID: id, Decision: "execute", Reason: reason}
	if err := s.save(); err != nil {
		return domain.FlowStepResult{}, err
	}
	if s.options.AfterStart != nil {
		s.options.AfterStart(step.ID)
	}
	response, err := invoke()
	if err == nil {
		err = response.Error
	}
	if err == nil && !response.Success {
		err = fmt.Errorf("action reported unsuccessful execution")
	}
	var encodedOutput json.RawMessage
	if err == nil {
		encodedOutput, err = json.Marshal(response.Response)
		if err == nil {
			var output map[string]interface{}
			output, err = decodedOutput(encodedOutput)
			if err == nil {
				_, err = typedArguments(output, step.Action.Outputs)
			}
		}
	}
	if err != nil {
		result.Status = "failed"
		result.Error = err.Error()
		revision.Steps[step.ID] = StepState{Status: "failed", Freshness: "stale", ResultID: id, Decision: "execute", Reason: result.Error}
		response.Success = false
		response.Error = err
	} else {
		result.Status = "succeeded"
		result.Output = encodedOutput
		revision.Steps[step.ID] = StepState{Status: "succeeded", Freshness: "fresh", ResultID: id, Decision: "execute", Reason: reason}
	}
	s.data.Results[id] = result
	if saveErr := s.save(); saveErr != nil {
		return domain.FlowStepResult{}, saveErr
	}
	return response, nil
}
func (s *Store) execute() error {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	revision := s.current()
	revision.Status = "running"
	revision.Output = nil
	revision.Error = ""
	if err := s.save(); err != nil {
		return err
	}
	impl := &transitions.CostTransitions{Observe: func(step string) error {
		s.data.ExecutionCounts[step]++
		if err := s.save(); err != nil {
			return err
		}
		if step == s.options.FailStep {
			return fmt.Errorf("injected action failure in %s", step)
		}
		return nil
	}}
	di.ToResolve(defines.TransitionPrefix+"selective/cost", func() interface{} {
		return workflow.ServiceTransitionMapping{ServiceName: "selective", Name: "cost", Impl: impl}
	})
	path := filepath.Join(s.dir, "definition.wsl")
	if err := os.WriteFile(path, []byte(s.data.Definition), 0600); err != nil {
		return s.fail(err)
	}
	engine := &workflow.Engine{Name: "selective-demo", WorkflowName: "cost", AppContext: context.Background()}
	engine.Engine = engine
	schemas, err := engine.WSLLoadToSchema("cost", path, false)
	if err != nil {
		return s.fail(err)
	}
	schema, ok := schemas["cost"].(map[string]interface{})
	if !ok {
		return s.fail(fmt.Errorf("cost workflow schema missing"))
	}
	flow := &domain.Flow{Name: "cost", ConfigName: "cost", Properties: &domain.FlowOptions{}}
	if err := flow.FromMap(schema); err != nil {
		return s.fail(err)
	}
	if err := engine.CorrectFlow(flow); err != nil {
		return s.fail(err)
	}
	ctx := map[string]interface{}{workflow.StepInterceptorKey: s}
	for name, input := range revision.Inputs {
		value, err := valueData(input.Value)
		if err != nil {
			return s.fail(err)
		}
		ctx[name] = value
	}
	worker := workflow.NewWorkflowWorker(workflow.NewWorkflowContext(&ctx), map[string]interfaces.ServiceTransitions{})
	engine.Flow = flow
	engine.Worker = worker
	if !engine.Start() || !engine.Run() {
		return s.fail(fmt.Errorf("WSL execution failed: %v", worker.GetWorkerResponse().GetError()))
	}
	for _, id := range s.plan.Order {
		state := revision.Steps[id]
		if state.Status != "succeeded" || state.Freshness != "fresh" {
			return s.fail(fmt.Errorf("step %s did not succeed", id))
		}
	}
	total, err := decodedOutput(s.data.Results[revision.Steps["CalculateTotal"].ResultID].Output)
	if err != nil {
		return s.fail(err)
	}
	answer, err := decodedOutput(s.data.Results[revision.Steps["RenderAnswer"].ResultID].Output)
	if err != nil {
		return s.fail(err)
	}
	revision.Output = &Output{TotalMinor: total["total_minor"].(int64), Currency: total["currency"].(string), Answer: answer["answer"].(string)}
	revision.Status = "succeeded"
	return s.save()
}
func (s *Store) fail(err error) error {
	revision := s.current()
	for id, state := range revision.Steps {
		if state.Status == "running" {
			state.Status = "failed"
			state.Freshness = "stale"
			state.Reason = err.Error()
			revision.Steps[id] = state
			result := s.data.Results[state.ResultID]
			if result.Status == "running" {
				result.Status = "failed"
				result.Error = err.Error()
				s.data.Results[result.ID] = result
			}
		}
	}
	revision.Status = "failed"
	revision.Output = nil
	revision.Error = err.Error()
	if saveErr := s.save(); saveErr != nil {
		return fmt.Errorf("%v; persistence: %w", err, saveErr)
	}
	return err
}
