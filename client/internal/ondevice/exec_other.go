//go:build !windows

package ondevice

import "os/exec"

func hideWindow(*exec.Cmd) {}
