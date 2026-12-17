//go:build !wasip1

// The plugin only runs as wasm (scripts/build.sh). This file lets
// `go build ./...` and `go vet ./...` work natively.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "build the plugin with scripts/build.sh (GOOS=wasip1 GOARCH=wasm)")
	os.Exit(2)
}
