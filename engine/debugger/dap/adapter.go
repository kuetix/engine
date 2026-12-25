// Package dap serves the Debug Adapter Protocol on top of the engine's debug
// server, so editors can debug a running (possibly remote) workflow. Editor
// lines are mapped to states by parsing the local copy of the workflow.
package dap

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/kuetix/engine/engine/debugger"
	"github.com/kuetix/engine/internal/wsl"
)

type request struct {
	Seq       int             `json:"seq"`
	Command   string          `json:"command"`
	Arguments json.RawMessage `json:"arguments"`
}

type obj = map[string]interface{}

type source struct {
	Name string `json:"name,omitempty"`
	Path string `json:"path,omitempty"`
}

// variableRef is what a DAP variablesReference stands for.
type variableRef struct {
	thread   int
	value    interface{} // nil until the context is fetched
	context  bool        // the root of the workflow context
	settable bool        // its children may be assigned
}

type adapter struct {
	mu          sync.Mutex // one request or one state update at a time
	out         io.Writer
	seq         int
	api         *debugger.Client
	roots       []string
	files       []string         // local workflow files under roots
	breakpoints map[string][]int // local path -> server breakpoint ids
	refs        []variableRef
	stops       map[int]int // thread id -> Stops already reported
	lineBase    int         // 0 if the client counts lines from 0
	done        chan struct{}
}

// Serve runs one debug session until the client disconnects.
func Serve(in io.Reader, out io.Writer) error {
	a := &adapter{
		out: out, breakpoints: map[string][]int{}, stops: map[int]int{},
		lineBase: 1, done: make(chan struct{}),
	}
	defer close(a.done)
	r := bufio.NewReader(in)
	for {
		req, err := read(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// the editor went away: do not leave runs paused
				a.detach()
				return nil
			}
			return err
		}
		a.mu.Lock()
		body, after, err := a.handle(req)
		msg := obj{"type": "response", "request_seq": req.Seq, "command": req.Command, "success": err == nil}
		if err != nil {
			msg["message"] = err.Error()
			msg["body"] = obj{"error": obj{"id": 1, "format": err.Error(), "showUser": true}}
		} else if body != nil {
			msg["body"] = body
		}
		a.send(msg)
		if after != nil && err == nil {
			after()
		}
		a.mu.Unlock()
		if req.Command == "disconnect" {
			return nil
		}
	}
}

func read(r *bufio.Reader) (request, error) {
	var req request
	length := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return req, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			length, err = strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return req, err
			}
		}
	}
	if length <= 0 || length > 1<<22 {
		return req, fmt.Errorf("bad Content-Length %d", length)
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return req, err
	}
	return req, json.Unmarshal(data, &req)
}

// send must be called with mu held.
func (a *adapter) send(msg obj) {
	a.seq++
	msg["seq"] = a.seq
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(a.out, "Content-Length: %d\r\n\r\n%s", len(data), data)
}

func (a *adapter) event(name string, body obj) {
	a.send(obj{"type": "event", "event": name, "body": body})
}

