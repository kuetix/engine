package selective

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/kuetix/engine/boot"
	_ "github.com/kuetix/engine/examples/selective/modules"
	"github.com/kuetix/engine/internal/wsl"
	"regexp"
	"sort"
	"strings"
)

type action struct {
	Identity, Version   string
	Pure                bool
	Inputs, Outputs     map[string]string
	OutputSchemaVersion int
}
type step struct {
	ID, Alias                 string
	Action                    action
	InputFields, Dependencies []string
}
type plan struct {
	Steps   map[string]step
	Order   []string
	Version string
}

var reference = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*:\s*\$([A-Za-z_][A-Za-z0-9_]*)(?:\.[A-Za-z_][A-Za-z0-9_]*)*$`)
var fields = map[string]string{"quantity": "integer", "unit_price_minor": "minor_units", "currency": "currency"}
var actionNames = []string{"AcquireQuantity", "AcquireUnitPrice", "CalculateTotal", "RenderAnswer"}

func hash(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func makePlan(source string, versions map[string]string, pure map[string]bool) (*plan, error) {
	mod, graphs, err := wsl.ParseAll(source, "cost")
	if err != nil {
		return nil, err
	}
	if len(mod.Workflows) != 1 || graphs["cost"] == nil {
		return nil, fmt.Errorf("selective mode requires the single cost workflow")
	}
	g := graphs["cost"]
	p := &plan{Steps: map[string]step{}, Version: hash(source)}
	aliases := map[string]string{}
	registry := map[string]action{}
	for _, name := range actionNames {
		version := "1"
		if versions[name] != "" {
			version = versions[name]
		}
		isPure := true
		if value, ok := pure[name]; ok {
			isPure = value
		}
		inputs, outputs := schemas(name)
		registry["selective/cost/"+name] = action{Identity: "selective/cost/" + name, Version: version, Pure: isPure, Inputs: inputs, Outputs: outputs, OutputSchemaVersion: 1}
	}
	for name, n := range g.Nodes {
		if n.ForEach != nil || n.While != nil || n.Parallel || n.Wait || n.Retry != nil || n.IfExpr != nil || len(n.Lets) > 0 || n.SkipTo || n.ContinueOnFail {
			return nil, fmt.Errorf("unsupported dynamic/loop/parallel/retry state %s in selective mode", name)
		}
		if n.Terminal {
			continue
		}
		if n.Action == nil {
			return nil, fmt.Errorf("state %s has no pure action", name)
		}
		identity := strings.Trim(n.Action.Module, "/") + "/" + n.Action.Name
		a, ok := registry[identity]
		if !ok || !a.Pure {
			return nil, fmt.Errorf("action %s is not registered as pure", identity)
		}
		if name != n.Action.Name {
			return nil, fmt.Errorf("stable step ID must match registered action: %s", name)
		}
		if _, ok := boot.MetaFunctionCache["selective"]["cost"][n.Action.Name]; !ok {
			return nil, fmt.Errorf("generated action metadata missing for %s", identity)
		}
		if n.Action.As == "" {
			return nil, fmt.Errorf("step %s requires a result alias", name)
		}
		if _, collision := fields[n.Action.As]; collision {
			return nil, fmt.Errorf("result alias collides with declared input %s", n.Action.As)
		}
		if _, ok := aliases[n.Action.As]; ok {
			return nil, fmt.Errorf("duplicate alias")
		}
		aliases[n.Action.As] = name
		p.Steps[name] = step{ID: name, Alias: n.Action.As, Action: a}
	}
	if len(p.Steps) != 4 {
		return nil, fmt.Errorf("scenario requires four pure steps")
	}
	for name, s := range p.Steps {
		node := g.Nodes[name]
		inputs, deps := map[string]bool{}, map[string]bool{}
		for _, arg := range node.Action.Args {
			match := reference.FindStringSubmatch(strings.TrimSpace(arg.Raw))
			if match == nil {
				return nil, fmt.Errorf("dynamic or literal argument unsupported in selective mode: %s", arg.Raw)
			}
			if _, ok := fields[match[2]]; ok {
				inputs[match[2]] = true
			} else if dependency, ok := aliases[match[2]]; ok {
				deps[dependency] = true
			} else {
				return nil, fmt.Errorf("undeclared input/alias %s", match[2])
			}
		}
		for field := range inputs {
			s.InputFields = append(s.InputFields, field)
		}
		for dep := range deps {
			s.Dependencies = append(s.Dependencies, dep)
		}
		sort.Strings(s.InputFields)
		sort.Strings(s.Dependencies)
		p.Steps[name] = s
	}
	colors := map[string]int{}
	var visit func(string) error
	visit = func(name string) error {
		if colors[name] == 1 {
			return fmt.Errorf("cycle in selective workflow at %s", name)
		}
		if colors[name] == 2 {
			return nil
		}
		colors[name] = 1
		n := g.Nodes[name]
		if n == nil {
			return fmt.Errorf("unknown state %s", name)
		}
		for _, edge := range n.Edges {
			if edge.WhenExpr != nil || edge.Condition.Kind != wsl.CondSuccess && edge.Condition.Kind != wsl.CondError {
				return fmt.Errorf("dynamic transition unsupported")
			}
			if err := visit(edge.To); err != nil {
				return err
			}
		}
		colors[name] = 2
		return nil
	}
	for name := range g.Nodes {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	// The engine, not this list, executes states. This traversal validates availability of static data dependencies.
	current := g.Start
	seen := map[string]bool{}
	for !g.Nodes[current].Terminal {
		if seen[current] {
			return nil, fmt.Errorf("cycle")
		}
		seen[current] = true
		s, ok := p.Steps[current]
		if !ok {
			return nil, fmt.Errorf("unknown step")
		}
		for _, dep := range s.Dependencies {
			if !seen[dep] || dep == current {
				return nil, fmt.Errorf("dependency %s is not available before %s", dep, current)
			}
		}
		p.Order = append(p.Order, current)
		next := ""
		for _, edge := range g.Nodes[current].Edges {
			if edge.Condition.Kind == wsl.CondSuccess {
				if next != "" {
					return nil, fmt.Errorf("ambiguous success transition")
				}
				next = edge.To
			}
		}
		if next == "" {
			return nil, fmt.Errorf("missing success transition")
		}
		current = next
	}
	if len(p.Order) != len(p.Steps) {
		return nil, fmt.Errorf("unreachable pure steps")
	}
	return p, nil
}
func (p *plan) invalidated(input string, changedActions map[string]bool) map[string]string {
	out := map[string]string{}
	for _, id := range p.Order {
		s := p.Steps[id]
		if changedActions[id] {
			out[id] = "action implementation version changed"
		}
		for _, field := range s.InputFields {
			if field == input {
				out[id] = "input " + input + " changed"
			}
		}
		for _, dep := range s.Dependencies {
			if out[dep] != "" {
				out[id] = "dependency " + dep + " invalidated"
			}
		}
	}
	return out
}

func schemas(name string) (map[string]string, map[string]string) {
	switch name {
	case "AcquireQuantity":
		return map[string]string{"quantity": "integer"}, map[string]string{"quantity": "integer"}
	case "AcquireUnitPrice":
		return map[string]string{"unit_price_minor": "minor_units", "currency": "currency"}, map[string]string{"unit_price_minor": "minor_units", "currency": "currency"}
	case "CalculateTotal":
		return map[string]string{"quantity": "integer", "unit_price_minor": "minor_units", "currency": "currency"}, map[string]string{"total_minor": "minor_units", "currency": "currency"}
	case "RenderAnswer":
		return map[string]string{"total_minor": "minor_units", "currency": "currency"}, map[string]string{"answer": "string"}
	}
	panic("unregistered action")
}
