package chunker

import (
	"encoding/binary"
	"errors"
)

// EncodeWAV wraps 16 kHz mono s16le samples in a 44-byte RIFF/WAVE header.
func EncodeWAV(samples []int16, sampleRate int) []byte {
	dataLen := len(samples) * 2
	b := make([]byte, 44+dataLen)
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+dataLen))
	copy(b[8:], "WAVE")
	copy(b[12:], "fmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)                   // fmt chunk size
	binary.LittleEndian.PutUint16(b[20:], 1)                    // PCM
	binary.LittleEndian.PutUint16(b[22:], 1)                    // mono
	binary.LittleEndian.PutUint32(b[24:], uint32(sampleRate))   // sample rate
	binary.LittleEndian.PutUint32(b[28:], uint32(sampleRate*2)) // byte rate
	binary.LittleEndian.PutUint16(b[32:], 2)                    // block align
	binary.LittleEndian.PutUint16(b[34:], 16)                   // bits per sample
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(dataLen))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(s))
	}
	return b
}

// DecodeWAV returns the samples of a WAV produced by EncodeWAV.
func DecodeWAV(b []byte) (samples []int16, sampleRate int, err error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" || string(b[36:40]) != "data" {
		return nil, 0, errors.New("chunker: not a canonical WAV")
	}
	sampleRate = int(binary.LittleEndian.Uint32(b[24:]))
	n := int(binary.LittleEndian.Uint32(b[40:])) / 2
	if 44+2*n > len(b) {
		return nil, 0, errors.New("chunker: truncated WAV")
	}
	samples = make([]int16, n)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(b[44+2*i:]))
	}
	return samples, sampleRate, nil
}
