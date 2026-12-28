package ingest

// Concern file: an arrival-time hls-pull channel's audio held for its video
// (#2528): it waits for its session's first video unit, starts at that video's
// position, keeps a resumed channel's catch-up start, and wakes when the
// session offers a video unit, against hack/cmafposter's origin on a scripted
// clock.

import (
	"bytes"
	"context"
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
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// posterOrigin is hack/cmafposter's -serve hls -segment-fragments 2 on a
// scripted clock: video segments of two 2 s fragments at 25 fps, one GOP a
// segment; audio segments of two fragments of 94 AAC frames, 4.010667 s a
// segment. Each track lists segment n once its last sample has ended, its PDT
// the segment's start on base, so audio's newest listed trails video's by
// (n+1)·10.67 ms (#2528's debug record, §Premise).
type posterOrigin struct {
	t           *testing.T
	clock       *timing.ScriptedClock
	base        time.Time
	video, audi []byte
}

func (o *posterOrigin) span(audio bool) time.Duration {
	if audio {
		return time.Duration(2*94*1024) * time.Second / 48000
	}
	return 4 * time.Second
}

func (o *posterOrigin) edge(audio bool) int64 {
	return int64(o.clock.Now().Sub(o.base)/o.span(audio)) - 1
}

func (o *posterOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	track, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	audio := strings.HasPrefix(track, "a")
	var n int64
	switch {
	case name == "media.m3u8":
		var b strings.Builder
		edge := o.edge(audio)
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:5\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n", edge-5)
		for n := edge - 5; n <= edge; n++ {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.6f,\n%d.m4s\n",
				o.base.Add(time.Duration(n)*o.span(audio)).UTC().Format(time.RFC3339Nano), o.span(audio).Seconds(), n)
		}
		_, _ = w.Write([]byte(b.String()))
	case name == "init.mp4" && audio:
		_, _ = w.Write(o.audi)
	case name == "init.mp4":
		_, _ = w.Write(o.video)
	case func() bool { _, err := fmt.Sscanf(name, "%d.m4s", &n); return err != nil || n > o.edge(audio) }():
		http.NotFound(w, r)
	default:
		var body []byte
		for k := range int64(2) {
			sequence := uint32(2*n + k + 1)
			if audio {
				samples := make([]mp4.Sample, 94)
				for i := range samples {
					samples[i] = mp4.Sample{Flags: syncSample, Dur: 1024}
				}
				body = append(body, testFragment(o.t, sequence, uint64(2*n+k)*94*1024, samples, 8)...)
				continue
			}
			samples := testVideoSamples(50, 3600)
			if k == 1 {
				samples[0].Flags = nonSyncSample
			}
			body = append(body, testFragment(o.t, sequence, uint64(2*n+k)*50*3600, samples, 8)...)
		}
		_, _ = w.Write(body)
	}
}

// pullPoster joins an arrival-time session of one video and two audio tracks
// to a posterOrigin phase past its base, steps the followers on the scripted
// clock in 1 ms steps for span, and returns the units in the order offered.
// The audio's first load is sent 5 ms before the video's (a 573 KB segment
// against a 33 KB one), or, videoFirst, 1 ms after it while the video's first
// segment is still being fetched (review r2 of #2531, B3): dialHLSPull starts the
// followers in the input's track order, and a channel declares its video first.
// resumed, when set, is the channel's catch-up (#2520).
func pullPoster(t *testing.T, phase, span time.Duration, resumed *inputclock.Arrivals, videoFirst bool) []api.MediaUnit {
	t.Helper()
	// On the poster's 8 s grid, its scripted instants ahead of the wall clock
	// the puller's request deadlines are held to.
	base := time.Unix(time.Now().Unix()/8*8+16-40, 0)
	clock := timing.NewScriptedClock(base.Add(phase))
	o := &posterOrigin{t: t, clock: clock, base: base,
		video: encodeInit(t, testAVCInit(t, 90000)), audi: encodeInit(t, testAACInit(t, 48000))}
	fetching, fetched := make(chan struct{}), make(chan struct{}) // the video's first segment
	var held sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if videoFirst && strings.HasPrefix(r.URL.Path, "/v/") && strings.HasSuffix(r.URL.Path, ".m4s") {
			held.Do(func() { close(fetching); <-fetched })
		}
		o.ServeHTTP(w, r)
	}))
	defer server.Close()

	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.branch.options.Clock, s.opened, s.branch.options.Arrivals = clock, clock.Now(), resumed
	s.grid = 0 // arrival-time
	s.branch.input.Tracks = []demux.TrackBinding{
		{ID: "a0", Kind: demux.KindAudio}, {ID: "a1", Kind: demux.KindAudio}, {ID: "v", Kind: demux.KindVideo}}
	s.tracks = map[api.TrackID]*cmafTrack{}
	type stepper struct {
		f   *follower
		due time.Time
	}
	var steppers []*stepper
	for _, track := range s.branch.input.Tracks {
		playlist, _ := url.Parse(server.URL + "/" + string(track.ID) + "/media.m3u8")
		s.tracks[track.ID] = &cmafTrack{id: track.ID}
		st := &stepper{f: &follower{s: s, track: track.ID, playlist: playlist}, due: clock.Now()}
		if track.Kind == demux.KindVideo && !videoFirst {
			st.due = st.due.Add(5 * time.Millisecond)
		}
		steppers = append(steppers, st)
	}
	if videoFirst {
		video := steppers[len(steppers)-1]
		due := make(chan time.Duration)
		go func() { due <- video.f.step(context.Background()) }()
		<-fetching
		clock.Advance(time.Millisecond)
		for _, st := range steppers[:len(steppers)-1] {
			st.due = clock.Now().Add(st.f.step(context.Background()))
		}
		close(fetched)
		video.due = clock.Now().Add(<-due)
	}
	var units []api.MediaUnit
	done := make(chan struct{})
	go func() {
		defer close(done)
		for unit := range s.units {
			units = append(units, unit)
		}
	}()
	for joined := clock.Now(); clock.Now().Sub(joined) < span; clock.Advance(time.Millisecond) {
		for _, st := range steppers {
			select {
			case <-st.f.wake(): // follow's sleep, cut short as it is
				st.due = clock.Now()
			default:
			}
			if !clock.Now().Before(st.due) {
				st.due = clock.Now().Add(st.f.step(context.Background()))
			}
		}
	}
	close(s.units)
	<-done
	if len(units) == 0 {
		t.Fatal("nothing was offered")
	}
	return units
}

