package ingest

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// svtD and svtT are SVT's segment and target durations (ADR-0015: d 3.2 s
// under a 4 s target).
const (
	svtD = 3200 * time.Millisecond
	svtT = 4
)

// svtOrigin is SVT's shape: video at 90 kHz and audio at 48 kHz of 150 AAC
// frames a segment, both listed alike with a millisecond PDT on the 3.2 s grid,
// segment n listed once its PDT plus d has passed on the scripted clock. It
// records each track's earliest segment fetched, when its first was, and how
// many it served at or past their position's deadline, (n+1+2)·d on the grid.
type svtOrigin struct {
	t          *testing.T
	clock      *timing.ScriptedClock
	base       time.Time // segment 0's PDT, on the grid
	video      []byte
	audio      []byte
	videoUntil time.Time // the video playlist answers 404 before it
	audioFrom  time.Time // and the audio playlist from audioFrom until audioUntil
	audioUntil time.Time

	mu      sync.Mutex
	firstN  map[string]int64
	firstAt map[string]time.Time
	late    map[string]int
}

func newSVTOrigin(t *testing.T, clock *timing.ScriptedClock) *svtOrigin {
	return &svtOrigin{
		t: t, clock: clock, // segment 0 a hundred d before the clock, on the grid: the puller holds
		// requests to deadlines on the session clock, so it starts at the wall clock
		base:  time.Unix(0, clock.Now().UnixNano()/int64(svtD)*int64(svtD)).Add(-100 * svtD),
		video: encodeInit(t, testAVCInit(t, 90000)), audio: encodeInit(t, testAACInit(t, 48000)),
		firstN: map[string]int64{}, firstAt: map[string]time.Time{}, late: map[string]int{},
	}
}

func (o *svtOrigin) edge() int64 { return int64(o.clock.Now().Sub(o.base)/svtD) - 1 }

func (o *svtOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	track, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case name == "media.m3u8":
		now := o.clock.Now()
		if track == "v" && now.Before(o.videoUntil) || track == "a" && !now.Before(o.audioFrom) && now.Before(o.audioUntil) {
			http.NotFound(w, r)
			return
		}
		var b strings.Builder
		edge := o.edge()
		first := edge - 5
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n", svtT, first)
		for n := first; n <= edge; n++ {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:3.200,\n%d.m4s\n",
				o.base.Add(time.Duration(n)*svtD).UTC().Format("2006-01-02T15:04:05.000Z"), n)
		}
		_, _ = w.Write([]byte(b.String()))
	case name == "init.mp4" && track == "v":
		_, _ = w.Write(o.video)
	case name == "init.mp4":
		_, _ = w.Write(o.audio)
	default:
		var n int64
		if _, err := fmt.Sscanf(name, "%d.m4s", &n); err != nil || n > o.edge() {
			http.NotFound(w, r)
			return
		}
		o.mu.Lock()
		if first, ok := o.firstN[track]; !ok || n < first {
			o.firstN[track] = n
		}
		if _, ok := o.firstAt[track]; !ok {
			o.firstAt[track] = o.clock.Now()
		}
		if !o.clock.Now().Before(o.base.Add(time.Duration(n+3) * svtD)) {
			o.late[track]++
		}
		o.mu.Unlock()
		if track == "v" {
			_, _ = w.Write(testFragment(o.t, uint32(n+1), uint64(n)*288000, testVideoSamples(160, 1800), 8))
			return
		}
		samples := make([]mp4.Sample, 150)
		for i := range samples {
			samples[i] = mp4.Sample{Flags: syncSample, Dur: 1024}
		}
		_, _ = w.Write(testFragment(o.t, uint32(n+1), uint64(n)*153600, samples, 8))
	}
}

