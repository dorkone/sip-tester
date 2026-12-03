package engine

import (
	"os"
	"testing"
)

// The SIP library's tracing switch is process-wide and is flipped the first
// time an engine is created. The app does that before opening any socket;
// do the same here, before any test starts a peer.
func TestMain(m *testing.M) {
	rec := NewRecorder("")
	New(rec)
	rec.Close()
	os.Exit(m.Run())
}
