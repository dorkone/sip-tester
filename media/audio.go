package media

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/gen2brain/malgo"
)

const (
	sampleRate  = 16000 // sound card rate; codecs convert to their own
	frameSize   = 320   // 20 ms
	maxBuffered = 3840  // 240 ms cap on either queue
	prebuffer   = 960   // 60 ms before playback (re)starts
)

// Audio couples the default microphone and speaker to two small queues.
type Audio struct {
	ctx *malgo.AllocatedContext
	dev *malgo.Device

	mu      sync.Mutex
	capBuf  []int16
	playBuf []int16
	primed  bool
}

// ListDevices returns the names of the capture and playback devices.
func ListDevices() (inputs, outputs []string, err error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		_ = ctx.Uninit()
		ctx.Free()
	}()
	if in, err := ctx.Devices(malgo.Capture); err == nil {
		for _, d := range in {
			inputs = append(inputs, d.Name())
		}
	}
	if out, err := ctx.Devices(malgo.Playback); err == nil {
		for _, d := range out {
			outputs = append(outputs, d.Name())
		}
	}
	return inputs, outputs, nil
}

// OpenAudio starts a duplex 16 kHz mono stream. Empty names mean the
// system default device; a name that no longer exists also falls back to it.
func OpenAudio(input, output string) (*Audio, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, fmt.Errorf("audio init: %w", err)
	}
	a := &Audio{ctx: ctx}
	cfg := malgo.DefaultDeviceConfig(malgo.Duplex)
	cfg.SampleRate = sampleRate
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = 1
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = 1
	cfg.PeriodSizeInMilliseconds = 20
	cfg.Alsa.NoMMap = 1
	// Keep the DeviceInfo slices alive until InitDevice has copied the IDs.
	var ins, outs []malgo.DeviceInfo
	if input != "" {
		ins, _ = ctx.Devices(malgo.Capture)
		for i := range ins {
			if ins[i].Name() == input {
				cfg.Capture.DeviceID = ins[i].ID.Pointer()
			}
		}
	}
	if output != "" {
		outs, _ = ctx.Devices(malgo.Playback)
		for i := range outs {
			if outs[i].Name() == output {
				cfg.Playback.DeviceID = outs[i].ID.Pointer()
			}
		}
	}

	dev, err := malgo.InitDevice(ctx.Context, cfg, malgo.DeviceCallbacks{Data: a.onData})
	if err != nil {
		_ = ctx.Uninit()
		ctx.Free()
		return nil, fmt.Errorf("open microphone/speaker: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		_ = ctx.Uninit()
		ctx.Free()
		return nil, fmt.Errorf("start audio device: %w", err)
	}
	a.dev = dev
	return a, nil
}

func (a *Audio) onData(out, in []byte, frames uint32) {
	n := int(frames)
	a.mu.Lock()
	defer a.mu.Unlock()

	if len(in) >= n*2 {
		for i := 0; i < n; i++ {
			a.capBuf = append(a.capBuf, int16(binary.LittleEndian.Uint16(in[i*2:])))
		}
		if extra := len(a.capBuf) - maxBuffered; extra > 0 {
			a.capBuf = a.capBuf[:copy(a.capBuf, a.capBuf[extra:])]
		}
	}

	if len(out) >= n*2 {
		if !a.primed && len(a.playBuf) >= prebuffer {
			a.primed = true
		}
		got := 0
		if a.primed {
			got = min(n, len(a.playBuf))
			for i := 0; i < got; i++ {
				binary.LittleEndian.PutUint16(out[i*2:], uint16(a.playBuf[i]))
			}
			a.playBuf = a.playBuf[:copy(a.playBuf, a.playBuf[got:])]
			if got < n {
				a.primed = false // underrun: refill before resuming
			}
		}
		clear(out[got*2 : n*2])
	}
}

// ReadFrame fills pcm with microphone samples, zero-padding on shortage.
func (a *Audio) ReadFrame(pcm []int16) {
	a.mu.Lock()
	n := copy(pcm, a.capBuf)
	a.capBuf = a.capBuf[:copy(a.capBuf, a.capBuf[n:])]
	a.mu.Unlock()
	clear(pcm[n:])
}

// Play queues decoded samples for the speaker.
func (a *Audio) Play(pcm []int16) {
	a.mu.Lock()
	a.playBuf = append(a.playBuf, pcm...)
	if extra := len(a.playBuf) - maxBuffered; extra > 0 {
		a.playBuf = a.playBuf[:copy(a.playBuf, a.playBuf[extra:])]
	}
	a.mu.Unlock()
}

func (a *Audio) Close() {
	if a.dev != nil {
		a.dev.Uninit()
	}
	if a.ctx != nil {
		_ = a.ctx.Uninit()
		a.ctx.Free()
	}
}