// svtJoin opens a session on the origin, as every dial does, steps its video
// and audio followers on the scripted clock as follow would, and returns the
// positions between the audio's earliest segment and the video's, and the time
// from the session's opening to the audio's first segment. A segment fetched
// past its deadline, or a late or repeated WARN, fails the test: its units are
// dropped (#2428 review r4, B4). A silence past zero then fails the audio's
// playlist for that long after its first segment, and the session is followed
// until two segments after it ends; the log is returned.
func svtJoin(t *testing.T, server string, origin *svtOrigin, silence time.Duration) (int64, time.Duration, string) {
	t.Helper()
	origin.mu.Lock()
	origin.firstN, origin.firstAt, origin.late = map[string]int64{}, map[string]time.Time{}, map[string]int{}
	origin.mu.Unlock()
	logged := &bytes.Buffer{}
	s := testPullSession(t, server, logged, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = svtD, timing.VideoTimescale
	s.branch.options.Clock, s.opened = origin.clock, origin.clock.Now()
	s.grid, _ = s.branch.options.gridTicks(deliveredTimescale)
	s.branch.input.Pull.PlaylistEntries = productionEntries(s)
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	s.tracks = map[api.TrackID]*cmafTrack{"v": {id: "v"}, "a": {id: "a"}}
	go func() { // the session's units, drained as the channel would
		for range s.units {
		}
	}()
	t.Cleanup(func() { close(s.units) })
	var followers []*follower
	due := map[*follower]time.Time{}
	for _, track := range []string{"a", "v"} { // the audio loads first, as it does when its fetch is quicker
		playlist, _ := url.Parse(server + "/" + track + "/media.m3u8")
		f := &follower{s: s, track: api.TrackID(track), playlist: playlist}
		followers, due[f] = append(followers, f), origin.clock.Now()
	}
	for range 6000 { // a minute, in 10 ms steps
		for _, f := range followers {
			if !origin.clock.Now().Before(due[f]) {
				due[f] = origin.clock.Now().Add(f.step(t.Context()))
			}
		}
		origin.mu.Lock()
		_, done := origin.firstN["a"]
		origin.mu.Unlock()
		if done && silence > 0 && origin.audioUntil.IsZero() {
			origin.audioFrom, origin.audioUntil = origin.clock.Now(), origin.clock.Now().Add(silence)
		}
		if done && (silence == 0 || !origin.clock.Now().Before(origin.audioUntil.Add(2*svtD))) {
			break
		}
		origin.clock.Advance(10 * time.Millisecond)
	}
	origin.mu.Lock()
	defer origin.mu.Unlock()
	v, vok := origin.firstN["v"]
	a, aok := origin.firstN["a"]
	if !vok || !aok {
		t.Fatalf("in a minute the video fetched a segment %t and the audio %t, want both; log:\n%s", vok, aok, logged)
	}
	if origin.late["a"]+origin.late["v"] > 0 || strings.Contains(logged.String(), "repeats media") ||
		strings.Contains(logged.String(), "after its position's deadline") {
		t.Errorf("audio fetched %d segments and video %d past their deadlines (audio from %d, video from %d), want none; log:\n%s",
			origin.late["a"], origin.late["v"], a, v, logged)
	}
	return a - v, origin.firstAt["a"].Sub(s.opened), logged.String()
}

// TestAudioAndVideoStartAtTheSamePositionOnEveryDial is the user's option 2 on
// #2428 (2026-11-25): after its wait for the first video placement, an audio
// track joins at the segment its video first placed, not at its newest listed,
// so a restart scheduled from the operator page starts audio and video at the
// same position. Every start, restart and redial is a new session (dialHLSPull),
// so each is a session opened on SVT's shape: a start at every phase of d in
// 100 ms steps, a restart as a second session on the same origin, and a redial
// whose video playlist fails for 10 s after it opens. It logs the time to the
// first audio segment, the measurement row 3 of the PR's table gives.
func TestAudioAndVideoStartAtTheSamePositionOnEveryDial(t *testing.T) {
	// On a grid line just past the wall clock, so every run sweeps the same phases.
	clock := timing.NewScriptedClock(time.Unix(0, time.Now().UnixNano()/int64(svtD)*int64(svtD)).Add(svtD))
	origin := newSVTOrigin(t, clock)
	server := httptest.NewServer(origin)
	defer server.Close()

	var worst, sum time.Duration
	apart := 0
	phases := int(svtD / (100 * time.Millisecond))
	for phase := range phases {
		clock.Advance(svtD + 100*time.Millisecond) // the next phase, one segment on
		gap, wait, _ := svtJoin(t, server.URL, origin, 0)
		if gap != 0 {
			apart++
			t.Errorf("start at phase %d of d: the audio's first position was %d from the video's, want 0", phase, gap)
		}
		worst, sum = max(worst, wait), sum+wait
	}
	t.Logf("start, %d phases of d: audio and video apart on %d; first audio after %v on average, %v at worst",
		phases, apart, sum/time.Duration(phases), worst)

	// The run before the restart, which then opens 2.5 s into a segment, where the
	// newest listed moves on between the two tracks' first loads.
	clock.Advance(7*svtD - clock.Now().Sub(origin.base)%svtD + 2500*time.Millisecond)
	if gap, wait, _ := svtJoin(t, server.URL, origin, 0); gap != 0 {
		t.Errorf("restart: the audio's first position was %d from the video's, want 0", gap)
	} else {
		t.Logf("restart: first audio after %v", wait)
	}

	clock.Advance(7*svtD - clock.Now().Sub(origin.base)%svtD + 1700*time.Millisecond)
	origin.videoUntil = clock.Now().Add(10 * time.Second)
	if gap, wait, _ := svtJoin(t, server.URL, origin, 0); gap != 0 {
		t.Errorf("redial with its video failing 10 s: the audio's first position was %d from the video's, want 0", gap)
	} else {
		t.Logf("redial, video failing 10 s: first audio after %v", wait)
	}
	origin.videoUntil = time.Time{}

	// A start whose first audio load fails, the video placing before its retry:
	// the audio's first join in the session is at its video's first position
	// all the same (review r4 on #2428, its (a)).
	apart = 0
	for phase := range phases {
		clock.Advance(svtD + 100*time.Millisecond)
		origin.audioFrom, origin.audioUntil = clock.Now(), clock.Now().Add(time.Millisecond)
		if gap, _, _ := svtJoin(t, server.URL, origin, 0); gap != 0 {
			apart++
			t.Errorf("start at phase %d of d, first audio load failed: the audio's first position was %d from the video's, want 0",
				phase, gap)
		}
	}
	t.Logf("start with the first audio load failing, %d phases of d: audio and video apart on %d", phases, apart)

	// An audio that waited, then whose playlist failed for 30 s, past the video's
	// first position leaving the playlist: it joins at the earliest segment still
	// deliverable, fetching none past its deadline (svtJoin), not at the oldest
	// listed (review r4 on #2428, B4).
	clock.Advance(svtD + 100*time.Millisecond)
	origin.audioFrom, origin.audioUntil = clock.Now().Add(time.Millisecond), clock.Now().Add(30*time.Second)
	gap, wait, _ := svtJoin(t, server.URL, origin, 0)
	t.Logf("audio failing 30 s after its wait: first audio after %v, %d positions from the video's first", wait, gap)

	// An audio that joined, then whose playlist failed past its idle timeout of
	// 3·T: its rejoin is not a first join, so it is at its newest as before.
	clock.Advance(svtD + 100*time.Millisecond)
	origin.audioFrom, origin.audioUntil = time.Time{}, time.Time{}
	_, _, logged := svtJoin(t, server.URL, origin, 4*svtT*time.Second)
	var rejoin string
	joins := 0
	for line := range strings.Lines(logged) {
		if strings.Contains(line, "joining an hls-pull") && strings.Contains(line, "track=a") {
			joins, rejoin = joins+1, line
		}
	}
	var newest, sequence uint64
	_, after, _ := strings.Cut(rejoin, " newest=")
	if _, err := fmt.Sscanf(after, "%d sequence=%d", &newest, &sequence); joins != 2 || err != nil || sequence != newest {
		t.Errorf("an audio silent past its idle timeout joined %d times, the last saying %q, want twice, "+
			"the rejoin at its newest listed; log:\n%s", joins, rejoin, logged)
	}
}

// pdtAnchorSession is a session on the PDT anchor at d = 1 s, on the origin at
// server, declaring tracks, on a scripted clock that starts at the wall clock,
// counting refusals in refusals and logging to logged.
func pdtAnchorSession(t *testing.T, server string, logged *bytes.Buffer, refusals *recordingRefusals,
	tracks ...demux.TrackBinding) (*hlsSession, *timing.ScriptedClock) {
	t.Helper()
	s := testPullSession(t, server, logged, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.grid = deliveredTimescale
	s.branch.input.Tracks = tracks
	s.tracks = map[api.TrackID]*cmafTrack{}
	for _, track := range tracks {
		s.tracks[track.ID] = &cmafTrack{id: track.ID}
	}
	s.branch.options.Refusals = refusals
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock, s.opened = clock, clock.Now()
	return s, clock
}

var (
	pulledVideo = demux.TrackBinding{ID: "v", Kind: demux.KindVideo}
	pulledAudio = demux.TrackBinding{ID: "a", Kind: demux.KindAudio}
)

// TestAnAudioWithNoVideoToFollowJoinsOnItsFirstLoad is #2354's "nothing to wait
// for" (#2390's coverage gap 2, probe B4): an audio track waits for its
// session's first video placement only when the session declares a video track
// and its playlist lists a PDT. An audio-only session on a PDT playlist joins on
// its first load; an audio whose playlist lists no PDT, beside a declared video,
// joins on its first load too, and its segments are refused pdt-missing, told
// rather than waited on in silence.
func TestAnAudioWithNoVideoToFollowJoinsOnItsFirstLoad(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	s, _ := pdtAnchorSession(t, server.URL, &bytes.Buffer{}, &recordingRefusals{}, pulledAudio)
	playlist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	audio := &follower{s: s, track: "a", playlist: playlist}
	audio.step(t.Context())
	if !audio.joined || audio.waiting {
		t.Errorf("an audio-only session on a PDT playlist: after its first load the audio joined %t and waits %t, "+
			"want joined, not waiting", audio.joined, audio.waiting)
	}

	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n" +
				"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.000,\n0.m4s\n#EXTINF:1.000,\n1.m4s\n"))
			return
		}
		http.NotFound(w, r)
	}))
	defer bare.Close()
	refusals := &recordingRefusals{}
	s, _ = pdtAnchorSession(t, bare.URL, &bytes.Buffer{}, refusals, pulledVideo, pulledAudio)
	playlist, _ = url.Parse(bare.URL + "/audio/media.m3u8")
	audio = &follower{s: s, track: "a", playlist: playlist}
	audio.step(t.Context())
	if !audio.joined || audio.waiting {
		t.Errorf("an audio playlist with no PDT beside a declared video: after its first load the audio joined %t "+
			"and waits %t, want joined, not waiting", audio.joined, audio.waiting)
	}
	if got := refusals.count(TransportHLSPull, RefusedPDTMissing); got == 0 {
		t.Error("the PDT-less audio's segments were never refused pdt-missing, want them told")
	}
}

