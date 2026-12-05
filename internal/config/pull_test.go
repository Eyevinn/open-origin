package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// The hls-pull transport and the hls-program-date-time anchor in the config
// plane (ING-15, ADR-0015, #1247): what the loader admits and refuses for them,
// and what each load-time reader of segmentDuration does while the source has
// not stated it yet.
//
// #1248 registers hls-pull's reader, so a document every check admits loads.
// Until it did, each such document was refused as "declared, not built"
// (checkTransports), and the cases below held each load to that one refusal;
// they now hold it to loading.
//
// The first playlist read resolves an unset segmentDuration by loading the
// document again with one more layer, channels.<id>.segmentDuration (ADR-0015:
// "written into the resolved configuration before the config digest is
// taken"). firstRead is that layer.

// pullChannel is an hls-program-date-time channel every rule admits: a pulled
// input with the format declared and segmentDuration left to the source.
const pullChannel = `
channels: news: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	inputs: svt: {
		address: {
			transport:    "hls-pull"
			url:          "https://origin.example/live/master.m3u8"
			maxBandwidth: 3_000_000
			allowHosts: ["cdn.example"]
		}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"},
			{name: "v360", kind: "video", bandwidth: 800_000, resolution: "640x360", rendition: "360"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2, rendition: "audio"},
		]
	}
}
`

// firstRead is the layer the first playlist read writes: the source's d.
func firstRead(d string) Source {
	return FromFields("first read", map[string]any{
		"channels": map[string]any{"news": map[string]any{"segmentDuration": d}},
	})
}

// refusals loads the sources and returns the field errors by path, failing the
// test on any other kind of error, and on a load that succeeded.
func refusals(t *testing.T, sources ...Source) map[string]string {
	t.Helper()
	_, err := Load(sources...)
	if err == nil {
		t.Fatal("the document loaded, and this case expects it refused")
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

// requireLoads holds a load to succeeding: no check refuses the document.
func requireLoads(t *testing.T, sources ...Source) *Config {
	t.Helper()
	cfg, err := Load(sources...)
	if err != nil {
		t.Fatalf("the document was refused: %v", err)
	}
	return cfg
}

// TestAPulledInputIsValidatedAndAdmitted: #1247's criteria 1 and 4, with the
// reader registered (#1248). A url, a cap, an allowHosts entry and a rendition
// per track pass every rule, two video tracks with no pid among them, and the
// channel loads with its d left to the source.
func TestAPulledInputIsValidatedAndAdmitted(t *testing.T) {
	channel := requireLoads(t, FromBytes("config.cue", []byte(pullChannel))).Channels["news"]
	address := channel.Inputs["svt"].Address
	if address.Transport != "hls-pull" || address.MaxBandwidth != 3_000_000 || !channel.SegmentDurationUnresolved() ||
		!channel.AwaitingFirstRead() {
		t.Errorf("loaded %+v (d %s), want the pulled input with d unresolved and awaiting its first read",
			address, channel.SegmentDuration)
	}
}

// TestTheProgramDateTimeAnchorIsRefusedUnlessEveryInputIsPulled: criterion 2.
// Both ways out are named, and a channel with no input has nothing to read a
// PDT from.
func TestTheProgramDateTimeAnchorIsRefusedUnlessEveryInputIsPulled(t *testing.T) {
	cases := map[string]string{
		"a pushed input beside the pulled one": strings.Replace(pullChannel, "	inputs: svt: {", `	inputs: udp: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000, resolution: "1920x1080", pid: 256}]
	}
	inputs: svt: {`, 1),
		"no input at all": `channels: news: {anchorSource: "hls-program-date-time", frameRate: "25", segmentDuration: "2s"}`,
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			got := refusals(t, FromBytes("config.cue", []byte(document)))
			msg := got["channels.news.anchorSource"]
			for _, want := range []string{`make every input "hls-pull"`, `use "arrival-time"`} {
				if !strings.Contains(msg, want) {
					t.Errorf("the anchor refusal %q does not say %q", msg, want)
				}
			}
		})
	}
}

