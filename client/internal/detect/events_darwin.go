//go:build darwin

package detect

/*
int botless_detect_listen(void);
*/
import "C"

import (
	"context"
	"sync"
)

var (
	coreAudioOnce    sync.Once
	coreAudioOK      bool
	coreAudioChanged = make(chan struct{}, 1)
)

// botlessDetectChanged is called by Core Audio on its own thread.
//
//export botlessDetectChanged
func botlessDetectChanged() { signal(coreAudioChanged) }

func listenCoreAudio(context.Context) <-chan struct{} {
	coreAudioOnce.Do(func() { coreAudioOK = C.botless_detect_listen() == 0 })
	if !coreAudioOK {
		return nil // macOS 13 or older: polling only
	}
	return coreAudioChanged
}
