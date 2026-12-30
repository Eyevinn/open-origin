package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// jumpClock is a scripted clock on which every wait ends the instant it is asked
// for: NewTicker(d) moves the clock d and hands back a tick already due. A feed on
// it posts at exactly the instants its schedule chose, so a test asserts the
// schedule itself and not how fast the machine running it was (dev-1433).
type jumpClock struct{ *timing.ScriptedClock }

func (c jumpClock) NewTicker(d time.Duration) timing.Ticker {
	ticker := c.ScriptedClock.NewTicker(d)
	c.Advance(d)
	return ticker
}

// The fixture is what gen.go says it is, and the two tracks disagree about
// their timescale — which is the measurement the receiver's wire-learned
// timescale decision rests on, so it is asserted here rather than remembered.
func TestTheCommittedFixtureIsTwoTracksThatDisagreeAboutTheirTimescale(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	if len(tracks) != 2 {
		t.Fatalf("got %d tracks, want the muxer's two", len(tracks))
	}

	timescales := map[string]uint32{}
	for _, track := range tracks {
		if len(track.Fragments) != 2 {
			t.Errorf("track %s carries %d fragments, want 2", track.Name, len(track.Fragments))
		}
		if track.Duration == 0 {
			t.Errorf("track %s has a zero fixture duration", track.Name)
		}
		timescales[track.Name] = track.Timescale
	}
	if timescales["stream0"] != 90000 {
		t.Errorf("the video track's mdhd timescale is %d, want 90000", timescales["stream0"])
	}
	if timescales["stream1"] != 48000 {
		t.Errorf("the audio track's mdhd timescale is %d, want 48000", timescales["stream1"])
	}
}

// The fixture's own duration is measured from the fragments and not assumed
// from a nominal segment length, which is what makes a loop a continuation.
func TestTheFixtureDurationIsTheSpanTheFragmentsActuallyCover(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	for _, track := range tracks {
		first, err := decodeTime(track.Fragments[0])
		if err != nil {
			t.Fatalf("%s: %v", track.Name, err)
		}
		last, err := decodeTime(track.Fragments[len(track.Fragments)-1])
		if err != nil {
			t.Fatalf("%s: %v", track.Name, err)
		}
		span, err := fragmentDuration(track.Fragments[len(track.Fragments)-1])
		if err != nil {
			t.Fatalf("%s: %v", track.Name, err)
		}
		if want := last + span - first; track.Duration != want {
			t.Errorf("%s: duration %d, want %d", track.Name, track.Duration, want)
		}

		// And it is about four seconds, which is what gen.go asks ffmpeg for.
		seconds := float64(track.Duration) / float64(track.Timescale)
		if seconds < 3.5 || seconds > 4.5 {
			t.Errorf("%s: the fixture covers %.3f s, want about 4", track.Name, seconds)
		}
	}
}

