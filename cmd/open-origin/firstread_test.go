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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// A pulled channel's first playlist read, as the node applies it across loads
// (#1248). internal/hub's firstread_test.go (same basename) proves a channel
// awaiting that read is held out of admission.

// firstReadOrigin is an HLS origin of two video renditions, 4 and 1 Mb/s, each
// listing two segments of extinf under target, and the count of its master's
// reads.
func firstReadOrigin(t *testing.T, target int, extinf string) (*httptest.Server, *masterReads) {
	t.Helper()
	masters := &masterReads{at: make(chan time.Time, 16)}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			masters.Add(1)
			select {
			case masters.at <- time.Now():
			default:
			}
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
			return
		}
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:9\n"+
			"#EXTINF:%[2]s,\n9.m4s\n#EXTINF:%[2]s,\n10.m4s\n", target, extinf)
	}))
	t.Cleanup(origin.Close)
	return origin, masters
}

// masterReads counts an origin's master playlist reads, and says when each
// came on at while it has room.
type masterReads struct {
	atomic.Int64
	at chan time.Time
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
	return startReadsLogging(t, reads, slog.DiscardHandler, refuse)
}

// startReadsLogging is startReads, with reads logging to handler.
func startReadsLogging(t *testing.T, reads *firstReads, handler slog.Handler, refuse func() bool) <-chan bool {
	t.Helper()
	reapplied := make(chan bool, 16)
	reads.start(t.Context(), slog.New(handler), nil, func() {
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

// awaitReapply returns whether the next re-apply applied, or fails t if none
// ever comes (testsupport.WaitCap).
func awaitReapply(t *testing.T, reapplied <-chan bool) bool {
	t.Helper()
	select {
	case applied := <-reapplied:
		return applied
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no re-apply ever came")
		return false
	}
}

// TestAFirstReadIsAppliedAtEveryLaterLoadUntilThePulledHalfIsEdited is
// review-1274 Q1 item 2 and the lead's O2 on #1248: a channel with an hls-pull
// input loads held out until its first read; the read writes the source's d and
// drops the track the cap leaves out; every load after it applies that, so a
// reload never loads the channel unresolved again; and an edit of the pulled
// half reads the origin again: its inputs, and its window, anchor or d (#1248
// B5, pulledKey), each on its own, and once the node runs the edit, it asks
// the origin again.
func TestAFirstReadIsAppliedAtEveryLaterLoadUntilThePulledHalfIsEdited(t *testing.T) {
	origin, masters := firstReadOrigin(t, 4, "3.200")
	const pdt = "hls-program-date-time"
	document := func(anchor string, maxBandwidth int, extra string) config.Source {
		return pulledChannel(origin.URL, anchor, maxBandwidth, extra)
	}

	reads := newFirstReads()
	before := loadApplied(t, reads, document(pdt, 2_000_000, ""))
	if news := before.Channels["news"]; !news.AwaitingFirstRead() || !news.SegmentDurationUnresolved() {
		t.Fatalf("before its read the channel is awaiting %t, unresolved %t; want both",
			news.AwaitingFirstRead(), news.SegmentDurationUnresolved())
	}
	reapplied := startReads(t, reads, nil)
	awaitReapply(t, reapplied)

	for i := range 2 {
		after, err := reads.load(document(pdt, 2_000_000, ""))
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

	// Each edit moves its own field of the key alone: on d left to the source,
	// an anchor or d edit would also move whether d is the source's.
	edited := func(on string, edits map[string]config.Source) {
		t.Helper()
		for field, edit := range edits {
			cfg, err := reads.load(edit)
			if err != nil {
				t.Fatalf("the %s edit %s: %v", field, on, err)
			}
			if !cfg.Channels["news"].AwaitingFirstRead() {
				t.Errorf("an edited %s %s kept the read made under the old one", field, on)
			}
		}
	}
	edited("on d left to the source", map[string]config.Source{
		"maxBandwidth": document(pdt, 5_000_000, ""),
		"window":       document(pdt, 2_000_000, `window: "120s"`),
	})

	// An edit the node runs is read again: the origin is asked, and the read is
	// kept for the edited channel.
	written := document(pdt, 2_000_000, `segmentDuration: "3.2s"`)
	asked := masters.Load()
	if cfg := loadApplied(t, reads, written); !cfg.Channels["news"].AwaitingFirstRead() {
		t.Fatal("writing d kept the read made with d left to the source")
	}
	if !awaitReapply(t, reapplied) {
		t.Fatal("the re-apply after the edit's read was refused")
	}
	if masters.Load() <= asked {
		t.Error("the edited channel was re-applied without a new read of the origin")
	}
	again, err := reads.load(written)
	if err != nil {
		t.Fatal(err)
	}
	if again.Channels["news"].AwaitingFirstRead() {
		t.Fatal("a load after the edit's read left the channel awaiting it")
	}

	edited("on a written d", map[string]config.Source{
		"anchorSource":    document("arrival-time", 2_000_000, `segmentDuration: "3.2s"`),
		"segmentDuration": document(pdt, 2_000_000, `segmentDuration: "6.4s"`),
	})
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
	if awaitReapply(t, reapplied) {
		t.Fatal("the first re-apply was meant to be refused")
	}
	if !awaitReapply(t, reapplied) {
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
	awaitReapply(t, startReads(t, reads, nil))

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
// arrival-time channel with d written as 2 s, on an origin of 3.2 s segments
// (SVT's shape), is resolved and re-applied, since a written d is its own
// there. With none written it takes the source's 3.2 s at the read, as the PDT
// anchor does (the user's decision on #2362).
func TestAnArrivalTimeChannelOnAnOffGridOriginStarts(t *testing.T) {
	for written, want := range map[string]time.Duration{`segmentDuration: "2s"`: 2 * time.Second,
		"": 3200 * time.Millisecond} {
		t.Run(fmt.Sprintf("written %q", written), func(t *testing.T) {
			origin, _ := firstReadOrigin(t, 4, "3.200")
			reads := newFirstReads()
			loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, written))
			if !awaitReapply(t, startReads(t, reads, nil)) {
				t.Fatal("the re-apply was refused")
			}
			cfg, err := reads.load(reads.held()...)
			if err != nil {
				t.Fatal(err)
			}
			if news := cfg.Channels["news"]; news.AwaitingFirstRead() || news.SegmentDuration.Duration() != want {
				t.Errorf("after its read: awaiting %t, d %s; want applied on %s", news.AwaitingFirstRead(),
					news.SegmentDuration, want)
			}
		})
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
	awaitReapply(t, startReads(t, reads, nil))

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

	// One pulled input reads the master once per attempt. The retry is paced on
	// the wall clock (firstReads.run's time.After), so its T/2 = 3 s is a lower
	// bound, which load can only lengthen: the origin stamps each read, and the
	// read after the refused one comes no sooner than 3 s after it.
	reapplied := startReads(t, reads, nil)
	nextRead := func() time.Time {
		t.Helper()
		select {
		case at := <-masters.at:
			return at
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("the master was read %d times, and never again", masters.Load())
			return time.Time{}
		}
	}
	nextRead() // readFirst's, above
	refused := nextRead()
	if gap := nextRead().Sub(refused); gap < 3*time.Second {
		t.Errorf("the read was retried %s after a refusal under T = 6 s; want T/2 = 3 s", gap)
	}
	select {
	case <-reapplied:
		t.Error("the refused read was re-applied")
	default:
	}
}

// TestAHeldOutChannelHoldsItsReadsLastFailureUntilAReadIsKept is #1639: a
// channel waiting for its first read holds the read's last failure for
// /api/streams' reason, a refusal without its "ingest: hls-pull refused"
// prefix and a dead origin's as its error says it, and holds none once a read
// is kept, though the re-apply that follows is refused and the channel waits;
// none once the channel is removed or its pulled half edited, none of a removed
// channel's when it is declared again, and a read of an old key leaves the
// current key's failure as it is.
func TestAHeldOutChannelHoldsItsReadsLastFailureUntilAReadIsKept(t *testing.T) {
	t.Run("a refused read, then a read kept", func(t *testing.T) {
		var extinf atomic.Value
		extinf.Store("3.200")
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/master.m3u8" {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
					"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
				return
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:9\n"+
				"#EXTINF:%[1]s,\n9.m4s\n#EXTINF:%[1]s,\n10.m4s\n", extinf.Load())
		}))
		t.Cleanup(origin.Close)
		reads := newFirstReads()
		loadApplied(t, reads, pulledChannel(origin.URL, "hls-program-date-time", 0, `segmentDuration: "2s"`))
		reapplied := startReads(t, reads, func() bool { return true })

		want := "segment-duration-off-grid: the source's segments are 3.2s, which the channel's " +
			"segmentDuration 2s does not divide"
		if got := heldFailure(t, reads); got != want {
			t.Errorf("held failure %q, want %q", got, want)
		}
		extinf.Store("4.000")
		if awaitReapply(t, reapplied) {
			t.Fatal("the re-apply was not refused")
		}
		if got := reads.failure("news"); got != "" {
			t.Errorf("a kept read's channel holds failure %q, want none", got)
		}
	})
	t.Run("a dead origin", func(t *testing.T) {
		origin := httptest.NewServer(http.NotFoundHandler())
		origin.Close()
		reads := newFirstReads()
		loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, ""))
		startReads(t, reads, nil)
		// The fetch that failed and how: what the reason's cut keeps. The cut
		// itself is the monitor's (TestStreamsCarriesTheFirstReadFailureAfterTheToken).
		want := "ingest: an hls-pull playlist fetch failed (connect): "
		if got := heldFailure(t, reads); !strings.HasPrefix(got, want) {
			t.Errorf("held failure %q, want the failed fetch's, starting %q", got, want)
		}
	})
	t.Run("a removed channel, one declared again, an old key's late failure, and an edit", func(t *testing.T) {
		// /a refuses at 3.2 s and /b at 3.6 s. While hang is set, /a's master
		// waits for free; /c's always waits for its request to end.
		var hang atomic.Bool
		release, once := make(chan struct{}), sync.Once{}
		free := func() { once.Do(func() { close(release) }) }
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			prefix, extinf := r.URL.Path[:2], map[string]string{"/a": "3.200", "/b": "3.600"}[r.URL.Path[:2]]
			if strings.HasSuffix(r.URL.Path, "/master.m3u8") {
				switch {
				case prefix == "/c":
					<-r.Context().Done()
					return
				case prefix == "/a" && hang.Load():
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
					"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
				return
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:9\n"+
				"#EXTINF:%[1]s,\n9.m4s\n#EXTINF:%[1]s,\n10.m4s\n", extinf)
		}))
		t.Cleanup(origin.Close)
		t.Cleanup(free)
		document := func(path string) config.Source {
			return pulledChannel(origin.URL+path, "hls-program-date-time", 0, `segmentDuration: "2s"`)
		}
		refusal := func(seconds string) string {
			return "segment-duration-off-grid: the source's segments are " + seconds +
				"s, which the channel's segmentDuration 2s does not divide"
		}
		reads := newFirstReads()
		loadApplied(t, reads, document("/a"))
		warned := make(logLines, 16)
		startReadsLogging(t, reads, slog.NewTextHandler(warned, &slog.HandlerOptions{Level: slog.LevelWarn}), nil)
		if got := heldFailure(t, reads); got != refusal("3.2") {
			t.Fatalf("held failure %q, want %q", got, refusal("3.2"))
		}

		loadApplied(t, reads, config.FromBytes("config.cue", []byte("channels: {}\n")))
		if got := reads.failure("news"); got != "" {
			t.Errorf("a removed channel holds failure %q, want none", got)
		}
		// Its read ends at its next waiting check, T/2 = 2 s after it failed.
		for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(10 * time.Millisecond) {
			reads.mu.Lock()
			_, running := reads.running["news"]
			reads.mu.Unlock()
			if !running {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the removed channel's read still runs at the test's deadline")
			}
		}
		hang.Store(true)
		loadApplied(t, reads, document("/a"))
		if got := reads.failure("news"); got != "" {
			t.Errorf("a channel declared again under the same key holds the removed one's failure %q, want none", got)
		}

		// The /a read hangs while the edit to /b is read and fails; then the /a
		// read fails too, and must leave /b's failure as it is.
		loadApplied(t, reads, document("/b"))
		if got := heldFailure(t, reads); got != refusal("3.6") {
			t.Fatalf("held failure %q, want %q", got, refusal("3.6"))
		}
		free()
		// The /a run logs its failure after the write it may make. The first
		// 3.2 s WARN was the removed run's; the second is this one's.
		deadline := time.After(testsupport.WaitCap(t))
		for seen := 0; seen < 2; {
			select {
			case err := <-warned:
				if strings.Contains(err, refusal("3.2")) {
					seen++
				}
			case <-deadline:
				t.Fatal("no WARN from the old key's read by the test's deadline")
			}
		}
		if got := reads.failure("news"); got != refusal("3.6") {
			t.Fatalf("once a read of the old key failed, the channel holds failure %q, want %q", got, refusal("3.6"))
		}

		loadApplied(t, reads, document("/c"))
		if got := reads.failure("news"); got != "" {
			t.Errorf("an edited pulled half holds the old key's failure %q, want none", got)
		}
	})
}

