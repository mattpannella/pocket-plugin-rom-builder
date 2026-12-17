//go:build !wasip1

package runner

import (
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

func TestRunMarker(t *testing.T) {
	wfs.Mount("pocket", t.TempDir())
	defer wfs.Unmount("pocket")
	m := RunMarker("pocket/Plugins/x/running")

	if m.Begin() {
		t.Fatal("first run reported as interrupted")
	}
	m.End()
	if wfs.Exists(string(m)) {
		t.Fatal("marker left after a normal end")
	}
	if m.Begin() {
		t.Fatal("run after a normal end reported as interrupted")
	}
	// the call is cut off: End never runs
	if !m.Begin() {
		t.Fatal("run after a cut-off call not reported as interrupted")
	}
	m.End()
	if RunMarker("").Begin() {
		t.Fatal("empty marker")
	}
}
