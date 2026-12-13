package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fieldErrors loads document and returns its field errors by path, failing the
// test on any other kind of error.
func fieldErrors(t *testing.T, document string) map[string]string {
	t.Helper()
	_, err := Load(FromBytes("config.cue", []byte(document+"\n")))
	if err == nil {
		return nil
	}
	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("Load: %v (%T), want *config.Error", err, err)
	}
	out := map[string]string{}
	for _, f := range invalid.Fields {
		out[f.Path] = f.Msg
	}
	return out
}

// A live window shorter than three target durations is a playlist RFC 8216
// §6.2.2 forbids the server to produce, so the loader refuses it per channel,
// after the template layer (#514). The target is EXT-X-TARGETDURATION as
// internal/hls renders it — d rounded to the nearest second, never below one —
// so a fractional d is bounded by its rounded target, not by 3·d (#523). The
// playlist lists whole segments, so the bound is not 3T but ceil(3T/d)·d
// (#607), and its newest segment is the packaged-through watermark, which can
// trail the clock by timing.DeadlineGraceSegments, so the window carries those
// two on top (#662): (ceil(3T/d) + 2)·d. A window between the #607 bound and
// this one loaded before #662 and is refused now, and the refusal names the
// figure it wants. SIGHUP and the control API's validate and PUT all load
// through Load, so each refuses it the same way.
func TestAWindowThatCannotHoldThreeTargetDurationsOfWholeSegmentsIsRefused(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		least    string // the bound the refusal names, or empty when the window loads
	}{
		{"d 2s: three segments and the grace exactly", `channels: c: {segmentDuration: "2s", window: "10s"}`, ""},
		{"d 2s: just below", `channels: c: {segmentDuration: "2s", window: "9.9s"}`, "10s"},
		{"d 2s: three target durations, the #607 bound", `channels: c: {segmentDuration: "2s", window: "6s"}`, "10s"},
		{"d 1.6s: four segments and the grace", `channels: c: {segmentDuration: "1.6s", window: "9.6s"}`, ""},
		{"d 1.6s: four segments, the #607 bound", `channels: c: {segmentDuration: "1.6s", window: "6.4s"}`, "9.6s"},
		{"d 1.6s: above 3·d, below 3 × target", `channels: c: {segmentDuration: "1.6s", window: "5s"}`, "9.6s"},
		{"d 1.5s: four segments and the grace", `channels: c: {segmentDuration: "1.5s", window: "9s"}`, ""},
		{"d 1.5s: four whole segments, the #607 bound", `channels: c: {segmentDuration: "1.5s", window: "6s"}`, "9s"},
		{"d 1.4s: three segments and the grace", `channels: c: {segmentDuration: "1.4s", window: "7s"}`, ""},
		{"d 1.4s: three segments, the #607 bound", `channels: c: {segmentDuration: "1.4s", window: "4.2s"}`, "7s"},
		{"d 2.002s: three segments and the grace", `channels: c: {segmentDuration: "2.002s", window: "10.01s"}`, ""},
		{"d 2.002s: just below", `channels: c: {segmentDuration: "2.002s", window: "10.009s"}`, "10.01s"},
		{"d 2.002s: three segments, the #607 bound", `channels: c: {segmentDuration: "2.002s", window: "6.006s"}`, "10.01s"},
		{"d 6.006s: three segments and the grace", `channels: c: {segmentDuration: "6.006s", window: "30.03s"}`, ""},
		{"d 6.006s: three segments, the #607 bound", `channels: c: {segmentDuration: "6.006s", window: "18.018s"}`, "30.03s"},
		{"a window a template supplies", `templates: t: {segmentDuration: "4s", window: "12s"}
channels: c: template: "t"`, "20s"},
		{"a channel that overrides its template's window", `templates: t: {segmentDuration: "4s", window: "12s"}
channels: c: {template: "t", window: "20s"}`, ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["channels.c.window"]
			if want := each.least != ""; refused != want {
				t.Fatalf("refused = %v, want %v: %v", refused, want, errs)
			}
			if refused && !strings.Contains(msg, "must be at least "+each.least+",") {
				t.Errorf("the refusal does not name the bound %s: %q", each.least, msg)
			}
			if refused && !strings.Contains(msg, "RFC 8216 §6.2.2") {
				t.Errorf("the refusal does not cite the rule: %q", msg)
			}
			if refused && !strings.Contains(msg, "target duration") {
				t.Errorf("the refusal does not name the target duration it used: %q", msg)
			}
			if !refused && len(errs) != 0 {
				t.Errorf("an accepted window came with other errors: %v", errs)
			}
		})
	}
}

// A channel with thumbnails on lists whole sheets of its window in the image
// playlist (#1018), so its window takes the same RFC 8216 §6.2.2 bound on the
// sheet grid (#1162): timing.MinimumThumbnailWindow, ceil(3T/S)·S plus the
// grace's two segments, 94s at d = 2s and 121.6s at 3.2s. A written window below
// it is refused and the refusal names it; an unset one is that minimum, on a
// channel, through a template, and on the template itself, and /api/config
// shows it. A channel without thumbnails keeps the "60s" default. hlsWindow is
// not bounded by it: the image playlist is never capped (#1018).
func TestAThumbnailsWindowThatCannotHoldThreeTargetDurationsOfWholeSheetsIsRefused(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		least    string // the bound the refusal names, or empty when the window loads
	}{
		{"d 2s: at the minimum", `channels: c: {segmentDuration: "2s", thumbnails: true, window: "94s"}`, ""},
		{"d 2s: one segment below", `channels: c: {segmentDuration: "2s", thumbnails: true, window: "92s"}`, "1m34s"},
		{"d 2s: the 60s default written", `channels: c: {segmentDuration: "2s", thumbnails: true, window: "60s"}`, "1m34s"},
		{"d 3.2s: at the minimum", `channels: c: {segmentDuration: "3.2s", thumbnails: true, window: "121.6s"}`, ""},
		{"d 3.2s: one segment below", `channels: c: {segmentDuration: "3.2s", thumbnails: true, window: "118.4s"}`, "2m1.6s"},
		{"a window a template supplies", `templates: t: {segmentDuration: "2s", thumbnails: true, window: "60s"}
channels: c: template: "t"`, "1m34s"},
		{"thumbnails off below it", `channels: c: {segmentDuration: "2s", window: "60s"}`, ""},
		{"an hlsWindow below it", `channels: c: {segmentDuration: "2s", thumbnails: true, window: "94s", hlsWindow: "30s"}`, ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["channels.c.window"]
			if want := each.least != ""; refused != want {
				t.Fatalf("refused = %v, want %v: %v", refused, want, errs)
			}
			if refused && !strings.Contains(msg, "must be at least "+each.least+" with thumbnails on,") {
				t.Errorf("the refusal does not name the bound %s: %q", each.least, msg)
			}
			if refused && !strings.Contains(msg, "RFC 8216 §6.2.2") {
				t.Errorf("the refusal does not cite the rule: %q", msg)
			}
			if !refused && len(errs) != 0 {
				t.Errorf("an accepted window came with other errors: %v", errs)
			}
		})
	}
}

