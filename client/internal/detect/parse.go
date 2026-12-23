package detect

import (
	"encoding/json"
	"strconv"
	"strings"
)

// consentStorePath turns a key name of the Windows microphone consent store
// ("C:#Program Files#Google#Chrome#Application#chrome.exe") into a path.
func consentStorePath(key string) string {
	return strings.ReplaceAll(key, "#", `\`)
}

// parsePactl reads `pactl -f json list source-outputs`: the streams that are
// recording from a PulseAudio/PipeWire source.
func parsePactl(b []byte) ([]MicUser, error) {
	var outputs []struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(b, &outputs); err != nil {
		return nil, err
	}
	var users []MicUser
	for _, o := range outputs {
		str := func(k string) string { s, _ := o.Properties[k].(string); return s }
		pid, _ := strconv.Atoi(str("application.process.id"))
		name := str("application.process.binary")
		if name == "" {
			name = str("application.name")
		}
		users = append(users, MicUser{PID: pid, Name: normalize(name)})
	}
	return users, nil
}

// signal wakes the detector; one pending wake-up is enough.
func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