// placePoster runs units, in the order offered, through a real timing stage
// built as an arrival-time channel of d = 4 s builds it, and returns what it
// placed, each track's in order, and its fault.
func placePoster(t *testing.T, units []api.MediaUnit) (map[api.TrackID][]timing.GridUnit, error) {
	t.Helper()
	tracks := map[api.TrackID]timing.Track{"v": {Timescale: timing.VideoTimescale, Video: true},
		"a0": {Timescale: timing.VideoTimescale}, "a1": {Timescale: timing.VideoTimescale}}
	var fault error
	in := make(chan api.MediaUnit, len(units))
	for _, unit := range units {
		in <- unit
	}
	close(in)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		SegmentDuration: 4 * timing.VideoTimescale,
		Timescale:       timing.VideoTimescale,
		SourceTimescale: timing.MPEG2TSTimescale,
		ChunkDuration:   4 * time.Second,
		Classification:  api.ClassificationPolicy{DriftTolerance: 2 * time.Second, Debounce: 8, JudgeFrames: 1},
		Tracks:          tracks,
		ReferenceVideo:  "v",
		ReferenceAudio:  "a0",
		Fault:           func(err error) { fault = err },
	})
	if err != nil {
		t.Fatal(err)
	}
	placed := map[api.TrackID][]timing.GridUnit{}
	for g := range out {
		placed[g.Unit.TrackID] = append(placed[g.Unit.TrackID], g)
	}
	return placed, fault
}

// positionAt is the grid position the unit of placed that holds media instant
// at was placed in, or -1 when none holds it.
func positionAt(placed []timing.GridUnit, at int64) int64 {
	for _, g := range placed {
		if g.Unit.DTS <= at && at < g.Unit.DTS+g.Unit.Duration {
			return g.Segment
		}
	}
	return -1
}

// TestArrivalTimeAudioWaitsForItsSessionsFirstVideo is #2528's B (user,
// 2026-12-03): on the arrival-time anchor an audio follower joins its playlist
// only once its session has offered a video unit, as #2354 has it wait on the
// PDT anchor. The join is the one the debug record's lane faulted at: 40.104 s
// past the poster's base, the video's first segment answered 5 ms after the
// audio's. Joined at once, each audio track fetched its newest and, 3 ms later,
// the next one listed, 752 units of two tracks before any video, and the
// anchoring stage, holding at most DefaultMaxHeld units a channel, stopped the
// channel for good.
func TestArrivalTimeAudioWaitsForItsSessionsFirstVideo(t *testing.T) {
	units := pullPoster(t, 40104*time.Millisecond, 3*time.Second, nil, false)
	audio := 0
	for _, unit := range units {
		if unit.TrackID != "v" {
			audio++
		}
	}
	if units[0].TrackID != "v" || audio == 0 {
		t.Errorf("offered %d units, %d of them audio, the first of track %q; want the video's first, then audio",
			len(units), audio, units[0].TrackID)
	}
	if placed, fault := placePoster(t, units); fault != nil || len(placed["a0"]) == 0 {
		t.Errorf("the stage placed %d of %d a0 units and faulted %v; want them placed and no fault",
			len(placed["a0"]), audio/2, fault)
	}
}