// TestAPulledInputIsRefusedUnderTheTfdtAnchorAndAdmittedUnderArrivalTime: the
// lead's decision on #1247. The refusal names the anchor to use.
func TestAPulledInputIsRefusedUnderTheTfdtAnchorAndAdmittedUnderArrivalTime(t *testing.T) {
	tfdt := strings.Replace(pullChannel, `"hls-program-date-time"`, `"cmaf-ingest-tfdt"`, 1)
	msg := refusals(t, FromBytes("config.cue", []byte(tfdt)))["channels.news.anchorSource"]
	if !strings.Contains(msg, `use "hls-program-date-time"`) {
		t.Errorf("the tfdt anchor on a pulled input was refused with %q, which does not name hls-program-date-time", msg)
	}

	arrival := strings.Replace(pullChannel, `"hls-program-date-time"`, `"arrival-time"`, 1)
	requireLoads(t, FromBytes("config.cue", []byte(arrival)))
}

// TestAnArrivalTimePulledChannelLeavesItsSegmentDurationToTheSource: #2362,
// the user's decision. With no segmentDuration written, an arrival-time
// channel with an hls-pull input takes the source's at its first read, as the
// PDT anchor does, so the schema gives it no default; a written value wins, and
// a channel with no pulled input keeps the schema's 2 s.
func TestAnArrivalTimePulledChannelLeavesItsSegmentDurationToTheSource(t *testing.T) {
	declared := strings.Replace(pullChannel, `anchorSource: "hls-program-date-time"`, `anchorSource: "arrival-time"`, 1)
	defaulted := strings.Replace(pullChannel, `anchorSource: "hls-program-date-time"`, ``, 1)
	mixed := strings.Replace(declared, "	inputs: svt: {", `	inputs: udp: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000, resolution: "1920x1080", pid: 256}]
	}
	inputs: svt: {`, 1)
	for name, document := range map[string]string{"arrival-time written": declared,
		"arrival-time by default": defaulted, "a pushed input beside the pulled one": mixed} {
		t.Run(name, func(t *testing.T) {
			cfg := requireLoads(t, FromBytes("config.cue", []byte(document)))
			if channel := cfg.Channels["news"]; channel.SegmentDuration != 0 || !channel.SegmentDurationUnresolved() {
				t.Errorf("loaded d %s (unresolved %t), want it left to the source",
					channel.SegmentDuration, channel.SegmentDurationUnresolved())
			}
			written := strings.Replace(document, `frameRate:    "25"`, `frameRate:    "25"
	segmentDuration: "4s"`, 1)
			channel := requireLoads(t, FromBytes("config.cue", []byte(written))).Channels["news"]
			if time.Duration(channel.SegmentDuration) != 4*time.Second || channel.SegmentDurationUnresolved() {
				t.Errorf("a written 4s loaded as %s (unresolved %t), want it to win",
					channel.SegmentDuration, channel.SegmentDurationUnresolved())
			}
		})
	}

	pushed := `channels: news: inputs: udp: {
	address: {transport: "udp", host: "239.0.0.1", port: 5000}
	tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000, pid: 256}]
}`
	channel := requireLoads(t, FromBytes("config.cue", []byte(pushed))).Channels["news"]
	if time.Duration(channel.SegmentDuration) != 2*time.Second || channel.SegmentDurationUnresolved() {
		t.Errorf("an arrival-time channel with no pulled input loaded d %s (unresolved %t), want the schema's 2s",
			channel.SegmentDuration, channel.SegmentDurationUnresolved())
	}
}

