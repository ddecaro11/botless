//go:build windows

package detect

import (
	"context"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/go-ole/go-ole"
)

// WASAPI interfaces used to list the capture sessions of every microphone.
var (
	clsidMMDeviceEnumerator  = ole.NewGUID("{BCDE0395-E52F-467C-8E3D-C4579291692E}")
	iidIMMDeviceEnumerator   = ole.NewGUID("{A95664D2-9614-4F35-A746-DE8DB63617E6}")
	iidIAudioSessionManager2 = ole.NewGUID("{77AA99A0-1BD6-484F-8BC7-2C654C9A9B6F}")
	iidIAudioSessionControl2 = ole.NewGUID("{BFB7FF88-7239-4FC9-8FA2-07C950BE9C6D}")
)

const (
	eCapture           = 1
	deviceStateActive  = 1
	clsctxAll          = 0x17
	sessionStateActive = 1

	// Method positions in each interface's vtable.
	enumeratorEnumAudioEndpoints = 3
	collectionGetCount           = 3
	collectionItem               = 4
	deviceActivate               = 3
	manager2GetSessionEnumerator = 5
	sessionsGetCount             = 3
	sessionsGetSession           = 4
	sessionGetState              = 3
	session2GetProcessID         = 14
)

// com calls a method of a COM object by its position in the vtable.
func com(obj *ole.IUnknown, method int, args ...uintptr) error {
	vtbl := *(**[32]uintptr)(unsafe.Pointer(obj))
	hr, _, _ := syscall.SyscallN(vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(obj))}, args...)...)
	if int32(hr) < 0 {
		return ole.NewError(hr)
	}
	return nil
}

func ptr[T any](p *T) uintptr { return uintptr(unsafe.Pointer(p)) }

// captureSessions lists the processes with an active capture session on any
// active microphone.
func captureSessions(ctx context.Context) ([]MicUser, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// S_FALSE (already initialized) comes back as an error but still needs
	// the matching CoUninitialize; RPC_E_CHANGED_MODE does not.
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		if oe, ok := err.(*ole.OleError); ok && oe.Code() == 1 {
			defer ole.CoUninitialize()
		}
	} else {
		defer ole.CoUninitialize()
	}

	enumerator, err := ole.CreateInstance(clsidMMDeviceEnumerator, iidIMMDeviceEnumerator)
	if err != nil {
		return nil, err
	}
	defer enumerator.Release()
	var devices *ole.IUnknown
	if err := com(enumerator, enumeratorEnumAudioEndpoints, eCapture, deviceStateActive, ptr(&devices)); err != nil {
		return nil, err
	}
	defer devices.Release()
	var n uint32
	if err := com(devices, collectionGetCount, ptr(&n)); err != nil {
		return nil, err
	}
	pids := map[uint32]bool{}
	for i := uint32(0); i < n; i++ {
		var dev *ole.IUnknown
		if com(devices, collectionItem, uintptr(i), ptr(&dev)) != nil {
			continue
		}
		deviceSessions(dev, pids)
		dev.Release()
	}
	users := make([]MicUser, 0, len(pids))
	for pid := range pids {
		users = append(users, MicUser{PID: int(pid), Name: processName(ctx, int(pid))})
	}
	return users, nil
}

func deviceSessions(dev *ole.IUnknown, pids map[uint32]bool) {
	var manager, sessions *ole.IUnknown
	if com(dev, deviceActivate, ptr(iidIAudioSessionManager2), clsctxAll, 0, ptr(&manager)) != nil {
		return
	}
	defer manager.Release()
	if com(manager, manager2GetSessionEnumerator, ptr(&sessions)) != nil {
		return
	}
	defer sessions.Release()
	var n int32
	if com(sessions, sessionsGetCount, ptr(&n)) != nil {
		return
	}
	for i := int32(0); i < n; i++ {
		var s *ole.IUnknown
		if com(sessions, sessionsGetSession, uintptr(i), ptr(&s)) != nil {
			continue
		}
		var state, pid uint32
		if com(s, sessionGetState, ptr(&state)) == nil && state == sessionStateActive {
			var s2 *ole.IUnknown
			if com(s, 0, ptr(iidIAudioSessionControl2), ptr(&s2)) == nil {
				if com(s2, session2GetProcessID, ptr(&pid)) == nil && pid != 0 {
					pids[pid] = true
				}
				s2.Release()
			}
		}
		s.Release()
	}
}
