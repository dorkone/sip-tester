package media

import (
	"encoding/binary"
	"os"
	"sync"
)

// recorder writes a stereo 16 kHz WAV: left = what we sent, right = what we received.
type recorder struct {
	mu   sync.Mutex
	f    *os.File
	n    uint32 // data bytes written
	path string
}

func newRecorder(path string) (*recorder, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	r := &recorder{f: f, path: path}
	if _, err := f.Write(make([]byte, 44)); err != nil {
		_ = f.Close()
		return nil, err
	}
	return r, nil
}

func (r *recorder) write(left, right []int16) {
	buf := make([]byte, 4*len(left))
	for i := range left {
		binary.LittleEndian.PutUint16(buf[4*i:], uint16(left[i]))
		binary.LittleEndian.PutUint16(buf[4*i+2:], uint16(right[i]))
	}
	r.mu.Lock()
	if r.f != nil {
		if n, err := r.f.Write(buf); err == nil {
			r.n += uint32(n)
		}
	}
	r.mu.Unlock()
}

// close writes the WAV header and closes the file. It reports an error if
// the recording could not be completed.
func (r *recorder) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	h := make([]byte, 44)
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], 36+r.n)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 2)
	binary.LittleEndian.PutUint32(h[24:], sampleRate)
	binary.LittleEndian.PutUint32(h[28:], sampleRate*4)
	binary.LittleEndian.PutUint16(h[32:], 4)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], r.n)
	_, werr := r.f.WriteAt(h, 0)
	cerr := r.f.Close()
	r.f = nil
	if werr != nil {
		return werr
	}
	return cerr
}

// dtmfFreqs are the two tones of each in-band DTMF digit.
var dtmfFreqs = map[byte][2]float64{
	'1': {697, 1209}, '2': {697, 1336}, '3': {697, 1477}, 'A': {697, 1633},
	'4': {770, 1209}, '5': {770, 1336}, '6': {770, 1477}, 'B': {770, 1633},
	'7': {852, 1209}, '8': {852, 1336}, '9': {852, 1477}, 'C': {852, 1633},
	'*': {941, 1209}, '0': {941, 1336}, '#': {941, 1477}, 'D': {941, 1633},
}