// idleWarns is how many idle WARN lines logged names track.
func idleWarns(logged *bytes.Buffer, track string) int {
	n := 0
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "served nothing for its idle timeout") &&
			strings.Contains(line, "track="+track+" ") {
			n++
		}
	}
	return n
}

// TestAWaitingAudioIsWarnedOfOnlyOnceItsPlaylistFails is #2354's idle rule for a
// waiting audio (#2390's coverage gap 7): an audio waiting for its video is
// served its playlist, so past its idle bound of 3·T it goes quiet with no idle
// WARN; an audio that waited, for less than, exactly or more than 3·T, and whose
// playlist then fails is warned of and counted idle once, as any track is (#2452).
func TestAWaitingAudioIsWarnedOfOnlyOnceItsPlaylistFails(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()

	logged := &bytes.Buffer{}
	s, clock := pdtAnchorSession(t, server.URL, logged, &recordingRefusals{}, pulledVideo, pulledAudio)
	playlist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	audio := &follower{s: s, track: "a", playlist: playlist}
	for range 6 { // 6·T at T = 1 s, twice the idle bound
		audio.step(t.Context())
		clock.Advance(time.Second)
	}
	s.writing.Lock()
	quiet := s.quiet["a"]
	s.writing.Unlock()
	if got := idleWarns(logged, "a"); got != 0 || !quiet || audio.joined {
		t.Errorf("an audio waiting 6·T on a served playlist: %d idle WARNs, quiet %t, joined %t, want none, quiet, "+
			"not joined; log:\n%s", got, quiet, audio.joined, logged)
	}

	for _, wait := range []int{1, 2, 3, 4, 6} { // in T: below, at and past the idle bound
		logged = &bytes.Buffer{}
		refusals := &recordingRefusals{}
		s, clock = pdtAnchorSession(t, server.URL, logged, refusals, pulledVideo, pulledAudio)
		audio = &follower{s: s, track: "a", playlist: playlist}
		for i := range wait + 6 {
			if i == wait { // the audio waited; now its playlist fails
				audio.playlist, _ = url.Parse(server.URL + "/unserved-audio.m3u8")
			}
			audio.step(t.Context())
			clock.Advance(time.Second)
		}
		if got, n := idleWarns(logged, "a"), refusals.count(TransportHLSPull, RefusedIdle); got != 1 || n != 1 {
			t.Errorf("an audio that waited %d·T, then whose playlist failed for 6·T: %d idle WARNs, counted idle %d "+
				"times, want 1 and 1; log:\n%s", wait, got, n, logged)
		}
	}
}

