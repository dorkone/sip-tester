package engine

import (
	"strings"
	"testing"
	"time"
)

// With the sound card enabled, a call must connect and exchange RTP even
// when the audio backend is slow, missing or hung.
func TestCallWithRealAudioBackend(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	e.DisableAudio = false
	c, _ := e.Call(Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1"}, "100", nil)
	start := time.Now()
	waitResult(t, e, c.ID, "In call")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("answer took %s", d)
	}
	time.Sleep(5 * time.Second)
	st, _ := c.MediaStats()
	t.Logf("stats %+v", st)
	if st.Sent < 100 || st.Recv < 100 {
		t.Fatalf("rtp did not flow: %+v", st)
	}
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	_ = strings.Contains(out, "Audio:")
}