// With thumbnails on and window unset, the window is the derived minimum
// (#1162, decided 2026-10-19), whatever turns thumbnails on and whatever sets
// segmentDuration; with thumbnails off it is the schema's "60s".
func TestAThumbnailsChannelsUnsetWindowIsTheMinimum(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		want     time.Duration
		shown    string // as /api/config writes it
	}{
		{"d 2s", `channels: c: {segmentDuration: "2s", thumbnails: true}`, 94 * time.Second, "1m34s"},
		{"d 3.2s", `channels: c: {segmentDuration: "3.2s", thumbnails: true}`, 121600 * time.Millisecond, "2m1.6s"},
		{"the default segmentDuration", `channels: c: thumbnails: true`, 94 * time.Second, "1m34s"},
		{"thumbnails from a template", `templates: t: {segmentDuration: "3.2s", thumbnails: true}
channels: c: template: "t"`, 121600 * time.Millisecond, "2m1.6s"},
		{"thumbnails off", `channels: c: {segmentDuration: "2s"}`, time.Minute, "60s"},
		{"a template's thumbnails turned off", `templates: t: thumbnails: true
channels: c: {template: "t", thumbnails: false}`, time.Minute, "60s"},
		{"written", `channels: c: {segmentDuration: "2s", thumbnails: true, window: "12h"}`, 12 * time.Hour, "12h"},
	} {
		t.Run(each.name, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", []byte(each.document+"\n")))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := time.Duration(cfg.Channels["c"].Window); got != each.want {
				t.Errorf("window = %s, want %s", got, each.want)
			}
			var shown struct {
				Channels map[string]struct{ Window string }
			}
			if err := json.Unmarshal(cfg.EffectiveJSON(), &shown); err != nil {
				t.Fatalf("/api/config: %v", err)
			}
			if got := shown.Channels["c"].Window; got != each.shown {
				t.Errorf("/api/config shows window %q, want %q", got, each.shown)
			}
		})
	}
}

// On a node running with a disk tier, an unset window is 4h (#1523, the user's
// 2026-11-02 decisions): on a channel, through a template, and on the template
// itself, above the thumbnail minimum, and /api/config shows it. The tier that
// decides is the running one when the chain carries it, else the document's
// node.segdir, so a reload that adds a segdir to a RAM-only node keeps "60s",
// and one that drops it from a spilling node keeps 4h. A written window is kept.
func TestASpillingNodesUnsetWindowIsFourHours(t *testing.T) {
	const segdir = `node: {segdir: "/var/lib/open-origin/segments", segdirQuota: "64GiB"}` + "\n"
	ram, spills := false, true
	for _, each := range []struct {
		name     string
		document string
		running  *bool // the RunningTier layer, nil for none
		want     time.Duration
		shown    string // as /api/config writes it
	}{
		{"a segdir document", segdir + `channels: c: {}`, nil, 4 * time.Hour, "4h0m0s"},
		{"a segdir document, the tier running", segdir + `channels: c: {}`, &spills, 4 * time.Hour, "4h0m0s"},
		{"through a template", segdir + `templates: t: {}
channels: c: template: "t"`, nil, 4 * time.Hour, "4h0m0s"},
		{"with thumbnails on", segdir + `channels: c: {segmentDuration: "2s", thumbnails: true}`, nil, 4 * time.Hour, "4h0m0s"},
		{"written", segdir + `channels: c: window: "60s"`, nil, time.Minute, "60s"},
		{"a RAM-only document", `channels: c: {}`, nil, time.Minute, "60s"},
		{"a segdir document on a RAM-only node", segdir + `channels: c: {}`, &ram, time.Minute, "60s"},
		{"a RAM-only document on a spilling node", `channels: c: {}`, &spills, 4 * time.Hour, "4h0m0s"},
		{"thumbnails on a RAM-only node", segdir + `channels: c: {segmentDuration: "2s", thumbnails: true}`, &ram,
			94 * time.Second, "1m34s"},
	} {
		t.Run(each.name, func(t *testing.T) {
			sources := []Source{FromBytes("config.cue", []byte(each.document+"\n"))}
			if each.running != nil {
				sources = append(sources, RunningTier(*each.running))
			}
			cfg, err := Load(sources...)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := time.Duration(cfg.Channels["c"].Window); got != each.want {
				t.Errorf("window = %s, want %s", got, each.want)
			}
			var shown struct {
				Channels map[string]struct{ Window string }
			}
			if err := json.Unmarshal(cfg.EffectiveJSON(), &shown); err != nil {
				t.Fatalf("/api/config: %v", err)
			}
			if got := shown.Channels["c"].Window; got != each.shown {
				t.Errorf("/api/config shows window %q, want %q", got, each.shown)
			}
		})
	}
}

