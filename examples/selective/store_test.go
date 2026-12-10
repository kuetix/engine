package selective

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kuetix/engine/internal/wsl"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func openTest(t *testing.T, path string, options Options) *Store {
	t.Helper()
	s, err := Open(path, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func quantityProposal(base, n int64) Proposal {
	return Proposal{ExpectedRevision: base, Target: "quantity", NewValue: IntegerValue("integer", n), Source: Source{ID: fmt.Sprintf("quantity-%d", n), Kind: "fixture", Text: fmt.Sprintf("There were %d parts.", n)}, Reason: "correct the quantity only"}
}
func requireAnswer(t *testing.T, v View, total int64, answer string) {
	t.Helper()
	if v.Revision.Status != "succeeded" || v.Revision.Output == nil || v.Revision.Output.TotalMinor != total || v.Revision.Output.Currency != "USD" || v.Revision.Output.Answer != answer {
		t.Fatalf("unexpected current output: %+v", v)
	}
}
func requireCounts(t *testing.T, v View, q, p, total, answer int) {
	t.Helper()
	want := map[string]int{"AcquireQuantity": q, "AcquireUnitPrice": p, "CalculateTotal": total, "RenderAnswer": answer}
	if !reflect.DeepEqual(v.ExecutionCounts, want) {
		t.Fatalf("actual action calls %v want %v", v.ExecutionCounts, want)
	}
}
func TestInitialCorrectionNoOpPriceHistoryAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	initial, err := s.Initialize()
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, initial, 100000, "Total cost: $1,000.00")
	requireCounts(t, initial, 1, 1, 1, 1)
	oldResult := clone(s.data.Results)
	oldRevision := clone(initial.Revision)
	changed, err := s.Patch(quantityProposal(1, 12))
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, changed, 120000, "Total cost: $1,200.00")
	requireCounts(t, changed, 2, 1, 2, 2)
	if changed.Revision.Steps["AcquireUnitPrice"].Decision != "reuse" || changed.Revision.Steps["AcquireUnitPrice"].ResultID != initial.Revision.Steps["AcquireUnitPrice"].ResultID {
		t.Fatal("price was not restored from its actual prior result")
	}
	for id, result := range oldResult {
		if !reflect.DeepEqual(result, s.data.Results[id]) {
			t.Fatal("historical successful result mutated")
		}
	}
	if !reflect.DeepEqual(s.data.Revisions[0], oldRevision) {
		t.Fatal("historical successful revision mutated")
	}
	snapshot, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	noop, err := s.Patch(quantityProposal(2, 12))
	if err != nil {
		t.Fatal(err)
	}
	if !noop.NoOp || noop.Revision.ID != 2 {
		t.Fatal("identical correction created a revision")
	}
	requireCounts(t, noop, 2, 1, 2, 2)
	after, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if !bytes.Equal(snapshot, after) {
		t.Fatal("no-op changed persisted state")
	}
	p := Proposal{ExpectedRevision: 2, Target: "unit_price_minor", NewValue: IntegerValue("minor_units", 12500), Source: Source{ID: "price-correction", Kind: "correction", Text: "Price is $125."}, Reason: "correct price"}
	priced, err := s.Patch(p)
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, priced, 150000, "Total cost: $1,500.00")
	requireCounts(t, priced, 2, 2, 3, 3)
	if priced.Revision.Steps["AcquireQuantity"].Decision != "reuse" {
		t.Fatal("price change recalculated independent quantity")
	}
	history, err := s.History()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || history[0].Output.Answer != "Total cost: $1,000.00" || history[1].Output.Answer != "Total cost: $1,200.00" {
		t.Fatalf("wrong history: %+v", history)
	}
	s.Close()
	restored := openTest(t, dir, Options{})
	v, err := restored.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v.Revision, priced.Revision) {
		t.Fatal("revision changed after restart")
	}
	requireCounts(t, v, 2, 2, 3, 3)
	resumed, err := restored.Resume()
	if err != nil {
		t.Fatal(err)
	}
	if !resumed.NoOp {
		t.Fatal("completed revision was executed again")
	}
}
func TestInvalidAndStaleCorrectionsAreAtomic(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{})
	if _, err := s.Initialize(); err != nil {
		t.Fatal(err)
	}
	proposals := []Proposal{}
	for _, raw := range []string{"-1", "1.5", "1.0", `"12"`, "9223372036854775808", "null"} {
		p := quantityProposal(1, 12)
		p.NewValue.Value = []byte(raw)
		proposals = append(proposals, p)
	}
	p := quantityProposal(1, math.MaxInt64)
	proposals = append(proposals, p)
	p = quantityProposal(1, 12)
	p.Target = "action"
	proposals = append(proposals, p)
	p = quantityProposal(1, 12)
	p.NewValue.Type = "string"
	proposals = append(proposals, p)
	p = quantityProposal(1, 12)
	p.Target = "currency"
	p.NewValue = Value{Type: "currency", Value: []byte(`"EUR"`)}
	proposals = append(proposals, p)
	before, _ := os.ReadFile(filepath.Join(s.dir, "state.json"))
	for _, proposal := range proposals {
		if _, err := s.Patch(proposal); err == nil {
			t.Fatalf("invalid proposal accepted: %+v", proposal)
		}
		after, _ := os.ReadFile(filepath.Join(s.dir, "state.json"))
		if !bytes.Equal(before, after) {
			t.Fatal("invalid correction partially changed state")
		}
	}
	if _, err := ParseProposal([]byte(`{"expected_revision":1,"target":"quantity","new_value":{"type":"integer","value":12},"source":{"id":"x","kind":"fixture","text":"x"},"reason":"x","execute":"rm"}`)); err == nil {
		t.Fatal("unknown proposal field accepted")
	}
	if _, err := s.Patch(quantityProposal(1, 12)); err != nil {
		t.Fatal(err)
	}
	before, _ = os.ReadFile(filepath.Join(s.dir, "state.json"))
	if _, err := s.Patch(quantityProposal(1, 12)); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected optimistic conflict: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("conflict changed persisted state")
	}
}
func TestZeroQuantityAndExactLargeIntegerReuse(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{})
	s.Initialize()
	v, err := s.Patch(quantityProposal(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, v, 0, "Total cost: $0.00")
	p := Proposal{ExpectedRevision: 2, Target: "unit_price_minor", NewValue: IntegerValue("minor_units", math.MaxInt64), Source: Source{ID: "large-price", Kind: "fixture", Text: "Exact integer range test"}, Reason: "range check"}
	v, err = s.Patch(p)
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, v, 0, "Total cost: $0.00")
	v, err = s.Patch(quantityProposal(3, 1))
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, v, math.MaxInt64, "Total cost: $92,233,720,368,547,758.07")
	if v.Revision.Steps["AcquireUnitPrice"].Decision != "reuse" {
		t.Fatal("large integer price did not exercise persisted reuse")
	}

}

