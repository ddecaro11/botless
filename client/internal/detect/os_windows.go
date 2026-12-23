//go:build windows

package detect

import (
	"context"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func platformMicUsers(ctx context.Context) ([]MicUser, error) {
	if users, err := captureSessions(ctx); err == nil {
		return users, nil
	}
	return consentStoreUsers()
}

// Windows announces new capture sessions only through COM callbacks: reading
// the session list every few seconds costs little and is far simpler.
func platformChanges(context.Context) <-chan struct{} { return nil }

// The microphone privacy store is where Windows records which app uses the
// microphone; it drives the microphone icon in the taskbar. An app is using
// the microphone right now when its LastUsedTimeStop is 0.
const consentStore = `Software\Microsoft\Windows\CurrentVersion\CapabilityAccessManager\ConsentStore\microphone`

// consentStoreUsers is the fallback when WASAPI sessions cannot be read. It
// has no PIDs, and an app that crashed while recording stays "in use".
func consentStoreUsers() ([]MicUser, error) {
	root, err := registry.OpenKey(registry.CURRENT_USER, consentStore, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := root.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var users []MicUser
	for _, name := range names {
		if name == "NonPackaged" {
			// Desktop apps: one subkey per executable path, with # for \.
			np, err := registry.OpenKey(root, name, registry.ENUMERATE_SUB_KEYS)
			if err != nil {
				continue
			}
			exes, _ := np.ReadSubKeyNames(-1)
			for _, exe := range exes {
				if inUse(np, exe) {
					users = append(users, MicUser{Path: consentStorePath(exe)})
				}
			}
			np.Close()
			continue
		}
		// Store apps (new Teams, WhatsApp): the key is the package family name.
		if inUse(root, name) {
			users = append(users, MicUser{Path: name})
		}
	}
	return users, nil
}

func inUse(parent registry.Key, name string) bool {
	k, err := registry.OpenKey(parent, name, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	start, _, err1 := k.GetIntegerValue("LastUsedTimeStart")
	stop, _, err2 := k.GetIntegerValue("LastUsedTimeStop")
	return err1 == nil && err2 == nil && start > 0 && stop == 0
}

var (
	user32             = windows.NewLazySystemDLL("user32.dll")
	procGetWindowTextW = user32.NewProc("GetWindowTextW")
)

// platformWindowTitles lists visible top-level windows. Browsers put the
// active tab's title in the window title ("Meet - abc-defg-hij - Google Chrome").
func platformWindowTitles(ctx context.Context) ([]Window, error) {
	var windows_ []Window
	names := map[uint32]string{}
	cb := syscall.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		if !windows.IsWindowVisible(hwnd) {
			return 1
		}
		buf := make([]uint16, 512)
		n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n == 0 {
			return 1
		}
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &pid); err != nil {
			return 1
		}
		owner, ok := names[pid]
		if !ok {
			owner = processName(ctx, int(pid))
			names[pid] = owner
		}
		windows_ = append(windows_, Window{PID: int(pid), Owner: owner, Title: windows.UTF16ToString(buf[:n])})
		return 1
	})
	if err := windows.EnumWindows(cb, nil); err != nil {
		return nil, err
	}
	return windows_, nil
}
