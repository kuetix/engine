package selective

import (
	"encoding/json"
	"fmt"
	"sort"
)

// ModelAdapter proposes changes; it has no store reference or mutation capability.
type ModelAdapter interface {
	Propose(Context, Source) (Proposal, error)
}
type FixtureAdapter struct{}

func (FixtureAdapter) Propose(ctx Context, command Source) (Proposal, error) {
	if command.Text != "There were 12 parts." {
		return Proposal{}, fmt.Errorf("fixture adapter only recognizes the agreed quantity correction")
	}
	if err := validateSource(command); err != nil {
		return Proposal{}, err
	}
	return Proposal{ExpectedRevision: ctx.ExpectedRevision, Target: "quantity", NewValue: IntegerValue("integer", 12), Source: command, Reason: "The correction changes only the number of parts."}, nil
}
func (s *Store) QuantityContext() (Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(true); err != nil {
		return Context{}, err
	}
	revision := s.current()
	ctx := Context{Goal: Goal, ExpectedRevision: revision.ID, Fields: clone(revision.Inputs), Results: clone(revision.Steps), AllowedCorrectionSchema: []byte(`{"type":"object","additionalProperties":false,"required":["expected_revision","target","new_value","source","reason"],"properties":{"expected_revision":{"type":"integer"},"target":{"const":"quantity"},"new_value":{"type":"object","additionalProperties":false,"required":["type","value"],"properties":{"type":{"const":"integer"},"value":{"type":"integer","minimum":0,"maximum":9223372036854775807}}},"source":{"type":"object","required":["id","kind","text"],"additionalProperties":false,"properties":{"id":{"type":"string"},"kind":{"enum":["fixture","input","correction"]},"text":{"type":"string"}}},"reason":{"type":"string"}}}`)}
	ctx.ResultOutputs = map[string]json.RawMessage{}
	for id, state := range revision.Steps {
		if state.Freshness == "fresh" && state.Status == "succeeded" {
			ctx.ResultOutputs[id] = append(json.RawMessage(nil), s.data.Results[state.ResultID].Output...)
		}
	}
	ids := map[string]bool{}
	for _, input := range revision.Inputs {
		ids[input.SourceID] = true
	}
	for _, state := range revision.Steps {
		if result, ok := s.data.Results[state.ResultID]; ok {
			for _, id := range result.Sources {
				ids[id] = true
			}
		}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	for _, id := range ordered {
		source, ok := s.data.Sources[id]
		if !ok {
			return Context{}, fmt.Errorf("source %s cannot be resolved", id)
		}
		ctx.Sources = append(ctx.Sources, source)
	}
	if revision.Error != "" {
		ctx.Diagnostics = []string{revision.Error}
	}
	return ctx, nil
}
