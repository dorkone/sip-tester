//go:build !nog729

package media

import "siptester/media/g729"

func init() {
	RegisterCodec(CodecSpec{Name: "G729", RTPMap: "G729/8000", FMTP: "annexb=no", PT: 18, TSPer20: 160, DTMFRate: 8000,
		New: func() (Codec, error) { return &g729Codec{c: g729.New()}, nil }})
}

// g729Codec adapts bcg729 (8 kHz, 10 ms frames) to 20 ms of 16 kHz PCM.
type g729Codec struct {
	c  *g729.Codec
	rs resampler
	nb [160]int16
}

func (g *g729Codec) Encode(pcm []int16, out []byte) int {
	n := g.rs.down(pcm, g.nb[:])
	k := 0
	for off := 0; off+g729.FrameSamples <= n; off += g729.FrameSamples {
		k += g.c.Encode(g.nb[off:off+g729.FrameSamples], out[k:])
	}
	return k
}

func (g *g729Codec) Decode(payload []byte, out []int16) int {
	total := 0
	for len(payload) > 0 && total+2*g729.FrameSamples <= len(out) {
		n := g729.FrameBytes
		if len(payload) < n {
			if len(payload) < 2 {
				break
			}
			n = len(payload) // trailing SID frame
		}
		g.c.Decode(payload[:n], g.nb[:g729.FrameSamples])
		total += g.rs.up(g.nb[:g729.FrameSamples], out[total:])
		payload = payload[n:]
	}
	return total
}
