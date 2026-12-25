// Command wsl-dap is a Debug Adapter Protocol server (over stdio) for WSL
// workflows. Editors start it; it connects to the engine's debug server.
package main

import (
	"fmt"
	"os"

	"github.com/kuetix/engine/engine/debugger/dap"
)

func main() {
	if err := dap.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "wsl-dap:", err)
		os.Exit(1)
	}
}
