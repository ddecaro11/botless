// C interface of the Swift system-audio capture (Core Audio process tap).
#pragma once
#include <stdint.h>

// Called on a Core Audio thread with 16 kHz mono s16 samples.
typedef void (*botless_audio_cb)(uintptr_t handle, int16_t *samples, int32_t count);

// Starts capturing the system output. Returns 0 on success; on failure writes
// a message into err (NUL-terminated, at most errlen bytes) and returns -1.
int32_t botless_tap_start(botless_audio_cb cb, uintptr_t handle, char *err, int32_t errlen);

// Stops the capture and releases the tap and the aggregate device.
void botless_tap_stop(void);