// TestWithNoListedSegmentInTimeTheAudioJoinsAtItsNewest is withVideo's fallback
// (#2390's coverage gap 8): an audio whose video has placed joins at the
// earliest listed segment that ends after the video's first position and is
// still in time; when every listed segment is past its deadline, none
// qualifies, and it joins at its newest listed. The origin's playlist is held
// at one instant while the session's clock is 30 s past it.
func TestWithNoListedSegmentInTimeTheAudioJoinsAtItsNewest(t *testing.T) {
	listedAt := time.Now()
	origin := newPullOriginOn(t, func() time.Time { return listedAt })
	server := httptest.NewServer(origin)
	defer server.Close()
	logged := &bytes.Buffer{}
	s, clock := pdtAnchorSession(t, server.URL, logged, &recordingRefusals{}, pulledVideo, pulledAudio)
	video := &follower{s: s, track: "v"}
	if !video.deliver(origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the video header was refused")
	}
	edge := origin.edge()
	if !video.deliver(origin.segment(edge), pulled{sequence: uint64(edge), pdt: time.Unix(origin.base+edge, 0),
		pdtDigits: 3}, time.Now().Add(time.Hour)) {
		t.Fatal("the video segment was refused")
	}
	clock.Advance(30 * time.Second)
	s.opened = clock.Now()
	playlist, _ := url.Parse(server.URL + "/audio/media.m3u8")
	audio := &follower{s: s, track: "a", playlist: playlist}
	audio.step(t.Context())
	want := fmt.Sprintf("newest=%d sequence=%d", edge, edge)
	if !audio.joined || !strings.Contains(logged.String(), want) {
		t.Errorf("every listed audio segment past its deadline: the audio joined %t, want joined saying %q; log:\n%s",
			audio.joined, want, logged)
	}
}