// handle returns the response body and what to do after the response is sent.
func (a *adapter) handle(req request) (body interface{}, after func(), err error) {
	var arg struct {
		// attach / launch
		URL           string   `json:"url"`
		Token         string   `json:"token"`
		Cwd           string   `json:"cwd"`
		Roots         []string `json:"roots"`
		StopOnEntry   bool     `json:"stopOnEntry"`
		LinesStartAt1 *bool    `json:"linesStartAt1"`
		// requests
		ThreadID           int    `json:"threadId"`
		VariablesReference int    `json:"variablesReference"`
		Expression         string `json:"expression"`
		Name               string `json:"name"`
		Value              string `json:"value"`
		TerminateDebuggee  bool   `json:"terminateDebuggee"`
		Source             source `json:"source"`
		Breakpoints        []struct {
			Line      int    `json:"line"`
			Condition string `json:"condition"`
		} `json:"breakpoints"`
		Filters []string `json:"filters"`
	}
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &arg); err != nil {
			return nil, nil, err
		}
	}
	if a.api == nil {
		switch req.Command {
		case "initialize", "attach", "launch", "disconnect":
		default:
			return nil, nil, errors.New("not attached")
		}
	}
	thread := "/threads/" + strconv.Itoa(arg.ThreadID)
	command := func(cmd string) error {
		a.refs = nil
		return a.api.Call("POST", thread+"/"+cmd, nil, nil)
	}

	switch req.Command {
	case "initialize":
		if arg.LinesStartAt1 != nil && !*arg.LinesStartAt1 {
			a.lineBase = 0
		}
		return obj{
			"supportsConfigurationDoneRequest": true,
			"supportsConditionalBreakpoints":   true,
			"supportsEvaluateForHovers":        true,
			"supportsSetVariable":              true,
			"supportsTerminateRequest":         true,
			"exceptionBreakpointFilters":       []obj{{"filter": "error", "label": "Failed states", "default": false}},
		}, nil, nil

	// "launch" attaches too: some clients only offer launch over stdio.
	case "attach", "launch":
		if arg.URL == "" {
			arg.URL = "127.0.0.1:2345"
		}
		if arg.Token == "" {
			arg.Token = os.Getenv("KUETIX_DEBUG_TOKEN")
		}
		api := debugger.NewClient(arg.URL, arg.Token)
		if err := api.Call("GET", "/state", nil, nil); err != nil {
			return nil, nil, fmt.Errorf("cannot attach to %s: %w", arg.URL, err)
		}
		// only switch it on: the server may have been started with it
		if arg.StopOnEntry {
			if err := api.Call("POST", "/entry", obj{"stop": true}, nil); err != nil {
				return nil, nil, err
			}
		}
		a.api, a.roots = api, arg.Roots
		if arg.Cwd != "" {
			a.roots = append(a.roots, arg.Cwd)
		}
		if len(a.roots) == 0 {
			if wd, err := os.Getwd(); err == nil {
				a.roots = []string{wd}
			}
		}
		a.scan()
		return nil, func() { a.event("initialized", nil) }, nil

	case "setBreakpoints":
		var wanted []breakpointRequest
		for _, b := range arg.Breakpoints {
			wanted = append(wanted, breakpointRequest{line: b.Line, condition: b.Condition})
		}
		out, err := a.setBreakpoints(arg.Source.Path, wanted)
		return obj{"breakpoints": out}, nil, err

	case "setExceptionBreakpoints":
		return nil, nil, a.api.Call("POST", "/errors", obj{"break": slices.Contains(arg.Filters, "error")}, nil)

	case "configurationDone":
		return nil, func() { go a.watch() }, nil

	case "threads":
		var st debugger.State
		if err := a.api.Call("GET", "/state", nil, &st); err != nil {
			return nil, nil, err
		}
		threads := []obj{}
		for _, t := range st.Threads {
			threads = append(threads, obj{"id": t.ID, "name": threadName(t)})
		}
		return obj{"threads": threads}, nil, nil

	case "stackTrace":
		t, err := a.thread(arg.ThreadID)
		if err != nil {
			return nil, nil, err
		}
		frames := []obj{}
		for i := len(t.Stack) - 1; i >= 0; i-- {
			f := t.Stack[i]
			frame := obj{
				"id":     t.ID*1000 + i,
				"name":   strings.TrimSpace(f.Workflow + " / " + f.State),
				"line":   max(f.Line, 1) - 1 + a.lineBase,
				"column": a.lineBase,
			}
			if p := a.localFile(f.File); p != "" {
				frame["source"] = source{Name: filepath.Base(p), Path: p}
			}
			frames = append(frames, frame)
		}
		return obj{"stackFrames": frames, "totalFrames": len(frames)}, nil, nil

	case "scopes":
		var frameArg struct {
			FrameID int `json:"frameId"`
		}
		_ = json.Unmarshal(req.Arguments, &frameArg)
		t, err := a.thread(frameArg.FrameID / 1000)
		if err != nil {
			return nil, nil, err
		}
		step := obj{}
		if i := frameArg.FrameID % 1000; i < len(t.Stack) {
			step["action"], step["arguments"] = t.Stack[i].Action, t.Stack[i].Args
		}
		if t.Last != nil {
			step["last"] = t.Last
		}
		if t.Reason != "" {
			step["stopped"] = strings.TrimSpace(t.Reason + " " + t.Error)
		}
		return obj{"scopes": []obj{
			{"name": "Variables", "variablesReference": a.ref(variableRef{thread: t.ID, context: true, settable: true}), "expensive": false},
			{"name": "Step", "variablesReference": a.ref(variableRef{thread: t.ID, value: plain(step)}), "expensive": false},
		}}, nil, nil

	case "variables":
		vars, err := a.variables(arg.VariablesReference)
		return obj{"variables": vars}, nil, err

	case "setVariable":
		i := arg.VariablesReference - 1
		if i < 0 || i >= len(a.refs) || !a.refs[i].settable {
			return nil, nil, errors.New("only workflow variables and their values can be assigned")
		}
		var value interface{}
		if json.Unmarshal([]byte(arg.Value), &value) != nil {
			value = arg.Value // unquoted text is a string
		}
		path := "/threads/" + strconv.Itoa(a.refs[i].thread) + "/variables"
		if err := a.api.Call("POST", path, obj{"name": arg.Name, "value": value}, nil); err != nil {
			return nil, nil, err
		}
		return obj{"value": render(value)}, nil, nil

	case "evaluate":
		var frameArg struct {
			FrameID int `json:"frameId"`
		}
		_ = json.Unmarshal(req.Arguments, &frameArg)
		id := frameArg.FrameID / 1000
		var out struct {
			Value interface{} `json:"value"`
		}
		if err := a.api.Call("POST", "/threads/"+strconv.Itoa(id)+"/eval", obj{"expr": arg.Expression}, &out); err != nil {
			return nil, nil, err
		}
		ref := 0
		if hasChildren(out.Value) {
			ref = a.ref(variableRef{thread: id, value: out.Value})
		}
		return obj{"result": render(out.Value), "variablesReference": ref}, nil, nil

	case "continue":
		return obj{"allThreadsContinued": false}, nil, command(debugger.Continue)
	case "next":
		return nil, nil, command(debugger.Next)
	case "stepIn":
		return nil, nil, command(debugger.StepIn)
	case "stepOut":
		return nil, nil, command(debugger.StepOut)
	case "pause":
		return nil, nil, command(debugger.Pause)

	case "terminate":
		var st debugger.State
		if err := a.api.Call("GET", "/state", nil, &st); err != nil {
			return nil, nil, err
		}
		for _, t := range st.Threads {
			_ = a.api.Call("POST", "/threads/"+strconv.Itoa(t.ID)+"/"+debugger.Kill, nil, nil)
		}
		return nil, func() { a.event("terminated", nil) }, nil

	case "disconnect":
		a.detach()
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("unsupported request %q", req.Command)
}

