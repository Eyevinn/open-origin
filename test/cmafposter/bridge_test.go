package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
)

// receiver records every POST by path, in arrival order: a door that refuses
// nothing.
type receiver struct {
	mu    sync.Mutex
	posts map[string][][]byte
}

func newReceiver(t *testing.T) (*receiver, string) {
	t.Helper()
	r := &receiver{posts: map[string][][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.posts[req.URL.Path] = append(r.posts[req.URL.Path], body)
		r.mu.Unlock()
	}))
	t.Cleanup(server.Close)
	return r, server.URL + "/live/ch1"
}

func (r *receiver) tracks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for path := range r.posts {
		out = append(out, strings.TrimPrefix(path, "/live/ch1/"))
	}
	sort.Strings(out)
	return out
}

func (r *receiver) of(track string) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.posts["/live/ch1/"+track]
}

// served is a testOrigin behind a real listener, and its master decoded.
func served(t *testing.T, f faults) (*origin, *time.Time, *url.URL, *m3u8.MasterPlaylist) {
	t.Helper()
	o, clock := testOrigin(t, f)
	server := httptest.NewServer(o.handler())
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL + "/master.m3u8")
	playlist, kind, err := m3u8.DecodeFrom(bytes.NewReader(mustGet(t, o, "/master.m3u8")), false)
	if err != nil || kind != m3u8.MASTER {
		t.Fatalf("decoding the master: %v", err)
	}
	return o, clock, base, playlist.(*m3u8.MasterPlaylist)
}

var everyRendition = []binding{
	{"v4000", "video0"}, {"v2000", "video1"}, {"v1000", "video2"}, {"a0", "audio0"}, {"a1", "audio1"},
}

// Criterion 1: against the fixture origin, the bridge POSTs every rendition at
// or under -max-bandwidth (every one when it is unset) and both audio
// renditions, each under its declared track name, the header first.
func TestTheBridgePostsEveryRenditionUnderTheCapUnderItsDeclaredTrackName(t *testing.T) {
	o, _, base, master := served(t, noFaults)
	for _, c := range []struct {
		limit uint64
		want  []string
	}{
		{0, []string{"a0", "a1", "v1000", "v2000", "v4000"}},
		{2_000_000, []string{"a0", "a1", "v1000", "v2000"}},
		{1_000_000, []string{"a0", "a1", "v1000"}},
	} {
		selected, err := selectTracks(master, base, c.limit, everyRendition)
		if err != nil {
			t.Fatalf("-max-bandwidth %d: %v", c.limit, err)
		}
		recorded, dest := newReceiver(t)
		for _, track := range selected {
			newPull(track, []string{dest}, "").step()
		}
		if got := recorded.tracks(); strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Fatalf("-max-bandwidth %d posted tracks %v, want %v", c.limit, got, c.want)
		}
		for _, pair := range everyRendition {
			posts := recorded.of(pair.name)
			if len(posts) == 0 {
				continue
			}
			r, _ := o.rendition(pair.match)
			if !bytes.Equal(posts[0], r.track.Init) {
				t.Errorf("-max-bandwidth %d: track %s's first POST is not %s's header", c.limit, pair.name, pair.match)
			}
			if len(posts) < 2 {
				t.Errorf("-max-bandwidth %d: track %s posted its header and no segment", c.limit, pair.name)
			}
			if got := boxes(t, posts[1]); strings.Join(got, " ") != "styp sidx moof mdat" {
				t.Errorf("track %s's segment is %v, want styp sidx moof mdat", pair.name, got)
			}
		}
	}

	// Under every video rendition: no AUDIO group is selected either.
	if _, err := selectTracks(master, base, 999_999, everyRendition); err == nil {
		t.Error("a cap under every rendition selected something")
	}
	// A substring that names two renditions is refused; one that names none is
	// skipped and the rest still bind.
	if _, err := selectTracks(master, base, 0, []binding{{"v", "video"}}); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("-track v=video: %v, want ambiguous", err)
	}
	selected, err := selectTracks(master, base, 0, []binding{{"x", "video9"}, {"a0", "audio0"}})
	if err != nil || len(selected) != 1 || selected[0].name != "a0" {
		t.Errorf("-track x=video9 -track a0=audio0 selected %v (%v), want a0 alone", selected, err)
	}
	if _, err := selectTracks(master, base, 0, nil); err == nil {
		t.Error("no -track at all was accepted")
	}
}

