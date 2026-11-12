package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/channel"
	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// A pulled channel's first playlist read, as the node applies it across loads
// (#1248). internal/hub's firstread_test.go (same basename) proves a channel
// awaiting that read is held out of admission.

// firstReadOrigin is an HLS origin of two video renditions, 4 and 1 Mb/s, each
// listing two segments of extinf under target, and the count of its master's
// reads.
func firstReadOrigin(t *testing.T, target int, extinf string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var masters atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			masters.Add(1)
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
			return
		}
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:9\n"+
			"#EXTINF:%[2]s,\n9.m4s\n#EXTINF:%[2]s,\n10.m4s\n", target, extinf)
	}))
	t.Cleanup(origin.Close)
	return origin, &masters
}

// pulledChannel is one channel "news" on anchor with one hls-pull input
// declaring both renditions under maxBandwidth (0 is none), and extra inside
// the channel.
func pulledChannel(origin, anchor string, maxBandwidth int, extra string) config.Source {
	capLine := ""
	if maxBandwidth > 0 {
		capLine = fmt.Sprintf(", maxBandwidth: %d", maxBandwidth)
	}
	return config.FromBytes("config.cue", []byte(fmt.Sprintf(`
channels: news: {
	anchorSource: %q
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"%s}
		tracks: [
			{name: "v4000", kind: "video", bandwidth: 4_000_000, resolution: "1920x1080", rendition: "v4000"},
			{name: "v1000", kind: "video", bandwidth: 1_000_000, resolution: "640x360", rendition: "v1000"},
		]
	}
	%s
}
`, anchor, origin, capLine, extra)))
}

// startReads starts reads with a re-apply that does what the node's does,
// load the held chain and commit it as applied, unless refuse says the
// re-apply is refused, and reports each call on the channel returned.
func startReads(t *testing.T, reads *firstReads, refuse func() bool) <-chan bool {
	t.Helper()
	reapplied := make(chan bool, 16)
	reads.start(t.Context(), slog.New(slog.DiscardHandler), nil, func() {
		if refuse != nil && refuse() {
			reapplied <- false
			return
		}
		cfg, err := reads.load(reads.held()...)
		if err != nil {
			t.Errorf("re-applying the held chain: %v", err)
			reapplied <- false
			return
		}
		reads.applied(cfg)
		reapplied <- true
	})
	return reapplied
}

// loadApplied is a load the node runs.
func loadApplied(t *testing.T, reads *firstReads, sources ...config.Source) *config.Config {
	t.Helper()
	cfg, err := reads.load(sources...)
	if err != nil {
		t.Fatal(err)
	}
	reads.applied(cfg)
	return cfg
}

func awaitReapply(t *testing.T, reapplied <-chan bool, within time.Duration) bool {
	t.Helper()
	select {
	case applied := <-reapplied:
		return applied
	case <-time.After(within):
		t.Fatalf("no re-apply in %s", within)
		return false
	}
}

