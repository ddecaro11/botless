package transcript

import (
	"fmt"
	"strings"

	"github.com/ddecaro11/botless/core/meeting"
)

// Clock formats milliseconds as 03:21 or 1:03:21.
func Clock(ms int64) string {
	s := ms / 1000
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

// Text is the plain transcript, one paragraph per segment.
func Text(t meeting.Transcript) string {
	var b strings.Builder
	for _, s := range t.Segments {
		fmt.Fprintf(&b, "[%s] %s: %s\n", Clock(s.StartMs), s.Speaker.Name(), s.Text)
	}
	return b.String()
}

func stamp(ms int64, sep string) string {
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3600000, ms/60000%60, ms/1000%60, sep, ms%1000)
}

// SRT subtitles.
func SRT(t meeting.Transcript) string {
	var b strings.Builder
	for i, s := range t.Segments {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s: %s\n\n", i+1, stamp(s.StartMs, ","), stamp(s.EndMs, ","), s.Speaker.Name(), s.Text)
	}
	return b.String()
}

// VTT subtitles.
func VTT(t meeting.Transcript) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	for _, s := range t.Segments {
		fmt.Fprintf(&b, "%s --> %s\n<v %s>%s\n\n", stamp(s.StartMs, "."), stamp(s.EndMs, "."), r.Replace(s.Speaker.Name()), r.Replace(s.Text))
	}
	return b.String()
}
