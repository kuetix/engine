package debugger_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	di "github.com/kuetix/container"
	"github.com/kuetix/engine/boot"
	"github.com/kuetix/engine/engine/debugger"
	"github.com/kuetix/engine/engine/debugger/dap"
	"github.com/kuetix/engine/engine/defines"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/interfaces"
	"github.com/kuetix/engine/engine/workflow"
)

type dapEcho struct{ workflow.BaseServiceTransition }

func (dapEcho) Say(value string) (r domain.FlowStepResult) {
	r.Success, r.Response = true, value
	return r
}

type dapClient struct {
	t    *testing.T
	w    io.Writer
	msgs chan map[string]interface{}
	seq  int
}

// next returns the first message that matches, discarding the others.
func (c *dapClient) next(kind, name string) map[string]interface{} {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-c.msgs:
			if m["type"] == kind && (m["command"] == name || m["event"] == name) {
				if m["success"] == false {
					c.t.Fatalf("%s: %v", name, m["message"])
				}
				body, _ := m["body"].(map[string]interface{})
				return body
			}
		case <-timeout:
			c.t.Fatalf("no %s %s", kind, name)
		}
	}
}

func (c *dapClient) call(command string, args map[string]interface{}) map[string]interface{} {
	c.t.Helper()
	c.seq++
	data, _ := json.Marshal(map[string]interface{}{"seq": c.seq, "type": "request", "command": command, "arguments": args})
	if _, err := fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n%s", len(data), data); err != nil {
		c.t.Fatal(err)
	}
	return c.next("response", command)
}

func readDAP(r io.Reader, out chan<- map[string]interface{}) {
	br := bufio.NewReader(r)
	for {
		header, err := br.ReadString('\n')
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "Content-Length:")))
		_, _ = br.ReadString('\n')
		data := make([]byte, n)
		if _, err := io.ReadFull(br, data); err != nil {
			return
		}
		var m map[string]interface{}
		_ = json.Unmarshal(data, &m)
		out <- m
	}
}

// A SWSL chain, to check that editor lines map to generated state names.
const dapFlow = `module dapflow

tests/dapecho.Say(value: "one") as first ->
tests/dapecho.Say(value: "two") as second -> .
`

func TestDebugAdapter(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "dapflow.swsl")
	if err := os.WriteFile(file, []byte(dapFlow), 0o600); err != nil {
		t.Fatal(err)
	}
	key := defines.TransitionPrefix + "tests/dapecho"
	di.ToResolve(key, func() interface{} {
		return workflow.ServiceTransitionMapping{ServiceName: "tests", Name: "dapecho", Impl: &dapEcho{}}
	})
	t.Cleanup(func() { delete(di.FactoryContainer, key) })
	boot.AddMetaFunctionCache(map[string]map[string]map[string]interfaces.FunctionMetadata{
		"tests": {"dapecho": {"Say": {ArgNames: []string{"value"}, ArgTypes: []string{"string"}}}},
	})
	server, err := debugger.Start(debugger.Config{Addr: "127.0.0.1:0", Token: "tk"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- dap.Serve(inR, outW) }()
	c := &dapClient{t: t, w: inW, msgs: make(chan map[string]interface{}, 100)}
	go readDAP(outR, c.msgs)

	c.call("initialize", map[string]interface{}{})
	c.call("attach", map[string]interface{}{"url": server.Addr, "token": "tk", "cwd": dir})
	c.next("event", "initialized")
	set := c.call("setBreakpoints", map[string]interface{}{
		"source":      map[string]interface{}{"path": file},
		"breakpoints": []interface{}{map[string]interface{}{"line": 4}},
	})
	if bp := set["breakpoints"].([]interface{})[0].(map[string]interface{}); bp["verified"] != true || bp["line"] != 4.0 {
		t.Fatalf("breakpoint = %v", bp)
	}
	c.call("configurationDone", nil)

	done := make(chan struct{})
	app := domain.NewApplication(domain.NewEnvironment("tests", &domain.Options{}))
	go func() {
		defer close(done)
		workflow.ExecuteWorkflowRoutine(domain.WorkflowConfigItem{Name: "dapflow"}, app, "dapflow", &map[string]interface{}{}, nil)
	}()

	stopped := c.next("event", "stopped")
	if stopped["reason"] != "breakpoint" {
		t.Fatalf("stopped = %v", stopped)
	}
	thread := map[string]interface{}{"threadId": stopped["threadId"]}
	frame := c.call("stackTrace", thread)["stackFrames"].([]interface{})[0].(map[string]interface{})
	if frame["line"] != 4.0 || frame["source"].(map[string]interface{})["path"] != file {
		t.Fatalf("frame = %v", frame)
	}
	scopes := c.call("scopes", map[string]interface{}{"frameId": frame["id"]})["scopes"].([]interface{})
	ref := scopes[0].(map[string]interface{})["variablesReference"]
	vars := c.call("variables", map[string]interface{}{"variablesReference": ref})
	if !strings.Contains(fmt.Sprint(vars), "values") {
		t.Fatalf("variables = %v", vars)
	}
	eval := c.call("evaluate", map[string]interface{}{"expression": "$first", "frameId": frame["id"]})
	if eval["result"] != `"one"` {
		t.Fatalf("evaluate = %v", eval)
	}
	c.call("next", thread)
	if s := c.next("event", "stopped"); s["reason"] != "step" {
		t.Fatalf("stopped = %v", s)
	}
	c.call("continue", thread)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
	c.call("disconnect", nil)
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func TestSameFile(t *testing.T) {
	for _, c := range []struct {
		local, name string
		want        bool
	}{
		{"/w/flows/pay", "pay", true},
		{"/w/flows/pay", "flows/pay.wsl", true},
		{"/w/flows/repay", "pay", false},
		{"/w/billing/workflow/pay", "@billing/pay", true},
		{"/w/flows/pay", "/srv/app/pay.swsl", true},
	} {
		if got := debugger.SameFile(c.local, c.name); got != c.want {
			t.Errorf("SameFile(%q, %q) = %v", c.local, c.name, got)
		}
	}
}