// pullOne joins a pull of rendition name, declared as track t, and follows it
// for three more segment durations of the clock.
func pullOne(t *testing.T, base *url.URL, master *m3u8.MasterPlaylist, clock *time.Time, name string) (*pull, *receiver) {
	t.Helper()
	selected, err := selectTracks(master, base, 0, []binding{{"t", name}})
	if err != nil {
		t.Fatal(err)
	}
	recorded, dest := newReceiver(t)
	p := newPull(selected[0], []string{dest}, "")
	p.step()
	for range 3 {
		*clock = clock.Add(2 * time.Second)
		p.step()
	}
	return p, recorded
}

// Criterion 2: every POSTed segment's tfdt and sidx earliest time are the
// source's plus PDT − tfdt/timescale, in the track's ticks. The origin's PDT
// is stepped two segments (4 s) late on every segment, so the offset is 4 s:
// 360000 ticks of video, 192000 of audio. Its audio PDTs are exact to their
// nanosecond only, which is whole by the decision.
func TestEveryPostedSegmentIsShiftedOntoItsPDT(t *testing.T) {
	f := noFaults
	f.stepBy, f.stepAt = 2, 0
	for _, name := range []string{"video0", "audio0"} {
		o, clock, base, master := served(t, f)
		r, _ := o.rendition(name)
		_, recorded := pullOne(t, base, master, clock, name)
		posts := recorded.of("t")
		edge := o.edge(r, o.now())
		joined := edge + 1 - int64(len(posts)-1)
		if len(posts) < 3 {
			t.Fatalf("%s: %d POSTs, want the header and the segments followed", name, len(posts))
		}
		offset := 4 * uint64(r.track.Timescale)
		for i, body := range posts[1:] {
			sequence := joined + int64(i)
			source, err := o.segmentOf(r, sequence)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := mustDecodeTime(t, body), mustDecodeTime(t, source)+offset; got != want {
				t.Errorf("%s segment %d: tfdt %d, want the source's %d plus %d", name, sequence, got,
					mustDecodeTime(t, source), offset)
			}
			if got, want := sidxEarliest(t, body), sidxEarliest(t, source)+offset; got != want {
				t.Errorf("%s segment %d: sidx earliest %d, want %d", name, sequence, got, want)
			}
			if samplesOf(t, body) != samplesOf(t, source) {
				t.Errorf("%s segment %d: the samples changed", name, sequence)
			}
		}
	}
}

// Criterion 2's second half, both ways. A PDT a fraction of a tick past the
// text's resolution (5 µs late: 0.45 of a 90 kHz tick, 0.24 of a 48 kHz one)
// skips that segment alone. A PDT a whole second late is whole ticks, so it is
// shifted and posted, and its off-grid placement is the door's to refuse.
func TestAnOffsetThatIsNotAWholeNumberOfTicksSkipsItsSegment(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	for _, by := range []time.Duration{5 * time.Microsecond, time.Second} {
		f := noFaults
		f.offGrid, f.offGridBy = edgeOf(t, clean, "video0")+1, by
		for _, name := range []string{"video0", "audio0"} {
			o, clock, base, master := served(t, f)
			r, _ := o.rendition(name)
			_, recorded := pullOne(t, base, master, clock, name)
			edge := o.edge(r, o.now())
			posted := map[uint64]bool{}
			for i, body := range recorded.of("t") {
				if i > 0 { // the header first
					posted[mustDecodeTime(t, body)] = true
				}
			}
			for sequence := edge - 2; sequence <= edge; sequence++ {
				at, _ := o.decodeTimeOf(r, sequence)
				moved := at
				if sequence == f.offGrid {
					moved += uint64(by) * uint64(r.track.Timescale) / uint64(time.Second)
				}
				skip := sequence == f.offGrid && by < time.Second
				if posted[moved] == skip {
					t.Errorf("-fault-pdt-off-grid-by %v: %s segment %d posted=%v, want %v",
						by, name, sequence, posted[moved], !skip)
				}
			}
		}
	}
}