// hlsWindow is what the HLS media playlist lists when it is written (#1018),
// so it takes window's RFC 8216 §6.2.2 bound, and it lists no more than the
// node keeps, so it is refused above window. Either bound itself loads, and an
// unset hlsWindow is never refused: its default is derived (EffectiveHLSWindow).
func TestAnHLSWindowOutsideItsBoundsIsRefused(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		want     string // a fragment of the refusal, or empty when it loads
	}{
		{"unset", `channels: c: {segmentDuration: "2s", window: "10s"}`, ""},
		{"at window's bound", `channels: c: {segmentDuration: "2s", hlsWindow: "10s"}`, ""},
		{"just below window's bound", `channels: c: {segmentDuration: "2s", hlsWindow: "9.9s"}`,
			"must be at least 10s, got 9.9s: a live HLS playlist"},
		{"the refusal names hlsWindow", `channels: c: {segmentDuration: "2s", hlsWindow: "6s"}`,
			"so at every instant hlsWindow must hold the 3 segments"},
		{"written as zero", `channels: c: {segmentDuration: "2s", hlsWindow: "0s"}`,
			"must be a positive duration, got 0s"},
		{"written as zero in a template", `templates: t: {segmentDuration: "2s", hlsWindow: "0s"}
channels: c: {template: "t"}`, "must be a positive duration, got 0s"},
		{"below the bound at 2.002s", `channels: c: {segmentDuration: "2.002s", hlsWindow: "10.009s"}`,
			"must be at least 10.01s, got 10.009s"},
		{"equal to window", `channels: c: {segmentDuration: "2s", window: "60s", hlsWindow: "60s"}`, ""},
		{"above window", `channels: c: {segmentDuration: "2s", window: "60s", hlsWindow: "61s"}`,
			"must not be longer than window, got 1m1s against 1m0s"},
		{"above the default window", `channels: c: {segmentDuration: "2s", hlsWindow: "2m"}`,
			"must not be longer than window, got 2m0s against 1m0s"},
		{"negative", `channels: c: {segmentDuration: "2s", hlsWindow: "-30s"}`,
			"must be a positive duration"},
		{"above a template's window", `templates: t: {segmentDuration: "2s", window: "20s"}
channels: c: {template: "t", hlsWindow: "30s"}`, "must not be longer than window"},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["channels.c.hlsWindow"]
			if want := each.want != ""; refused != want {
				t.Fatalf("refused = %v, want %v: %v", refused, want, errs)
			}
			if refused && !strings.Contains(msg, each.want) {
				t.Errorf("the refusal = %q, want it to contain %q", msg, each.want)
			}
			if !refused && len(errs) != 0 {
				t.Errorf("an accepted hlsWindow came with other errors: %v", errs)
			}
		})
	}
}

// presentationDelay, when written, is the DASH documents' delay (the user,
// 2026-10-31): refused below 2·d, where a $Number$ client asks for positions not
// yet closed, and above window less one segment, past the $Number$ document's
// timeShiftBufferDepth, which is the window cut down to whole segments. Either
// bound itself loads, and an unset one is never refused: it is derived.
func TestAPresentationDelayOutsideItsBoundsIsRefused(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		want     string // a fragment of the refusal, or empty when it loads
	}{
		{"unset", `channels: c: {segmentDuration: "2s"}`, ""},
		{"at 2·d", `channels: c: {segmentDuration: "2s", presentationDelay: "4s"}`, ""},
		{"below 2·d", `channels: c: {segmentDuration: "2s", presentationDelay: "3.9s"}`,
			"must be at least 4s, twice segmentDuration, got 3.9s"},
		{"written as zero", `channels: c: {segmentDuration: "2s", presentationDelay: "0s"}`,
			"must be a positive duration, got 0s"},
		{"window less one segment", `channels: c: {segmentDuration: "2s", window: "60s", presentationDelay: "58s"}`, ""},
		{"equal to window", `channels: c: {segmentDuration: "2s", window: "60s", presentationDelay: "60s"}`,
			"must be at most window less one segmentDuration, 58s, got 1m0s"},
		{"below a template's 2·d", `templates: t: {segmentDuration: "3.2s"}
channels: c: {template: "t", presentationDelay: "6s"}`, "must be at least 6.4s"},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["channels.c.presentationDelay"]
			if want := each.want != ""; refused != want {
				t.Fatalf("refused = %v, want %v: %v", refused, want, errs)
			}
			if refused && !strings.Contains(msg, each.want) {
				t.Errorf("the refusal = %q, want it to contain %q", msg, each.want)
			}
			if !refused && len(errs) != 0 {
				t.Errorf("an accepted presentationDelay came with other errors: %v", errs)
			}
		})
	}
}

// An unset hlsWindow lists DefaultHLSWindowSegments segments, clamped to
// window, and a written one is what it says (#1018). /api/config is the CUE
// rendering, and the default is computed in Go, so it shows hlsWindow only when
// it is written.
func TestTheHLSWindowDefaultsToFifteenSegmentsClampedToTheWindow(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		want     time.Duration
	}{
		{"2s and the default window", `channels: c: {segmentDuration: "2s"}`, 30 * time.Second},
		{"3.2s and a long window", `channels: c: {segmentDuration: "3.2s", window: "12h"}`, 48 * time.Second},
		{"a window shorter than fifteen segments", `channels: c: {segmentDuration: "2s", window: "20s"}`, 20 * time.Second},
		{"written", `channels: c: {segmentDuration: "2s", hlsWindow: "40s"}`, 40 * time.Second},
	} {
		t.Run(each.name, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", []byte(each.document+"\n")))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Channels["c"].EffectiveHLSWindow(); got != each.want {
				t.Errorf("EffectiveHLSWindow = %s, want %s", got, each.want)
			}
			written := strings.Contains(each.document, "hlsWindow")
			if shown := strings.Contains(string(cfg.EffectiveJSON()), `"hlsWindow"`); shown != written {
				t.Errorf("/api/config shows hlsWindow = %v, want %v (written = %v)", shown, written, written)
			}
		})
	}
}

