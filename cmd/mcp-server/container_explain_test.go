package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

const containerExplainSrc = `
module api_boot

container api {
  bean Cors { action api/http/http.SetupCORS(options: $constants.cors) }
  bean Db {
    action infra/db.Connect(dsn: $env.Config.db.dsn)
    destroy infra/db.Close(handle: $self)
  }
  bean Routes { action api/http/http.RegisterRoutes(db: $bean.Db, cors: $bean.Cors) }
  bean Listener { action api/http/http.Listen(port: $args.port ?? "9999") }
  bean Server go needs Routes { action api/http/http.Serve(listener: $bean.Listener) }
  bean Req prototype { action http/request.NewContext(db: $bean.Db) }
}
`

func explainResult(t *testing.T, source, filename string) map[string]interface{} {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]interface{}{"source": source, "filename": filename}
	res, err := handleExplain(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(mcp.TextContent).Text
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("bad json %q: %v", text, err)
	}
	return out
}

func TestExplain_ContainerShowsBeansAndBootPlan(t *testing.T) {
	out := explainResult(t, containerExplainSrc, "api_boot.wsl")
	if out["ok"] != true {
		t.Fatalf("explain failed: %v", out)
	}
	wfs := out["explain"].(map[string]interface{})["workflows"].([]interface{})
	wf := wfs[0].(map[string]interface{})
	if wf["type"] != "container" {
		t.Fatalf("type = %v", wf["type"])
	}
	if got := len(wf["beans"].([]interface{})); got != 6 {
		t.Errorf("beans = %d, want 6", got)
	}
	lines := wf["plan"].(map[string]interface{})["lines"].([]interface{})
	var joined []string
	for _, l := range lines {
		joined = append(joined, l.(string))
	}
	text := strings.Join(joined, "\n")
	for _, want := range []string{
		"wave 1: Cors || Db || Listener",
		"wave 2: Routes",
		"wave 3: go Server (detached)",
		"on demand: Req",
		"shutdown: Server -> Routes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan lacks %q:\n%s", want, text)
		}
	}
}

func TestExplain_ContainerErrorsAreReported(t *testing.T) {
	bad := `
module m
container c {
  bean A { action x/x.A(v: $bean.B) }
  bean B { action x/x.B(v: $bean.A) }
}`
	out := explainResult(t, bad, "m.wsl")
	if out["ok"] != false || !strings.Contains(out["error"].(string), "cycle: A -> B -> A") {
		t.Errorf("explain of a cyclic container = %v", out)
	}
}