func TestFailureNeverPublishesOldAnswerAndCanResume(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	first, err := s.Initialize()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	failing := openTest(t, dir, Options{FailStep: "CalculateTotal"})
	failed, err := failing.Patch(quantityProposal(1, 12))
	if err == nil {
		t.Fatal("injected failure did not fail")
	}
	if failed.Revision.Status != "failed" || failed.Revision.Output != nil {
		t.Fatal("old answer presented as current after failed correction")
	}
	if failing.data.Revisions[0].Output.Answer != first.Revision.Output.Answer || failing.data.Revisions[0].Status != "succeeded" {
		t.Fatal("old historical success was changed")
	}
	ctx, err := failing.QuantityContext()
	if err != nil {
		t.Fatal(err)
	}
	if len(ctx.Diagnostics) == 0 || ctx.ResultOutputs["RenderAnswer"] != nil {
		t.Fatal("context presented stale answer as a required current output")
	}
	failing.Close()
	recovered := openTest(t, dir, Options{})
	v, err := recovered.Resume()
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, v, 120000, "Total cost: $1,200.00")
	requireCounts(t, v, 2, 1, 3, 2)
}
func TestImplementationVersionInvalidatesOnlyAffectedSubgraph(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	s.Initialize()
	first, err := s.Patch(quantityProposal(1, 12))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	upgraded := openTest(t, dir, Options{ActionVersions: map[string]string{"AcquireUnitPrice": "2"}})
	v, err := upgraded.Resume()
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, v, 120000, "Total cost: $1,200.00")
	requireCounts(t, v, 2, 2, 3, 3)
	if v.Revision.ID != 3 || v.Revision.Steps["AcquireQuantity"].ResultID != first.Revision.Steps["AcquireQuantity"].ResultID {
		t.Fatal("version upgrade invalidated unrelated quantity")
	}
	previous := upgraded.data.Results[first.Revision.Steps["AcquireUnitPrice"].ResultID]
	next := upgraded.data.Results[v.Revision.Steps["AcquireUnitPrice"].ResultID]
	if previous.ReuseKey == next.ReuseKey || next.ImplementationVersion != "2" {
		t.Fatal("implementation version missing from key")
	}
}
func TestBoundedContextAndFixtureAdapter(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{})
	s.Initialize()
	s.data.Sources["unrelated"] = Source{ID: "unrelated", Kind: "input", Text: "unrelated confidential conversation"}
	ctx, err := s.QuantityContext()
	if err != nil {
		t.Fatal(err)
	}
	if ctx.ExpectedRevision != 1 || ctx.Goal == "" || len(ctx.Sources) != 1 || len(ctx.ResultOutputs) != 4 || ctx.ResultOutputs["CalculateTotal"] == nil {
		t.Fatalf("incomplete bounded context: %+v", ctx)
	}
	raw, _ := json.Marshal(ctx)
	if strings.Contains(string(raw), "unrelated") {
		t.Fatal("entire conversation was included")
	}
	p, err := (FixtureAdapter{}).Propose(ctx, quantityProposal(1, 12).Source)
	if err != nil {
		t.Fatal(err)
	}
	if p.ExpectedRevision != 1 || p.Target != "quantity" {
		t.Fatal("bad fixture proposal")
	}
	if _, err := (FixtureAdapter{}).Propose(ctx, Source{ID: "other", Kind: "fixture", Text: "Some arbitrary request"}); err == nil {
		t.Fatal("fixture pretended to interpret arbitrary language")
	}
	if s.current().ID != 1 {
		t.Fatal("adapter modified the store")
	}
}
func TestSelectiveModeRejectsUnsupportedGraphsAndEffects(t *testing.T) {
	for name, options := range map[string]Options{
		"cycle":          {Definition: strings.Replace(definition, "on success -> AcquireUnitPrice", "on success -> AcquireQuantity", 1)},
		"dynamic":        {Definition: strings.Replace(definition, "$quantity_result.quantity", "$quantity_result[$currency]", 1)},
		"side effect":    {Pure: map[string]bool{"AcquireUnitPrice": false}},
		"unknown action": {Definition: strings.Replace(definition, "selective/cost.AcquireQuantity", "external/http.Delete", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if s, err := Open(dir, options); err == nil {
				s.Close()
				t.Fatal("unsupported selective program accepted")
			}
			if _, err := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(err) {
				t.Fatal("rejected plan created persisted state")
			}
		})
	}
}
func TestStoreSingleWriterAndCopies(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	s.Initialize()
	if other, err := Open(dir, Options{}); err == nil {
		other.Close()
		t.Fatal("two in-process writers accepted")
	}
	view, _ := s.Inspect()
	view.Revision.Inputs["quantity"] = Input{}
	fresh, _ := s.Inspect()
	if fresh.Revision.Inputs["quantity"].Type != "integer" {
		t.Fatal("view mutated live state")
	}
}

