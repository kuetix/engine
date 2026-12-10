// Package selective is a single-writer, pure-action example around the real Kuetix runtime.
//
//go:generate go run ./generate
package selective

import (
	"encoding/json"
	"errors"
)

var ErrConflict = errors.New("stale expected revision")

const Goal = "Calculate the cost of the parts in USD."

type Source struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}
type Value struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}
type Input struct {
	Value
	Version  int64  `json:"version"`
	SourceID string `json:"source_id"`
}
type Proposal struct {
	ExpectedRevision int64  `json:"expected_revision"`
	Target           string `json:"target"`
	NewValue         Value  `json:"new_value"`
	Source           Source `json:"source"`
	Reason           string `json:"reason"`
}
type StepState struct {
	Status    string `json:"status"`
	Freshness string `json:"freshness"`
	ResultID  string `json:"result_id,omitempty"`
	Decision  string `json:"decision"`
	Reason    string `json:"reason"`
}
type Result struct {
	ID                    string            `json:"id"`
	StepID                string            `json:"step_id"`
	WorkflowID            string            `json:"workflow_id"`
	WorkflowVersion       string            `json:"workflow_version"`
	Action                string            `json:"action"`
	ImplementationVersion string            `json:"implementation_version"`
	Inputs                map[string]Value  `json:"inputs"`
	InputVersions         map[string]int64  `json:"input_versions"`
	Dependencies          map[string]string `json:"dependencies"`
	Status                string            `json:"status"`
	Output                json.RawMessage   `json:"output,omitempty"`
	OutputSchemaVersion   int               `json:"output_schema_version"`
	Sources               []string          `json:"sources"`
	Revision              int64             `json:"revision"`
	Error                 string            `json:"error,omitempty"`
	ReuseKey              string            `json:"reuse_key"`
	Reason                string            `json:"reason"`
}
type Output struct {
	TotalMinor int64  `json:"total_minor"`
	Currency   string `json:"currency"`
	Answer     string `json:"answer"`
}
type Revision struct {
	ID       int64                `json:"id"`
	Status   string               `json:"status"`
	Inputs   map[string]Input     `json:"inputs"`
	Steps    map[string]StepState `json:"steps"`
	Proposal *Proposal            `json:"proposal,omitempty"`
	Output   *Output              `json:"output"`
	Error    string               `json:"error,omitempty"`
}
type Data struct {
	SchemaVersion   int               `json:"schema_version"`
	WorkflowID      string            `json:"workflow_id"`
	WorkflowVersion string            `json:"workflow_version"`
	Definition      string            `json:"definition"`
	CurrentRevision int64             `json:"current_revision"`
	Revisions       []Revision        `json:"revisions"`
	Results         map[string]Result `json:"results"`
	Sources         map[string]Source `json:"sources"`
	ExecutionCounts map[string]int    `json:"execution_counts"`
	NextResult      int64             `json:"next_result"`
}
type View struct {
	Revision        Revision       `json:"revision"`
	ExecutionCounts map[string]int `json:"execution_counts"`
	NoOp            bool           `json:"no_op"`
}
type Context struct {
	Goal                    string                     `json:"goal"`
	ExpectedRevision        int64                      `json:"expected_revision"`
	Fields                  map[string]Input           `json:"fields"`
	AllowedCorrectionSchema json.RawMessage            `json:"allowed_correction_schema"`
	Results                 map[string]StepState       `json:"results"`
	Sources                 []Source                   `json:"sources"`
	ResultOutputs           map[string]json.RawMessage `json:"result_outputs"`
	Diagnostics             []string                   `json:"diagnostics,omitempty"`
}
