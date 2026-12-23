package ondevice

import (
	"runtime"

	"github.com/shirou/gopsutil/v4/mem"
)

// Hardware of this computer, as far as models care.
type Hardware struct {
	RAM          int    `json:"ram_gb"`
	Cores        int    `json:"cores"`
	GPU          string `json:"gpu,omitempty"`
	VRAM         int    `json:"vram_gb"` // on Apple Silicon, the share of memory the GPU may use
	AppleModel   bool   `json:"apple_intelligence"`
	NeuralEngine bool   `json:"neural_engine"`
}

// Detect reads the hardware.
func Detect() Hardware {
	h := Hardware{Cores: runtime.NumCPU()}
	if v, err := mem.VirtualMemory(); err == nil {
		h.RAM = int((v.Total + 1<<29) >> 30)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		h.GPU, h.VRAM, h.NeuralEngine = "Apple Silicon", h.RAM*2/3, true
	} else {
		h.GPU, h.VRAM = gpu()
	}
	h.AppleModel = AppleAvailable()
	return h
}

// Strong says that processing on the device is quick enough to be the
// automatic choice.
func (h Hardware) Strong() bool {
	return h.RAM >= 15 && (h.AppleModel || h.VRAM >= 6)
}

// Recommend picks the largest language model that runs well here.
func (h Hardware) Recommend(list []Model) (Model, bool) {
	best, ok := Model{}, false
	for _, m := range list {
		if m.RAM > h.RAM || m.Kind == KindLLM && h.VRAM > 0 && m.Size()>>30+1 > int64(h.VRAM) || h.VRAM == 0 && m.Size() > 4<<30 {
			continue
		}
		if !ok || m.Size() > best.Size() {
			best, ok = m, true
		}
	}
	return best, ok
}