func TestConcurrentCorrectionsSerializeWithinProcess(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{})
	if _, err := s.Initialize(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, quantity := range []int64{12, 13} {
		wg.Add(1)
		go func(n int64) { defer wg.Done(); _, err := s.Patch(quantityProposal(1, n)); results <- err }(quantity)
	}
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("success=%d conflicts=%d", successes, conflicts)
	}
	v, _ := s.Inspect()
	if v.Revision.ID != 2 {
		t.Fatal("concurrent writes created extra revisions")
	}
	requireCounts(t, v, 2, 1, 2, 2)
}
func TestValidWSLLoopSyntaxIsRejectedOnlyBySelectiveMode(t *testing.T) {
	original := "action selective/cost.AcquireQuantity(quantity: $quantity) as quantity_result"
	for _, loop := range []string{
		"while[max: 3] $quantity > 0 { action selective/cost.AcquireQuantity(quantity: $quantity) as quantity_result }",
		"foreach item in $quantity { action selective/cost.AcquireQuantity(quantity: $quantity) as quantity_result }",
	} {
		source := strings.Replace(definition, original, loop, 1)
		if _, _, err := wsl.ParseAll(source, "cost"); err != nil {
			t.Fatalf("test must use valid existing WSL syntax: %v", err)
		}
		if _, err := makePlan(source, nil, nil); err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("selective loop accepted or wrong reason: %v", err)
		}
	}
}