// TestTheProgramDateTimeAnchorNeedsADeclaredFormat: inherited from #1246, the
// same refusal as cmaf-ingest-tfdt's.
func TestTheProgramDateTimeAnchorNeedsADeclaredFormat(t *testing.T) {
	undeclared := strings.ReplaceAll(pullChannel, `frameRate:    "25"`, "")
	undeclared = strings.NewReplacer(`, resolution: "1280x720"`, "", `, resolution: "640x360"`, "",
		`, channels: 2`, "").Replace(undeclared)
	msg := refusals(t, FromBytes("config.cue", []byte(undeclared)))["channels.news.anchorSource"]
	if !strings.Contains(msg, "declare the whole of its media format") {
		t.Errorf("an undeclared format on the PDT anchor was refused with %q", msg)
	}
}

// readersOfD is one row per load-time check that reads d: the edit to
// pullChannel that check refuses once the first read writes d, and where.
func readersOfD() []struct{ reader, edit, d, refusedAt string } {
	window := timing.MinimumWindow(3200 * time.Millisecond)
	return []struct{ reader, edit, d, refusedAt string }{
		// load.go's checkDurations: the bound on segmentDuration itself.
		{"segmentDuration > 0", "", "0s", "channels.news.segmentDuration"},
		// checkChannels: chunkDuration's default, 500ms, is longer than a zero d,
		// which is what an unresolved one decodes as.
		{"chunkDuration ≤ segmentDuration", `channels: news: chunkDuration: "4s"`, "3.2s", "channels.news.chunkDuration"},
		// checkChannels: the 1 s floor. SVT's fragments would admit 0.8 s.
		{"the 1 s floor", "", "0.8s", "channels.news.segmentDuration"},
		// checkChannels: RFC 8216's three target durations on window.
		{"window ≥ MinimumWindow(d)", `channels: news: window: "` + (window - time.Second).String() + `"`, "3.2s", "channels.news.window"},
		// checkChannels: the same bound on a written hlsWindow.
		{"hlsWindow ≥ MinimumWindow(d)", `channels: news: hlsWindow: "` + (window - time.Second).String() + `"`, "3.2s", "channels.news.hlsWindow"},
		// checkChannels: the thumbnail sheets' bound on a written window.
		{"window ≥ MinimumThumbnailWindow(d)", `channels: news: {thumbnails: true, window: "` + window.String() + `"}`, "3.2s", "channels.news.window"},
		// checkGrid: whole frames at the declared 25 fps.
		{"a whole number of frames", "", "3.22s", "channels.news.segmentDuration"},
		// checkFiller: maxDuration against lossTimeout's default, 2·d.
		{"maxDuration ≥ lossTimeout", `channels: news: filler: maxDuration: "5s"`, "3.2s", "channels.news.filler.maxDuration"},
		// checkReadiness: the node-level bound against every channel's d.
		{"readiness.freshnessBound > d", `readiness: freshnessBound: "3s"`, "3.2s", "readiness.freshnessBound"},
	}
}

// TestEachReaderOfAnUnresolvedSegmentDurationWaitsForTheFirstRead: criterion 3,
// one row per load-time check that reads d. Each row's document is admitted
// while d is the source's to state, and refused by that check once the first
// read writes a d the check refuses.
func TestEachReaderOfAnUnresolvedSegmentDurationWaitsForTheFirstRead(t *testing.T) {
	for _, c := range readersOfD() {
		t.Run(c.reader, func(t *testing.T) {
			sources := []Source{FromBytes("config.cue", []byte(pullChannel))}
			if c.edit != "" {
				sources = append(sources, FromBytes("edit.cue", []byte(c.edit)))
			}
			requireLoads(t, sources...)

			got := refusals(t, append(sources, firstRead(c.d))...)
			if _, refused := got[c.refusedAt]; !refused {
				t.Errorf("with the source's d at %s, %s was not refused: got %v", c.d, c.refusedAt, got)
			}
		})
	}
}

