// Package wav reads and writes the only audio format Botless exchanges: mono
// 16-bit PCM in a RIFF container.
package wav

import (
	"encoding/binary"
	"errors"
	"math"
)

// Rate is the sample rate used everywhere.
const Rate = 16000

// ErrFormat is returned for anything that is not mono 16-bit PCM at 16 kHz.
var ErrFormat = errors.New("wav: not 16 kHz mono 16-bit PCM")

// Encode wraps samples in a WAV file.
func Encode(pcm []int16) []byte {
	n := len(pcm) * 2
	b := make([]byte, 44+n)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+n))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], Rate)
	binary.LittleEndian.PutUint32(b[28:], Rate*2)
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(n))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(s))
	}
	return b
}

// Decode returns the samples of a WAV file. Unknown RIFF chunks are skipped.
func Decode(b []byte) ([]int16, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, ErrFormat
	}
	okFormat := false
	for p := 12; p+8 <= len(b); {
		id := string(b[p : p+4])
		size := int(binary.LittleEndian.Uint32(b[p+4:]))
		body := b[p+8:]
		if size < 0 || size > len(body) {
			size = len(body)
		}
		body = body[:size]
		switch id {
		case "fmt ":
			if size < 16 || binary.LittleEndian.Uint16(body) != 1 || binary.LittleEndian.Uint16(body[2:]) != 1 ||
				binary.LittleEndian.Uint32(body[4:]) != Rate || binary.LittleEndian.Uint16(body[14:]) != 16 {
				return nil, ErrFormat
			}
			okFormat = true
		case "data":
			if !okFormat {
				return nil, ErrFormat
			}
			pcm := make([]int16, size/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(body[2*i:]))
			}
			return pcm, nil
		}
		p += 8 + size + size%2
	}
	return nil, ErrFormat
}

// Float converts samples to the [-1,1] range the models want.
func Float(pcm []int16) []float32 {
	out := make([]float32, len(pcm))
	for i, s := range pcm {
		out[i] = float32(s) / 32768
	}
	return out
}

// RMS is the level of the samples, between 0 and 1.
func RMS(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var sum float64
	for _, s := range pcm {
		f := float64(s) / 32768
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

// Ms converts a number of samples to milliseconds.
func Ms(samples int) int64 { return int64(samples) * 1000 / Rate }

// Samples converts milliseconds to a number of samples.
func Samples(ms int64) int { return int(ms * Rate / 1000) }