// slowSegments serves an origin's segments taking took each on the session's
// scripted clock, as a loaded rig's fetch does.
type slowSegments struct {
	origin http.Handler
	clock  *timing.ScriptedClock
	took   time.Duration
}

func (s slowSegments) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.origin.ServeHTTP(w, r)
	if strings.HasSuffix(r.URL.Path, ".m4s") {
		s.clock.Advance(s.took)
	}
}

// TestAnAudiosFirstJoinSkipsASegmentItsFetchCannotReachInTime is D-2536-1
// (#2536): withVideo keeps a segment only if its deadline is more than the
// session's video's first fetch away, so an audio whose earliest segment from
// the video's first position is due sooner than that skips it for the next,
// rather than fetching it late, dropping its units and saying so. Every segment
// fetch takes 40 ms on the scripted clock; the audio loads its playlist 20 ms
// before that segment's deadline.
func TestAnAudiosFirstJoinSkipsASegmentItsFetchCannotReachInTime(t *testing.T) {
	const took = 40 * time.Millisecond
	clock := timing.NewScriptedClock(time.Unix(0, time.Now().UnixNano()/int64(svtD)*int64(svtD)).Add(svtD / 2))
	origin := newSVTOrigin(t, clock)
	server := httptest.NewServer(slowSegments{origin: origin, clock: clock, took: took})
	defer server.Close()
	logged := &bytes.Buffer{}
	reporter := &recordingReporter{}
	s := testPullSession(t, server.URL, logged, reporter)
	s.branch.options.SegmentDuration, s.branch.options.Timescale = svtD, timing.VideoTimescale
	s.branch.options.Clock, s.opened = clock, clock.Now()
	s.grid, _ = s.branch.options.gridTicks(deliveredTimescale)
	s.branch.input.Pull.PlaylistEntries = productionEntries(s)
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	s.tracks = map[api.TrackID]*cmafTrack{"v": {id: "v"}, "a": {id: "a"}}
	go func() { // the session's units, drained as the channel would
		for range s.units {
		}
	}()
	t.Cleanup(func() { close(s.units) })
	follower := func(track string) *follower {
		playlist, _ := url.Parse(server.URL + "/" + track + "/media.m3u8")
		return &follower{s: s, track: api.TrackID(track), playlist: playlist}
	}

	edge := origin.edge()
	follower("v").step(t.Context())
	origin.mu.Lock()
	first, placed := origin.firstN["v"]
	origin.mu.Unlock()
	if !placed || first != edge {
		t.Fatalf("the video fetched from %d (fetched %t), want its newest listed, %d; log:\n%s", first, placed, edge, logged)
	}
	// The audio segment at the video's first position is due at (edge+3)·d.
	clock.Advance(origin.base.Add(time.Duration(edge+3)*svtD - took/2).Sub(clock.Now()))
	follower("a").step(t.Context())

	origin.mu.Lock()
	audio := origin.firstN["a"]
	origin.mu.Unlock()
	reporter.mu.Lock()
	drops := fmt.Sprint(reporter.drops)
	reporter.mu.Unlock()
	if audio != edge+1 || strings.Contains(logged.String(), "after its position's deadline") || drops != "map[]" {
		t.Errorf("an audio segment due %v after the audio's load, the video's first fetch taking %v: the audio "+
			"fetched from %d and dropped %s, want from %d, nothing dropped and no late WARN; log:\n%s",
			took/2, took, audio, drops, edge+1, logged)
	}
}
