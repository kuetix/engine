// Command generate uses Kuetix's existing transition-cache generator.
package main

import (
	"fmt"
	"github.com/kuetix/engine/engine/services/caches"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	root, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			panic("module root not found")
		}
		root = parent
	}
	if err := os.Chdir(root); err != nil {
		panic(err)
	}
	const modules = "examples/selective/modules"
	caches.ParseGoFile(modules+"/selective/transitions/cost.go", root, modules)
	if len(caches.FunctionCache["selective"]["cost"]) < 4 {
		panic("transition discovery failed")
	}
	if err := caches.GenerateMetaFiles("github.com/kuetix/engine", modules, ""); err != nil {
		panic(err)
	}
	cmd := exec.Command("gofmt", "-w", modules+"/meta.go", modules+"/di.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(fmt.Sprintf("gofmt: %v: %s", err, out))
	}
}
