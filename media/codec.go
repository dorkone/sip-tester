package media

import (
	"fmt"
	"strings"

	"github.com/thesyncim/gopus"
)

// Codec converts between 20 ms frames of 16 kHz mono PCM (the sound card
// format) and RTP payloads.
type Codec interface {
	// Encode consumes exactly 320 samples and returns the payload length.
	Encode(pcm []int16, out []byte) int
	// Decode returns the number of 16 kHz samples written to out.
	Decode(payload []byte, out []int16) int
}

// CodecSpec describes a codec for SDP and creates instances of it.
// Register additional codecs (for example G.729) with RegisterCodec.
type CodecSpec struct {
	Name     string // as in rtpmap, e.g. "PCMU", "opus", "G729"
	RTPMap   string // "PCMU/8000", "opus/48000/2"
	FMTP     string // optional a=fmtp value
	PT       uint8  // payload type used in our offers
	TSPer20  uint32 // RTP timestamp units in 20 ms
	DTMFRate int    // clock rate of the matching telephone-event
	New      func() (Codec, error)
}

var codecs = map[string]CodecSpec{}

// RegisterCodec makes a codec available for negotiation.
func RegisterCodec(s CodecSpec) { codecs[strings.ToLower(s.Name)] = s }

func lookupCodec(name string) (CodecSpec, bool) {
	s, ok := codecs[strings.ToLower(strings.TrimSpace(name))]
	return s, ok
}

// CodecNames lists registered codecs.
func CodecNames() []string {
	var n []string
	for _, s := range codecs {
		n = append(n, s.Name)
	}
	return n
}

func init() {
	RegisterCodec(CodecSpec{Name: "PCMU", RTPMap: "PCMU/8000", PT: 0, TSPer20: 160, DTMFRate: 8000,
		New: func() (Codec, error) { return &g711{}, nil }})
	RegisterCodec(CodecSpec{Name: "PCMA", RTPMap: "PCMA/8000", PT: 8, TSPer20: 160, DTMFRate: 8000,
		New: func() (Codec, error) { return &g711{alaw: true}, nil }})
	RegisterCodec(CodecSpec{Name: "opus", RTPMap: "opus/48000/2", FMTP: "minptime=10;useinbandfec=1",
		PT: 111, TSPer20: 960, DTMFRate: 48000, New: newOpus})
}

// resampler converts between the 16 kHz device rate and 8 kHz codecs.
type resampler struct {
	downPrev int32 // last input sample, for the decimation filter
	upPrev   int32 // last output sample, for interpolation
}

// down halves the rate with a small low-pass; returns samples written.
func (r *resampler) down(in, out []int16) int {
	n := len(in) / 2
	for i := 0; i < n; i++ {
		a, b := int32(in[2*i]), int32(in[2*i+1])
		out[i] = int16((r.downPrev + 2*a + b) / 4)
		r.downPrev = b
	}
	return n
}

// up doubles the rate by linear interpolation; returns samples written.
func (r *resampler) up(in, out []int16) int {
	if len(in)*2 > len(out) {
		in = in[:len(out)/2]
	}
	for i, s := range in {
		v := int32(s)
		out[2*i] = int16((r.upPrev + v) / 2)
		out[2*i+1] = int16(v)
		r.upPrev = v
	}
	return len(in) * 2
}

// g711 is PCMU/PCMA.
type g711 struct {
	alaw bool
	rs   resampler
	nb   [1024]int16
}

func (g *g711) Encode(pcm []int16, out []byte) int {
	n := g.rs.down(pcm, g.nb[:])
	for i, v := range g.nb[:n] {
		if g.alaw {
			out[i] = linearToAlaw(v)
		} else {
			out[i] = linearToUlaw(v)
		}
	}
	return n
}

func (g *g711) Decode(payload []byte, out []int16) int {
	if len(payload) > len(g.nb) {
		payload = payload[:len(g.nb)]
	}
	for i, b := range payload {
		if g.alaw {
			g.nb[i] = alawToLinear(b)
		} else {
			g.nb[i] = ulawToLinear(b)
		}
	}
	return g.rs.up(g.nb[:len(payload)], out)
}

type opusCodec struct {
	enc *gopus.Encoder
	dec *gopus.Decoder
}

func newOpus() (Codec, error) {
	enc, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: sampleRate, Channels: 1, Application: gopus.ApplicationVoIP})
	if err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	if err := enc.SetBitrate(24000); err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	enc.SetFEC(true)
	if err := enc.SetPacketLoss(5); err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	dec, err := gopus.NewDecoder(gopus.DefaultDecoderConfig(sampleRate, 1))
	if err != nil {
		return nil, fmt.Errorf("opus decoder: %w", err)
	}
	return &opusCodec{enc, dec}, nil
}

func (o *opusCodec) Encode(pcm []int16, out []byte) int {
	n, err := o.enc.EncodeInt16(pcm, out)
	if err != nil {
		return 0
	}
	return n
}

func (o *opusCodec) Decode(payload []byte, out []int16) int {
	n, err := o.dec.DecodeInt16(payload, out)
	if err != nil {
		return 0
	}
	return n
}