// TestEveryRuleTheFirstReadRefusesIsNamedBeforeIt is the guard under #1635's
// warning, whose list the user decided is derived from the rules that skip an
// unresolved d (2026-11-09): FirstReadChecks names only the rules whose gate is
// skips.readsD, so a rule that reads d past it would leave the list unnoticed.
// For each reader's document, and for each d the first read could write over a
// range, every path the load with that d refuses is named while d is unresolved.
// The range runs past the default readiness.freshnessBound (10s), which a 10 s
// origin meets.
func TestEveryRuleTheFirstReadRefusesIsNamedBeforeIt(t *testing.T) {
	ds := []string{"0s", "0.5s", "0.8s", "3.22s"} // a written zero, below the floor, off the grid
	for d := time.Second; d <= 12*time.Second; d += time.Second {
		ds = append(ds, d.String())
	}
	for _, c := range readersOfD() {
		t.Run(c.reader, func(t *testing.T) {
			sources := []Source{FromBytes("config.cue", []byte(pullChannel))}
			if c.edit != "" {
				sources = append(sources, FromBytes("edit.cue", []byte(c.edit)))
			}
			named := requireLoads(t, sources...).FirstReadChecks()["news"]
			for _, d := range append(ds, c.d) {
				_, err := Load(append(sources, firstRead(d))...)
				if err == nil {
					continue
				}
				var invalid *Error
				if !errors.As(err, &invalid) {
					t.Fatalf("d %s: %v", d, err)
				}
				for _, refused := range invalid.Fields {
					if !slices.Contains(named, refused.Path) {
						t.Errorf("d %s refuses %s, which the unresolved load does not name among %v",
							d, refused.Path, named)
					}
				}
			}
		})
	}
}

// TestAWrittenSegmentDurationOrLossTimeoutIsBoundedAtLoadOnTheProgramDateTimeAnchor:
// leaving d to the source is the absence of the field, not a zero.
func TestAWrittenSegmentDurationOrLossTimeoutIsBoundedAtLoadOnTheProgramDateTimeAnchor(t *testing.T) {
	for field, edit := range map[string]string{
		"channels.news.segmentDuration":    `channels: news: segmentDuration: "0s"`,
		"channels.news.filler.lossTimeout": `channels: news: filler: lossTimeout: "0s"`,
	} {
		got := refusals(t, FromBytes("config.cue", []byte(pullChannel)), FromBytes("edit.cue", []byte(edit)))
		if !strings.Contains(got[field], "must be a positive duration") {
			t.Errorf("a written zero %s was not bounded: got %v", field, got)
		}
	}
}

// TestAPresentationDelayIsBoundedOnTheDTheFirstReadWrites: on an unresolved d
// the 2·d floor cannot be judged at load, so a written presentationDelay loads;
// the first read's layer writes d, and the same load then refuses it, which
// refuses the read (firstReads.keep) and keeps the channel waiting.
func TestAPresentationDelayIsBoundedOnTheDTheFirstReadWrites(t *testing.T) {
	edit := FromBytes("edit.cue", []byte(`channels: news: presentationDelay: "5s"`))
	if _, err := Load(FromBytes("config.cue", []byte(pullChannel)), edit); err != nil {
		t.Fatalf("a presentationDelay on an unresolved d was refused at load: %v", err)
	}
	read := FromFields("first read", map[string]any{
		"channels": map[string]any{"news": map[string]any{"segmentDuration": "3.2s"}},
	})
	got := refusals(t, FromBytes("config.cue", []byte(pullChannel)), edit, read)
	if !strings.Contains(got["channels.news.presentationDelay"], "must be at least 6.4s") {
		t.Errorf("5s on the 3.2s the first read wrote was not refused: %v", got)
	}
}

