package runner

import (
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// RunMarker is a file that exists only while a plugin call is working. The
// runtime ends a call on the spot when archive.org can't be reached, and hosts
// kill calls that run too long; neither can be caught, so finding the marker
// at the start of a run is how the plugin learns the previous call was cut off.
type RunMarker string

const InterruptedNotice = "The last run stopped before it finished, most likely because archive.org " +
	"couldn't be reached (check your internet connection) or the run took too long. " +
	"ROMs built and files downloaded before that were kept; carrying on from there."

// Begin reports whether the previous call was cut off.
func (m RunMarker) Begin() (interrupted bool) {
	if m == "" {
		return false
	}
	interrupted = wfs.Exists(string(m))
	_, _ = wfs.WriteFileAtomic(string(m), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"))
	return interrupted
}

func (m RunMarker) End() {
	if m != "" {
		_ = wfs.Remove(string(m))
	}
}