// TestArrivalTimeAudioStartsAtItsVideosPosition is D-2528-4 (user, 2026-12-03:
// "both start together as the base"): the audio that waited for its video is
// woken by the video's first unit and joins its newest then, so on every join
// phase and in either load order a media instant is placed at one grid position
// on every track: 2 s into the video's first position, so the audio starts
// with it, and 26 s in, so it stays with it. The phases are review r1's of
// #2531 (B2), where the audio, joined at its newest at its next poll, started a
// position late in 5 of 10, and review r3's 40.050 s (B4), where, joined at
// its first load's newest, it was placed a position behind its video
// throughout; the video-first order is review r2's (B3).
func TestArrivalTimeAudioStartsAtItsVideosPosition(t *testing.T) {
	for _, videoFirst := range []bool{false, true} {
		for _, phase := range []time.Duration{40050, 40104, 40300, 40800, 41200, 41600, 42000, 42500, 43000, 43500,
			43900} {
			phase *= time.Millisecond
			placed, fault := placePoster(t, pullPoster(t, phase, 32*time.Second, nil, videoFirst))
			if fault != nil || len(placed["v"]) == 0 {
				t.Fatalf("video first %t, joined %v past the base: placed %d video units, fault %v", videoFirst,
					phase, len(placed["v"]), fault)
			}
			for _, in := range []time.Duration{2 * time.Second, 26 * time.Second} {
				at := placed["v"][0].Unit.DTS + int64(in)*deliveredTimescale/int64(time.Second)
				v, a0, a1 := positionAt(placed["v"], at), positionAt(placed["a0"], at), positionAt(placed["a1"], at)
				if v < 0 || a0 != v || a1 != v {
					t.Errorf("video first %t, joined %v past the base: %v into the video, media %d is placed at "+
						"v %d, a0 %d, a1 %d; want one position on every track", videoFirst, phase, in, at, v, a0, a1)
				}
			}
		}
	}
}

// TestAResumedArrivalTimeChannelsAudioKeepsItsCatchUpStart is D-2528-4's
// bound: on a resumed channel the audio's first join, woken by its video, is the
// catch-up's (#2520, D-2520-5, D-2520-8), not its newest, so it fetches what the
// volume lacks as its video does.
func TestAResumedArrivalTimeChannelsAudioKeepsItsCatchUpStart(t *testing.T) {
	const phase = 42500 * time.Millisecond
	base := time.Unix(time.Now().Unix()/8*8+16-40, 0)
	resumed := inputclock.NewArrivals(24*time.Second, 4*time.Second)
	// Where the volume ends: three segments of d before the join.
	resumed.Resume(base.Add(phase).Unix()/4-3, []api.TrackID{"v", "a0", "a1"}, 8*time.Second, nil)
	units := pullPoster(t, phase, 12*time.Second, resumed, false)
	got := map[api.TrackID]int64{}
	for _, unit := range units {
		if _, ok := got[unit.TrackID]; !ok {
			got[unit.TrackID] = unit.DTS
		}
	}
	// Where the audio's playlist ended at the join: its newest, which a
	// fresh channel's audio would join at.
	waited := (int64(phase/((&posterOrigin{}).span(true))) - 1) * int64(2*94*1024) * deliveredTimescale / 48000
	if got["a0"] >= waited || got["a1"] >= waited || got["v"] == 0 {
		t.Errorf("the first DTS offered are v %d, a0 %d, a1 %d; want the audio's from the catch-up, before %d, "+
			"where it would join unresumed", got["v"], got["a0"], got["a1"], waited)
	}
}

// TestAWaitingAudioWakesWhenItsSessionOffersAVideoUnit is the follower's sleep
// of D-2528-4: an arrival-time audio track waiting for its video sleeps its T/2
// unless the session offers a video unit first, which ends the sleep at once,
// with no time passing.
func TestAWaitingAudioWakesWhenItsSessionOffersAVideoUnit(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock = clock
	s.branch.input.Tracks = []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio}}
	audio := &follower{s: s, track: "a", waiting: true}
	select {
	case <-audio.wake():
		t.Fatal("the waiting audio's wake was closed before any video unit was offered")
	default:
	}
	slept := make(chan bool, 1)
	go func() { slept <- audio.sleep(t.Context(), time.Hour) }()

	video := &follower{s: s, track: "v"}
	n := origin.edge()
	if !video.deliver(origin.init, pulled{}, time.Now().Add(time.Hour)) ||
		!video.deliver(origin.segment(n), pulled{sequence: uint64(n)}, time.Now().Add(time.Hour)) {
		t.Fatal("the video was refused")
	}
	select {
	case woke := <-slept:
		if !woke {
			t.Error("the sleep ended as cancelled, want woken")
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("offering the session's first video unit did not wake the waiting audio")
	}
}
