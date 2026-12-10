package wsl

import (
	"os"
	"reflect"
	"testing"
)

// The design file engine/docs/extend/plan.wsl carries a worked container
// example. Parsing it here keeps the document honest.
func TestPlanFileExampleParsesAndPlans(t *testing.T) {
	src, err := os.ReadFile("../../docs/extend/plan.wsl")
	if err != nil {
		t.Fatal(err)
	}
	_, graphs, err := ParseAll(string(src), "plan")
	if err != nil {
		t.Fatalf("plan.wsl does not parse: %v", err)
	}
	plan, err := graphs["api"].Plan()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"Cors", "Db", "Listener"}, {"Routes"}, {"Server"}}
	if !reflect.DeepEqual(plan.Waves, want) {
		t.Errorf("waves = %v, want %v", plan.Waves, want)
	}
}
