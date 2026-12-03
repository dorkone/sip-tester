package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hajimehoshi/go-mp3"
	"github.com/jfreymuth/oggvorbis"
	faad2 "github.com/llehouerou/go-faad2"
	m4a "github.com/llehouerou/go-m4a"
	"github.com/mewkiz/flac"
)

// AudioFileTypes lists the extensions LoadAudio decodes without outside help.
var AudioFileTypes = []string{".wav", ".mp3", ".flac", ".ogg", ".oga", ".aac", ".m4a", ".mp4"}

const maxAudioSeconds = 30 * 60

// LoadAudio decodes an audio file to 16 kHz mono samples. WAV, MP3, FLAC,
// Ogg Vorbis, AAC (ADTS) and M4A are decoded natively; anything else is
// handed to ffmpeg when one is installed (next to the program or on PATH).
func LoadAudio(path string) ([]int16, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 16 {
		return nil, fmt.Errorf("%s is too short to be an audio file", filepath.Base(path))
	}
	ext := strings.ToLower(filepath.Ext(path))
	var pcm []int16
	switch {
	case string(b[0:4]) == "RIFF":
		pcm, err = decodeWAV(b)
	case string(b[0:4]) == "fLaC":
		pcm, err = decodeFLAC(b)
	case string(b[0:4]) == "OggS":
		pcm, err = decodeVorbis(b)
	case string(b[4:8]) == "ftyp":
		pcm, err = decodeM4A(b)
	case ext == ".aac" || (b[0] == 0xFF && b[1]&0xF6 == 0xF0):
		pcm, err = decodeADTS(b)
	case ext == ".mp3" || string(b[0:3]) == "ID3" || (b[0] == 0xFF && b[1]&0xE0 == 0xE0):
		pcm, err = decodeMP3(b)
	default:
		err = fmt.Errorf("unrecognised format")
	}
	if err != nil {
		if viaFF, ffErr := decodeFFmpeg(path); ffErr == nil {
			pcm, err = viaFF, nil
		} else {
			return nil, fmt.Errorf("cannot decode %s: %v (supported natively: WAV, MP3, FLAC, Ogg Vorbis, AAC, M4A; other formats need ffmpeg installed)", filepath.Base(path), err)
		}
	}
	if len(pcm) == 0 {
		return nil, fmt.Errorf("%s contains no audio", filepath.Base(path))
	}
	if len(pcm) > maxAudioSeconds*sampleRate {
		pcm = pcm[:maxAudioSeconds*sampleRate]
	}
	return pcm, nil
}

// toDevice mixes interleaved samples down to mono and resamples to 16 kHz.
func toDevice(inter []int16, channels int, rate int) []int16 {
	if channels < 1 {
		channels = 1
	}
	mono := inter
	if channels > 1 {
		mono = make([]int16, len(inter)/channels)
		for i := range mono {
			sum := 0
			for c := 0; c < channels; c++ {
				sum += int(inter[i*channels+c])
			}
			mono[i] = int16(sum / channels)
		}
	}
	if rate == sampleRate || rate <= 0 || len(mono) == 0 {
		return mono
	}
	// Average over the source span of each output sample when downsampling
	// (a crude anti-alias filter), interpolate when upsampling.
	ratio := float64(rate) / sampleRate
	out := make([]int16, int(float64(len(mono))/ratio))
	for i := range out {
		pos := float64(i) * ratio
		j := int(pos)
		if ratio > 1 {
			end := min(int(pos+ratio), len(mono))
			sum, n := 0, 0
			for k := j; k < end; k++ {
				sum += int(mono[k])
				n++
			}
			if n > 0 {
				out[i] = int16(sum / n)
			}
			continue
		}
		if j+1 >= len(mono) {
			out[i] = mono[len(mono)-1]
			continue
		}
		frac := pos - float64(j)
		out[i] = int16(float64(mono[j])*(1-frac) + float64(mono[j+1])*frac)
	}
	return out
}

func decodeWAV(b []byte) ([]int16, error) {
	if len(b) < 12 || string(b[8:12]) != "WAVE" {
		return nil, fmt.Errorf("not a WAV file")
	}
	var format, channels, bits uint16
	var rate uint32
	var data []byte
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4:]))
		body := b[off+8 : min(off+8+size, len(b))]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, fmt.Errorf("corrupt WAV header")
			}
			format = binary.LittleEndian.Uint16(body[0:])
			channels = binary.LittleEndian.Uint16(body[2:])
			rate = binary.LittleEndian.Uint32(body[4:])
			bits = binary.LittleEndian.Uint16(body[14:])
			if format == 0xFFFE && len(body) >= 26 { // WAVE_FORMAT_EXTENSIBLE
				format = binary.LittleEndian.Uint16(body[24:])
			}
		case "data":
			data = body
		}
		off += 8 + size + size%2
	}
	if data == nil || channels == 0 || rate == 0 {
		return nil, fmt.Errorf("WAV file has no audio data")
	}
	var inter []int16
	switch {
	case format == 1 && bits == 16:
		inter = make([]int16, len(data)/2)
		for i := range inter {
			inter[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
		}
	case format == 1 && bits == 24:
		inter = make([]int16, len(data)/3)
		for i := range inter {
			inter[i] = int16(uint16(data[3*i+1]) | uint16(data[3*i+2])<<8)
		}
	case format == 1 && bits == 32:
		inter = make([]int16, len(data)/4)
		for i := range inter {
			inter[i] = int16(binary.LittleEndian.Uint16(data[4*i+2:]))
		}
	case format == 1 && bits == 8:
		inter = make([]int16, len(data))
		for i, v := range data {
			inter[i] = int16((int(v) - 128) << 8)
		}
	case format == 6:
		inter = make([]int16, len(data))
		for i, v := range data {
			inter[i] = alawToLinear(v)
		}
	case format == 7:
		inter = make([]int16, len(data))
		for i, v := range data {
			inter[i] = ulawToLinear(v)
		}
	default:
		return nil, fmt.Errorf("unsupported WAV encoding (format %d, %d bit)", format, bits)
	}
	return toDevice(inter, int(channels), int(rate)), nil
}

