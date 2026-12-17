#!/usr/bin/env sh
# Builds plugin.wasm with the standard Go toolchain (Go 1.24+ for go:wasmexport).
set -e
cd "$(dirname "$0")/.."
GOOS=wasip1 GOARCH=wasm go build -trimpath -ldflags="-s -w" -buildmode=c-shared -o plugin.wasm .
ls -l plugin.wasm