// A segmentDuration below 1s is refused per channel, after the template layer
// (#567): $Number$ is the grid position since 1970 and DASH's @startNumber is
// 32 bits, so a Configuration minted on a 0.4s grid today has a manifest.mpd
// that cannot be rendered. The refusal names the field, the floor and why.
func TestASegmentDurationBelowOneSecondIsRefused(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		refused  []string
	}{
		{"d 0.4s", `channels: c: {segmentDuration: "0.4s", chunkDuration: "200ms", window: "3s"}`,
			[]string{"channels.c.segmentDuration"}},
		{"d 999ms", `channels: c: {segmentDuration: "999ms", window: "3s"}`,
			[]string{"channels.c.segmentDuration"}},
		{"d 1s, the floor", `channels: c: {segmentDuration: "1s", window: "5s"}`, nil},
		{"d 0.4s on a template, refused on every channel that uses it",
			`templates: t: {segmentDuration: "0.4s", chunkDuration: "200ms", window: "3s"}
channels: {a: template: "t", b: template: "t", c: {}}`,
			[]string{"channels.a.segmentDuration", "channels.b.segmentDuration"}},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if len(errs) != len(each.refused) {
				t.Fatalf("errors = %v, want exactly %v", errs, each.refused)
			}
			for _, path := range each.refused {
				msg, refused := errs[path]
				if !refused {
					t.Fatalf("%s was not refused: %v", path, errs)
				}
				for _, want := range []string{"at least 1s", "@startNumber", "32-bit", "2106"} {
					if !strings.Contains(msg, want) {
						t.Errorf("%s: the refusal does not say %q: %q", path, want, msg)
					}
				}
			}
		})
	}
}

// A segmentDuration of whole frames that is no whole number of 48000 ticks is
// refused when the channel declares its rate and an audio track (#744). 2.1021 s
// is 63 frames at 30000/1001, so the whole-frames check passes it, and the node's
// audio restatement of the grid then fails the channel at runtime. 2.002 s (60
// frames) is whole at both. A channel with no audio track has no track at 48000,
// and a channel with no declared rate gives the loader nothing to judge — the
// runtime refusal is that channel's floor (TestAChannelWhoseSegmentAudioCannotHold
// FailsNamingTheTimescale in internal/channel).
func TestASegmentDurationNoAudioTrackCanHoldIsRefused(t *testing.T) {
	document := func(rate, d string, audio bool) string {
		frameRate, resolution, channels := "", "", ""
		if rate != "" {
			frameRate = fmt.Sprintf("frameRate: %q\n", rate)
			resolution, channels = `, resolution: "1920x1080"`, ", channels: 2"
		}
		tracks := `{name: "v", kind: "video", codec: "avc", bandwidth: 5_000_000` + resolution + `}`
		if audio {
			tracks += `, {name: "a", kind: "audio", codec: "aac", bandwidth: 128_000` + channels + `}`
		}
		return fmt.Sprintf(`channels: c: {
%ssegmentDuration: %q
window: "30s"
inputs: main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [%s]}
}`, frameRate, d, tracks)
	}
	for _, each := range []struct {
		name     string
		document string
		refused  bool
	}{
		{"2.1021s at 30000/1001 with audio", document("30000/1001", "2.1021s", true), true},
		{"2.3023s at 30000/1001 with audio", document("30000/1001", "2.3023s", true), true},
		{"1.1011s at 60000/1001 with audio", document("60000/1001", "1.1011s", true), true},
		{"2.002s at 30000/1001 with audio", document("30000/1001", "2.002s", true), false},
		{"2.1021s at 30000/1001, video only", document("30000/1001", "2.1021s", false), false},
		{"2.1021s with the rate undeclared", document("", "2.1021s", true), false},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["channels.c.segmentDuration"]
			if refused != each.refused || len(errs) != btoi(each.refused) {
				t.Fatalf("errors = %v, want segmentDuration refused: %v", errs, each.refused)
			}
			if !refused {
				return
			}
			for _, want := range []string{"48000", "use "} {
				if !strings.Contains(msg, want) {
					t.Errorf("the refusal does not say %q: %q", want, msg)
				}
			}
		})
	}
}

// The d a segmentDuration refusal offers is one the loader accepts when typed
// back, for a channel with audio too (#881). At 30000/1001 the next whole-frame d
// past 2.1 s is 2.1021 s, which is no whole number of 48000 ticks; the offer is
// the nearest d whole at both, 2.002 s.
func TestTheSegmentDurationARefusalOffersIsAccepted(t *testing.T) {
	document := func(d string) string {
		return fmt.Sprintf(`channels: c: {
frameRate: "30000/1001"
segmentDuration: %q
window: "30s"
inputs: main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [
	{name: "v", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"},
	{name: "a", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
]}
}`, d)
	}
	offered := regexp.MustCompile(`use (\S+?),? `)
	for _, d := range []string{"2.1s", "2.1021s", "2.3023s", "5s", "2s"} {
		t.Run(d, func(t *testing.T) {
			msg, refused := fieldErrors(t, document(d))["channels.c.segmentDuration"]
			if !refused {
				t.Fatalf("%s at 30000/1001 with audio was not refused", d)
			}
			match := offered.FindStringSubmatch(msg + " ")
			if match == nil {
				t.Fatalf("the refusal offers no d: %q", msg)
			}
			if errs := fieldErrors(t, document(match[1])); errs != nil {
				t.Errorf("%s is refused and offers %s, which is refused in turn: %v", d, match[1], errs)
			}
			if d == "2.1s" && match[1] != "2.002s" {
				t.Errorf("2.1s offers %s, want 2.002s, the nearest d whole in frames and at 48000", match[1])
			}
		})
	}
}