func (a *adapter) detach() {
	if a.api != nil {
		_ = a.api.Call("POST", "/detach", nil, nil)
	}
}

// watch turns server state changes into stopped and thread events.
func (a *adapter) watch() {
	seq := -1
	for {
		var st debugger.State
		err := a.api.Call("GET", "/state?since="+strconv.Itoa(seq), nil, &st)
		a.mu.Lock()
		select {
		case <-a.done:
			a.mu.Unlock()
			return
		default:
		}
		if err != nil {
			a.event("output", obj{"category": "stderr", "output": "debug server lost: " + err.Error() + "\n"})
			a.event("terminated", nil)
			a.mu.Unlock()
			return
		}
		seq = st.Seq
		a.report(st)
		a.mu.Unlock()
	}
}

func (a *adapter) report(st debugger.State) {
	alive := map[int]bool{}
	for _, t := range st.Threads {
		alive[t.ID] = true
		if _, known := a.stops[t.ID]; !known {
			a.stops[t.ID] = 0
			a.event("thread", obj{"reason": "started", "threadId": t.ID})
		}
		if t.Status == "paused" && t.Stops > a.stops[t.ID] {
			a.stops[t.ID] = t.Stops
			reason := map[string]string{"breakpoint": "breakpoint", "step": "step", "pause": "pause", "error": "exception"}[t.Reason]
			if reason == "" {
				reason = "step"
			}
			body := obj{"reason": reason, "threadId": t.ID, "allThreadsStopped": false}
			if t.Reason == "exit" {
				body["description"] = "Run finished"
			}
			if t.Error != "" {
				body["text"] = t.Error
			} else if t.Reason == "error" && t.Last != nil {
				body["text"] = t.Last.Error
			}
			a.event("stopped", body)
		}
	}
	for id := range a.stops {
		if !alive[id] {
			delete(a.stops, id)
			a.event("thread", obj{"reason": "exited", "threadId": id})
		}
	}
}

func (a *adapter) thread(id int) (debugger.Thread, error) {
	var st debugger.State
	if err := a.api.Call("GET", "/state", nil, &st); err != nil {
		return debugger.Thread{}, err
	}
	for _, t := range st.Threads {
		if t.ID == id {
			return t, nil
		}
	}
	return debugger.Thread{}, errors.New("no such thread")
}

func threadName(t debugger.Thread) string {
	name := "run " + strconv.Itoa(t.ID)
	if len(t.Stack) > 0 {
		name += ": " + t.Stack[0].Workflow
	}
	return name
}

func (a *adapter) ref(v variableRef) int {
	a.refs = append(a.refs, v)
	return len(a.refs)
}

