package main

import (
	"encoding/json"
	"github.com/kuetix/engine/examples/selective"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildDemo(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "selective-demo")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	return binary
}
func commandJSON(t *testing.T, binary string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(binary, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v: %s", args, err, out)
	}
	if !json.Valid(out) {
		t.Fatalf("not pure JSON: %s", out)
	}
	return out
}
func decodeView(t *testing.T, raw []byte) selective.View {
	t.Helper()
	var view selective.View
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}
func TestNewProcessInitialCorrectionHistoryAndResume(t *testing.T) {
	binary := buildDemo(t)
	dir := t.TempDir()
	initial := decodeView(t, commandJSON(t, binary, "init", "--store", dir, "--json"))
	if initial.Revision.Output.Answer != "Total cost: $1,000.00" {
		t.Fatal(initial.Revision.Output)
	}
	patched := decodeView(t, commandJSON(t, binary, "patch", "--store", dir, "--expected-revision", "1", "--fixture", "quantity-12", "--json"))
	if patched.Revision.Output.Answer != "Total cost: $1,200.00" || patched.ExecutionCounts["AcquireUnitPrice"] != 1 {
		t.Fatalf("incorrect selective result: %+v", patched)
	}
	inspected := decodeView(t, commandJSON(t, binary, "inspect", "--store", dir, "--json"))
	if inspected.Revision.ID != 2 || inspected.Revision.Output.TotalMinor != 120000 {
		t.Fatal("restart lost current output")
	}
	resumed := decodeView(t, commandJSON(t, binary, "resume", "--store", dir, "--json"))
	if !resumed.NoOp || resumed.ExecutionCounts["CalculateTotal"] != 2 {
		t.Fatal("completed revision was unnecessarily executed after process restart")
	}
	var history []selective.Revision
	if err := json.Unmarshal(commandJSON(t, binary, "history", "--store", dir, "--json"), &history); err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Output.TotalMinor != 100000 || history[1].Output.TotalMinor != 120000 {
		t.Fatal("history was lost")
	}
	noop := decodeView(t, commandJSON(t, binary, "patch", "--store", dir, "--expected-revision", "2", "--json"))
	if !noop.NoOp || noop.Revision.ID != 2 {
		t.Fatal("repeat correction changed revision")
	}
	cmd := exec.Command(binary, "inspect", "--store", dir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Total cost: $1,200.00") {
		t.Fatalf("human output: %v %s", err, out)
	}
}
func TestInterruptedProcessCannotPublishRunningAttempt(t *testing.T) {
	binary := buildDemo(t)
	dir := t.TempDir()
	cmd := exec.Command(binary, "init", "--store", dir, "--json")
	cmd.Env = append(os.Environ(), "KUETIX_DEMO_CRASH_AFTER_START=CalculateTotal")
	out, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 86 {
		t.Fatalf("expected deliberate process exit 86: %v %s", err, out)
	}
	before, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var interrupted selective.Data
	if err = json.Unmarshal(before, &interrupted); err != nil {
		t.Fatal(err)
	}
	if interrupted.Revisions[0].Status != "running" || interrupted.Revisions[0].Output != nil {
		t.Fatal("interrupted revision was already published")
	}
	inspected := decodeView(t, commandJSON(t, binary, "inspect", "--store", dir, "--json"))
	if inspected.Revision.Status != "pending" || inspected.Revision.Output != nil || inspected.Revision.Steps["CalculateTotal"].Status == "succeeded" {
		t.Fatal("recovery treated running action as successful")
	}
	resumed := decodeView(t, commandJSON(t, binary, "resume", "--store", dir, "--json"))
	if resumed.Revision.Output.Answer != "Total cost: $1,000.00" || resumed.ExecutionCounts["AcquireQuantity"] != 1 || resumed.ExecutionCounts["AcquireUnitPrice"] != 1 || resumed.ExecutionCounts["CalculateTotal"] != 1 {
		t.Fatalf("incorrect pure recovery/reuse: %+v", resumed)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	var restored selective.Data
	json.Unmarshal(raw, &restored)
	failed := 0
	for _, result := range restored.Results {
		if result.Status == "running" {
			t.Fatal("running attempt survived recovery")
		}
		if result.Status == "failed" && strings.Contains(result.Error, "interrupted") {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("expected one preserved failed interrupted attempt, got %d", failed)
	}
}
func TestProposalBaseCannotBeOverwrittenByCLIFlag(t *testing.T) {
	binary := buildDemo(t)
	dir := t.TempDir()
	commandJSON(t, binary, "init", "--store", dir, "--json")
	proposal := `{"expected_revision":9,"target":"quantity","new_value":{"type":"integer","value":12},"source":{"id":"x","kind":"fixture","text":"There were 12 parts."},"reason":"correction"}`
	path := filepath.Join(t.TempDir(), "proposal.json")
	os.WriteFile(path, []byte(proposal), 0600)
	cmd := exec.Command(binary, "patch", "--store", dir, "--proposal", path, "--expected-revision", "1", "--json")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("stale proposal base was replaced: %s", out)
	}
	view := decodeView(t, commandJSON(t, binary, "inspect", "--store", dir, "--json"))
	if view.Revision.ID != 1 {
		t.Fatal("invalid proposal changed revision")
	}
}
