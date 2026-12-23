//go:build darwin

// Core Audio listeners for "a process started or stopped using the
// microphone" (process objects, macOS 14+).
#include <CoreAudio/CoreAudio.h>
#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include "_cgo_export.h"

#define BOTLESS_MAX_PROCS 1024

static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static AudioObjectID watched[BOTLESS_MAX_PROCS];
static int nwatched = 0;

static OSStatus on_change(AudioObjectID obj, UInt32 n, const AudioObjectPropertyAddress *addrs, void *client);

// Adds a listener to every audio process not watched yet, and forgets the
// ones that are gone (their listeners die with the object).
static void watch_processes(void) {
	if (__builtin_available(macOS 14.0, *)) {
		AudioObjectPropertyAddress list = {
			kAudioHardwarePropertyProcessObjectList, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain };
		AudioObjectPropertyAddress input = {
			kAudioProcessPropertyIsRunningInput, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain };
		static AudioObjectID now[BOTLESS_MAX_PROCS];
		pthread_mutex_lock(&lock);
		UInt32 size = sizeof(now);
		if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &list, 0, NULL, &size, now) == noErr) {
			int n = (int)(size / sizeof(AudioObjectID));
			for (int i = 0; i < n; i++) {
				int known = 0;
				for (int j = 0; j < nwatched && !known; j++) known = watched[j] == now[i];
				if (!known) AudioObjectAddPropertyListener(now[i], &input, on_change, NULL);
			}
			memcpy(watched, now, (size_t)n * sizeof(AudioObjectID));
			nwatched = n;
		}
		pthread_mutex_unlock(&lock);
	}
}

static OSStatus on_change(AudioObjectID obj, UInt32 n, const AudioObjectPropertyAddress *addrs, void *client) {
	(void)n; (void)addrs; (void)client;
	if (obj == kAudioObjectSystemObject) watch_processes();
	botlessDetectChanged();
	return noErr;
}

int botless_detect_listen(void) {
	if (__builtin_available(macOS 14.0, *)) {
		AudioObjectPropertyAddress list = {
			kAudioHardwarePropertyProcessObjectList, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain };
		if (AudioObjectAddPropertyListener(kAudioObjectSystemObject, &list, on_change, NULL) != noErr) return -1;
		watch_processes();
		return 0;
	}
	return -2;
}
