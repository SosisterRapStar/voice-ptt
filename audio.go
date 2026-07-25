package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
)

const sampleRate = 16000

// recorder wraps a running arecord process capturing raw S16_LE mono 16 kHz
// PCM to an in-memory buffer.
type recorder struct {
	cmd  *exec.Cmd
	buf  *lockedBuffer
	once sync.Once
}

// lockedBuffer lets os/exec's copier goroutine write while we stay safe to read
// after Wait returns. It also tracks the peak level of the most recent chunk,
// which is what the on-screen meter displays.
type lockedBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	peak atomic.Uint32 // float32 bits of the last chunk's peak amplitude
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.peak.Store(math.Float32bits(chunkPeak(p)))

	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// level returns the peak amplitude of the most recently captured chunk, in
// [0, 1].
func (b *lockedBuffer) level() float32 {
	return math.Float32frombits(b.peak.Load())
}

// chunkPeak finds the loudest sample in a raw S16_LE buffer.
func chunkPeak(p []byte) float32 {
	var peak int16
	for i := 0; i+1 < len(p); i += 2 {
		v := int16(binary.LittleEndian.Uint16(p[i : i+2]))
		if v < 0 {
			v = -v // -32768 overflows to itself, which still reads as loud
		}
		if v > peak {
			peak = v
		}
	}
	return float32(peak) / 32768.0
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Bytes()
}

// startRecording launches arecord writing raw PCM to stdout. device may be
// empty to use the ALSA default.
func startRecording(device string) (*recorder, error) {
	// A 1600-frame period (100 ms) makes arecord flush ten times a second.
	// Without it the pipe delivers second-long chunks and the level meter
	// updates in visible steps.
	args := []string{"-q", "-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw",
		"--period-size=1600"}
	if device != "" {
		args = append(args, "-D", device)
	}
	args = append(args, "-")

	cmd := exec.Command("arecord", args...)
	buf := &lockedBuffer{}
	cmd.Stdout = buf
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start arecord: %w", err)
	}
	return &recorder{cmd: cmd, buf: buf}, nil
}

// level reports the current input peak, for the on-screen meter.
func (r *recorder) level() float32 {
	return r.buf.level()
}

// stop terminates arecord and returns the captured audio as normalized float32
// samples. It is safe to call more than once.
func (r *recorder) stop() []float32 {
	r.once.Do(func() {
		// SIGINT lets arecord flush and exit cleanly; SIGKILL would risk
		// losing the tail of the utterance still sitting in its buffer.
		_ = r.cmd.Process.Signal(syscall.SIGINT)
		_ = r.cmd.Wait()
	})
	return pcmS16ToFloat32(r.buf.Bytes())
}

// pcmS16ToFloat32 converts signed 16-bit little-endian PCM into float32
// samples normalized to [-1, 1], which is what faster-whisper-go expects.
func pcmS16ToFloat32(data []byte) []float32 {
	n := len(data) / 2
	samples := make([]float32, n)
	for i := range n {
		v := int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2]))
		samples[i] = float32(v) / 32768.0
	}
	return samples
}

// readWavS16Mono16k reads a PCM WAV file (S16_LE, mono, 16 kHz) and returns
// normalized float32 samples. Used by -bench; the library does not parse WAV.
func readWavS16Mono16k(path string) ([]float32, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, fmt.Errorf("not a valid WAV file")
	}

	pos := 12
	for pos+8 <= len(data) {
		chunkID := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		body := data[pos+8:]
		if chunkID == "data" {
			if chunkSize > len(body) {
				chunkSize = len(body)
			}
			return pcmS16ToFloat32(body[:chunkSize]), nil
		}
		pos += 8 + chunkSize
		if chunkSize%2 == 1 {
			pos++
		}
	}
	return nil, fmt.Errorf("no data chunk found")
}

// peakLevel returns the loudest absolute sample, used to detect a dead mic.
func peakLevel(samples []float32) float32 {
	var peak float32
	for _, s := range samples {
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	return peak
}