// A segmentDuration whose ticks are no multiple of three is refused, with or
// without audio, and the d it offers is accepted when typed back (#1239). A tick
// is 12500/3 ns, so 2.083334 s at 24 fps floors to 500000 ticks, 50 whole frames
// and whole at 48000, whose positions mostly begin between two nanoseconds; the
// node then reads its arrival anchor one tick early and fails the channel in two
// arrival positions of three. Every exactly typed d is a multiple of three ticks
// and is accepted as before.
func TestASegmentDurationNoWholeNumberOfNanosecondsIsRefused(t *testing.T) {
	document := func(rate, d string, audio bool) string {
		tracks := `{name: "v", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"}`
		if audio {
			tracks += `, {name: "a", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2}`
		}
		return fmt.Sprintf(`channels: c: {
frameRate: %q
segmentDuration: %q
window: "30s"
inputs: main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [%s]}
}`, rate, d, tracks)
	}
	offered := regexp.MustCompile(`use (\S+)$`)
	for _, each := range []struct {
		rate, d string
		audio   bool
		offer   string // "" when the document is accepted
	}{
		{"24", "2.083334s", true, "2.125s"},
		{"24", "2.083334s", false, "2.125s"},
		{"30", "1.666667s", true, "1.7s"},
		{"25", "2s", true, ""},
		{"24", "2s", true, ""},
		{"30000/1001", "2.002s", true, ""},
		{"60", "1.05s", true, ""},
	} {
		t.Run(fmt.Sprintf("%s at %s fps, audio %v", each.d, each.rate, each.audio), func(t *testing.T) {
			errs := fieldErrors(t, document(each.rate, each.d, each.audio))
			msg, refused := errs["channels.c.segmentDuration"]
			if refused != (each.offer != "") || len(errs) != btoi(refused) {
				t.Fatalf("errors = %v, want segmentDuration refused: %v", errs, each.offer != "")
			}
			if !refused {
				return
			}
			match := offered.FindStringSubmatch(msg)
			if !strings.Contains(msg, "nanoseconds") || match == nil || match[1] != each.offer {
				t.Fatalf("the refusal does not say why or does not offer %s: %q", each.offer, msg)
			}
			if errs := fieldErrors(t, document(each.rate, match[1], each.audio)); errs != nil {
				t.Errorf("%s offers %s, which is refused in turn: %v", each.d, match[1], errs)
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A declared frameRate below 20 fps is refused at load (#1623, the user's floor),
// and alone: 19 fps at 2s is no whole number of frames either, but the rate is
// the one thing worth saying. The floor reads no d, so an hls-pull channel whose
// d the first playlist read has not written yet meets it at load too.
func TestADeclaredFrameRateBelowTwentyIsRefused(t *testing.T) {
	pulled := strings.Replace(strings.Replace(pullChannel, `frameRate:    "25"`, `frameRate: "19"`, 1),
		"news", "c", 1)
	refusedOrLoaded(t, []frameRateCase{
		{"19/1", frameRateDoc("19/1", "2s"), "must be at least 20 fps, got 19/1"},
		{"1", frameRateDoc("1", "2s"), "must be at least 20 fps, got 1"},
		{"20, the floor", frameRateDoc("20", "2s"), ""},
		{"30000/1001", frameRateDoc("30000/1001", "2.002s"), ""},
		{"19 on hls-pull, d unresolved", pulled, "must be at least 20 fps, got 19"},
	})
}

// A declared frameRate whose numbers overflow int64 is refused as unparseable
// (#1738), not read as undeclared; an hls-pull channel with d unresolved meets it
// too. An absent frameRate still loads.
func TestADeclaredFrameRateThatOverflowsIsRefused(t *testing.T) {
	const refusal = "must be a ratio of whole numbers that each fit in a signed 64-bit integer, got "
	pulled := strings.Replace(strings.Replace(pullChannel, `frameRate:    "25"`,
		`frameRate: "1/99999999999999999999"`, 1), "news", "c", 1)
	refusedOrLoaded(t, []frameRateCase{
		{"denominator", frameRateDoc("1/99999999999999999999", "2s"), refusal + "1/99999999999999999999"},
		{"numerator", frameRateDoc("99999999999999999999", "2s"), refusal + "99999999999999999999"},
		{"hls-pull, d unresolved", pulled, refusal + "1/99999999999999999999"},
		{"undeclared", frameRateDoc("", "2s"), ""},
	})
}

type frameRateCase struct {
	name, document, refusal string // refusal is "" when the document is accepted
}

// frameRateDoc is a pushed channel "c" declaring rate, or, for "", no
// media-format field at all: the channel is estimated.
func frameRateDoc(rate, d string) string {
	if rate == "" {
		return fmt.Sprintf(`channels: c: {segmentDuration: %q, window: "30s"
inputs: main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [
	{name: "v", kind: "video", codec: "avc", bandwidth: 5_000_000},
	{name: "a", kind: "audio", codec: "aac", bandwidth: 128_000}]}}`, d)
	}
	return fmt.Sprintf(`channels: c: {frameRate: %q, segmentDuration: %q, window: "30s"
inputs: main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [
	{name: "v", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"},
	{name: "a", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2}]}}`, rate, d)
}

// refusedOrLoaded loads each case's document: accepted, or refused with
// exactly its one channels.c.frameRate error.
func refusedOrLoaded(t *testing.T, cases []frameRateCase) {
	t.Helper()
	for _, each := range cases {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if each.refusal == "" {
				if errs != nil {
					t.Fatalf("errors = %v, want the document accepted", errs)
				}
				return
			}
			if got := errs["channels.c.frameRate"]; got != each.refusal || len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly channels.c.frameRate: %s", errs, each.refusal)
			}
		})
	}
}

// A CMAF-Ingest door that admits one attempt per source per minute refuses the
// second track of every source, because tracks whose first requests arrive
// together are each charged (#514). Zero is no bound and two is the smallest
// bound that admits a pair; the other doors take a connection per source and
// may take 1.
func TestACMAFIngestAttemptBoundOfOneIsRefused(t *testing.T) {
	const door = `listeners: cmafIngest: {port: 9000, auth: {mode: "bearer", credentialRef: env: "CMAF_TOKEN"}, limits: attemptsPerMinute: `
	for _, each := range []struct {
		name     string
		document string
		refused  bool
	}{
		{"0, no bound", door + `0}`, false},
		{"1", door + `1}`, true},
		{"2", door + `2}`, false},
		{"1 on the SRT door", `listeners: srt: {host: "127.0.0.1", port: 6000, limits: attemptsPerMinute: 1}`, false},
		{"1 on the RTMP door", `listeners: rtmp: {port: 1935, limits: attemptsPerMinute: 1}`, false},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			msg, refused := errs["listeners.cmafIngest.limits.attemptsPerMinute"]
			if refused != each.refused {
				t.Fatalf("refused = %v, want %v: %v", refused, each.refused, errs)
			}
			if refused && !strings.Contains(msg, "second track") {
				t.Errorf("the refusal does not give the reason: %q", msg)
			}
			if !refused && len(errs) != 0 {
				t.Errorf("an accepted bound came with other errors: %v", errs)
			}
		})
	}
}

// No two sockets a node binds share a port on one interface (SEC-1, #506).
// Every interface collides with every host on its port; two distinct addresses
// do not; the SRT door is UDP and does not collide with a TCP listener; and the
// ACME HTTP-01 solver binds every interface on challengePort, 80 when unset.
func TestNoTwoListenersShareAPortOnOneInterface(t *testing.T) {
	const cmaf = `auth: {mode: "bearer", credentialRef: env: "CMAF_TOKEN"}`
	const acme = `mode: "acme", domains: ["origin.example.com"], email: "ops@example.com", storage: "/var/lib/open-origin/acme"`
	for _, each := range []struct {
		name     string
		document string
		refused  string // the path refused, or "" for an accepted document
	}{
		{"public on control's port, both loopback",
			`listeners: {public: {host: "127.0.0.1", port: 9000}, control: {host: "127.0.0.1", port: 9000}}`,
			"listeners.control.port"},
		{"every interface against loopback",
			`listeners: {public: {host: "", port: 9000}, control: {host: "127.0.0.1", port: 9000}}`,
			"listeners.control.port"},
		{"0.0.0.0 against a specific address",
			`listeners: {public: {host: "0.0.0.0", port: 9000}, control: {host: "10.0.0.5", port: 9000}}`,
			"listeners.control.port"},
		{"localhost against 127.0.0.1",
			`listeners: {public: {host: "127.0.0.1", port: 9000}, control: {host: "localhost", port: 9000}}`,
			"listeners.control.port"},
		{"two distinct addresses",
			`listeners: {public: {host: "10.0.0.5", port: 9000}, control: {host: "127.0.0.1", port: 9000}}`,
			""},
		{"the RTMP door on the public port",
			`listeners: {public: port: 1935, rtmp: port: 1935}`,
			"listeners.rtmp.port"},
		{"the CMAF-Ingest door on the control port",
			`listeners: {control: port: 9001, cmafIngest: {port: 9001, ` + cmaf + `}}`,
			"listeners.cmafIngest.port"},
		{"the RTMP and CMAF-Ingest doors on one port",
			`listeners: {rtmp: port: 9002, cmafIngest: {port: 9002, ` + cmaf + `}}`,
			"listeners.cmafIngest.port"},
		{"the SRT door on a TCP listener's port",
			`listeners: {srt: {host: "127.0.0.1", port: 9002}, cmafIngest: {port: 9002, ` + cmaf + `}}`,
			""},
		{"the ACME solver's default port",
			`listeners: {public: {port: 443, tls: {` + acme + `}}, rtmp: port: 80}`,
			"listeners.public.tls.challengePort"},
		{"the ACME solver on a listener's port",
			`listeners: {public: {port: 443, tls: {` + acme + `, challengePort: 8081}}, control: port: 8081}`,
			"listeners.public.tls.challengePort"},
		{"two ACME listeners share one solver",
			`listeners: {public: {port: 443, tls: {` + acme + `, challengePort: 8402}}, ` +
				`rtmp: {port: 1936, tls: {` + acme + `, challengePort: 8402}}}`,
			""},
		{"the defaults", `listeners: {}`, ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if each.refused == "" {
				if len(errs) != 0 {
					t.Fatalf("refused a document with no shared port: %v", errs)
				}
				return
			}
			msg, ok := errs[each.refused]
			if !ok || len(errs) != 1 {
				t.Fatalf("errors = %v, want %s alone", errs, each.refused)
			}
			if !strings.Contains(msg, "SEC-1") {
				t.Errorf("the refusal does not cite SEC-1: %q", msg)
			}
		})
	}
}

