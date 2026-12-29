package main

import (
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// doorDeadlinesDocument declares the three contribution doors with every
// deadline their options carry. Each value differs from its default, which the
// test checks against doorDefaultsDocument rather than trusting this comment.
// cmafIngest's readTimeout is "0s" because a non-zero one beside a non-zero
// sourceIdleTimeout is refused at load (dev-1152).
const doorDeadlinesDocument = `listeners: {
	srt: {port: 6000, readHeaderTimeout: "11s", readTimeout: "31s", idleTimeout: "6s"}
	rtmp: {port: 1935, readHeaderTimeout: "12s", writeTimeout: "7s", idleTimeout: "9s"}
	cmafIngest: {host: "127.0.0.1", port: 9000, readTimeout: "0s", sourceIdleTimeout: "13s"}
}
`

// doorDefaultsDocument declares the same three doors and none of their deadlines.
const doorDefaultsDocument = `listeners: {
	srt: port: 6000
	rtmp: port: 1935
	cmafIngest: {host: "127.0.0.1", port: 9000}
}
`

// doorDeadlines is every deadline a document hands the three doors, read off
// the options serve builds each door with.
func doorDeadlines(t *testing.T, document string) map[string]time.Duration {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading %q: %v", document, err)
	}
	clock := timing.NewScriptedClock(srtDoorEpoch)
	health := monitor.NewHealth(clock)
	logger := slog.New(slog.DiscardHandler)

	srt := srtDoorOptions(config.NewStore(cfg), cfg.Listeners.SRT, nil, clock, health, logger)
	rtmp := ertmpDoorOptions(cfg.Listeners.RTMP, &ertmpKeyring{}, clock, health, logger)
	cmaf := cmafIngestOptions(cfg.Listeners.CMAFIngest, nil, nil, clock, health, logger)
	deadlines := map[string]time.Duration{
		"listeners.srt.readHeaderTimeout":        srt.ReadHeaderTimeout,
		"listeners.srt.idleTimeout":              srt.IdleTimeout,
		"listeners.rtmp.readHeaderTimeout":       rtmp.ReadHeaderTimeout,
		"listeners.rtmp.writeTimeout":            rtmp.WriteTimeout,
		"listeners.rtmp.idleTimeout":             rtmp.IdleTimeout,
		"listeners.cmafIngest.sourceIdleTimeout": cmaf.SourceIdleTimeout,
	}
	// The SRT door's readTimeout is an override with no default (dev-2677 row
	// 11): absent, it is absent here too, and each route takes its channel's
	// lossTimeout.
	if srt.ReadTimeout != nil {
		deadlines["listeners.srt.readTimeout"] = *srt.ReadTimeout
	}
	return deadlines
}

// TestADocumentsDoorDeadlinesReachTheDoors is dev-1166: each door deadline is a
// copy from the document into the door's options in serve.go, and no door
// says what it was given, so a copy that dropped one left the door on the
// library's or the door's own default with nothing failing. An SRT door that
// lost readTimeout keeps a stalled-capture encoder's session open, and the
// channel off filler, for as long as the encoder keeps the session alive.
//
// The defaults arm is what makes the declared one an assertion: a declared
// value that equalled its default would pass with the copy deleted.
func TestADocumentsDoorDeadlinesReachTheDoors(t *testing.T) {
	declared := doorDeadlines(t, doorDeadlinesDocument)
	defaults := doorDeadlines(t, doorDefaultsDocument)
	want := map[string]time.Duration{
		"listeners.srt.readHeaderTimeout":        11 * time.Second,
		"listeners.srt.readTimeout":              31 * time.Second,
		"listeners.srt.idleTimeout":              6 * time.Second,
		"listeners.rtmp.readHeaderTimeout":       12 * time.Second,
		"listeners.rtmp.writeTimeout":            7 * time.Second,
		"listeners.rtmp.idleTimeout":             9 * time.Second,
		"listeners.cmafIngest.sourceIdleTimeout": 13 * time.Second,
	}
	if read, set := defaults["listeners.srt.readTimeout"]; set {
		t.Errorf("a document that writes no listeners.srt.readTimeout builds a door overriding every "+
			"channel's lossTimeout with %s", read)
	}
	for field, value := range want {
		if got := declared[field]; got != value {
			t.Errorf("a document declaring %s: %s builds a door given %s", field, value, got)
		}
		if defaults[field] == value {
			t.Errorf("%s: %s is its default, so this row cannot tell the copy from its absence", field, value)
		}
	}
}