func (a *adapter) variables(ref int) ([]obj, error) {
	i := ref - 1
	if i < 0 || i >= len(a.refs) {
		return []obj{}, nil
	}
	r := a.refs[i]
	if r.context && r.value == nil {
		var out struct {
			Value interface{} `json:"value"`
		}
		path := "/threads/" + strconv.Itoa(r.thread) + "/variables"
		if err := a.api.Call("GET", path, nil, &out); err != nil {
			return nil, err
		}
		r.value = out.Value
		a.refs[i] = r
	}
	vars := []obj{}
	add := func(name string, v interface{}) {
		child := 0
		if hasChildren(v) {
			child = a.ref(variableRef{thread: r.thread, value: v, settable: r.context && name == "values"})
		}
		vars = append(vars, obj{"name": name, "value": render(v), "variablesReference": child})
	}
	switch x := r.value.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(k, x[k])
		}
	case []interface{}:
		for n, v := range x {
			add(strconv.Itoa(n), v)
		}
	}
	return vars, nil
}

// plain converts typed values to the generic form JSON decoding produces.
func plain(v interface{}) interface{} {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out interface{}
	_ = json.Unmarshal(data, &out)
	return out
}

func hasChildren(v interface{}) bool {
	switch x := v.(type) {
	case map[string]interface{}:
		return len(x) > 0
	case []interface{}:
		return len(x) > 0
	}
	return false
}

func render(v interface{}) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(data) > 200 {
		return string(data[:200]) + "…"
	}
	return string(data)
}

func isWorkflow(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".wsl" || ext == ".swsl"
}

// scan indexes the local workflow files so server frames can be opened.
func (a *adapter) scan() {
	a.files = nil
	for _, root := range a.roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if n := d.Name(); n == "vendor" || n == "node_modules" || (n != "." && strings.HasPrefix(n, ".") && path != root) {
					return filepath.SkipDir
				}
				return nil
			}
			if isWorkflow(path) {
				a.files = append(a.files, path)
			}
			return nil
		})
	}
	sort.Slice(a.files, func(i, j int) bool { return len(a.files[i]) < len(a.files[j]) })
}

// localFile finds the local copy of a workflow the server loaded as name,
// preferring one the user has breakpoints in.
func (a *adapter) localFile(name string) string {
	found := ""
	for _, p := range a.files {
		if !debugger.SameFile(strings.TrimSuffix(p, filepath.Ext(p)), name) {
			continue
		}
		if _, ok := a.breakpoints[p]; ok {
			return p
		}
		if found == "" {
			found = p
		}
	}
	return found
}

type breakpointRequest struct {
	line      int
	condition string
}

type statePos struct {
	workflow, state string
	line            int
}

func states(path string) ([]statePos, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	parse := wsl.ParseAll
	if strings.EqualFold(filepath.Ext(path), ".swsl") {
		parse = wsl.ParseAllSimplifiedWithFilename
	}
	_, graphs, err := parse(string(src), path)
	if err != nil {
		return nil, err
	}
	var out []statePos
	for _, g := range graphs {
		for name, n := range g.Nodes {
			if n.Line > 0 {
				out = append(out, statePos{g.WorkflowName, name, n.Line})
			}
		}
	}
	return out, nil
}

// setBreakpoints replaces the breakpoints of one file. A line stands for the
// state declared on it, or the closest one above it.
func (a *adapter) setBreakpoints(path string, wanted []breakpointRequest) ([]obj, error) {
	for _, id := range a.breakpoints[path] {
		if err := a.api.Call("DELETE", "/breakpoints/"+strconv.Itoa(id), nil, nil); err != nil {
			return nil, err
		}
	}
	delete(a.breakpoints, path)
	if len(wanted) == 0 {
		return []obj{}, nil
	}
	if !slices.Contains(a.files, path) && isWorkflow(path) {
		a.files = append(a.files, path)
	}
	all, parseErr := states(path)
	out := []obj{}
	ids := []int{}
	for _, w := range wanted {
		line := w.line + 1 - a.lineBase
		best := 0
		for _, s := range all {
			if s.line <= line && s.line > best {
				best = s.line
			}
		}
		if best == 0 {
			msg := "no state at this line"
			if parseErr != nil {
				msg = parseErr.Error()
			}
			out = append(out, obj{"verified": false, "line": w.line, "message": msg})
			continue
		}
		for _, s := range all {
			if s.line != best {
				continue
			}
			var bp debugger.Breakpoint
			err := a.api.Call("POST", "/breakpoints", debugger.Breakpoint{
				File:     strings.TrimSuffix(path, filepath.Ext(path)),
				Workflow: s.workflow, State: s.state, Condition: w.condition,
			}, &bp)
			if err != nil {
				return nil, err
			}
			ids = append(ids, bp.ID)
		}
		out = append(out, obj{"verified": true, "line": best - 1 + a.lineBase})
	}
	a.breakpoints[path] = ids
	return out, nil
}
