package wsl

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const apiBootSrc = `
module api_boot

container api {
  bean Cors singleton {
    action api/http/http.SetupCORS(options: $constants.cors)
  }
  bean Db singleton {
    action infra/db.Connect(dsn: $env.Config.db.dsn, pool: $env.Config.db.pool ?? 10) as handle
    destroy infra/db.Close(handle: $self)
  }
  bean Routes {
    action api/http/http.RegisterRoutes(db: $bean.Db, cors: $bean.Cors)
  }
  bean Listener {
    action api/http/http.Listen(port: $args.port ?? "9999")
  }
  bean Server go {
    action api/http/http.Serve(listener: $bean.Listener, routes: $bean.Routes)
  }
  bean ReqCtx prototype {
    action http/request.NewContext(db: $bean.Db)
  }
  bean Reports lazy needs Db {
    action reports/reports.Open()
  }
}
`

func TestContainer_ParseAndPlan(t *testing.T) {
	_, graphs, err := ParseAll(apiBootSrc, "api_boot")
	if err != nil {
		t.Fatalf("ParseAll: %v", err)
	}
	g := graphs["api"]
	if g == nil || g.WorkflowType != "container" {
		t.Fatalf("container graph missing: %+v", g)
	}
	if got := g.Nodes["Server"].Bean; !got.Go || got.Scope != ScopeSingleton {
		t.Errorf("Server bean = %+v, want go singleton", got)
	}
	if got := g.Nodes["Db"].Bean.Destroy; got == nil || got.Name != "Close" {
		t.Errorf("Db destroy = %+v", got)
	}
	if got := g.Nodes["Routes"].Bean.Refs; !reflect.DeepEqual(got, []string{"Cors", "Db"}) {
		t.Errorf("Routes refs = %v", got)
	}
	plan, err := g.Plan()
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := [][]string{{"Cors", "Db", "Listener"}, {"Routes"}, {"Server"}}
	if !reflect.DeepEqual(plan.Waves, want) {
		t.Errorf("waves = %v, want %v", plan.Waves, want)
	}
	if !reflect.DeepEqual(plan.Deferred, []string{"ReqCtx", "Reports"}) && !reflect.DeepEqual(plan.Deferred, []string{"Reports", "ReqCtx"}) {
		t.Errorf("deferred = %v", plan.Deferred)
	}
}

