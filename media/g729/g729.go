// Package g729 wraps the bcg729 G.729A/B codec (Belledonne Communications,
// GPLv3 — see LICENSE.bcg729.txt). The C sources in this directory are
// bcg729 1.1.1, unmodified, compiled by cgo.
//
// Because bcg729 is GPLv3, a binary that includes this package may only be
// redistributed under GPLv3-compatible terms. Build with -tags nog729 to
// leave it out.
package g729

/*
#cgo CFLAGS: -I${SRCDIR} -DBCG729_STATIC -O2 -w
#cgo LDFLAGS: -lm
#include "bcg729/encoder.h"
#include "bcg729/decoder.h"
*/
import "C"

import (
	"runtime"
	"unsafe"
)

const (
	FrameSamples = 80 // 10 ms at 8 kHz
	FrameBytes   = 10
)

// handles are the C-side encoder and decoder states.
type handles struct {
	enc *C.bcg729EncoderChannelContextStruct
	dec *C.bcg729DecoderChannelContextStruct
}

// Codec holds one encoder and one decoder channel.
type Codec struct {
	enc *C.bcg729EncoderChannelContextStruct
	dec *C.bcg729DecoderChannelContextStruct
}

func New() *Codec {
	c := &Codec{enc: C.initBcg729EncoderChannel(0), dec: C.initBcg729DecoderChannel()}
	// Free the C-side state when the Go value is garbage collected. The
	// cleanup receives the two handles, not the Codec itself.
	runtime.AddCleanup(c, func(h handles) {
		C.closeBcg729EncoderChannel(h.enc)
		C.closeBcg729DecoderChannel(h.dec)
	}, handles{c.enc, c.dec})
	return c
}

// Encode turns 80 samples into a 10-byte frame; returns bytes written.
func (c *Codec) Encode(pcm []int16, out []byte) int {
	var n C.uint8_t
	C.bcg729Encoder(c.enc, (*C.int16_t)(unsafe.Pointer(&pcm[0])), (*C.uint8_t)(unsafe.Pointer(&out[0])), &n)
	runtime.KeepAlive(c)
	return int(n)
}

// Decode turns one frame (10 bytes of speech, or a 2-byte SID) into 80 samples.
func (c *Codec) Decode(frame []byte, out []int16) {
	sid := C.uint8_t(0)
	if len(frame) < FrameBytes {
		sid = 1
	}
	C.bcg729Decoder(c.dec, (*C.uint8_t)(unsafe.Pointer(&frame[0])), C.uint8_t(len(frame)), 0, sid, 0, (*C.int16_t)(unsafe.Pointer(&out[0])))
	runtime.KeepAlive(c)
}
