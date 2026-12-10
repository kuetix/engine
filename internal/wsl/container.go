package wsl

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Bean scopes.
const (
	ScopeSingleton = "singleton"
	ScopePrototype = "prototype"
)

// ContainerType is the workflow type keyword that declares a container.
const ContainerType = "container"

// BeanSpec is the container-specific part of a `bean` state.
type BeanSpec struct {
	Scope string // singleton (default) | prototype
	Lazy  bool   // singleton built on first Get instead of at boot
	Go    bool   // detached: started in its own goroutine, never joined
	// Needs are explicit `needs A, B` dependencies (ordering without data flow).
	Needs []string
	// Refs are the beans referenced as $bean.X in the action arguments and
	// let bindings. Together with Needs they form the dependency edges.
	Refs []string
	// Destroy is the optional teardown hook, run in reverse boot order.
	Destroy *Action
	// Timeout bounds one build of this bean (0 = the container's bean_timeout).
	Timeout time.Duration
}

// Deps returns Needs and Refs merged, de-duplicated and sorted.
func (b *BeanSpec) Deps() []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range append(append([]string{}, b.Needs...), b.Refs...) {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

var beanRefRe = regexp.MustCompile(`\$bean\.([A-Za-z_][A-Za-z0-9_]*)`)

// ExtractBeanRefs returns the distinct bean names referenced as $bean.X in the
// given raw expression texts, sorted.
func ExtractBeanRefs(raws ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range raws {
		for _, m := range beanRefRe.FindAllStringSubmatch(raw, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	sort.Strings(out)
	return out
}

// BeanNode is the planner's view of one bean.
type BeanNode struct {
	Name  string
	Scope string
	Lazy  bool
	Go    bool
	Deps  []string
}

// BeanPlan is the boot plan of a container.
type BeanPlan struct {
	// Waves are the boot waves: every bean in a wave depends only on beans of
	// earlier waves, so a wave can boot concurrently.
	Waves [][]string
	// Deferred are beans that are not booted: lazy singletons nothing needs,
	// and prototypes. They are built on demand.
	Deferred []string
}

// Order returns the boot order flattened wave by wave.
func (p *BeanPlan) Order() []string {
	var out []string
	for _, w := range p.Waves {
		out = append(out, w...)
	}
	return out
}

// Describe renders the plan as human-readable lines: one per wave, the beans
// built on demand, and the shutdown order (reverse of boot).
func (p *BeanPlan) Describe(nodes []BeanNode) []string {
	byName := make(map[string]BeanNode, len(nodes))
	for _, n := range nodes {
		byName[n.Name] = n
	}
	var lines []string
	for i, w := range p.Waves {
		parts := make([]string, len(w))
		for j, name := range w {
			parts[j] = name
			if byName[name].Go {
				parts[j] = "go " + name + " (detached)"
			}
		}
		lines = append(lines, fmt.Sprintf("wave %d: %s", i+1, strings.Join(parts, " || ")))
	}
	if len(p.Deferred) > 0 {
		lines = append(lines, "on demand: "+strings.Join(p.Deferred, ", "))
	}
	order := p.Order()
	if len(order) > 0 {
		rev := make([]string, len(order))
		for i, n := range order {
			rev[len(order)-1-i] = n
		}
		lines = append(lines, "shutdown: "+strings.Join(rev, " -> "))
	}
	return lines
}

// PlanBeans validates the bean graph and computes its boot waves.
//
// Rules (each is a validation error):
//   - dependencies must name existing beans, and not the bean itself;
//   - no cycles;
//   - a singleton cannot depend on a prototype (it would capture one instance);
//   - nothing can depend on a `go` bean (it is detached and has no readiness
//     signal: depend on its synchronous half instead);
//   - a `go` bean must be a non-lazy singleton.
//
// A lazy singleton that a booted bean depends on is booted eagerly.
func PlanBeans(beans []BeanNode) (*BeanPlan, error) {
	byName := make(map[string]BeanNode, len(beans))
	for _, b := range beans {
		if _, dup := byName[b.Name]; dup {
			return nil, &SemanticError{Msg: fmt.Sprintf("duplicate bean '%s'", b.Name)}
		}
		byName[b.Name] = b
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, n := range names {
		b := byName[n]
		if b.Go && b.Scope == ScopePrototype {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s': a 'go' bean must be a singleton", n)}
		}
		if b.Go && b.Lazy {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s': a 'go' bean cannot be lazy", n)}
		}
		if b.Lazy && b.Scope == ScopePrototype {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s': 'lazy' is redundant on a prototype (prototypes are always built on demand)", n)}
		}
		for _, d := range b.Deps {
			if d == n {
				return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' depends on itself", n)}
			}
			dep, ok := byName[d]
			if !ok {
				return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' references unknown bean '%s'", n, d)}
			}
			if dep.Go {
				return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' depends on 'go' bean '%s': a detached bean has no readiness signal, depend on its synchronous half instead", n, d)}
			}
			if b.Scope != ScopePrototype && dep.Scope == ScopePrototype {
				return nil, &SemanticError{Msg: fmt.Sprintf("singleton bean '%s' depends on prototype bean '%s': it would capture a single instance", n, d)}
			}
		}
	}

	// cycle detection (DFS, reports the cycle path)
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var visit func(n string) error
	visit = func(n string) error {
		color[n] = grey
		stack = append(stack, n)
		for _, d := range byName[n].Deps {
			switch color[d] {
			case grey:
				i := len(stack) - 1
				for stack[i] != d {
					i--
				}
				cyc := append(append([]string{}, stack[i:]...), d)
				return &SemanticError{Msg: fmt.Sprintf("bean dependency cycle: %s", strings.Join(cyc, " -> "))}
			case white:
				if err := visit(d); err != nil {
					return err
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return nil
	}
	for _, n := range names {
		if color[n] == white {
			if err := visit(n); err != nil {
				return nil, err
			}
		}
	}

	// boot set: non-lazy singletons plus everything they transitively need
	boot := map[string]bool{}
	var mark func(n string)
	mark = func(n string) {
		if boot[n] {
			return
		}
		boot[n] = true
		for _, d := range byName[n].Deps {
			mark(d)
		}
	}
	for _, n := range names {
		b := byName[n]
		if b.Scope != ScopePrototype && !b.Lazy {
			mark(n)
		}
	}

	// layer by longest path
	depth := map[string]int{}
	var depthOf func(n string) int
	depthOf = func(n string) int {
		if d, ok := depth[n]; ok {
			return d
		}
		d := 0
		for _, dep := range byName[n].Deps {
			if x := depthOf(dep) + 1; x > d {
				d = x
			}
		}
		depth[n] = d
		return d
	}
	plan := &BeanPlan{}
	for _, n := range names {
		if !boot[n] {
			plan.Deferred = append(plan.Deferred, n)
			continue
		}
		d := depthOf(n)
		for len(plan.Waves) <= d {
			plan.Waves = append(plan.Waves, nil)
		}
		plan.Waves[d] = append(plan.Waves[d], n)
	}
	return plan, nil
}

// BeanNodes returns the container beans of a graph for planning.
func (g *Graph) BeanNodes() []BeanNode {
	var out []BeanNode
	for name, n := range g.Nodes {
		if n.Bean == nil {
			continue
		}
		out = append(out, BeanNode{Name: name, Scope: n.Bean.Scope, Lazy: n.Bean.Lazy, Go: n.Bean.Go, Deps: n.Bean.Deps()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Plan validates and plans the graph's beans.
func (g *Graph) Plan() (*BeanPlan, error) { return PlanBeans(g.BeanNodes()) }

// buildBeanSpec converts a parsed bean header (and the factory action already
// set on st) into a BeanSpec, with the per-bean validation that does not need
// the other beans. Shared by WSL and SWSL.
func buildBeanSpec(cb *CSTBean, st *State, wfName string) (*BeanSpec, error) {
	b := &BeanSpec{Scope: ScopeSingleton}
	scopeSet := false
	seen := map[string]bool{}
	for _, m := range cb.Mods {
		if seen[m.Lexeme] {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': duplicate modifier '%s'", st.Name, wfName, m.Lexeme)}
		}
		seen[m.Lexeme] = true
		switch m.Lexeme {
		case ScopeSingleton, ScopePrototype:
			if scopeSet {
				return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': 'singleton' and 'prototype' are mutually exclusive", st.Name, wfName)}
			}
			scopeSet = true
			b.Scope = m.Lexeme
		case "lazy":
			b.Lazy = true
		case "go":
			b.Go = true
		}
	}
	for _, n := range cb.Needs {
		b.Needs = append(b.Needs, n.Lexeme)
	}
	if cb.Timeout != nil {
		d, err := time.ParseDuration(unescapeString(cb.Timeout.Lexeme))
		if err != nil || d <= 0 {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': timeout %s is not a positive duration (e.g. \"30s\")", st.Name, wfName, cb.Timeout.Lexeme)}
		}
		if b.Go {
			return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': a 'go' bean runs for the container's lifetime and cannot have a timeout", st.Name, wfName)}
		}
		b.Timeout = d
	}
	if st.Action == nil {
		return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s' must have an action (its factory)", st.Name, wfName)}
	}
	if isSubWorkflowQName(st.Action.Name) {
		return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': the factory must be a transition (module/class.Method), not '%s'; a bean cannot run a sub-workflow", st.Name, wfName, st.Action.Name)}
	}
	if len(st.Transitions) > 0 || st.End != nil || st.IfExpr != nil || st.ForEach != nil || st.While != nil || st.Parallel || st.Wait {
		return nil, &SemanticError{Msg: fmt.Sprintf("bean '%s' in container '%s': a bean has a factory action and an optional destroy hook only (no transitions, end, if, foreach, while or parallel); compose those inside the factory workflow", st.Name, wfName)}
	}
	raws := make([]string, 0, len(st.Action.Args)+len(st.Lets))
	for _, a := range st.Action.Args {
		raws = append(raws, a.Raw)
	}
	for _, l := range st.Lets {
		raws = append(raws, l.Expr.Raw)
	}
	b.Refs = ExtractBeanRefs(raws...)
	return b, nil
}

// validateContainer plans the beans of a container workflow, so every rule of
// PlanBeans is a validation error at parse time.
func validateContainer(wf *Workflow) error {
	var nodes []BeanNode
	for _, st := range wf.States {
		nodes = append(nodes, BeanNode{Name: st.Name, Scope: st.Bean.Scope, Lazy: st.Bean.Lazy, Go: st.Bean.Go, Deps: st.Bean.Deps()})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	if _, err := PlanBeans(nodes); err != nil {
		return &SemanticError{Msg: fmt.Sprintf("container '%s': %s", wf.Name, err.Error())}
	}
	return nil
}