// A udp or rtp input's unicast bind is checked against the SRT door, which is
// the one other UDP socket a node binds (#524); inputs are never checked
// against each other, because they share a port on purpose (ING-3).
func TestAUDPInputOnTheSRTDoorsPortIsRefused(t *testing.T) {
	const door = `listeners: srt: {host: "0.0.0.0", port: 6000}
`
	input := func(name, transport, host string, port int) string {
		return fmt.Sprintf(`channels: c: inputs: %s: {address: {transport: %q, host: %q, port: %d}, `+
			`tracks: [{name: "v%[1]s", kind: "video", bandwidth: 5_000_000}]}
`, name, transport, host, port)
	}
	for _, each := range []struct {
		name     string
		document string
		refused  string // the path refused, or "" for an accepted document
	}{
		{"a udp input on the door's port", door + input("main", "udp", "0.0.0.0", 6000),
			"channels.c.inputs.main.address.port"},
		{"an rtp input on the door's port", door + input("main", "rtp", "127.0.0.1", 6000),
			"channels.c.inputs.main.address.port"},
		{"a udp input on another port", door + input("main", "udp", "0.0.0.0", 6001), ""},
		{"a door and an input on two distinct addresses",
			`listeners: srt: {host: "127.0.0.1", port: 6000}
` + input("main", "udp", "10.0.0.5", 6000), ""},
		{"an input on the door's port with no door", input("main", "udp", "0.0.0.0", 6000), ""},
		{"two multicast udp inputs on one port",
			door + input("a", "udp", "239.1.1.1", 5000) + input("b", "udp", "239.1.1.2", 5000), ""},
		// A multicast input binds :port, every interface, before it joins (#529).
		{"a multicast udp input on the door's port", door + input("main", "udp", "239.1.2.3", 6000),
			"channels.c.inputs.main.address.port"},
		{"a multicast rtp input on a specific door's port",
			`listeners: srt: {host: "127.0.0.1", port: 6000}
` + input("main", "rtp", "239.1.2.3", 6000), "channels.c.inputs.main.address.port"},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if each.refused == "" {
				if len(errs) != 0 {
					t.Fatalf("refused a document with no input on the door's port: %v", errs)
				}
				return
			}
			msg, ok := errs[each.refused]
			if !ok || len(errs) != 1 {
				t.Fatalf("errors = %v, want %s alone", errs, each.refused)
			}
			if !strings.Contains(msg, "listeners.srt.port") {
				t.Errorf("the refusal does not name the door: %q", msg)
			}
		})
	}
}

