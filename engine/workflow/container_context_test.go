package workflow

import (
	"reflect"
	"testing"
)

// Every bean run is its own workflow: it must not write into the variables of
// the workflow that booted the container, which its sibling beans also start
// from. Run with -race to check the parallel boot.
func TestContainer_BeanRunsDoNotShareTheCallersValues(t *testing.T) {
	newProbe(t)
	values := map[string]interface{}{"caller": "x"}
	c := newTestContainer(t, diamondSrc, ContainerOptions{Context: map[string]interface{}{"values": values}})
	if err := c.Boot(); err != nil {
		t.Fatal(err)
	}
	if want := (map[string]interface{}{"caller": "x"}); !reflect.DeepEqual(values, want) {
		t.Fatalf("bean runs wrote into the caller's values: %#v", values)
	}
}
