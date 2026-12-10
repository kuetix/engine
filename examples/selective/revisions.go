package selective

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

func IntegerValue(kind string, n int64) Value {
	return Value{Type: kind, Value: json.RawMessage(fmt.Sprintf("%d", n))}
}
func currencyValue(currency string) Value {
	raw, _ := json.Marshal(currency)
	return Value{Type: "currency", Value: raw}
}
func valueData(value Value) (any, error) {
	switch value.Type {
	case "integer", "minor_units":
		if len(bytes.TrimSpace(value.Value)) == 0 || bytes.Equal(bytes.TrimSpace(value.Value), []byte("null")) {
			return nil, fmt.Errorf("integer value cannot be null")
		}
		var n int64
		if err := json.Unmarshal(value.Value, &n); err != nil {
			return nil, fmt.Errorf("expected integer: %w", err)
		}
		if n < 0 {
			return nil, fmt.Errorf("negative values are forbidden")
		}
		return n, nil
	case "currency":
		var currency string
		if err := json.Unmarshal(value.Value, &currency); err != nil || currency != "USD" {
			return nil, fmt.Errorf("currency must be USD")
		}
		return currency, nil
	default:
		return nil, fmt.Errorf("unknown input type %q", value.Type)
	}
}
func validateInputs(inputs map[string]Input) error {
	values := map[string]any{}
	if len(inputs) != 3 {
		return fmt.Errorf("expected the three declared inputs")
	}
	for field, kind := range fields {
		input, ok := inputs[field]
		if !ok || input.Type != kind {
			return fmt.Errorf("invalid type for %s", field)
		}
		value, err := valueData(input.Value)
		if err != nil {
			return err
		}
		values[field] = value
	}
	q, p := values["quantity"].(int64), values["unit_price_minor"].(int64)
	if q > 0 && p > math.MaxInt64/q {
		return fmt.Errorf("total_minor overflows int64")
	}
	return nil
}
func (s *Store) Initialize() (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(false); err != nil {
		return View{}, err
	}
	if len(s.data.Revisions) > 0 {
		return View{}, fmt.Errorf("store is already initialized")
	}
	source := Source{ID: "initial-request", Kind: "fixture", Text: "Calculate the cost of 10 parts at $100 each."}
	inputs := map[string]Input{"quantity": {Value: IntegerValue("integer", 10), Version: 1, SourceID: source.ID}, "unit_price_minor": {Value: IntegerValue("minor_units", 10000), Version: 1, SourceID: source.ID}, "currency": {Value: currencyValue("USD"), Version: 1, SourceID: source.ID}}
	if err := validateInputs(inputs); err != nil {
		return View{}, err
	}
	s.data.Sources[source.ID] = source
	s.newRevision(inputs, nil, s.plan.invalidated("", nil))
	if err := s.save(); err != nil {
		return View{}, err
	}
	err := s.execute()
	return s.view(false), err
}
func (s *Store) newRevision(inputs map[string]Input, proposal *Proposal, invalid map[string]string) {
	steps := map[string]StepState{}
	for _, id := range s.plan.Order {
		state := StepState{Status: "pending", Freshness: "stale", Decision: "execute", Reason: "no successful result exists"}
		if len(s.data.Revisions) > 0 {
			state = s.current().Steps[id]
			state.Status = "pending"
			state.Decision = "reuse_candidate"
			state.Reason = "independent inputs and action version unchanged"
			if reason := invalid[id]; reason != "" {
				state.Freshness = "stale"
				state.Decision = "invalidate"
				state.Reason = reason
			}
		}
		steps[id] = state
	}
	id := int64(len(s.data.Revisions) + 1)
	s.data.Revisions = append(s.data.Revisions, Revision{ID: id, Status: "pending", Inputs: clone(inputs), Steps: steps, Proposal: clone(proposal)})
	s.data.CurrentRevision = id
}
func validateSource(source Source) error {
	if strings.TrimSpace(source.ID) == "" || len(source.ID) > 128 || strings.TrimSpace(source.Text) == "" || len(source.Text) > 4096 || (source.Kind != "fixture" && source.Kind != "correction" && source.Kind != "input") {
		return fmt.Errorf("invalid correction source")
	}
	return nil
}
func ParseProposal(data []byte) (Proposal, error) {
	var p Proposal
	err := decodeStrict(data, &p)
	return p, err
}
func (s *Store) Patch(p Proposal) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(true); err != nil {
		return View{}, err
	}
	expected, ok := fields[p.Target]
	if !ok || p.NewValue.Type != expected {
		return View{}, fmt.Errorf("unknown target or wrong input type")
	}
	if err := validateSource(p.Source); err != nil {
		return View{}, err
	}
	if strings.TrimSpace(p.Reason) == "" || len(p.Reason) > 512 {
		return View{}, fmt.Errorf("correction reason is required")
	}
	if p.ExpectedRevision != s.current().ID {
		return View{}, ErrConflict
	}
	value, err := valueData(p.NewValue)
	if err != nil {
		return View{}, err
	}
	canonical, _ := json.Marshal(value)
	p.NewValue.Value = canonical
	inputs := clone(s.current().Inputs)
	old := inputs[p.Target]
	inputs[p.Target] = Input{Value: p.NewValue, Version: old.Version + 1, SourceID: p.Source.ID}
	if err := validateInputs(inputs); err != nil {
		return View{}, err
	}
	if old.Type == p.NewValue.Type && bytes.Equal(bytes.TrimSpace(old.Value.Value), canonical) {
		return s.view(true), nil
	}
	if prior, ok := s.data.Sources[p.Source.ID]; ok && prior != p.Source {
		return View{}, fmt.Errorf("source ID already refers to different immutable content")
	}
	// One atomic publication contains the new field revision and transitive invalidation.
	snapshot := clone(s.data)
	s.data.Sources[p.Source.ID] = p.Source
	s.newRevision(inputs, &p, s.plan.invalidated(p.Target, nil))
	if err := s.save(); err != nil {
		s.data = snapshot
		return View{}, err
	}
	err = s.execute()
	return s.view(false), err
}
func (s *Store) Resume() (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(true); err != nil {
		return View{}, err
	}
	changed := map[string]bool{}
	for id, step := range s.plan.Steps {
		state := s.current().Steps[id]
		result, ok := s.data.Results[state.ResultID]
		if ok && result.ImplementationVersion != step.Action.Version {
			changed[id] = true
		}
	}
	if len(changed) > 0 {
		s.newRevision(s.current().Inputs, nil, s.plan.invalidated("", changed))
		if err := s.save(); err != nil {
			return View{}, err
		}
	}
	if s.current().Status == "succeeded" {
		return s.view(true), nil
	}
	err := s.execute()
	return s.view(false), err
}
