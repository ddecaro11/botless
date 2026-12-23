package ondevice

import (
	"fmt"

	"golang.org/x/sys/windows/registry"
)

// gpu reads the dedicated memory the display drivers declare.
func gpu() (name string, gb int) {
	const class = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}\`
	for i := range 8 {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, class+fmt.Sprintf("%04d", i), registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		if n, _, err := k.GetIntegerValue("HardwareInformation.qwMemorySize"); err == nil && int(n>>30) > gb {
			gb = int(n >> 30)
			name, _, _ = k.GetStringValue("DriverDesc")
		}
		k.Close()
	}
	return name, gb
}
