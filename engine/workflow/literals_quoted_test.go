package workflow

import (
	"reflect"
	"testing"

	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/internal/wsl"
)

// A quoted string is data wherever it is written; only $refs and bare names are looked up.
func TestQuotedStringsInNestedArgsStayLiteral(t *testing.T) {
	args := []wsl.Expr{{Raw: `config : { version : "v2.0" , url : "http://a.b/c" , name : "who" , list : [ "1.2.3" , who ] , ref : $who , bare : who , tmpl : "<<who>>" }`}}
	values := map[string]interface{}{"values": map[string]interface{}{"who": "Ann"}}
	flow := &domain.Flow{CurrentTransition: &domain.FlowTransition{Options: argsToOptions(args), QuotedArgs: quotedArgs(args)}}
	s := NewWorkerSessionContext(nil, flow, nil, NewWorkflowContext(&values), nil)

	got, err := s.ExprLookup("config")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{"version": "v2.0", "url": "http://a.b/c", "name": "who",
		"list": []interface{}{"1.2.3", "Ann"}, "ref": "Ann", "bare": "Ann", "tmpl": "Ann"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
	// whoever reads the options directly still sees plain strings
	if v := flow.CurrentTransition.Options["config"].(map[string]interface{})["version"]; v != "v2.0" {
		t.Fatalf("options hold %#v", v)
	}
}

// The engine merges a workflow's constants into themselves; that must change nothing.
func TestMergeConstantsDoesNotGrowArrays(t *testing.T) {
	c := map[string]interface{}{"rules": map[string]interface{}{"ids": []interface{}{"a", "b"}}, "tags": []interface{}{"x", "y"}}
	got := mergeConstants(mergeConstants(c, c), map[string]interface{}{"tags": []interface{}{"z"}, "n": 1})
	want := map[string]interface{}{"rules": map[string]interface{}{"ids": []interface{}{"a", "b"}}, "tags": []interface{}{"z"}, "n": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}
