//go:build !windows

package ondevice

import "os/exec"

// The shell waits for the program and, when its input closes, kills it. That
// happens on purpose or because Botless died, however it died.
const guardScript = `exec 3<&0
"$@" </dev/null 3<&- &
p=$!
(cat <&3 >/dev/null; kill -9 $p) 2>/dev/null &
exec 3<&-
wait $p`

// launch starts a program that cannot outlive Botless and returns how to stop
// it.
func launch(cmd *exec.Cmd) (stop func(), err error) {
	cmd.Args = append([]string{"sh", "-c", guardScript, "sh", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = "/bin/sh"
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() { _ = in.Close() }, nil
}