func TestRecoveryDoesNotRewritePublishedSuccessForOrphanAttempt(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	view, err := s.Initialize()
	if err != nil {
		t.Fatal(err)
	}
	result := s.data.Results[view.Revision.Steps["AcquireQuantity"].ResultID]
	result.ID = "unreferenced-attempt"
	result.Status = "running"
	result.Output = nil
	s.data.Results[result.ID] = result
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	restored := openTest(t, dir, Options{})
	actual, err := restored.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual.Revision, view.Revision) {
		t.Fatal("recovery of unreferenced work rewrote a published successful revision")
	}
	if restored.data.Results[result.ID].Status != "failed" {
		t.Fatal("orphan running attempt was not marked interrupted")
	}
}
func TestActionPayloadSchemasAreEnforced(t *testing.T) {
	_, outputs := schemas("CalculateTotal")
	if _, err := typedArguments(map[string]interface{}{"total_minor": "120000", "currency": "USD"}, outputs); err == nil {
		t.Fatal("string money accepted by output schema")
	}
	if _, err := typedArguments(map[string]interface{}{"total_minor": int64(120000), "currency": "USD", "execute": "code"}, outputs); err == nil {
		t.Fatal("undeclared output field accepted")
	}
}

func TestStoreWriterLeaseResolvesSymlinkAliases(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	if _, err := s.Initialize(); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "store-alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(alias, Options{}); err == nil {
		other.Close()
		t.Fatal("symlink opened a second writer to the same store")
	}
}

func TestStoreIOFailureCannotExposeStaleInMemorySuccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s := openTest(t, dir, Options{})
	if _, err := s.Initialize(); err != nil {
		t.Fatal(err)
	}
	backup := dir + ".backup"
	if err := os.Rename(dir, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Patch(quantityProposal(1, 12)); err == nil {
		t.Fatal("write failure did not fail")
	}
	if _, err := s.Inspect(); err == nil {
		t.Fatal("store exposed a possibly stale in-memory answer after I/O failure")
	}
	s.Close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, dir); err != nil {
		t.Fatal(err)
	}
	restored := openTest(t, dir, Options{})
	view, err := restored.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	requireAnswer(t, view, 100000, "Total cost: $1,000.00")
	if view.Revision.ID != 1 {
		t.Fatal("failed pre-publication write partially accepted a revision")
	}
}