// TestTheFirstReadDerivesWhatTheSchemaDerivesFromD: the schema's half of
// criterion 3. A template is not a channel, so nothing refuses its transport,
// and it shows what decodes: no d, no lossTimeout default and no thumbnail
// window while the source has not stated d, and each derived from the d the
// first read writes.
func TestTheFirstReadDerivesWhatTheSchemaDerivesFromD(t *testing.T) {
	template := FromBytes("config.cue", []byte(
		`templates: pdt: {anchorSource: "hls-program-date-time", frameRate: "25", thumbnails: true}`))

	unresolved, err := Load(template)
	if err != nil {
		t.Fatalf("an unresolved template did not load: %v", err)
	}
	before := unresolved.Templates["pdt"]
	if !before.SegmentDurationUnresolved() || before.Filler.LossTimeout != 0 || before.EffectiveHLSWindow() != 0 {
		t.Errorf("unresolved: segmentDuration %s, lossTimeout %s, hlsWindow %s; want all unset",
			before.SegmentDuration, before.Filler.LossTimeout, before.EffectiveHLSWindow())
	}
	if before.Window != Duration(60*time.Second) {
		t.Errorf("unresolved, window is %s; want the schema's default, which defaultWindows cannot size without d", before.Window)
	}

	resolved, err := Load(template, FromFields("first read", map[string]any{
		"templates": map[string]any{"pdt": map[string]any{"segmentDuration": "3.2s"}},
	}))
	if err != nil {
		t.Fatalf("a resolved template did not load: %v", err)
	}
	d := 3200 * time.Millisecond
	after := resolved.Templates["pdt"]
	if after.SegmentDurationUnresolved() || time.Duration(after.Filler.LossTimeout) != 2*d ||
		time.Duration(after.Window) != timing.MinimumThumbnailWindow(d) {
		t.Errorf("resolved at %s: lossTimeout %s, window %s; want %s and %s",
			d, after.Filler.LossTimeout, after.Window, 2*d, timing.MinimumThumbnailWindow(d))
	}
}

// TestTheDigestRefusesAnUnresolvedSegmentDuration: ADR-0015 takes the digest
// after the first read writes d, so a digest taken before it is a caller's
// defect, not a hash that moves at the read.
func TestTheDigestRefusesAnUnresolvedSegmentDuration(t *testing.T) {
	unresolved := ChannelConfig{AnchorSource: AnchorHLSProgramDateTime}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("an unresolved channel was digested")
			}
		}()
		_ = unresolved.Hash()
	}()

	resolved := unresolved
	resolved.SegmentDuration = Duration(3200 * time.Millisecond)
	_ = resolved.Hash()
}

// TestAPulledAddressTheFetcherCouldNotUseIsRefusedByField: criterion 1's
// refusals. A url that is not absolute http or https, an allowHosts entry that
// is not a bare host or a leading-dot domain, a track with no rendition, and a rendition on a track of
// another transport.
func TestAPulledAddressTheFetcherCouldNotUseIsRefusedByField(t *testing.T) {
	broken := strings.NewReplacer(
		`"https://origin.example/live/master.m3u8"`, `"origin.example/live/master.m3u8"`,
		`["cdn.example"]`, `["https://cdn.example", "cdn.example:8443", "cdn.example/live", "*.example", "cdn.example:", "::1", "[::1]:", "[10.0.0.1]", "cdn.example", "[::1]", "*", ".", "..example", ".example"]`,
		`, rendition: "360"`, "",
	).Replace(pullChannel)
	got := refusals(t, FromBytes("config.cue", []byte(broken)))
	for _, path := range []string{
		"channels.news.inputs.svt.address.url",
		"channels.news.inputs.svt.address.allowHosts[0]",
		"channels.news.inputs.svt.address.allowHosts[1]",
		"channels.news.inputs.svt.address.allowHosts[2]",
		"channels.news.inputs.svt.address.allowHosts[3]",
		"channels.news.inputs.svt.address.allowHosts[4]",
		"channels.news.inputs.svt.address.allowHosts[5]",
		"channels.news.inputs.svt.address.allowHosts[6]",
		// Brackets hold an IPv6 literal only. net/url refuses this one itself
		// today ("invalid IP-literal"); checkPull's Is6 test is the floor
		// under it should that ever loosen.
		"channels.news.inputs.svt.address.allowHosts[7]",
		// A bare wildcard stays refused, and a leading dot names a domain
		// only when one follows it (user, 2026-11-25, #2357).
		"channels.news.inputs.svt.address.allowHosts[10]",
		"channels.news.inputs.svt.address.allowHosts[11]",
		"channels.news.inputs.svt.address.allowHosts[12]",
		"channels.news.inputs.svt.tracks[1].rendition",
	} {
		if _, ok := got[path]; !ok {
			t.Errorf("%s was not refused: got %v", path, got)
		}
	}
	// A host name, an IPv6 literal in brackets (#1247, lead, auto-accepted):
	// the bracketed form is matched against the URL's host without them, and a
	// domain with one leading dot, its subdomains (user, 2026-11-25, #2357).
	for _, admitted := range []string{"allowHosts[8]", "allowHosts[9]", "allowHosts[13]"} {
		if msg, ok := got["channels.news.inputs.svt.address."+admitted]; ok {
			t.Errorf("%s was refused: %s", admitted, msg)
		}
	}

	pushed := `channels: news: inputs: udp: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000, rendition: "1080"}]
	}`
	if msg := fieldErrors(t, pushed)["channels.news.inputs.udp.tracks[0].rendition"]; !strings.Contains(msg, "nothing would read it") {
		t.Errorf("a rendition on a udp track was refused with %q", msg)
	}
}

