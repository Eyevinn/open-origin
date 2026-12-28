package ingest

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestAudioIsMovedByWhatItsVideoWasMoved is #2354's criterion 1 on its shape
// (skynewsarabia, trial #2353): at d = 4 s the video PDT is printed in whole
// seconds, one second before each grid line, and the audio's to the
// millisecond, both at the same media time. place moves the video 1 s onto the
// grid line and the audio by the same second, so the two end where the source
// put them against each other, 0.0000 s apart, both 1.0000 s on.
func TestAudioIsMovedByWhatItsVideoWasMoved(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	video := p.f
	p.audio(48000)
	audio := p.f
	for n := range int64(3) {
		p.f = video
		v := p.fragment(n, uint64(n)*4*90000, pdt(n), 0)
		p.f = audio
		a := p.audioUnits(n, uint64(n)*4*48000, pdt(n), 48000)
		grid := pdt(n).Add(time.Second).Unix() * deliveredTimescale
		if len(v) != 25 || v[0] != grid {
			t.Fatalf("video segment %d offered %d units from %v, want 25 from the grid line %d", n, len(v), v, grid)
		}
		if len(a) != 48 || a[0] != v[0] {
			t.Errorf("audio segment %d offered %d units from %v, want 48 from its video's first, %d: %s apart",
				n, len(a), a, v[0], ticksDuration(v[0]-a[0], deliveredTimescale))
		}
	}
}

// TestRenditionsMovedOtherwiseAtOnePositionAreRefused is #2354's decision
// (comment of 2026-11-25): renditions must agree on the move, since the audio
// follows one. A second video rendition whose PDT at the same position is
// moved half a second where the first was moved one is refused pdt-off-grid by
// name; at the next position, moved as the first, it is placed.
func TestRenditionsMovedOtherwiseAtOnePositionAreRefused(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	p.f.s.tracks["w"] = &cmafTrack{id: "w"}
	other := &follower{s: p.f.s, track: "w"}
	if !other.deliver(p.origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the second rendition's header was refused")
	}
	if got := p.fragment(0, 0, pdt(0), 0); len(got) != 25 {
		t.Fatalf("the first rendition offered %d units, want 25", len(got))
	}
	p.f = other
	if got := p.fragment(0, 0, pdt(0).Add(500*time.Millisecond), 0); len(got) != 0 {
		t.Errorf("the second rendition, moved 0.5 s where the first was moved 1 s, offered %d units, want it refused",
			len(got))
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 1 {
		t.Errorf("refused pdt-off-grid %d times, want 1", got)
	}
	// The user's option 1 (2026-11-25): the detail names the other rendition and both moves.
	for _, want := range []string{"renditions must agree", "rendition v", "the video 500ms", "moved 1s"} {
		if !strings.Contains(p.logged.String(), want) {
			t.Errorf("the refusal's detail does not say %q:\n%s", want, p.logged)
		}
	}
	if got := p.fragment(1, 4*90000, pdt(1), 0); len(got) != 25 {
		t.Errorf("the second rendition, moved as the first, offered %d units, want 25", len(got))
	}
}

// TestRenditionsAtTwoTimescalesAreBothPlacedUnderOnePDT is #2681's criterion
// 1: one PDT 1 ms before a 2 s grid line, printed to the millisecond, is rounded
// by place to each rendition's own ticks, 90 at 90 kHz and 15 (0.977 ms) at
// 15360 Hz. The two moves are one within that rounding, so the rendition placed
// second is placed too, at every other timescale and with the PDT on the grid.
func TestRenditionsAtTwoTimescalesAreBothPlacedUnderOnePDT(t *testing.T) {
	for _, c := range []struct {
		name  string
		pdt   time.Duration // past a whole even second, printed to the millisecond
		scale int64
	}{
		{"1ms-before-grid-15360", 1999 * time.Millisecond, 15360},
		{"1ms-after-grid-15360", 2001 * time.Millisecond, 15360},
		{"1ms-before-grid-12800", 1999 * time.Millisecond, 12800},
		{"1ms-before-grid-48000", 1999 * time.Millisecond, 48000},
		{"on-grid-15360", 0, 15360},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPDTSession(t)
			p.f.s.branch.options.SegmentDuration = 2 * time.Second
			other := &follower{s: p.f.s, track: "w"}
			seg := pulled{sequence: 7, pdt: p.base.Truncate(2 * time.Second).Add(c.pdt), pdtDigits: 3}
			p.f.s.writing.Lock()
			defer p.f.s.writing.Unlock()
			if _, err := p.f.place(0, 90000, true, seg); err != nil {
				t.Fatalf("the 90 kHz rendition was refused: %v", err)
			}
			if _, err := other.place(0, c.scale, true, seg); err != nil {
				t.Errorf("the %d Hz rendition under the same PDT was refused: %v", c.scale, err)
			}
		})
	}
}

