package debugger

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	di "github.com/kuetix/container"
	"github.com/kuetix/engine/boot"
	"github.com/kuetix/engine/engine/defines"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/interfaces"
	"github.com/kuetix/engine/engine/workflow"
)

type echo struct{ workflow.BaseServiceTransition }

func (echo) Say(value string) (r domain.FlowStepResult) {
	r.Success, r.Response = true, value
	return r
}

const child = `module child

workflow child {
    start: Inner

    state Inner {
        action tests/echo.Say(value: "inside") as inner
        on success -> Done
    }

    state Done { end ok }
}
`

const parent = `module parent

workflow parent {
    start: First

    state First {
        action tests/echo.Say(value: "one") as first
        on success -> Call
    }

    state Call {
        action workflow child
        on success -> Last
    }

    state Last {
        action tests/echo.Say(value: "two") as last
        on success -> Done
    }

    state Done { end ok }
}
`

// start runs the parent workflow under d and returns a channel that yields the
// final workflow context.
func start(t *testing.T, d *Debugger) <-chan map[string]interface{} {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	for name, src := range map[string]string{"parent.wsl": parent, "child.wsl": child} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	key := defines.TransitionPrefix + "tests/echo"
	di.ToResolve(key, func() interface{} {
		return workflow.ServiceTransitionMapping{ServiceName: "tests", Name: "echo", Impl: &echo{}}
	})
	boot.AddMetaFunctionCache(map[string]map[string]map[string]interfaces.FunctionMetadata{
		"tests": {"echo": {"Say": {ArgNames: []string{"value"}, ArgTypes: []string{"string"}}}},
	})
	workflow.SetDebugHook(d)
	done := make(chan map[string]interface{}, 1)
	t.Cleanup(func() {
		d.Close()
		workflow.SetDebugHook(nil)
		delete(di.FactoryContainer, key)
	})
	app := domain.NewApplication(domain.NewEnvironment("tests", &domain.Options{}))
	go func() {
		vars := map[string]interface{}{"password": "hunter2"}
		responses := workflow.ExecuteWorkflowRoutine(domain.WorkflowConfigItem{Name: "parent"}, app, "parent", &vars, nil)
		for _, r := range responses {
			if r.IsError() {
				vars["failed"] = r.GetError().Error()
			}
		}
		done <- vars
	}()
	return done
}

func paused(t *testing.T, d *Debugger) Thread {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		seq, threads := d.Threads()
		for _, th := range threads {
			if th.Status == statusPaused {
				return th
			}
		}
		d.Wait(seq, time.Second)
	}
	t.Fatal("no thread paused")
	return Thread{}
}

func at(t *testing.T, th Thread, depth int, state string) {
	t.Helper()
	if len(th.Stack) != depth || th.Stack[depth-1].State != state {
		t.Fatalf("stack = %+v, want depth %d at %s", th.Stack, depth, state)
	}
}

func command(t *testing.T, d *Debugger, th Thread, cmd string) {
	t.Helper()
	if err := d.Command(th.ID, cmd); err != nil {
		t.Fatal(err)
	}
}

func finish(t *testing.T, done <-chan map[string]interface{}) map[string]interface{} {
	t.Helper()
	select {
	case v := <-done:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("workflow did not finish")
		return nil
	}
}

func TestStepInOutAndInspect(t *testing.T) {
	d := New(Options{StopOnEntry: true})
	done := start(t, d)

	th := paused(t, d)
	at(t, th, 1, "First")
	command(t, d, th, StepIn)
	th = paused(t, d)
	at(t, th, 1, "Call")

	if v, err := d.Eval(th.ID, "$first", false); err != nil || v != "one" {
		t.Fatalf("eval $first = %v, %v", v, err)
	}
	if v, err := d.Variables(th.ID, "password", false); err != nil || v != "<redacted>" {
		t.Fatalf("password = %v, %v", v, err)
	}
	if _, err := d.Variables(th.ID, "env", false); err == nil {
		t.Fatal("env must not be exposed")
	}
	if err := d.Set(th.ID, "first", "changed"); err != nil {
		t.Fatal(err)
	}

	command(t, d, th, StepIn)
	th = paused(t, d)
	at(t, th, 2, "Inner")
	command(t, d, th, StepOut)
	th = paused(t, d)
	at(t, th, 1, "Last")
	command(t, d, th, Continue)

	vars := finish(t, done)
	if vars["failed"] != nil {
		t.Fatal(vars["failed"])
	}
}

func TestStepOverSkipsSubWorkflow(t *testing.T) {
	d := New(Options{StopOnEntry: true})
	done := start(t, d)
	for _, want := range []string{"First", "Call", "Last"} {
		th := paused(t, d)
		at(t, th, 1, want)
		command(t, d, th, Next)
	}
	// terminal state, then the final look at the finished run
	th := paused(t, d)
	at(t, th, 1, "Done")
	command(t, d, th, Next)
	th = paused(t, d)
	if th.Reason != "exit" {
		t.Fatalf("reason = %q, want exit", th.Reason)
	}
	command(t, d, th, Continue)
	finish(t, done)
}

func TestBreakpointInSubWorkflowAndKill(t *testing.T) {
	d := New(Options{})
	if _, err := d.AddBreakpoint(Breakpoint{State: "Inner", Condition: `$first == "one"`}); err != nil {
		t.Fatal(err)
	}
	done := start(t, d)
	th := paused(t, d)
	at(t, th, 2, "Inner")
	command(t, d, th, Kill)
	if vars := finish(t, done); vars["failed"] == nil || vars["last"] != nil {
		t.Fatalf("killed run: %v", vars)
	}
}

func TestIdleClientIsDetached(t *testing.T) {
	d := New(Options{StopOnEntry: true, IdleTimeout: 50 * time.Millisecond})
	finish(t, start(t, d))
}

func TestHandlerRequiresToken(t *testing.T) {
	h := New(Options{}).Handler("s3cret")
	for header, want := range map[string]int{"": 401, "Bearer wrong": 401, "Bearer s3cret": 200} {
		req := httptest.NewRequest(http.MethodGet, "/state", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%q: status %d, want %d", header, rec.Code, want)
		}
	}
}

func TestStartFromEnvIsReentrant(t *testing.T) {
	// a fixed free port: a second bind of it would fail
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	t.Setenv("KUETIX_DEBUG_ADDR", addr)
	t.Setenv("KUETIX_DEBUG_TOKEN", "tk")
	outer, err := StartFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	inner, err := StartFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	inner()
	if _, err := net.Listen("tcp", addr); err == nil {
		t.Fatal("inner stop closed the outer server")
	}
	outer()
}
