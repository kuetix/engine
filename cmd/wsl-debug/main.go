// Command wsl-debug is a terminal client for the engine's remote debugger.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kuetix/engine/engine/debugger"
)

const help = `  n              next state (run sub-workflows without stopping)
  s              step (enter sub-workflows)
  o              step out to the caller
  c              continue to the next breakpoint
  w              where: threads and call stacks
  v [path]       variables, e.g. v values.total
  V [path]       variables without size limits
  p <expr>       evaluate a WSL expression
  set <name> <json>
  b [wf:]<state> [if <expr>]   add breakpoint (state name or module.Method)
  bl             list breakpoints
  d <id>         delete breakpoint
  errors on|off  pause after a failed state
  t <id>         select thread
  wait           wait for a thread to pause
  pause | kill   stop a running thread, or abort it
  detach         drop breakpoints, resume everything and quit
  q              quit
`

type client struct {
	api    *debugger.Client
	thread int
	seq    int
}

type state = debugger.State

func (c *client) call(method, path string, in, out interface{}) error {
	return c.api.Call(method, path, in, out)
}

func (c *client) print(method, path string, in interface{}) error {
	var out interface{}
	if err := c.call(method, path, in, &out); err != nil {
		return err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err == nil {
		fmt.Println(string(b))
	}
	return err
}

// show prints the threads and selects a paused one.
func (c *client) show(st state) (paused bool) {
	c.seq = st.Seq
	if len(st.Threads) == 0 {
		fmt.Println("no active runs")
	}
	selected := false
	for _, t := range st.Threads {
		if t.Status == "paused" {
			paused = true
			if t.ID == c.thread {
				selected = true
			}
		}
	}
	for _, t := range st.Threads {
		if t.Status == "paused" && !selected {
			c.thread, selected = t.ID, true
		}
		mark := " "
		if t.ID == c.thread {
			mark = "*"
		}
		fmt.Printf("%s thread %d %s %s %s\n", mark, t.ID, t.Status, t.Reason, t.Error)
		for i := len(t.Stack) - 1; i >= 0; i-- {
			f := t.Stack[i]
			fmt.Printf("    #%d %s / %s  %s %v\n", len(t.Stack)-1-i, f.Workflow, f.State, f.Action, f.Args)
		}
		if t.Status == "paused" && t.Last != nil {
			b, _ := json.Marshal(t.Last)
			fmt.Printf("    last: %s\n", b)
		}
	}
	return paused
}

// wait blocks until the selected thread pauses again or ends.
func (c *client) wait() error {
	for {
		var st state
		if err := c.call("GET", "/state?since="+strconv.Itoa(c.seq), nil, &st); err != nil {
			return err
		}
		c.seq = st.Seq
		alive, paused := false, false
		for _, t := range st.Threads {
			alive = alive || t.ID == c.thread
			paused = paused || t.Status == "paused"
		}
		if paused || (c.thread != 0 && !alive) {
			c.show(st)
			return nil
		}
	}
}

func (c *client) run(line string) error {
	cmd, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	rest = strings.TrimSpace(rest)
	thread := "/threads/" + strconv.Itoa(c.thread)
	resume := map[string]string{"n": debugger.Next, "s": debugger.StepIn, "o": debugger.StepOut, "c": debugger.Continue}
	switch cmd {
	case "":
		return nil
	case "n", "s", "o", "c":
		var st state
		if err := c.call("GET", "/state", nil, &st); err != nil {
			return err
		}
		c.seq = st.Seq
		if err := c.call("POST", thread+"/"+resume[cmd], nil, nil); err != nil {
			return err
		}
		return c.wait()
	case "w":
		var st state
		if err := c.call("GET", "/state", nil, &st); err != nil {
			return err
		}
		c.show(st)
	case "wait":
		c.thread, c.seq = 0, -1
		return c.wait()
	case "v", "V":
		q := url.Values{"path": {rest}}
		if cmd == "V" {
			q.Set("full", "1")
		}
		return c.print("GET", thread+"/variables?"+q.Encode(), nil)
	case "p":
		return c.print("POST", thread+"/eval", map[string]string{"expr": rest})
	case "set":
		name, raw, _ := strings.Cut(rest, " ")
		var value interface{}
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return fmt.Errorf("value must be JSON: %w", err)
		}
		return c.call("POST", thread+"/variables", map[string]interface{}{"name": name, "value": value}, nil)
	case "b":
		spec, condition, _ := strings.Cut(rest, " if ")
		bp := debugger.Breakpoint{State: strings.TrimSpace(spec), Condition: condition}
		if wf, st, ok := strings.Cut(bp.State, ":"); ok {
			bp.Workflow, bp.State = wf, st
		}
		return c.print("POST", "/breakpoints", bp)
	case "bl":
		return c.print("GET", "/breakpoints", nil)
	case "d":
		return c.call("DELETE", "/breakpoints/"+url.PathEscape(rest), nil, nil)
	case "errors":
		return c.call("POST", "/errors", map[string]bool{"break": rest == "on"}, nil)
	case "t":
		n, err := strconv.Atoi(rest)
		c.thread = n
		return err
	case "pause", "kill":
		return c.call("POST", thread+"/"+cmd, nil, nil)
	case "detach":
		if err := c.call("POST", "/detach", nil, nil); err != nil {
			return err
		}
		os.Exit(0)
	case "q":
		os.Exit(0)
	default:
		fmt.Print(help)
	}
	return nil
}

func main() {
	addr := flag.String("addr", "http://127.0.0.1:2345", "debugger URL")
	token := flag.String("token", os.Getenv("KUETIX_DEBUG_TOKEN"), "debugger token (default $KUETIX_DEBUG_TOKEN)")
	flag.Parse()

	c := &client{api: debugger.NewClient(*addr, *token)}
	if err := c.run("w"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// keep the engine from treating a thinking user as a vanished client
	go func() {
		for range time.Tick(time.Minute) {
			_ = c.call("GET", "/breakpoints", nil, nil)
		}
	}()
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 1<<20)
	last := ""
	for fmt.Print("(wsl) "); in.Scan(); fmt.Print("(wsl) ") {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			line = last // Enter repeats a step command
		}
		switch line {
		case "n", "s", "o", "c":
			last = line
		default:
			last = ""
		}
		if err := c.run(line); err != nil {
			fmt.Println("error:", err)
		}
	}
}