// TestAPulledURLWithCredentialsIsRefusedWithoutRepeatingThem: the lead's
// decision on #1247 (N2). The URL is folded into the config hash and may be
// logged, so a user or password in it is refused at load, and the refusal
// does not carry it either.
//
// A URL that is malformed besides is refused by the scheme, host or parse rule
// instead, and that refusal must not repeat them either (review round 2, B2).
// Neither repeats a query or a fragment, where an origin's token would ride
// (the user's D-2538-1 on #2538).
func TestAPulledURLWithCredentialsIsRefusedWithoutRepeatingThem(t *testing.T) {
	for _, raw := range []string{
		"https://operator:s3cret@origin.example/live/master.m3u8",
		"ftp://operator:s3cret@origin.example/live/master.m3u8",
		"operator:s3cret@origin.example/live/master.m3u8",
		"https://operator:s3cret@/live/master.m3u8",
		"https://operator:s3cret@origin.example:bad/live/master.m3u8",
		"//operator:s3cret@origin.example/live/master.m3u8",
		"ftp://origin.example/live/master.m3u8",
	} {
		raw += "?token=a-query-token#a-fragment-token"
		withUser := strings.Replace(pullChannel, `"https://origin.example/live/master.m3u8"`, `"`+raw+`"`, 1)
		msg, refused := refusals(t, FromBytes("config.cue", []byte(withUser)))["channels.news.inputs.svt.address.url"]
		if !refused {
			t.Errorf("%s was not refused", raw)
			continue
		}
		for _, secret := range []string{"operator", "s3cret", "a-query-token", "a-fragment-token"} {
			if strings.Contains(msg, secret) {
				t.Errorf("the refusal of %s repeats %q: %q", raw, secret, msg)
			}
		}
		t.Logf("%s: %s", raw, msg)
	}
}

// TestTracksBoundByNameNeedNoPid: the decision posted on #1247 from #1245's
// check. Two video tracks on a CMAF-Ingest input load without a pid; on a
// transport stream they still need one.
func TestTracksBoundByNameNeedNoPid(t *testing.T) {
	ladder := func(transport, address string) string {
		return `listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: inputs: in: {
	address: {transport: "` + transport + `", ` + address + `}
	tracks: [
		{name: "v720", kind: "video", bandwidth: 3_000_000},
		{name: "v360", kind: "video", bandwidth: 800_000},
	]
}`
	}
	if got := fieldErrors(t, ladder("cmaf-ingest", `path: "/live/news"`)); len(got) != 0 {
		t.Errorf("a two-rung CMAF-Ingest ladder without pids was refused: %v", got)
	}
	if _, ok := fieldErrors(t, ladder("udp", `host: "239.0.0.1", port: 5000`))["channels.news.inputs.in.tracks[0].pid"]; !ok {
		t.Error("a two-rung udp ladder without pids loaded")
	}
}