// TestAFirstReadIsAppliedAtEveryLaterLoadUntilThePulledHalfIsEdited is
// review-1274 Q1 item 2 and the lead's O2 on #1248: a channel with an hls-pull
// input loads held out until its first read; the read writes the source's d and
// drops the track the cap leaves out; every load after it applies that, so a
// reload never loads the channel unresolved again; and an edit of the pulled
// half reads the origin again.
func TestAFirstReadIsAppliedAtEveryLaterLoadUntilThePulledHalfIsEdited(t *testing.T) {
	origin, _ := firstReadOrigin(t, 4, "3.200")
	document := func(maxBandwidth int) config.Source {
		return pulledChannel(origin.URL, "hls-program-date-time", maxBandwidth, "")
	}

	reads := newFirstReads()
	before := loadApplied(t, reads, document(2_000_000))
	if news := before.Channels["news"]; !news.AwaitingFirstRead() || !news.SegmentDurationUnresolved() {
		t.Fatalf("before its read the channel is awaiting %t, unresolved %t; want both",
			news.AwaitingFirstRead(), news.SegmentDurationUnresolved())
	}
	awaitReapply(t, startReads(t, reads, nil), 10*time.Second)

	for i := range 2 {
		after, err := reads.load(document(2_000_000))
		if err != nil {
			t.Fatalf("load %d after the read: %v", i, err)
		}
		news := after.Channels["news"]
		var tracks []string
		for _, track := range news.Inputs["origin"].Tracks {
			tracks = append(tracks, track.Name)
		}
		if news.AwaitingFirstRead() || news.SegmentDuration.Duration() != 3200*time.Millisecond ||
			news.Filler.LossTimeout.Duration() != 6400*time.Millisecond || strings.Join(tracks, ",") != "v1000" {
			t.Errorf("load %d after the read: awaiting %t, d %s, lossTimeout %s, tracks %v; want applied, 3.2s, "+
				"the schema's 2·d and v1000 alone", i, news.AwaitingFirstRead(), news.SegmentDuration,
				news.Filler.LossTimeout, tracks)
		}
		_ = news.Hash() // a resolved channel is digested without a panic
	}

	edited, err := reads.load(document(5_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if !edited.Channels["news"].AwaitingFirstRead() {
		t.Error("an edited maxBandwidth kept the read made under the old one")
	}
}

// TestALoadTheNodeNeverRunsLeavesAWaitingChannelReading is B3 of #1284's
// review: a transaction or a SIGHUP refused after its load (at resolve, at the
// write) must not end the read of a channel the running generation still holds
// out, and a re-apply that is refused leaves the read going until one applies.
func TestALoadTheNodeNeverRunsLeavesAWaitingChannelReading(t *testing.T) {
	origin, _ := firstReadOrigin(t, 1, "3.200")
	reads := newFirstReads()
	loadApplied(t, reads, pulledChannel(origin.URL, "hls-program-date-time", 0, ""))
	news := reads.wanted["news"].key

	// A transaction that removes the channel, refused after its load.
	if _, err := reads.load(config.FromBytes("config.cue", []byte("channels: {}\n"))); err != nil {
		t.Fatal(err)
	}
	if !reads.waiting("news", news) {
		t.Fatal("a load the node never ran stopped holding the channel out for its read")
	}

	refusals := 1
	reapplied := startReads(t, reads, func() bool { refusals--; return refusals >= 0 })
	if awaitReapply(t, reapplied, 10*time.Second) {
		t.Fatal("the first re-apply was meant to be refused")
	}
	if !awaitReapply(t, reapplied, 10*time.Second) {
		t.Fatal("after a refused re-apply the read never asked again")
	}
	if reads.waiting("news", news) {
		t.Error("an applied re-apply left the channel waiting")
	}
}

// TestAReadIsReappliedFromTheChainTheNodeRunsNotFromTheDisk is the user's B7
// on #1248: what a resolved read re-applies is the chain the running generation
// was loaded from, held in memory, so an edit of the file nobody has applied
// does not land with it.
func TestAReadIsReappliedFromTheChainTheNodeRunsNotFromTheDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte("channels: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := newFirstReads()
	loadApplied(t, reads, config.FromFile(path))
	if err := os.WriteFile(path, []byte("channels: unapplied: {frameRate: \"25\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := reads.load(reads.held()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, read := cfg.Channels["unapplied"]; read {
		t.Error("the re-apply read the file's unapplied edit")
	}
}

// TestTheDryRunsLoadAppliesAHeldRead is M1 of #1635 at the load the dry run is
// given (check): a candidate config.Load accepts with d unresolved is refused
// on the 3.2 s a kept read writes, in the transaction's sentence.
func TestTheDryRunsLoadAppliesAHeldRead(t *testing.T) {
	origin, _ := firstReadOrigin(t, 4, "3.200")
	reads := newFirstReads()
	loadApplied(t, reads, pulledChannel(origin.URL, "hls-program-date-time", 0, ""))
	awaitReapply(t, startReads(t, reads, nil), 10*time.Second)

	candidate := pulledChannel(origin.URL, "hls-program-date-time", 0, `presentationDelay: "2s"`)
	if _, err := config.Load(candidate); err != nil {
		t.Fatalf("with no read applied the candidate is refused already, so this proves nothing: %v", err)
	}
	if _, err := reads.check(candidate); err == nil || !strings.Contains(err.Error(), "6.4s, twice segmentDuration") {
		t.Errorf("the dry run's load = %v; want presentationDelay refused against the held 3.2s", err)
	}
}

// TestADryRunDuringATransactionVoidsNotItsCommit is the premise #1635's dispatch
// corrected: the dry run takes no lock a transaction holds, so one that lands
// between a transaction's load and the commit of its generation (applied) must
// not replace what that load staged, or the generation the node then runs
// starts no read for the channel it holds out.
func TestADryRunDuringATransactionVoidsNotItsCommit(t *testing.T) {
	origin, _ := firstReadOrigin(t, 4, "3.200")
	reads := newFirstReads()
	loadApplied(t, reads, config.FromBytes("config.cue", []byte("channels: {}\n")))

	next, err := reads.load(pulledChannel(origin.URL, "hls-program-date-time", 0, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reads.check(config.FromBytes("config.cue", []byte("channels: {}\n"))); err != nil {
		t.Fatal(err)
	}
	reads.applied(next)
	if !reads.waiting("news", pulledKey(next.Channels["news"])) {
		t.Error("a dry run between a transaction's load and its commit left the applied generation's " +
			"channel with no read")
	}
}

// TestAnArrivalTimeChannelOnAnOffGridOriginStarts is B6 of #1284's review: an
// arrival-time channel, d left at the schema's 2 s, on an origin of 3.2 s
// segments (SVT's shape) is resolved and re-applied, since d is its own there.
func TestAnArrivalTimeChannelOnAnOffGridOriginStarts(t *testing.T) {
	origin, _ := firstReadOrigin(t, 4, "3.200")
	reads := newFirstReads()
	loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, ""))
	if !awaitReapply(t, startReads(t, reads, nil), 5*time.Second) {
		t.Fatal("the re-apply was refused")
	}
	cfg, err := reads.load(reads.held()...)
	if err != nil {
		t.Fatal(err)
	}
	if news := cfg.Channels["news"]; news.AwaitingFirstRead() || news.SegmentDuration.Duration() != 2*time.Second {
		t.Errorf("after its read: awaiting %t, d %s; want applied on its own 2s", news.AwaitingFirstRead(),
			news.SegmentDuration)
	}
}

// TestARemovedChannelForgetsItsRead is N8 of #1284's review: a channel removed
// and declared again reads its origin again rather than reuse a read kept for
// it before.
func TestARemovedChannelForgetsItsRead(t *testing.T) {
	origin, _ := firstReadOrigin(t, 4, "3.200")
	document := pulledChannel(origin.URL, "hls-program-date-time", 0, "")
	reads := newFirstReads()
	loadApplied(t, reads, document)
	awaitReapply(t, startReads(t, reads, nil), 10*time.Second)

	loadApplied(t, reads, config.FromBytes("config.cue", []byte("channels: {}\n")))
	again, err := reads.load(document)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Channels["news"].AwaitingFirstRead() {
		t.Error("a channel declared again took the read kept before it was removed")
	}
}

// TestAStandbyTheCapLeavesPartOfTheVideoSetIsRefusedByName is B2 of #1284's
// review, and N9: a read whose selection leaves a standby part of its actives'
// video set is refused with the loader's own words, the channel keeps waiting,
// and the read is retried at T/2 like the read's own refusals. The channel
// takes one hls-pull input (#1379), so the standby is the pulled one and the
// active is a udp input; both are 90 kHz, which arrival-time admits.
func TestAStandbyTheCapLeavesPartOfTheVideoSetIsRefusedByName(t *testing.T) {
	origin, masters := firstReadOrigin(t, 6, "3.200")
	reads := newFirstReads()
	cfg := loadApplied(t, reads, config.FromBytes("config.cue", fmt.Appendf(nil, `
channels: news: {
	anchorSource: "arrival-time"
	frameRate:    "25"
	inputs: {
		main: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [
				{name: "v4000", kind: "video", bandwidth: 4_000_000, resolution: "1920x1080", pid: 256},
				{name: "v1000", kind: "video", bandwidth: 1_000_000, resolution: "640x360", pid: 257},
			]
		}
		backup: {
			role: "standby"
			address: {transport: "hls-pull", url: "%s/master.m3u8", maxBandwidth: 2_000_000}
			tracks: [
				{name: "v4000", kind: "video", bandwidth: 4_000_000, resolution: "1920x1080", rendition: "v4000"},
				{name: "v1000", kind: "video", bandwidth: 1_000_000, resolution: "640x360", rendition: "v1000"},
			]
		}
	}
}
`, origin.URL)))
	ch := cfg.Channels["news"]
	read, err := readFirst(t, ch)
	if err != nil {
		t.Fatal(err)
	}
	if err := reads.keep("news", pulledKey(ch), ch, read); err == nil ||
		!strings.Contains(err.Error(), "a standby must declare the whole set") {
		t.Fatalf("a standby left with v1000 of v4000 and v1000: got %v, want the loader's refusal", err)
	}

	reapplied := startReads(t, reads, nil)
	time.Sleep(2500 * time.Millisecond)
	select {
	case <-reapplied:
		t.Error("the refused read was re-applied")
	default:
	}
	// One pulled input reads per attempt; at T/2 = 3 s, one attempt in 2.5 s.
	if got := masters.Load(); got > 2 {
		t.Errorf("the master was read %d times in 2.5 s after a refusal under T = 6 s; want one attempt", got)
	}
}

// readFirst is the first read run makes for ch.
func readFirst(t *testing.T, ch config.ChannelConfig) (ingest.FirstRead, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return ingest.ReadFirst(ctx, channel.InputSpecs(ch), ch.SegmentDuration.Duration(), timing.SystemClock{})
}
