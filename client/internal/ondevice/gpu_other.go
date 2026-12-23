//go:build !linux && !windows

package ondevice

func gpu() (string, int) { return "", 0 }
