package domain

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestUnionFSFirstLayerWinsAndFallsThrough(t *testing.T) {
	app := fstest.MapFS{"workflows/a.wsl": {Data: []byte("app-a")}}
	pkg := fstest.MapFS{"workflows/a.wsl": {Data: []byte("pkg-a")}, "workflows/b.wsl": {Data: []byte("pkg-b")}}
	u := UnionFS(app, pkg)
	for name, want := range map[string]string{"workflows/a.wsl": "app-a", "workflows/b.wsl": "pkg-b"} {
		b, err := u.ReadFile(name)
		if err != nil || string(b) != want {
			t.Fatalf("%s: %q %v", name, b, err)
		}
		if f, err := u.Open(name); err != nil {
			t.Fatalf("open %s: %v", name, err)
		} else {
			f.Close()
		}
	}
	if _, err := u.Open("workflows/missing.wsl"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing file must be ErrNotExist, got %v", err)
	}
	if _, err := u.ReadFile("workflows/missing.wsl"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	if _, err := UnionFS().ReadFile("x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("an empty union has nothing")
	}
}
