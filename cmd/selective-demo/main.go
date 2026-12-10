// Command selective-demo executes the persisted, fixture-driven USD WSL scenario.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/kuetix/engine/examples/selective"
	"os"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: selective-demo <init|inspect|patch|history|resume|context> --store DIR [--json]")
	}
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	path := flags.String("store", "runtime/selective-demo", "Local single-writer store directory")
	asJSON := flags.Bool("json", false, "Print structured JSON")
	expected := flags.Int64("expected-revision", 0, "Required optimistic base revision for patch")
	fixture := flags.String("fixture", "quantity-12", "Deterministic correction fixture")
	proposalPath := flags.String("proposal", "", "Read a strict structured proposal JSON file")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	switch command {
	case "init", "inspect", "patch", "history", "resume", "context":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	options := selective.Options{}
	// Test-only crash injection happens after the running attempt is durably journaled.
	if step := os.Getenv("KUETIX_DEMO_CRASH_AFTER_START"); step != "" {
		options.AfterStart = func(current string) {
			if current == step {
				os.Exit(86)
			}
		}
	}
	store, err := selective.Open(*path, options)
	if err != nil {
		return err
	}
	defer store.Close()
	var value any
	switch command {
	case "init":
		value, err = store.Initialize()
	case "inspect":
		value, err = store.Inspect()
	case "resume":
		value, err = store.Resume()
	case "history":
		value, err = store.History()
	case "context":
		value, err = store.QuantityContext()
	case "patch":
		var proposal selective.Proposal
		if *proposalPath != "" {
			raw, e := os.ReadFile(*proposalPath)
			if e != nil {
				return e
			}
			proposal, err = selective.ParseProposal(raw)
		} else {
			if *fixture != "quantity-12" {
				return fmt.Errorf("unknown fixture %q", *fixture)
			}
			ctx, e := store.QuantityContext()
			if e != nil {
				return e
			}
			proposal, err = (selective.FixtureAdapter{}).Propose(ctx, selective.Source{ID: "quantity-correction-12", Kind: "fixture", Text: "There were 12 parts."})
		}
		if err != nil {
			return err
		}
		if *proposalPath != "" {
			if *expected != 0 && proposal.ExpectedRevision != *expected {
				return fmt.Errorf("--expected-revision conflicts with proposal base")
			}
			if proposal.ExpectedRevision <= 0 {
				return fmt.Errorf("proposal requires expected_revision")
			}
		} else {
			if *expected == 0 {
				return fmt.Errorf("patch requires --expected-revision")
			}
			proposal.ExpectedRevision = *expected
		}
		value, err = store.Patch(proposal)
	}
	if value != nil {
		if *asJSON {
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if e := encoder.Encode(value); e != nil {
				return e
			}
		} else {
			printHuman(value)
		}
	}
	return err
}
func printHuman(value any) {
	if view, ok := value.(selective.View); ok {
		fmt.Printf("Revision %d: %s (no-op: %t)\n", view.Revision.ID, view.Revision.Status, view.NoOp)
		for _, id := range []string{"AcquireQuantity", "AcquireUnitPrice", "CalculateTotal", "RenderAnswer"} {
			step := view.Revision.Steps[id]
			fmt.Printf("  %s: %s / %s; calls=%d; %s\n", id, step.Decision, step.Freshness, view.ExecutionCounts[id], step.Reason)
		}
		if view.Revision.Output != nil {
			fmt.Println(view.Revision.Output.Answer)
		} else {
			fmt.Println("No current successful answer")
		}
		if view.Revision.Error != "" {
			fmt.Println(view.Revision.Error)
		}
		return
	}
	if history, ok := value.([]selective.Revision); ok {
		for _, revision := range history {
			fmt.Printf("Revision %d: %s", revision.ID, revision.Status)
			if revision.Output != nil {
				fmt.Printf(" — %s", revision.Output.Answer)
			}
			fmt.Println()
		}
		return
	}
	encoded, _ := json.MarshalIndent(value, "", "  ")
	fmt.Println(string(encoded))
}