// TestRenditionsMovedBeyondTheirRoundingAreRefused is #2681's criterion 2: the
// agreement is no wider than place's rounding, which takes a fraction in
// [k − ½, k + ½) of a tick to k, so two moves from one PDT differ by less than
// half a tick of each scale. Against a 90 kHz move of 90 ticks (1 ms), a 15360 Hz
// move of 15 ticks (0.977 ms) is placed, and one a tick either side (0.911 ms,
// 1.042 ms) is refused as moved otherwise; at one timescale, where one PDT
// rounds alike, a move one tick apart (91 at 90 kHz) is refused too.
func TestRenditionsMovedBeyondTheirRoundingAreRefused(t *testing.T) {
	for _, c := range []struct {
		ticks, scale int64
		agrees       bool
	}{{14, 15360, false}, {15, 15360, true}, {16, 15360, false}, {90, 90000, true}, {91, 90000, false}} {
		p := newPDTSession(t)
		other := &follower{s: p.f.s, track: "w"}
		p.f.s.writing.Lock()
		if err := p.f.placedVideo(videoMove{track: "v", position: 3, ticks: 90, scale: 90000}, pulled{}); err != nil {
			t.Fatalf("the first rendition was refused: %v", err)
		}
		err := other.placedVideo(videoMove{track: "w", position: 3, ticks: c.ticks, scale: c.scale}, pulled{})
		p.f.s.writing.Unlock()
		switch {
		case c.agrees && err != nil:
			t.Errorf("a %d Hz move of %d ticks against 90 of 90 kHz was refused: %v", c.scale, c.ticks, err)
		case !c.agrees && (err == nil || !strings.Contains(err.Error(), "renditions must agree")):
			t.Errorf("a %d Hz move of %d ticks against 90 of 90 kHz gave %v, want it refused as moved otherwise",
				c.scale, c.ticks, err)
		}
	}
}

// productionEntries is the PlaylistEntries a channel at the schema's default
// 60 s window gives an hls-pull input on s's d, as channel.playlistEntries
// derives it: the window over d, plus three.
func productionEntries(s *hlsSession) int {
	return int(60*time.Second/s.branch.options.SegmentDuration) + 3
}