func TestContainer_LazyForcedEagerByDependent(t *testing.T) {
	plan, err := PlanBeans([]BeanNode{
		{Name: "A", Scope: ScopeSingleton, Lazy: true},
		{Name: "B", Scope: ScopeSingleton, Deps: []string{"A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"A"}, {"B"}}; !reflect.DeepEqual(plan.Waves, want) {
		t.Errorf("waves = %v, want %v", plan.Waves, want)
	}
}

func TestContainer_Validation(t *testing.T) {
	wrap := func(body string) string { return "module m\ncontainer c {\n" + body + "\n}" }
	cases := []struct{ name, src, want string }{
		{"cycle", wrap(`bean A { action x/x.A(v: $bean.B) }
bean B { action x/x.B(v: $bean.A) }`), "cycle: A -> B -> A"},
		{"unknown", wrap(`bean A { action x/x.A(v: $bean.Nope) }`), "unknown bean 'Nope'"},
		{"self", wrap(`bean A needs A { action x/x.A() }`), "depends on itself"},
		{"singleton on prototype", wrap(`bean P prototype { action x/x.P() }
bean S { action x/x.S(p: $bean.P) }`), "prototype bean 'P'"},
		{"depends on go", wrap(`bean G go { action x/x.G() }
bean S { action x/x.S(g: $bean.G) }`), "'go' bean 'G'"},
		{"go prototype", wrap(`bean G go prototype { action x/x.G() }`), "'go' bean must be a singleton"},
		{"go lazy", wrap(`bean G go lazy { action x/x.G() }`), "'go' bean cannot be lazy"},
		{"both scopes", wrap(`bean G singleton prototype { action x/x.G() }`), "mutually exclusive"},
		{"no action", wrap(`bean G { }`), "must have an action"},
		{"transition in bean", wrap(`bean G { action x/x.G() on success -> G }`), "no transitions"},
		{"bad modifier", wrap(`bean G eager { action x/x.G() }`), "unknown bean modifier 'eager'"},
		{"state in container", wrap(`state S { action x/x.S() end ok }`), "may only contain 'bean' states"},
		{"bean in workflow", "module m\nworkflow w {\n start: B\n bean B { action x/x.B() }\n}", "only allowed in a 'container'"},
		{"duplicate", wrap(`bean G { action x/x.G() }
bean G { action x/x.G() }`), "duplicate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ParseAll(tc.src, "m")
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestContainer_ContextualKeywordsStayIdentifiers(t *testing.T) {
	// `go`, `needs`, `bean` etc. must remain usable as ordinary names.
	src := `
module m
workflow w {
  start: go
  state go { action x/x.Do(bean: 1, needs: 2) end ok }
}`
	if _, _, err := ParseAll(src, "m"); err != nil {
		t.Fatalf("ParseAll: %v", err)
	}
}

const apiBootSWSL = `
module api_boot

container api

bean Cors = api/http/http.SetupCORS(options: $constants.cors)
bean Db singleton timeout "10s" = infra/db.Connect(dsn: $env.Config.db.dsn, pool: $env.Config.db.pool ?? 10) as handle destroy infra/db.Close(handle: $self)
bean Routes = api/http/http.RegisterRoutes(db: $bean.Db, cors: $bean.Cors)
bean Listener = api/http/http.Listen(port: $args.port ?? "9999")
bean Server go needs Routes = api/http/http.Serve(listener: $bean.Listener)
bean ReqCtx prototype = http/request.NewContext(db: $bean.Db)
bean Reports lazy needs Db = reports/reports.Open()
`

func TestContainerSWSL_ParsesAndPlansLikeWSL(t *testing.T) {
	_, graphs, err := ParseAllSimplified(apiBootSWSL, "api_boot.swsl")
	if err != nil {
		t.Fatalf("ParseAllSimplified: %v", err)
	}
	g := graphs["api"]
	if g == nil || g.WorkflowType != "container" {
		t.Fatalf("container graph missing: %+v", g)
	}
	db := g.Nodes["Db"].Bean
	if db.Timeout.String() != "10s" || db.Destroy == nil || db.Destroy.Name != "Close" || db.Destroy.Module != "infra/db" {
		t.Errorf("Db bean = %+v destroy=%+v", db, db.Destroy)
	}
	if got := g.Nodes["Routes"].Bean.Refs; !reflect.DeepEqual(got, []string{"Cors", "Db"}) {
		t.Errorf("Routes refs = %v", got)
	}
	plan, err := g.Plan()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"Cors", "Db", "Listener"}, {"Routes"}, {"Server"}}
	if !reflect.DeepEqual(plan.Waves, want) {
		t.Errorf("waves = %v, want %v", plan.Waves, want)
	}

	// the WSL form of the same container yields the same plan
	_, wg, err := ParseAll(apiBootSrc, "api_boot")
	if err != nil {
		t.Fatal(err)
	}
	wplan, _ := wg["api"].Plan()
	if !reflect.DeepEqual(plan.Waves, wplan.Waves) {
		t.Errorf("SWSL waves %v != WSL waves %v", plan.Waves, wplan.Waves)
	}
}

func TestContainerSWSL_UnnamedContainerAndErrors(t *testing.T) {
	ok := "module m\ncontainer\nbean A = x/x.A()\nbean B = x/x.B(a: $bean.A)\n"
	_, graphs, err := ParseAllSimplified(ok, "m.swsl")
	if err != nil {
		t.Fatalf("unnamed container: %v", err)
	}
	if graphs["main"] == nil || len(graphs["main"].Nodes) != 2 {
		t.Fatalf("graphs = %v", graphs)
	}

	hdr := "module m\ncontainer c\n"
	cases := []struct{ name, src, want string }{
		{"cycle", hdr + "bean A = x/x.A(v: $bean.B)\nbean B = x/x.B(v: $bean.A)\n", "cycle: A -> B -> A"},
		{"unknown", hdr + "bean A = x/x.A(v: $bean.Nope)\n", "unknown bean 'Nope'"},
		{"chain", hdr + "bean A = x/x.A() -> x/x.B()\n", "single call"},
		{"action in container", hdr + "x/x.Do()\n", "'bean' lines only"},
		{"go prototype", hdr + "bean G go prototype = x/x.G()\n", "must be a singleton"},
		{"bad modifier", hdr + "bean G eager = x/x.G()\n", "unknown bean modifier"},
		{"missing =", hdr + "bean G x/x.G()\n", "unknown bean modifier 'x/x.G'"},
		{"dup", hdr + "bean G = x/x.G()\nbean G = x/x.G()\n", "duplicate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ParseAllSimplified(tc.src, "m.swsl")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestContainerSWSL_BeanKeywordStillAnActionElsewhere(t *testing.T) {
	// outside a container, `bean` is an ordinary action name
	src := "module m\nbean.Do() -> .\n"
	if _, _, err := ParseAllSimplified(src, "m.swsl"); err != nil {
		t.Fatalf("bean.Do(): %v", err)
	}
}

func TestContainer_Timeout(t *testing.T) {
	wrap := func(body string) string { return "module m\ncontainer c {\n" + body + "\n}" }
	_, graphs, err := ParseAll(wrap(`bean Db timeout "45s" { action x/x.Db() }`), "m")
	if err != nil {
		t.Fatal(err)
	}
	if got := graphs["c"].Nodes["Db"].Bean.Timeout.String(); got != "45s" {
		t.Errorf("timeout = %s", got)
	}
	for name, tc := range map[string]struct{ src, want string }{
		"go":       {wrap(`bean G go timeout "5s" { action x/x.G() }`), "cannot have a timeout"},
		"bad":      {wrap(`bean G timeout "soon" { action x/x.G() }`), "not a positive duration"},
		"zero":     {wrap(`bean G timeout "0s" { action x/x.G() }`), "not a positive duration"},
		"unquoted": {wrap(`bean G timeout 5 { action x/x.G() }`), "expected a duration string"},
		"twice":    {wrap(`bean G timeout "1s" timeout "2s" { action x/x.G() }`), "duplicate 'timeout'"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ParseAll(tc.src, "m")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestContainer_FileWithWorkflowChecksBeanReads(t *testing.T) {
	const tmpl = `
module m
container app {
  bean Db { action x/x.Open() }
}
workflow main {
  start: A
  state A {
    action x/x.Use(db: $bean.%s)
    end ok
  }
}`
	if _, _, err := ParseAll(fmt.Sprintf(tmpl, "Db"), "m"); err != nil {
		t.Fatalf("valid mixed file rejected: %v", err)
	}
	_, _, err := ParseAll(fmt.Sprintf(tmpl, "Dbb"), "m")
	if err == nil || !strings.Contains(err.Error(), "reads $bean.Dbb") {
		t.Fatalf("misspelled bean read accepted or wrong error: %v", err)
	}
	// without a container in the file nothing can be checked: the beans may come
	// from a container a solution boots
	if _, _, err := ParseAll(strings.Replace(fmt.Sprintf(tmpl, "Dbb"), "container app {\n  bean Db { action x/x.Open() }\n}", "", 1), "m"); err != nil {
		t.Fatalf("workflow-only file must not be checked: %v", err)
	}
}

func TestContainer_BeanFactoryCannotBeASubWorkflow(t *testing.T) {
	for _, act := range []string{"workflow other", "feature other", "solution other", "container other"} {
		_, _, err := ParseAll("module m\ncontainer c {\n  bean A { action "+act+" }\n}", "m")
		if err == nil || !strings.Contains(err.Error(), "must be a transition") {
			t.Errorf("%q: err = %v, want 'must be a transition'", act, err)
		}
	}
}

func TestContainer_FileThatBootsAnotherContainerMayReadItsBeans(t *testing.T) {
	src := `
module m
container own { bean A { action x/x.A() } }
workflow main {
  start: Boot
  state Boot { action container infra
    on success -> Use }
  state Use { action x/x.Use(db: $bean.Db)
    end ok }
}`
	if _, _, err := ParseAll(src, "m"); err != nil {
		t.Fatalf("beans of a container booted by the workflow were rejected: %v", err)
	}
}
