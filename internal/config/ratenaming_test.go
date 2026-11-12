package config

import (
	"fmt"
	"strings"
	"testing"
)

// Concern: the loader's rate-naming refusal (#1873): a millisecond clock with no
// declared rate is refused where the stage would stop, judged at the slowest rate
// the clock waits for. internal/timing's ratenaming_test.go holds the stage's side.

// The refusal's own text is the golden case ertmp-rate-naming-past-held. This
// holds where it falls (#1873): a millisecond clock with no declared rate is
// judged at 23.976 fps, where three video legs and three AAC tracks hold 532,
// past DefaultMaxHeld's 512, and two hold 415. An audio track that declares
// ac3 is counted at AC-3's 1536-sample frame, so four hold 493 and load where
// four undeclared tracks, counted as AAC, are refused (user 2026-11-11).
func TestTheRateNamingRefusalFallsWhereTheStageWouldStop(t *testing.T) {
	for _, c := range []struct {
		name     string
		address  string
		audio    int
		declared bool
		ac3      bool
		refused  bool
	}{
		{"3v+4a on eRTMP", `transport: "ertmp", app: "%s"`, 4, false, false, true},
		{"3v+3a on eRTMP", `transport: "ertmp", app: "%s"`, 3, false, false, true},
		{"3v+2a on eRTMP", `transport: "ertmp", app: "%s"`, 2, false, false, false},
		// A declared frameRate is used at once (TIME-3): there is no rate to name.
		{"3v+4a on eRTMP, format declared", `transport: "ertmp", app: "%s"`, 4, true, false, false},
		{"3v+4a declared ac3 on eRTMP", `transport: "ertmp", app: "%s"`, 4, false, true, false},
		{"3v+5a declared ac3 on eRTMP", `transport: "ertmp", app: "%s"`, 5, false, true, true},
		// The decision covers a millisecond clock only; the 90 kHz shape is #1884.
		{"3v+4a on SRT", `transport: "srt", mode: "listener", streamid: "news/%s"`, 4, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(ladder(c.address, c.audio, c.declared, c.ac3))))
			if refused := err != nil && strings.Contains(err.Error(), "rate-naming-past-held"); refused != c.refused {
				t.Errorf("refused as rate-naming-past-held = %v, want %v (err: %v)", refused, c.refused, err)
			}
			if !c.refused && err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

// ladder is a channel of three video renditions and audio tracks, declared
// ac3 when ac3 is set, one publish per video and audio pair as the eRTMP door
// takes them, the extra audio tracks one to an input of their own.
func ladder(address string, audio int, declared, ac3 bool) string {
	var b strings.Builder
	b.WriteString("listeners: rtmp: {port: 1935, streamKeyRef: file: \"/run/secrets/rtmp-key\"}\nlisteners: srt: {host: \"127.0.0.1\", port: 9000}\n")
	if declared {
		b.WriteString("channels: news: {frameRate: \"30000/1001\", segmentDuration: \"2.002s\"}\n")
	}
	resolution, channels := "", ""
	if declared {
		resolution, channels = `, resolution: "1280x720"`, ", channels: 2"
	}
	if ac3 {
		channels += `, codec: "ac3"`
	}
	for i := range max(3, audio) {
		input := fmt.Sprintf("in%d", i)
		var tracks []string
		if i < 3 {
			tracks = append(tracks, fmt.Sprintf(`{name: "v%d", kind: "video", bandwidth: 3_000_000%s}`, i, resolution))
		}
		if i < audio {
			tracks = append(tracks, fmt.Sprintf(`{name: "a%d", kind: "audio", bandwidth: 128_000%s}`, i, channels))
		}
		fmt.Fprintf(&b, "channels: news: inputs: %s: {address: {%s}, tracks: [%s]}\n",
			input, fmt.Sprintf(address, input), strings.Join(tracks, ", "))
	}
	return b.String()
}