// A channel marks at most one video track `reference: true` (#1664, TIME-8's
// note): an audio track cannot be it, since only a video IDR opens an Interval,
// and a second track name cannot, since a channel has one timing map. A standby
// input redeclaring the reference marks the same track, which loads. An unknown
// name has no row: the flag sits on the track it names.
func TestADeclaredReferenceVideoIsOneVideoTrack(t *testing.T) {
	doc := func(active, standby string) string {
		return fmt.Sprintf(`channels: c: {segmentDuration: "2s", window: "30s"
inputs: {
	main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [%s]}
	spare: {role: "standby", address: {transport: "udp", host: "127.0.0.1", port: 5002}, tracks: [%s]}
}}`, active, standby)
	}
	const (
		hi      = `{name: "hi", kind: "video", bandwidth: 5_000_000, pid: 256}`
		lo      = `{name: "lo", kind: "video", bandwidth: 1_000_000, pid: 257}`
		loRef   = `{name: "lo", kind: "video", bandwidth: 1_000_000, pid: 257, reference: true}`
		hiRef   = `{name: "hi", kind: "video", bandwidth: 5_000_000, pid: 256, reference: true}`
		aud     = `{name: "aud", kind: "audio", bandwidth: 128_000}`
		audRef  = `{name: "aud", kind: "audio", bandwidth: 128_000, reference: true}`
		refPath = "channels.c.inputs.main.tracks[%d].reference"
	)
	for _, each := range []struct {
		name, document, path, refusal string // path and refusal are "" when the document loads
	}{
		{"none", doc(hi+", "+lo+", "+aud, hi+", "+lo+", "+aud), "", ""},
		{"the second video", doc(hi+", "+loRef+", "+aud, hi+", "+lo+", "+aud), "", ""},
		{"the second video, redeclared by the standby", doc(hi+", "+loRef+", "+aud, hi+", "+loRef+", "+aud), "", ""},
		{"two videos", doc(hiRef+", "+loRef+", "+aud, hi+", "+lo+", "+aud), fmt.Sprintf(refPath, 1),
			"marks track lo, but track hi is already the reference: a channel has one timing map, so mark one video track"},
		{"the audio", doc(hi+", "+lo+", "+audRef, hi+", "+lo+", "+aud), fmt.Sprintf(refPath, 2),
			"marks track aud, which is audio: only a video track's IDR opens an Interval, so the reference is a video track"},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if each.refusal == "" {
				if errs != nil {
					t.Fatalf("errors = %v, want the document accepted", errs)
				}
				return
			}
			if got := errs[each.path]; got != each.refusal || len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly %s: %s", errs, each.path, each.refusal)
			}
		})
	}
}

// A track name a standby shares with an active is one track (ING-13), so it has
// one kind (#2736): a standby that redeclares the reference video as audio, and
// sorts first, would hand the timing stage a reference whose Video is false.
// The refusal names both inputs and both kinds.
func TestAStandbyRedeclaresATrackWithItsKind(t *testing.T) {
	doc := func(standby string) string {
		return fmt.Sprintf(`channels: c: {segmentDuration: "2s", window: "30s"
inputs: {
	main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [
		{name: "lo", kind: "video", bandwidth: 1_000_000, pid: 257, reference: true},
		{name: "aud", kind: "audio", bandwidth: 128_000}]}
	aspare: {role: "standby", address: {transport: "udp", host: "127.0.0.1", port: 5002}, tracks: [%s]}
}}`, standby)
	}
	const (
		lo      = `{name: "lo", kind: "video", bandwidth: 1_000_000, pid: 257}`
		loAudio = `{name: "lo", kind: "audio", bandwidth: 1_000_000, pid: 257}`
		aud     = `{name: "aud", kind: "audio", bandwidth: 128_000, pid: 258}`
		audVid  = `{name: "aud", kind: "video", bandwidth: 128_000, pid: 258}`
		path    = "channels.c.inputs.aspare.tracks[%d].kind"
		why     = `: a standby carries the tracks of the active it stands in for, so a name the two ` +
			`share is one track of one kind`
	)
	for _, each := range []struct {
		name, document, path, refusal string // path and refusal are "" when the document loads
	}{
		{"the same kinds", doc(lo + ", " + aud), "", ""},
		{"the reference video as audio", doc(loAudio + ", " + aud), fmt.Sprintf(path, 0),
			`track "lo" is video on input main and audio on standby input aspare` + why},
		{"the audio as video", doc(lo + ", " + audVid), fmt.Sprintf(path, 1),
			`track "aud" is audio on input main and video on standby input aspare` + why},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := fieldErrors(t, each.document)
			if each.refusal == "" {
				if errs != nil {
					t.Fatalf("errors = %v, want the document accepted", errs)
				}
				return
			}
			if got := errs[each.path]; got != each.refusal || len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly %s: %s", errs, each.path, each.refusal)
			}
		})
	}
}