// The join and the reload cadence: at the newest listed segment (the user's
// decision of 2026-10-21 on #1244, in place of RFC 8216 §6.3.3's three target
// durations), then only what is new; the next load when the next segment
// should have ended after one that posted (#1265), half a target duration
// after one that found nothing (§6.3.4). The clock is 0.5 s into a segment.
func TestTheBridgeJoinsAtTheNewestListedSegmentAndFollows(t *testing.T) {
	o, clock, base, master := served(t, noFaults)
	r, _ := o.rendition("video0")
	selected, _ := selectTracks(master, base, 0, []binding{{"t", "video0"}})
	recorded, dest := newReceiver(t)
	p := newPull(selected[0], []string{dest}, "")
	p.now = func() time.Time { return *clock }

	edge := o.edge(r, o.now())
	if wait := p.step(); wait != 1500*time.Millisecond {
		t.Errorf("after the join the next load is due in %v, want 1.5s, when the next segment ends", wait)
	}
	posts := recorded.of("t")
	newest, _ := o.decodeTimeOf(r, edge)
	if len(posts) != 2 || mustDecodeTime(t, posts[1]) != newest {
		t.Fatalf("the join posted %d objects, want the header and the newest listed segment, %d",
			len(posts), edge)
	}
	if wait := p.step(); wait != time.Second || len(recorded.of("t")) != 2 {
		t.Errorf("an unchanged playlist posted %d objects and is reloaded in %v, want 2 and 1s",
			len(recorded.of("t")), wait)
	}
	*clock = clock.Add(2 * time.Second)
	if wait := p.step(); wait != 1500*time.Millisecond || len(recorded.of("t")) != 3 {
		t.Errorf("one new segment: %d objects and a reload in %v, want 3 and 1.5s", len(recorded.of("t")), wait)
	}
	next, _ := o.decodeTimeOf(r, edge+1)
	if got := mustDecodeTime(t, recorded.of("t")[2]); got != next {
		t.Errorf("the next segment posted has tfdt %d, want segment %d's %d", got, edge+1, next)
	}
}

// pdtDigits reads the text's own resolution.
func TestThePDTTextsResolutionIsItsFractionDigits(t *testing.T) {
	for text, want := range map[string]int{
		"2026-10-21T10:00:00Z": 0, "2026-10-21T10:00:00.5Z": 1, "2026-10-21T10:00:00.000+02:00": 3,
		"2026-10-21T10:00:00.005333333Z": 9,
	} {
		if got := pdtDigits(text); got != want {
			t.Errorf("pdtDigits(%q) = %d, want %d", text, got, want)
		}
	}
}

// The forward line, #1245's offset series: one per segment, naming the track,
// the media sequence, the PDT as the origin served it, the source's tfdt and
// the offset in ticks, and whether the tolerance rule skipped it. The origin's
// PDT is stepped 4 s late (360000 ticks of 90 kHz), and one segment's PDT is
// 5 µs later still, a fraction of a tick past its text's resolution.
func TestTheBridgeLogsOneForwardLinePerSegment(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.stepBy, f.stepAt = 2, 0
	f.offGrid, f.offGridBy = edgeOf(t, clean, "video0")+1, 5*time.Microsecond
	o, clock, base, master := served(t, f)
	r, _ := o.rendition("video0")
	pullOne(t, base, master, clock, "video0")
	texts := pdtTexts(mustGet(t, o, "/video0/media.m3u8"))

	var lines []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "cmafposter: forward ") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 4 {
		t.Fatalf("%d forward lines for the join and three segments after it, want 4:\n%s", len(lines), logged.String())
	}
	first := o.edge(r, o.now()) - 3
	for i, line := range lines {
		sequence := first + int64(i)
		source, err := o.segmentOf(r, sequence)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("cmafposter: forward track=t sequence=%d pdt=%s tfdt=%d offset=360000 skipped=%t",
			sequence, texts[fmt.Sprintf("%d.m4s", sequence)], mustDecodeTime(t, source), sequence == f.offGrid)
		if !strings.Contains(line, want) {
			t.Errorf("forward line %d is\n\t%s\nwant it to hold\n\t%s", i, line, want)
		}
	}
}

