package debugger

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kuetix/engine/engine/workflow"
)

const (
	maxDepth  = 12
	maxString = 4096
	maxItems  = 200
)

var secretKey = regexp.MustCompile(`(?i)passw|secret|token|api_?key|authorization|cookie|private_?key|credential|dsn`)

// Engine plumbing that lives in the workflow context but is not user data.
// "env" is left out as well: it is the whole process configuration.
var internalKeys = map[string]bool{
	"env": true, "quit": true, "Parent": true, "ast": true, "node": true,
	"workflow.Flow": true, "workflow.EngineInterface": true, "workflow.Worker": true,
}

type snapshotter struct {
	full, secrets bool
	seen          map[uintptr]bool
}

// snapshot turns an arbitrary runtime value into detached, JSON-safe data.
// full lifts the string and collection limits.
func snapshot(v interface{}, full, secrets bool) interface{} {
	sn := snapshotter{full: full, secrets: secrets, seen: map[uintptr]bool{}}
	return sn.value(reflect.ValueOf(v), 0)
}

func (sn *snapshotter) value(v reflect.Value, depth int) interface{} {
	if !v.IsValid() {
		return nil
	}
	if depth > maxDepth {
		return "<max depth>"
	}
	if v.CanInterface() {
		switch x := v.Interface().(type) {
		case time.Time:
			return x.Format(time.RFC3339Nano)
		case time.Duration:
			return x.String()
		case error:
			if v.Kind() != reflect.Pointer || !v.IsNil() {
				return sn.text(x.Error())
			}
		case json.RawMessage:
			return sn.text(string(x))
		case []byte:
			return sn.text(string(x))
		}
	}
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint()
	case reflect.Float32, reflect.Float64:
		return fmt.Sprintf("%v", v.Float())
	case reflect.String:
		return sn.text(v.String())
	case reflect.Interface:
		return sn.value(v.Elem(), depth)
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return nil
		}
		p := v.Pointer()
		if sn.seen[p] {
			return "<cycle>"
		}
		sn.seen[p] = true
		defer delete(sn.seen, p)
	}
	switch v.Kind() {
	case reflect.Pointer:
		return sn.value(v.Elem(), depth+1)
	case reflect.Map:
		out := map[string]interface{}{}
		for it := v.MapRange(); it.Next(); {
			k := fmt.Sprint(it.Key())
			switch {
			case internalKeys[k] || strings.HasPrefix(k, "_"):
			case !sn.secrets && secretKey.MatchString(k):
				out[k] = "<redacted>"
			default:
				out[k] = sn.value(it.Value(), depth+1)
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		n := v.Len()
		if !sn.full && n > maxItems {
			n = maxItems
		}
		out := make([]interface{}, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, sn.value(v.Index(i), depth+1))
		}
		if n < v.Len() {
			out = append(out, fmt.Sprintf("<%d more>", v.Len()-n))
		}
		return out
	case reflect.Struct:
		out := map[string]interface{}{}
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			if !sn.secrets && secretKey.MatchString(f.Name) {
				out[f.Name] = "<redacted>"
				continue
			}
			out[f.Name] = sn.value(v.Field(i), depth+1)
		}
		return out
	}
	return "<" + v.Type().String() + ">"
}

func (sn *snapshotter) text(s string) string {
	if !sn.full && len(s) > maxString {
		return s[:maxString] + fmt.Sprintf("<%d more bytes>", len(s)-maxString)
	}
	return s
}

// lookup walks a dotted path through snapshot data.
func lookup(v interface{}, path string) (interface{}, bool) {
	if path == "" {
		return v, true
	}
	// keys such as "workflow.Last.Success" contain dots themselves
	if m, ok := v.(map[string]interface{}); ok {
		if x, ok := m[path]; ok {
			return x, true
		}
	}
	head, rest, _ := strings.Cut(path, ".")
	switch x := v.(type) {
	case map[string]interface{}:
		if c, ok := x[head]; ok {
			return lookup(c, rest)
		}
	case []interface{}:
		if i, err := strconv.Atoi(head); err == nil && i >= 0 && i < len(x) {
			return lookup(x[i], rest)
		}
	}
	return nil, false
}

// Variables returns the workflow context of a paused thread.
func (d *Debugger) Variables(id int, path string, full bool) (out interface{}, err error) {
	found := false
	err = d.do(id, func(_ *thread, s *workflow.WorkerSessionContext) bool {
		all := snapshot(*s.WorkflowContext.Context(), full, d.opts.ShowSecrets)
		out, found = lookup(all, path)
		return false
	})
	if err == nil && !found {
		err = fmt.Errorf("no variable %q", path)
	}
	return out, err
}

// Eval evaluates a WSL expression in a paused thread.
func (d *Debugger) Eval(id int, expr string, full bool) (out interface{}, err error) {
	var evalErr error
	err = d.do(id, func(_ *thread, s *workflow.WorkerSessionContext) bool {
		v, e := workflow.EvalDebugExpr(s, expr)
		evalErr = e
		if !d.opts.ShowSecrets && secretKey.MatchString(expr) && e == nil && v != nil {
			out = "<redacted>"
		} else {
			out = snapshot(v, full, d.opts.ShowSecrets)
		}
		return false
	})
	if err == nil {
		err = evalErr
	}
	return out, err
}

// Set overwrites a variable in a paused thread.
func (d *Debugger) Set(id int, name string, value interface{}) error {
	if name == "" || internalKeys[name] {
		return fmt.Errorf("cannot set %q", name)
	}
	return d.do(id, func(_ *thread, s *workflow.WorkerSessionContext) bool {
		if values, ok := s.WorkflowContext.Value("values").(map[string]interface{}); ok {
			if _, exists := values[name]; exists {
				values[name] = value
				return false
			}
		}
		s.WorkflowContext.SetValue(name, value)
		return false
	})
}

// stepResult must run on the workflow goroutine.
func (d *Debugger) stepResult(s *workflow.WorkerSessionContext) *StepResult {
	r := &StepResult{}
	resp := s.Worker.GetWorkerResponse()
	if resp == nil {
		return r
	}
	r.StatusCode = resp.StatusCode
	r.Response = snapshot(resp.Response, false, d.opts.ShowSecrets)
	if resp.IsError() {
		r.Error = resp.GetError().Error()
	}
	return r
}
