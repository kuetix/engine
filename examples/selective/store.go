package selective

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

//go:embed cost.wsl
var definition string

type Options struct {
	ActionVersions map[string]string
	// Pure overrides only exist to exercise fail-closed policy validation.
	Pure       map[string]bool
	Definition string
	FailStep   string
	// AfterStart is a fault-injection hook for restart tests, never proposal data.
	AfterStart func(string)
}
type Store struct {
	mu      sync.Mutex
	dir     string
	data    Data
	plan    *plan
	options Options
	closed  bool
	ioError error
}

var leases = struct {
	sync.Mutex
	paths map[string]bool
}{paths: map[string]bool{}}

func Open(dir string, options Options) (store *Store, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	source := options.Definition
	if source == "" {
		source = definition
	}
	p, err := makePlan(source, options.ActionVersions, options.Pure)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}

	leases.Lock()
	if leases.paths[dir] {
		leases.Unlock()
		return nil, fmt.Errorf("store already open in this process")
	}
	leases.paths[dir] = true
	leases.Unlock()
	defer func() {
		if err != nil {
			leases.Lock()
			delete(leases.paths, dir)
			leases.Unlock()
		}
	}()
	s := &Store{dir: dir, plan: p, options: options}
	raw, e := os.ReadFile(filepath.Join(dir, "state.json"))
	if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	if e == nil {
		if err = decodeStrict(raw, &s.data); err != nil {
			return nil, fmt.Errorf("invalid persisted state: %w", err)
		}
		if s.data.SchemaVersion != 1 || s.data.WorkflowID != "selective.cost" || s.data.WorkflowVersion != p.Version || s.data.Definition != source {
			return nil, fmt.Errorf("incompatible store schema or workflow definition")
		}
		if len(s.data.Revisions) == 0 || s.data.CurrentRevision != int64(len(s.data.Revisions)) {
			return nil, fmt.Errorf("invalid revision history")
		}
		recovered := false
		incomplete := s.current().Status == "running"
		for _, state := range s.current().Steps {
			if state.Status == "running" {
				incomplete = true
			}
		}
		for id, result := range s.data.Results {
			if result.Status == "running" {
				result.Status = "failed"
				result.Error = "interrupted before successful completion"
				s.data.Results[id] = result
				recovered = true
			}
		}
		if incomplete {
			revision := s.current()
			revision.Status = "pending"
			revision.Output = nil
			revision.Error = "interrupted run; resume retries incomplete pure work"
			for id, state := range revision.Steps {
				if state.Status == "running" {
					state.Status = "pending"
					state.Freshness = "stale"
					state.Decision = "retry"
					state.Reason = "interrupted action is not a successful result"
					revision.Steps[id] = state
				}
			}
		}
		if incomplete || recovered {
			if err = s.save(); err != nil {
				return nil, err
			}
		}
	} else {
		s.data = Data{SchemaVersion: 1, WorkflowID: "selective.cost", WorkflowVersion: p.Version, Definition: source, Results: map[string]Result{}, Sources: map[string]Source{}, ExecutionCounts: map[string]int{}}
	}
	return s, nil
}
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		leases.Lock()
		delete(leases.paths, s.dir)
		leases.Unlock()
	}
	return nil
}
func (s *Store) current() *Revision { return &s.data.Revisions[len(s.data.Revisions)-1] }
func (s *Store) check(initialized bool) error {
	if s.closed {
		return fmt.Errorf("store is closed")
	}
	if s.ioError != nil {
		return fmt.Errorf("store I/O failed; close and reopen before further operations: %w", s.ioError)
	}
	if initialized && len(s.data.Revisions) == 0 {
		return fmt.Errorf("initialize the store first")
	}
	return nil
}

func (s *Store) save() (savedError error) {
	defer func() {
		if savedError != nil {
			s.ioError = savedError
		}
	}()
	file, err := os.CreateTemp(s.dir, ".state-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if err = file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(s.data); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(s.dir, "state.json")); err != nil {
		return err
	}
	directory, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON")
	}
	return nil
}
func clone[T any](value T) T {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var out T
	if err = json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}
func (s *Store) view(noop bool) View {
	return View{Revision: clone(*s.current()), ExecutionCounts: clone(s.data.ExecutionCounts), NoOp: noop}
}
func (s *Store) Inspect() (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(true); err != nil {
		return View{}, err
	}
	return s.view(false), nil
}
func (s *Store) History() ([]Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(true); err != nil {
		return nil, err
	}
	return clone(s.data.Revisions), nil
}
