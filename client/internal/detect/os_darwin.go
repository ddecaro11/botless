//go:build darwin

package detect

/*
#cgo LDFLAGS: -framework CoreAudio -framework CoreFoundation -framework CoreGraphics
#include <CoreAudio/CoreAudio.h>
#include <CoreFoundation/CoreFoundation.h>
#include <CoreGraphics/CoreGraphics.h>
#include <stdlib.h>

typedef struct { int pid; char bundle[256]; } botless_mic_user;

// Lists the processes capturing audio input, using the Core Audio process
// objects added in macOS 14. Returns the count, or -1 on error, -2 if the OS
// is too old.
static int botless_mic_users(botless_mic_user *out, int max) {
	if (__builtin_available(macOS 14.0, *)) {
		AudioObjectPropertyAddress addr = {
			kAudioHardwarePropertyProcessObjectList, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain };
		UInt32 size = 0;
		if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &addr, 0, NULL, &size) != noErr) return -1;
		int n = (int)(size / sizeof(AudioObjectID));
		if (n == 0) return 0;
		AudioObjectID *ids = malloc(size);
		if (ids == NULL) return -1;
		if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &addr, 0, NULL, &size, ids) != noErr) { free(ids); return -1; }
		n = (int)(size / sizeof(AudioObjectID));
		int count = 0;
		for (int i = 0; i < n && count < max; i++) {
			AudioObjectPropertyAddress a = {
				kAudioProcessPropertyIsRunningInput, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain };
			UInt32 running = 0, sz = sizeof(running);
			if (AudioObjectGetPropertyData(ids[i], &a, 0, NULL, &sz, &running) != noErr || !running) continue;
			pid_t pid = 0;
			sz = sizeof(pid);
			a.mSelector = kAudioProcessPropertyPID;
			if (AudioObjectGetPropertyData(ids[i], &a, 0, NULL, &sz, &pid) != noErr) continue;
			out[count].pid = (int)pid;
			out[count].bundle[0] = 0;
			CFStringRef bundle = NULL;
			sz = sizeof(bundle);
			a.mSelector = kAudioProcessPropertyBundleID;
			if (AudioObjectGetPropertyData(ids[i], &a, 0, NULL, &sz, &bundle) == noErr && bundle != NULL) {
				CFStringGetCString(bundle, out[count].bundle, sizeof(out[count].bundle), kCFStringEncodingUTF8);
				CFRelease(bundle);
			}
			count++;
		}
		free(ids);
		return count;
	}
	return -2;
}

typedef struct { int pid; char owner[128]; char title[512]; } botless_window;

// Lists on-screen windows with their titles. Titles are readable only with
// the Screen Recording permission: without it the function returns 0 and
// never prompts the user.
static int botless_windows(botless_window *out, int max) {
	if (__builtin_available(macOS 10.15, *)) {
		if (!CGPreflightScreenCaptureAccess()) return 0;
	}
	CFArrayRef list = CGWindowListCopyWindowInfo(
		kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID);
	if (list == NULL) return -1;
	int count = 0;
	CFIndex n = CFArrayGetCount(list);
	for (CFIndex i = 0; i < n && count < max; i++) {
		CFDictionaryRef w = (CFDictionaryRef)CFArrayGetValueAtIndex(list, i);
		CFStringRef title = (CFStringRef)CFDictionaryGetValue(w, kCGWindowName);
		if (title == NULL || CFStringGetLength(title) == 0) continue;
		CFStringRef owner = (CFStringRef)CFDictionaryGetValue(w, kCGWindowOwnerName);
		CFNumberRef pid = (CFNumberRef)CFDictionaryGetValue(w, kCGWindowOwnerPID);
		out[count].pid = 0;
		if (pid != NULL) CFNumberGetValue(pid, kCFNumberIntType, &out[count].pid);
		out[count].owner[0] = 0;
		if (owner != NULL) CFStringGetCString(owner, out[count].owner, sizeof(out[count].owner), kCFStringEncodingUTF8);
		CFStringGetCString(title, out[count].title, sizeof(out[count].title), kCFStringEncodingUTF8);
		count++;
	}
	CFRelease(list);
	return count;
}
*/
import "C"

import (
	"context"
	"errors"
)

const maxEntries = 64

func platformMicUsers(ctx context.Context) ([]MicUser, error) {
	var buf [maxEntries]C.botless_mic_user
	n := int(C.botless_mic_users(&buf[0], maxEntries))
	switch {
	case n == -2:
		return nil, errors.New("detect: microphone usage needs macOS 14 or later")
	case n < 0:
		return nil, errors.New("detect: Core Audio process list unavailable")
	}
	users := make([]MicUser, 0, n)
	for i := 0; i < n; i++ {
		pid := int(buf[i].pid)
		users = append(users, MicUser{
			PID:      pid,
			BundleID: C.GoString(&buf[i].bundle[0]),
			Name:     processName(ctx, pid),
		})
	}
	return users, nil
}

func platformWindowTitles(context.Context) ([]Window, error) {
	buf := make([]C.botless_window, maxEntries)
	n := int(C.botless_windows(&buf[0], maxEntries))
	if n < 0 {
		return nil, errors.New("detect: window list unavailable")
	}
	out := make([]Window, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Window{
			PID: int(buf[i].pid), Owner: C.GoString(&buf[i].owner[0]), Title: C.GoString(&buf[i].title[0]),
		})
	}
	return out, nil
}

// platformChanges registers Core Audio listeners (detect_darwin.c) that fire
// when a process appears or starts/stops capturing input. They live as long
// as the app.
func platformChanges(ctx context.Context) <-chan struct{} {
	return listenCoreAudio(ctx)
}
