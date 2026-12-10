package domain

import (
	"errors"
	"io/fs"
)

// UnionFS layers several filesystems into one read-only view. The first layer
// that has a file wins, so an application can put its own workflows first and
// the embedded workflows of the packages it is built from after them:
//
//	EmbedFS: domain.UnionFS(&app.WorkflowsFS, &broker.WorkflowsFS)
//
// Only the lookups the engine makes are supported: Open and ReadFile. A
// directory is served by the first layer that has it (it is not merged).
func UnionFS(layers ...fs.FS) fs.ReadFileFS { return unionFS(layers) }

type unionFS []fs.FS

func (u unionFS) Open(name string) (fs.File, error) {
	var firstErr error
	for _, l := range u {
		f, err := l.Open(name)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
			firstErr = err // a real failure is not "missing": keep looking, report it if nothing has the file
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (u unionFS) ReadFile(name string) ([]byte, error) {
	var firstErr error
	for _, l := range u {
		b, err := fs.ReadFile(l, name)
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}