// TestThePositionsHeldAreBoundedWhileARenditionDisagrees is B2 of #2428's
// second review: a rendition that agrees once and then disagrees at every
// position stays served, so not idle, and must not hold every position since.
// After 60 positions the session holds at most PlaylistEntries + 1 of them.
func TestThePositionsHeldAreBoundedWhileARenditionDisagrees(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	p.f.s.branch.input.Pull.PlaylistEntries = productionEntries(p.f.s)
	p.f.s.tracks["w"] = &cmafTrack{id: "w"}
	video, other := p.f, &follower{s: p.f.s, track: "w"}
	if !other.deliver(p.origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the second rendition's header was refused")
	}
	for n := range int64(60) {
		p.f = video
		if got := p.fragment(n, uint64(n)*4*90000, pdt(n), 0); len(got) != 25 {
			t.Fatalf("the first rendition offered %d units at position %d, want 25", len(got), n)
		}
		p.f = other
		at := pdt(n)
		if n > 0 {
			at = at.Add(500 * time.Millisecond)
		}
		p.fragment(n, uint64(n)*4*90000, at, 0)
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 59 {
		t.Errorf("refused pdt-off-grid %d times, want 59", got)
	}
	p.f.s.writing.Lock()
	held := len(p.f.s.videoAt)
	p.f.s.writing.Unlock()
	if held > p.f.s.branch.input.Pull.PlaylistEntries+1 {
		t.Errorf("after 60 positions the session holds %d, want at most PlaylistEntries + 1 = %d", held,
			p.f.s.branch.input.Pull.PlaylistEntries+1)
	}
}

// TestARenditionBehindIsJudgedAgainstThePositionItPlaces is N1 of #2428's
// review: whichever rendition is ahead, one that places a position the other
// already placed is judged against that position's move, not the other's
// latest. The first rendition places two positions moved 1 s; the second, a
// position behind, places the first of them moved 0.5 s and is refused. The
// input's PlaylistEntries is the production value for this shape, so the
// first position is still held.
func TestARenditionBehindIsJudgedAgainstThePositionItPlaces(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	p.f.s.branch.input.Pull.PlaylistEntries = productionEntries(p.f.s)
	p.f.s.tracks["w"] = &cmafTrack{id: "w"}
	other := &follower{s: p.f.s, track: "w"}
	if !other.deliver(p.origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the second rendition's header was refused")
	}
	for n := range int64(2) {
		if got := p.fragment(n, uint64(n)*4*90000, pdt(n), 0); len(got) != 25 {
			t.Fatalf("the first rendition offered %d units at position %d, want 25", len(got), n)
		}
	}
	p.f = other
	if got := p.fragment(0, 0, pdt(0).Add(500*time.Millisecond), 0); len(got) != 0 {
		t.Errorf("the rendition behind, moved 0.5 s where the first was moved 1 s at the same position, "+
			"offered %d units, want it refused", len(got))
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 1 {
		t.Errorf("refused pdt-off-grid %d times, want 1", got)
	}
}

// TestAudioWaitsForTheFirstVideoPlacement is #2354's decision (comment of
// 2026-11-25): an audio track on the PDT anchor loads its playlist but joins it,
// and fetches nothing, until its session has placed a video segment, so its
// first segment is moved as its video.
func TestAudioWaitsForTheFirstVideoPlacement(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.grid = deliveredTimescale
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	s.tracks["a"] = &cmafTrack{id: "a"}
	playlist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	audio := &follower{s: s, track: "a", playlist: playlist}
	edge := origin.edge()
	fetched := func() int { // the newest at the first load, or the one after it should a second pass
		return origin.served("/audio/"+strconv.FormatInt(edge, 10)+".m4s") +
			origin.served("/audio/"+strconv.FormatInt(edge+1, 10)+".m4s")
	}

	if wait := audio.step(t.Context()); wait != audio.half() || audio.joined || fetched() != 0 {
		t.Errorf("before any video placement the audio waited %v, joined %t and fetched its newest %d times, "+
			"want T/2, not joined, none", wait, audio.joined, fetched())
	}
	if origin.served("/audio/media.m3u8") != 1 {
		t.Errorf("the audio playlist was loaded %d times, want 1", origin.served("/audio/media.m3u8"))
	}

	// N2 of #2428's review: the origin serves the audio's playlist while it
	// waits, so however long the video takes, the audio is not idle.
	refusals := &recordingRefusals{}
	s.branch.options.Refusals = refusals
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock, s.opened = clock, clock.Now()
	for range 12 { // 6·T, twice the idle bound of 3·T
		clock.Advance(audio.half())
		audio.step(t.Context())
	}
	if got := refusals.count(TransportHLSPull, RefusedIdle); got != 0 || audio.joined {
		t.Errorf("waiting 6·T for the video, the audio was counted idle %d times and joined %t, want 0 and not "+
			"joined", got, audio.joined)
	}

	video := &follower{s: s, track: "v"}
	if !video.deliver(origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the video header was refused")
	}
	n := origin.edge()
	if !video.deliver(origin.segment(n), pulled{sequence: uint64(n), pdt: time.Unix(origin.base+n, 0), pdtDigits: 3},
		time.Now().Add(time.Hour)) {
		t.Fatal("the video segment was refused")
	}
	audio.step(t.Context())
	if !audio.joined || fetched() == 0 {
		t.Errorf("after the video placed, the audio joined %t and fetched its newest %d times, want joined and fetched",
			audio.joined, fetched())
	}
}

// TestAnInputWhoseVideoIsNeverServedIsReportedGoneThoughItsAudioWaits is B3 of
// #2428's second review: an origin that serves the audio's playlist but never
// the video's leaves the audio waiting. The waiting audio goes quiet, uncounted,
// so once the video is idle too the input is reported gone, as at the base;
// only the video is counted idle.
func TestAnInputWhoseVideoIsNeverServedIsReportedGoneThoughItsAudioWaits(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.grid = deliveredTimescale
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	s.tracks["a"] = &cmafTrack{id: "a"}
	refusals := &recordingRefusals{}
	s.branch.options.Refusals = refusals
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock, s.opened = clock, clock.Now()
	audioPlaylist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	videoPlaylist, _ := url.Parse(server.URL + "/unserved.m3u8")
	audio := &follower{s: s, track: "a", playlist: audioPlaylist}
	video := &follower{s: s, track: "v", playlist: videoPlaylist}
	for range 4 * pullRequestBound / time.Second { // past the video's idle bound, 3 × the request bound
		video.step(t.Context())
		audio.step(t.Context())
		clock.Advance(time.Second)
	}
	s.writing.Lock()
	gone, quiet := s.gone, fmt.Sprint(s.quiet)
	s.writing.Unlock()
	if !gone || audio.joined {
		t.Errorf("no video served for 4 request bounds: the input reported gone %t (quiet %s), the audio joined %t; "+
			"want gone and not joined", gone, quiet, audio.joined)
	}
	if got := refusals.count(TransportHLSPull, RefusedIdle); got != 1 {
		t.Errorf("counted idle %d times, want 1, the video's alone", got)
	}
}

// A waiting audio whose own playlist then fails is no longer served: its
// silence is counted idle like any track's (#2428's third review).
func TestAWaitingAudioWhosePlaylistFailsIsCountedIdle(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.grid = deliveredTimescale
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	s.tracks["a"] = &cmafTrack{id: "a"}
	refusals := &recordingRefusals{}
	s.branch.options.Refusals = refusals
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock, s.opened = clock, clock.Now()
	audioPlaylist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	videoPlaylist, _ := url.Parse(server.URL + "/unserved.m3u8")
	audio := &follower{s: s, track: "a", playlist: audioPlaylist}
	video := &follower{s: s, track: "v", playlist: videoPlaylist}
	for i := range 4 * pullRequestBound / time.Second {
		if i == 1 { // the audio waited once; now its playlist fails too
			audio.playlist, _ = url.Parse(server.URL + "/unserved-audio.m3u8")
		}
		video.step(t.Context())
		audio.step(t.Context())
		clock.Advance(time.Second)
	}
	if got := refusals.count(TransportHLSPull, RefusedIdle); got != 2 {
		t.Errorf("counted idle %d times, want 2: the video's and the audio's, whose playlist failed", got)
	}
}