func decodeMP3(b []byte) ([]int16, error) {
	d, err := mp3.NewDecoder(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(d, int64(maxAudioSeconds)*int64(d.SampleRate())*4))
	if err != nil && len(raw) == 0 {
		return nil, err
	}
	inter := make([]int16, len(raw)/2) // always 16-bit stereo
	for i := range inter {
		inter[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return toDevice(inter, 2, d.SampleRate()), nil
}

func decodeFLAC(b []byte) ([]int16, error) {
	st, err := flac.New(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	ch, bits, rate := int(st.Info.NChannels), int(st.Info.BitsPerSample), int(st.Info.SampleRate)
	var inter []int16
	for len(inter) < maxAudioSeconds*rate*ch {
		f, err := st.ParseNext()
		if err != nil {
			break
		}
		n := int(f.BlockSize)
		for i := 0; i < n; i++ {
			for c := 0; c < ch && c < len(f.Subframes); c++ {
				v := f.Subframes[c].Samples[i]
				if bits > 16 {
					v >>= uint(bits - 16)
				} else if bits < 16 {
					v <<= uint(16 - bits)
				}
				inter = append(inter, int16(v))
			}
		}
	}
	if len(inter) == 0 {
		return nil, fmt.Errorf("no FLAC frames decoded")
	}
	return toDevice(inter, ch, rate), nil
}

func decodeVorbis(b []byte) ([]int16, error) {
	f, format, err := oggvorbis.ReadAll(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("the Ogg file is not Vorbis: %w", err)
	}
	inter := make([]int16, len(f))
	for i, v := range f {
		inter[i] = int16(max(-1, min(1, v)) * 32767)
	}
	return toDevice(inter, format.Channels, format.SampleRate), nil
}

func decodeADTS(b []byte) ([]int16, error) {
	ctx := context.Background()
	r, err := faad2.OpenADTS(ctx, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close(ctx) }()
	var inter []int16
	buf := make([]int16, 8192)
	rate, ch := int(r.SampleRate()), int(r.Channels())
	for len(inter) < maxAudioSeconds*max(rate, 8000)*max(ch, 1) {
		n, err := r.Read(ctx, buf)
		inter = append(inter, buf[:n]...)
		if err != nil || n == 0 {
			break
		}
	}
	return toDevice(inter, int(r.Channels()), int(r.SampleRate())), nil
}

func decodeM4A(b []byte) ([]int16, error) {
	rd, err := m4a.Open(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if !strings.Contains(strings.ToUpper(rd.Codec().String()), "AAC") {
		return nil, fmt.Errorf("M4A audio codec is %s, not AAC", rd.Codec())
	}
	ctx := context.Background()
	dec, err := faad2.NewDecoder(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dec.Close(ctx) }()
	if err := dec.Init(ctx, rd.CodecConfig()); err != nil {
		return nil, err
	}
	var inter []int16
	for i := 0; i < rd.SampleCount(); i++ {
		frame, err := rd.ReadSample(i)
		if err != nil {
			break
		}
		pcm, err := dec.Decode(ctx, frame)
		if err != nil {
			continue
		}
		inter = append(inter, pcm...)
		if len(inter) > maxAudioSeconds*96000 {
			break
		}
	}
	rate, ch := int(dec.SampleRate()), int(dec.Channels())
	if rate == 0 {
		rate, ch = int(rd.SampleRate()), int(rd.Channels())
	}
	return toDevice(inter, ch, rate), nil
}

// findFFmpeg looks next to the executable first, then on PATH.
func findFFmpeg() string {
	if exe, err := os.Executable(); err == nil {
		for _, name := range []string{"ffmpeg", "ffmpeg.exe"} {
			p := filepath.Join(filepath.Dir(exe), name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	p, _ := exec.LookPath("ffmpeg")
	return p
}

func decodeFFmpeg(path string) ([]int16, error) {
	ff := findFFmpeg()
	if ff == "" {
		return nil, fmt.Errorf("ffmpeg not found")
	}
	out, err := exec.Command(ff, "-v", "error", "-i", path, "-t", fmt.Sprint(maxAudioSeconds),
		"-f", "s16le", "-acodec", "pcm_s16le", "-ar", fmt.Sprint(sampleRate), "-ac", "1", "-").Output()
	if err != nil || len(out) < 2 {
		return nil, fmt.Errorf("ffmpeg could not decode the file")
	}
	pcm := make([]int16, len(out)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(out[2*i:]))
	}
	return pcm, nil
}