// The rest of a shared track's declaration is one track's too (#2740). The
// standby here sorts before the active, so on base its bandwidth and language
// were what the manifests stated and its codec, resolution and channels what a
// cold start's slate was coded as. Each attribute is refused by name, naming
// both inputs and both values. An omitted language or codec differs from a
// declared one, and so does a language in another case (user 2026-12-11). A
// resolution declared on one side only is the cold-start rule's refusal alone,
// not a second one on the same path.
func TestAStandbyRedeclaresATrackWithItsAttributes(t *testing.T) {
	const (
		lo  = `name: "lo", kind: "video", pid: 257, codec: "avc", resolution: "1280x720"`
		aud = `name: "aud", kind: "audio", pid: 258, codec: "aac", channels: 2`
	)
	doc := func(loStandby, audStandby string) string {
		return fmt.Sprintf(`channels: c: {segmentDuration: "2s", window: "30s", frameRate: "25"
inputs: {
	main: {address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [
		{%s, bandwidth: 1_000_000, reference: true},
		{%s, bandwidth: 128_000, language: "en"}]}
	aspare: {role: "standby", address: {transport: "udp", host: "127.0.0.1", port: 5002}, tracks: [
		{%s}, {%s}]}
}}`, lo, aud, loStandby, audStandby)
	}
	const (
		sameLo  = lo + `, bandwidth: 1_000_000`
		sameAud = aud + `, bandwidth: 128_000, language: "en"`
		path    = "channels.c.inputs.aspare.tracks[%d].%s"
		why     = `: a standby carries the tracks of the active it stands in for, so a name the two ` +
			`share is one track, declared alike on both`
	)
	for _, each := range []struct {
		name, document, path, refusal string // path and refusal are "" when the document loads
	}{
		{"the same declaration", doc(sameLo, sameAud), "", ""},
		{"bandwidth", doc(lo+`, bandwidth: 9_000_000`, sameAud), fmt.Sprintf(path, 0, "bandwidth"),
			`track "lo" declares bandwidth 1000000 on input main and 9000000 on standby input aspare` + why},
		{"language", doc(sameLo, aud+`, bandwidth: 128_000, language: "sv"`), fmt.Sprintf(path, 1, "language"),
			`track "aud" declares language "en" on input main and "sv" on standby input aspare` + why},
		{"language omitted", doc(sameLo, aud+`, bandwidth: 128_000`), fmt.Sprintf(path, 1, "language"),
			`track "aud" declares language "en" on input main and none on standby input aspare` + why},
		{"codec", doc(`name: "lo", kind: "video", pid: 257, codec: "hevc", resolution: "1280x720", bandwidth: 1_000_000`, sameAud),
			fmt.Sprintf(path, 0, "codec"),
			`track "lo" declares codec "avc" on input main and "hevc" on standby input aspare` + why},
		{"resolution", doc(`name: "lo", kind: "video", pid: 257, codec: "avc", resolution: "1920x1080", bandwidth: 1_000_000`, sameAud),
			fmt.Sprintf(path, 0, "resolution"),
			`track "lo" declares resolution "1280x720" on input main and "1920x1080" on standby input aspare` + why},
		{"channels", doc(sameLo, `name: "aud", kind: "audio", pid: 258, codec: "aac", channels: 1, bandwidth: 128_000, language: "en"`),
			fmt.Sprintf(path, 1, "channels"),
			`track "aud" declares channels 2 on input main and 1 on standby input aspare` + why},
		{"codec on one side only", doc(`name: "lo", kind: "video", pid: 257, resolution: "1280x720", bandwidth: 1_000_000`, sameAud),
			fmt.Sprintf(path, 0, "codec"),
			`track "lo" declares codec "avc" on input main and none on standby input aspare` + why},
		{"language in another case", doc(sameLo, aud+`, bandwidth: 128_000, language: "EN"`), fmt.Sprintf(path, 1, "language"),
			`track "aud" declares language "en" on input main and "EN" on standby input aspare` + why},
		{"resolution on one side only", doc(`name: "lo", kind: "video", pid: 257, codec: "avc", bandwidth: 1_000_000`, sameAud),
			fmt.Sprintf(path, 0, "resolution"), "must be set: channels.c.frameRate declares part of this " +
				"channel's media format, and a channel goes on air before its first ingest only when all of " +
				"it is declared; declare this too, or drop the format fields to keep the start deadline's " +
				"failure by name"},
	} {
		t.Run(each.name, func(t *testing.T) {
			// Counted as a list, not fieldErrors' map, which would fold two
			// refusals on one path into one.
			var fields []FieldError
			if _, err := Load(FromBytes("config.cue", []byte(each.document+"\n"))); err != nil {
				var invalid *Error
				if !errors.As(err, &invalid) {
					t.Fatalf("Load: %v (%T), want *config.Error", err, err)
				}
				fields = invalid.Fields
			}
			if each.refusal == "" {
				if fields != nil {
					t.Fatalf("errors = %v, want the document accepted", fields)
				}
				return
			}
			if len(fields) != 1 || fields[0].Path != each.path || fields[0].Msg != each.refusal {
				t.Fatalf("errors = %v, want exactly %s: %s", fields, each.path, each.refusal)
			}
		})
	}
}
