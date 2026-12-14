//go:build darwin

#include "botless_audio.h"
#include "_cgo_export.h"

// Bridges the exported Go callback into the Swift capture.
int32_t botless_go_tap_start(uintptr_t handle, char *err, int32_t errlen) {
    return botless_tap_start(botlessSystemAudio, handle, err, errlen);
}