// longTarget serves o with every media playlist's EXT-X-TARGETDURATION raised
// to target seconds over the fixture's 2 s segments: a playlist whose target
// duration is longer than its segments, as SVT's 4 s over 3.2 s is.
func longTarget(t *testing.T, o *origin, target int) *url.URL {
	t.Helper()
	inner := o.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		recorder := httptest.NewRecorder()
		inner.ServeHTTP(recorder, req)
		body := recorder.Body.Bytes()
		if strings.HasSuffix(req.URL.Path, "/media.m3u8") {
			body = bytes.Replace(body, []byte("#EXT-X-TARGETDURATION:2\n"),
				fmt.Appendf(nil, "#EXT-X-TARGETDURATION:%d\n", target), 1)
		}
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL + "/master.m3u8")
	return base
}

// #1265's criteria 1 and 2: against a playlist whose target duration (3 s) is
// longer than its segments (2 s), the bridge posts each segment within one
// half-target retry of its listing, one segment per load, and does not slip by
// a segment per load; a load that finds nothing is retried at half the target
// duration. The origin lists each segment lag after it ends; the bridge sleeps
// each wait step returns, on the same scripted clock.
func TestATargetLongerThanItsSegmentsDoesNotSlipTheBridge(t *testing.T) {
	const target = 3 * time.Second
	// No listing delay; one on the first half-target retry; and one past it,
	// found only on the second, as SVT's is (2.2 to 2.6 s past the end of a
	// 3.2 s segment under a 4 s target, #1245 attempt 1).
	for _, lag := range []time.Duration{0, 1500 * time.Millisecond, 2 * time.Second} {
		t.Run(lag.String(), func(t *testing.T) {
			o, clock := testOrigin(t, noFaults)
			o.now = func() time.Time { return clock.Add(-lag) }
			base := longTarget(t, o, int(target/time.Second))
			r, _ := o.rendition("video0")
			master, _, _ := m3u8.DecodeFrom(bytes.NewReader(mustGet(t, o, "/master.m3u8")), false)
			selected, err := selectTracks(master.(*m3u8.MasterPlaylist), base, 0, []binding{{"t", "video0"}})
			if err != nil {
				t.Fatal(err)
			}
			recorded, dest := newReceiver(t)
			p := newPull(selected[0], []string{dest}, "")
			p.now = func() time.Time { return *clock }
			listed := func(sequence uint64) time.Time {
				span := r.spans[sequence%uint64(len(r.spans))]
				return o.programDateTime(r, int64(sequence)).Add(ticks(span, r.track.Timescale) + lag)
			}

			wait := p.step() // the join
			joined := p.next - 1
			for range 30 {
				*clock = clock.Add(wait)
				from := p.next
				wait = p.step()
				// Criterion 2: a load that found nothing, the next segment not
				// listed yet, is retried at half the target duration, never sooner.
				if p.next == from && wait != target/2 {
					t.Errorf("at %s a load that found nothing is retried in %v, want %v",
						clock.Format("15:04:05.000"), wait, target/2)
				}
				if p.next-from > 1 {
					t.Errorf("at %s one load posted %d segments, %d to %d",
						clock.Format("15:04:05.000"), p.next-from, from, p.next-1)
				}
				for sequence := from; sequence < p.next; sequence++ {
					late := clock.Sub(listed(sequence))
					t.Logf("segment %d posted %v after its listing", sequence, late)
					if late > target/2 {
						t.Errorf("segment %d posted %v after its listing, more than half the target duration",
							sequence, late)
					}
				}
			}
			if got, want := len(recorded.of("t")), 1+int(p.next-joined); got != want {
				t.Errorf("%d objects posted, want the header and %d segments", got, want-1)
			}
		})
	}
}

// A PDT ahead of the bridge's clock, here ten segments, would put the next
// segment's end far off: the reload after a posting load waits a target
// duration at most, §6.3.4's own wait, so the deviation only ever shortens it.
func TestAPDTAheadOfTheClockReloadsATargetDurationLater(t *testing.T) {
	f := noFaults
	f.stepAt, f.stepBy = 0, 10
	_, clock, base, master := served(t, f)
	selected, _ := selectTracks(master, base, 0, []binding{{"t", "video0"}})
	recorded, dest := newReceiver(t)
	p := newPull(selected[0], []string{dest}, "")
	p.now = func() time.Time { return *clock }
	if wait := p.step(); wait != 2*time.Second || len(recorded.of("t")) != 2 {
		t.Errorf("the join posted %d objects and reloads in %v, want 2 and the target duration, 2s",
			len(recorded.of("t")), wait)
	}
}