// Shifting a fragment's decode time moves the tfdt and nothing else: the
// samples a receiver decodes out of a shifted fragment are byte-identical to
// the ones it decodes out of the original, which is what makes looping a
// continuation of the encoder's timeline rather than a second stream.
func TestShiftingAFragmentMovesTheTfdtAndNoSampleBytes(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	track := tracks[0]
	original := track.Fragments[1]

	const by = 12_345_678
	shifted, err := shiftDecodeTime(original, by)
	if err != nil {
		t.Fatalf("shifting: %v", err)
	}

	before, err := decodeTime(original)
	if err != nil {
		t.Fatal(err)
	}
	after, err := decodeTime(shifted)
	if err != nil {
		t.Fatal(err)
	}
	if after != before+by {
		t.Errorf("the tfdt moved from %d to %d, want %d", before, after, before+by)
	}

	if samplesOf(t, original) != samplesOf(t, shifted) {
		t.Error("shifting the tfdt changed the sample bytes")
	}
	if a, b := durationOf(t, original), durationOf(t, shifted); a != b {
		t.Errorf("shifting the tfdt changed the fragment duration from %d to %d", a, b)
	}

	// A zero shift is the identity, byte for byte, so the first loop posts the
	// committed bytes and not a re-encoding of them.
	same, err := shiftDecodeTime(original, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(same, original) {
		t.Error("a zero shift re-encoded the fragment")
	}
}

// Looping is what the receiver sees: each loop's first fragment continues where
// the previous loop's last one ended, with no gap and no overlap.
func TestEachLoopContinuesWhereTheLastOneEnded(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	for _, track := range tracks {
		var times []uint64
		for loop := range 3 {
			for _, original := range track.Fragments {
				shifted, err := shiftDecodeTime(original, uint64(loop)*track.Duration)
				if err != nil {
					t.Fatalf("%s: %v", track.Name, err)
				}
				at, err := decodeTime(shifted)
				if err != nil {
					t.Fatalf("%s: %v", track.Name, err)
				}
				times = append(times, at)
			}
		}
		for i := 1; i < len(times); i++ {
			span := durationOf(t, track.Fragments[(i-1)%len(track.Fragments)])
			if got := times[i] - times[i-1]; got != span {
				t.Errorf("%s: fragment %d starts %d ticks after the one before, whose own "+
					"duration is %d", track.Name, i, got, span)
			}
		}
	}
}

// The oversize fragment declares more than it should and carries the bytes to
// back the claim, so a receiver refuses it on the declared size rather than on
// a malformation — the bound under test rather than the decoder.
func TestTheOversizeFragmentDeclaresAnOversizeMdatAndCarriesIt(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	original := tracks[0].Fragments[0]

	const size = 1 << 20
	big, err := oversizeFragment(original, size)
	if err != nil {
		t.Fatalf("building the oversize fragment: %v", err)
	}

	at := bytes.Index(big, []byte("mdat"))
	if at < 4 {
		t.Fatal("the oversize fragment has no mdat")
	}
	if declared := binary.BigEndian.Uint32(big[at-4:]); declared != size+8 {
		t.Errorf("the mdat declares %d bytes, want %d", declared, size+8)
	}
	if got := len(big) - at - 4; got != size {
		t.Errorf("the mdat carries %d bytes and declares %d", got, size)
	}

	// The moof in front of it is untouched, so the receiver reaches the mdat
	// header with a fragment already in progress.
	if !bytes.Equal(big[:at-4], original[:bytes.Index(original, []byte("mdat"))-4]) {
		t.Error("the oversize fragment's moof is not the original's")
	}
}

// A track directory with no header, or no fragments, is a fixture the poster
// refuses rather than a feed that posts nothing.
func TestAnIncompleteFixtureIsRefused(t *testing.T) {
	empty := t.TempDir()
	if _, err := readFixture(empty); err == nil {
		t.Error("a fixture with no track directories was accepted")
	}
	if _, err := readTrack(empty, "stream0"); err == nil {
		t.Error("a track directory with no init.cmf was accepted")
	}
}

func samplesOf(t *testing.T, body []byte) string {
	t.Helper()
	fragment, err := parseFragment(body)
	if err != nil {
		t.Fatalf("parsing a fragment: %v", err)
	}
	samples, err := fragment.GetFullSamples(nil)
	if err != nil {
		t.Fatalf("reading samples: %v", err)
	}
	var out bytes.Buffer
	for i := range samples {
		out.Write(samples[i].Data)
	}
	return out.String()
}

func durationOf(t *testing.T, body []byte) uint64 {
	t.Helper()
	span, err := fragmentDuration(body)
	if err != nil {
		t.Fatalf("reading a fragment duration: %v", err)
	}
	return span
}

// A refused fragment does not stop the track: the poster reconnects and carries
// on from the next one, which is what §6.2 item 5 asks of an ingest source and
// what makes a lane's "the channel keeps producing" a statement about the
// encoder rather than about the receiver's filler.
//
// Asserted against a real server that refuses one POST, because the property is
// the reconnect and a reconnect has no meaning against a function call.
func TestARefusedFragmentDoesNotStopTheTrack(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}

	var mu sync.Mutex
	var bodies []int
	refuseThird := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read, _ := io.Copy(io.Discard, r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, int(read))
		// The third body is the first fragment after two headers-and-fragments,
		// and refusing it stands in for the receiver refusing an oversize one.
		refuseThird++
		if refuseThird == 3 {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	feed := feeder{
		base:  server.URL + "/stream0",
		track: tracks[0],
		shape: "per-fragment",
		loops: 3,
		pace:  false,
		clock: timing.SystemClock{},
	}
	if err := feed.run(); err != nil {
		t.Fatalf("the feeder gave up: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// Three loops of two fragments is six, one of which was refused, plus a
	// CMAF header per connection — so more than six bodies arrived and the
	// feeder posted past the refusal rather than stopping at it.
	if len(bodies) < 7 {
		t.Fatalf("the server saw %d bodies, want at least seven: two connections' headers and "+
			"six fragments with one refused", len(bodies))
	}
	if refuseThird <= 3 {
		t.Fatalf("the server refused the third body and then saw %d in total, so the track stopped "+
			"at the refusal", refuseThird)
	}
}

// A scripted restart ends one track's session where it has got to, so run
// reconnects it from the fragment after — which is what a receiver closing a
// single POST does to a real encoder (§6.2 item 5), and the only way a lane can
// produce dev-233's seam on purpose rather than waiting for a door's attempt table
// to produce it by accident.
func TestAScriptedRestartEndsTheSessionWhereItHasGotTo(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}

	// The instant has already passed, so the session ends before its first
	// fragment — the header having gone out first, as §6.2 item 6 requires of
	// every reconnect. The instants are on the feeder's clock, a scripted one
	// whose epoch is long past on the wall clock (dev-1826).
	epoch := time.Unix(0, 0)
	clock := jumpClock{timing.NewScriptedClock(epoch)}
	posted := 0
	f := feeder{track: tracks[0], restartAt: epoch.Add(-time.Second), clock: clock}
	reached, err := f.each(0, func([]byte) error { posted++; return nil })
	if !errors.Is(err, errRestartScripted) {
		t.Fatalf("a session past its scripted restart ended with %v, want %v", err, errRestartScripted)
	}
	if reached != 0 {
		t.Errorf("the session ended at fragment %d, want the one it had reached, 0", reached)
	}
	if posted != 1 {
		t.Errorf("%d objects were posted, want the CMAF header alone", posted)
	}

	// And a restart instant that has not arrived changes nothing: the session
	// runs to the end of its loops exactly as it does without the flag.
	posted = 0
	f = feeder{track: tracks[0], loops: 2, restartAt: epoch.Add(time.Hour), clock: clock}
	if _, err := f.each(0, func([]byte) error { posted++; return nil }); err != nil {
		t.Fatalf("a session short of its scripted restart ended with %v", err)
	}
	if want := 1 + 2*len(tracks[0].Fragments); posted != want {
		t.Errorf("%d objects were posted, want the header and %d fragments (%d)",
			posted, 2*len(tracks[0].Fragments), want)
	}
}

// -stallafter is a track that goes quiet once, as an encoder whose output stops
// while its clock runs on: at its instant on the feeder's clock it posts nothing
// for -stallfor, then skips the fragments the silence covered, so it comes back
// on its own timeline where the clock now is. Here the silence is the fixture's
// two fragments from the third on, so the fifth is the next one posted, at the
// instant it would have been anyway (dev-1826).
func TestAStallGoesQuietAtItsInstantAndSkipsTheFragmentsItCovered(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	track := tracks[0]
	count := len(track.Fragments)
	const loops = 4
	epoch := time.Unix(0, 0)
	starts := []time.Time{epoch} // where the default pace puts each fragment
	for index := range loops * count {
		span := time.Duration(durationOf(t, track.Fragments[index%count])) * time.Second /
			time.Duration(track.Timescale)
		starts = append(starts, starts[index].Add(span))
	}
	stallAt := starts[2]
	clock := jumpClock{timing.NewScriptedClock(epoch)}
	f := feeder{track: track, pace: true, loops: loops, clock: clock, stallAt: &stallAt,
		stallFor: starts[4].Sub(starts[2])}

	type post struct {
		at   time.Time
		tfdt uint64
	}
	var posted []post
	header := true
	if _, err := f.each(0, func(body []byte) error {
		if header {
			header = false
			return nil
		}
		posted = append(posted, post{clock.Now(), mustDecodeTime(t, body)})
		return nil
	}); err != nil {
		t.Fatalf("each: %v", err)
	}
	var want []post
	for _, index := range []int{0, 1, 4, 5, 6, 7} {
		tfdt := mustDecodeTime(t, track.Fragments[index%count]) + uint64(index/count)*track.Duration
		want = append(want, post{starts[index], tfdt})
	}
	if len(posted) != len(want) {
		t.Fatalf("%d fragments were posted, want %d: %v", len(posted), len(want), posted)
	}
	for i := range want {
		if !posted[i].at.Equal(want[i].at) || posted[i].tfdt != want[i].tfdt {
			t.Errorf("post %d was tfdt %d at %s, want tfdt %d at %s", i, posted[i].tfdt,
				posted[i].at.Sub(epoch), want[i].tfdt, want[i].at.Sub(epoch))
		}
	}
}

// On -wallclock the poster is an encoder capturing the fixture live: it starts
// at the fragment being captured now and posts each fragment at the instant its
// last sample ends, so its timeline trails the grid by one fragment wherever in
// its eight-second bucket it started. It used to post fragment 0 at once and
// sleep a fragment's duration after each post, which put the timeline up to
// eight seconds behind the grid, past the packager's deadline backstop, and let
// the overshoot of every sleep accumulate on top (dev-328).
func TestAWallclockFeedPostsEachFragmentWhenItsLastSampleEnds(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	track := tracks[0]
	scale := int64(track.Timescale)

	// A base that puts fragment 1's end 300 ms ahead: an encoder started 1.7 s
	// into fragment 1, with fragment 0 already in its past.
	now := time.Now()
	base := now.Add(300*time.Millisecond - time.Duration(track.Duration)*time.Second/time.Duration(scale))
	f := feeder{
		track: track,
		pace:  true,
		live:  true,
		loops: 1,
		from:  uint64(base.Unix()*scale + int64(base.Nanosecond())*scale/int64(time.Second)),
		clock: jumpClock{timing.NewScriptedClock(now)},
	}

	from, err := f.liveFrom(now)
	if err != nil {
		t.Fatalf("liveFrom: %v", err)
	}
	if from != 1 {
		t.Fatalf("a feed started 1.7 s into fragment 1 starts at fragment %d, want 1", from)
	}
	end, err := f.endOf(1)
	if err != nil {
		t.Fatalf("endOf: %v", err)
	}
	if away := end.Sub(now.Add(300 * time.Millisecond)); away < -time.Millisecond || away > time.Millisecond {
		t.Fatalf("fragment 1 ends %v from where the base puts it", away)
	}

	var posted []time.Time
	if _, err := f.each(from, func([]byte) error { posted = append(posted, f.clock.Now()); return nil }); err != nil {
		t.Fatalf("each: %v", err)
	}
	if len(posted) != 2 {
		t.Fatalf("%d objects were posted, want the CMAF header and fragment 1", len(posted))
	}
	if !posted[1].Equal(end) {
		t.Errorf("fragment 1 was posted %v from the instant its last sample ends, want at it", posted[1].Sub(end))
	}
}

// The default pace keeps the fixture's own clock however long each post takes.
// A sleep of one fragment's duration after every post added that post's cost and
// the sleep's overshoot to every fragment after it, so a track fell further
// behind its own decode times each second, and two tracks with different costs
// drifted apart: open_origin_av_drift_seconds ramped past A17's 0.1 s on a healthy
// channel, and stayed flat at about 0.02 s with -wallclock's absolute schedule
// (dev-1035).
func TestTheDefaultPaceDoesNotAccumulateEachPostsCost(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	track := tracks[0]
	const loops = 15
	const cost = time.Second // each post's cost: half a fragment
	clock := jumpClock{timing.NewScriptedClock(time.Unix(0, 0))}
	f := feeder{track: track, pace: true, loops: loops, clock: clock}

	var posted []time.Time
	if _, err := f.each(0, func([]byte) error {
		posted = append(posted, clock.Now())
		clock.Advance(cost)
		return nil
	}); err != nil {
		t.Fatalf("each: %v", err)
	}
	fragments := posted[1:] // after the CMAF header
	if want := loops * len(track.Fragments); len(fragments) != want {
		t.Fatalf("%d fragments were posted, want %d", len(fragments), want)
	}

	// Fragment i is due when the fragments before it have played out.
	var media time.Duration
	for index := range len(fragments) - 1 {
		span, err := fragmentDuration(track.Fragments[index%len(track.Fragments)])
		if err != nil {
			t.Fatalf("fragmentDuration: %v", err)
		}
		media += time.Duration(span) * time.Second / time.Duration(track.Timescale)
	}
	lag := fragments[len(fragments)-1].Sub(fragments[0]) - media
	// A sleep per fragment lags by every post's cost, one per fragment before
	// the last. A schedule does not lag at all: on a scripted clock its waits end
	// exactly where it asked, so any lag is the schedule's own.
	if lag != 0 {
		t.Errorf("the last of %d fragments was posted %v behind the fixture's own clock (%v of media); "+
			"each post's cost is accumulating", len(fragments), lag, media)
	}
}

// A retimed video track is the same stream counted in other ticks (dev-551's lane):
// the header's mdhd, every tfdt and every duration scale exactly, and a track
// whose values do not convert exactly is refused rather than rounded.
func TestRetimingTheVideoTrackScalesEveryTimestampExactly(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	for _, track := range tracks {
		retimed, err := retime(track, 12800)
		if !isVideo(track.Init) {
			// 1024-sample AAC frames at 48 kHz are 273.07 ticks of 12800.
			if err == nil {
				t.Errorf("track %s converted into 12800 without a residue", track.Name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("retiming %s: %v", track.Name, err)
		}
		if got, _ := initTimescale(retimed.Init); got != 12800 || retimed.Timescale != 12800 {
			t.Errorf("the retimed header declares %d (track says %d), want 12800", got, retimed.Timescale)
		}
		if want := track.Duration * 12800 / 90000; retimed.Duration != want {
			t.Errorf("the retimed fixture spans %d ticks, want %d", retimed.Duration, want)
		}
		for i := range track.Fragments {
			before, _ := decodeTime(track.Fragments[i])
			after, _ := decodeTime(retimed.Fragments[i])
			spanBefore, _ := fragmentDuration(track.Fragments[i])
			spanAfter, _ := fragmentDuration(retimed.Fragments[i])
			if after != before*12800/90000 || spanAfter != spanBefore*12800/90000 {
				t.Errorf("fragment %d: tfdt %d->%d and span %d->%d, want both scaled by 12800/90000",
					i, before, after, spanBefore, spanAfter)
			}
		}
	}
}

// A padded fragment is larger by exactly the padding and still ends in its
// mdat, whose declared size covers it.
func TestPaddingAFragmentGrowsItsMdatAndNothingElse(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	body := tracks[0].Fragments[0]
	padded, err := padMdat(body, 1<<20)
	if err != nil {
		t.Fatalf("padding a fixture fragment: %v", err)
	}
	if len(padded) != len(body)+1<<20 {
		t.Errorf("the padded fragment is %d bytes, want %d", len(padded), len(body)+1<<20)
	}
	at := bytes.Index(body, []byte("mdat")) - 4
	if got, want := binary.BigEndian.Uint32(padded[at:]), binary.BigEndian.Uint32(body[at:])+1<<20; got != want {
		t.Errorf("the padded mdat declares %d bytes, want %d", got, want)
	}
	if before, after := mustDecodeTime(t, body), mustDecodeTime(t, padded); before != after {
		t.Errorf("padding moved the tfdt from %d to %d", before, after)
	}
}

// Splitting the fixture into chunks loses no sample and moves none: the chunks
// of a fragment follow each other in decode time from the fragment's own, and
// their media is its media. A feed starts, and starts again, on a segment.
func TestSplittingAFragmentIntoChunksKeepsItsSamples(t *testing.T) {
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	const n = 4
	media := func(body []byte) []byte {
		fragment, err := parseFragment(body)
		if err != nil {
			t.Fatal(err)
		}
		return fragment.Mdat.Data
	}
	for _, track := range tracks {
		split, err := chunk(track, n)
		if err != nil {
			t.Fatalf("splitting %s: %v", track.Name, err)
		}
		if len(split.Fragments) != n*len(track.Fragments) {
			t.Fatalf("%s: %d fragments became %d chunks, want %d each",
				track.Name, len(track.Fragments), len(split.Fragments), n)
		}
		for i, whole := range track.Fragments {
			at, joined := mustDecodeTime(t, whole), []byte(nil)
			for _, part := range split.Fragments[i*n : (i+1)*n] {
				if got := mustDecodeTime(t, part); got != at {
					t.Errorf("%s: a chunk of fragment %d is at %d, want %d", track.Name, i, got, at)
				}
				span, err := fragmentDuration(part)
				if err != nil {
					t.Fatal(err)
				}
				at, joined = at+span, append(joined, media(part)...)
			}
			if span, err := fragmentDuration(whole); err != nil || at != mustDecodeTime(t, whole)+span {
				t.Errorf("%s: fragment %d's chunks end at %d, not where it does (%v)", track.Name, i, at, err)
			}
			if !bytes.Equal(joined, media(whole)) {
				t.Errorf("%s: fragment %d's chunks do not carry its media", track.Name, i)
			}
		}
	}

	f := feeder{chunks: n}
	for index, want := range map[int]int{0: 0, 1: n, n: n, n + 1: 2 * n} {
		if got := f.segmentFrom(index); got != want {
			t.Errorf("a feed that could start at chunk %d starts at %d, want %d", index, got, want)
		}
	}
}

func mustDecodeTime(t *testing.T, body []byte) uint64 {
	t.Helper()
	at, err := decodeTime(body)
	if err != nil {
		t.Fatalf("decoding a fragment: %v", err)
	}
	return at
}

// Two posters started either side of an eight-second boundary derive bases one
// bucket apart, which is dev-1304; -base makes the second count from the first's.
func TestAPosterGivenABaseCountsFromItWhereTwoStartsAcrossABucketDisagree(t *testing.T) {
	first := time.Unix(1792688095, 900_000_000)
	second := first.Add(200 * time.Millisecond)
	if a, b := chooseBase(0, first), chooseBase(0, second); b != a+8 {
		t.Fatalf("starts across a bucket boundary derive %d and %d, want one bucket apart", a, b)
	}
	if a, b := chooseBase(0, first), chooseBase(chooseBase(0, first), second); a != b {
		t.Fatalf("a poster given the first's base counts from %d, want %d", b, a)
	}
}
