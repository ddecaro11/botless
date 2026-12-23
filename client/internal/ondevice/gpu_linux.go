package ondevice

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func gpu() (string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output(); err == nil {
		line, _, _ := strings.Cut(string(out), "\n")
		if name, mb, ok := strings.Cut(line, ", "); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(mb))
			return name, (n + 512) / 1024
		}
	}
	files, _ := filepath.Glob("/sys/class/drm/card*/device/mem_info_vram_total")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); n > 1<<30 {
			return "AMD", int(n >> 30)
		}
	}
	return "", 0
}