// TestAFailedFirstReadOfARedirectedMasterNamesTheFetchWithoutTheCDNsPath is
// #2444 (the coverage audit's gap 10) on the user's format B of #2405: a master
// redirected to a CDN that carries a token in its path, whose media playlist
// answers 404, leaves its channel awaiting_first_read holding a failure, and
// logging a WARN, that name the fetch relative to the URL the master was read
// from, beside the configured master, and never the CDN's path.
func TestAFailedFirstReadOfARedirectedMasterNamesTheFetchWithoutTheCDNsPath(t *testing.T) {
	const token = "PATH-TOKEN"
	cdn := "/bpk-token/" + token + "/live/"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			http.Redirect(w, r, cdn+"master.m3u8", http.StatusTemporaryRedirect)
		case cdn + "master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
		case cdn + "v1000/media.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:9\n"+
				"#EXTINF:4.000,\n9.m4s\n#EXTINF:4.000,\n10.m4s\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	reads := newFirstReads()
	loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, ""))
	warned := make(logLines, 16)
	startReadsLogging(t, reads, slog.NewTextHandler(warned, &slog.HandlerOptions{Level: slog.LevelWarn}), nil)

	want := "GET v4000/media.m3u8 (master " + origin.URL + "/master.m3u8) answered 404"
	if got := heldFailure(t, reads); strings.Contains(got, token) || !strings.Contains(got, want) {
		t.Errorf("held failure %q prints the CDN's path, or not %q", got, want)
	}
	select {
	case line := <-warned:
		if strings.Contains(line, token) || !strings.Contains(line, want) {
			t.Errorf("the WARN %q prints the CDN's path, or not %q", line, want)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no WARN by the test's deadline")
	}
}

// heldFailure is the first failure reads holds for news, by the test's deadline.
func heldFailure(t *testing.T, reads *firstReads) string {
	t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if failure := reads.failure("news"); failure != "" {
			return failure
		}
	}
	t.Fatal("no failure held by the test's deadline")
	return ""
}

// readFirst is the first read run makes for ch.
func readFirst(t *testing.T, ch config.ChannelConfig) (ingest.FirstRead, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer cancel()
	return ingest.ReadFirst(ctx, channel.InputSpecs(ch), ch.SegmentDuration.Duration(), timing.SystemClock{})
}
