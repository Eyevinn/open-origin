package hls

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Law 8 of the timing oracle (epic #1254, task #1256; Apple HLS authoring 8.1):
// a playlist's EXTINF sum matches the media within one frame. EXTINF is written
// here, from the timeline's rows and never from the bytes (ARC-3, media.go), so
// the law is held here: each oracle shape is placed by timing.Stage, packaged by
// internal/packager under each GEN-8 policy, and every track's playlist is
// rendered from the rows the packager recorded, against the media the packager
// wrote.
//
// The law is read as #1259's runtime check reads it, position by position (see
// lawEXTINFSum): a playlist whose every position holds its media within a frame
// of its EXTINF, the boundary-straddling steps telescoping, sums to it.

// lawWriter is the packager's writer and recorders: segment bytes, completion,
// and the rows a renderer reads; and its WARN lines, as JSON.
type lawWriter struct {
	segments map[lawKey]*lawSegment
	rows     []api.SegmentConcealed
	missing  []api.SegmentsMissing
	warned   bytes.Buffer
}

type lawKey struct {
	track api.TrackID
	seg   int64
}

type lawSegment struct {
	body     bytes.Buffer
	complete bool
}

func (w *lawWriter) WriteInit(api.TrackID, int, []byte) error { return nil }
func (w *lawWriter) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	s := &lawSegment{}
	w.segments[lawKey{track, seg}] = s
	return s, nil
}
func (w *lawWriter) StartInterval(api.IntervalBoundary) error { return nil }
func (w *lawWriter) RemoveSegment(api.TrackID, int64) error   { return nil }
func (w *lawWriter) Close() error                             { return nil }
func (w *lawWriter) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", nil
}
func (w *lawWriter) RecordConcealed(event api.SegmentConcealed) error {
	w.rows = append(w.rows, event)
	return nil
}
func (w *lawWriter) RecordMissing(event api.SegmentsMissing) error {
	w.missing = append(w.missing, event)
	return nil
}
func (s *lawSegment) Append(chunk []byte) error { s.body.Write(chunk); return nil }
func (s *lawSegment) Complete() error           { s.complete = true; return nil }

// lawConcealer covers a span with its last frame repeated, from a sync sample
// when it covers a position from its start (splice after a lost head): the
// durations are what law 8 reads, and the bytes are never decoded.
type lawConcealer struct{}

func (lawConcealer) Conceal(r packager.Concealment) ([]api.MediaUnit, error) {
	if r.Step <= 0 {
		return nil, nil
	}
	var units []api.MediaUnit
	for at := r.From; at < r.To; at += r.Step {
		units = append(units, api.MediaUnit{TrackID: r.Track, Payload: []byte{0x21, 0x22}, PTS: at, DTS: at,
			RandomAccess: at == r.From})
	}
	return units, nil
}

// lawStage is the stage internal/channel builds for the feed.
func lawStage(t *testing.T, f timingshapes.Feed) timing.StageOptions {
	t.Helper()
	segment, whole := f.SegmentTicks(timing.VideoTimescale)
	if !whole {
		t.Fatalf("%s: d = %v is no whole number of grid ticks", f, f.Segment)
	}
	options := timing.StageOptions{
		SegmentDuration: segment, Timescale: timing.VideoTimescale, ChunkDuration: 500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(), SourceTimescale: f.Source, MaxHeld: 1 << 16,
		Classification: f.Policy(), Tracks: map[api.TrackID]timing.Track{},
		ReferenceVideo: f.Reference(), PaceToArrival: f.Paced,
	}
	for _, leg := range f.Legs {
		options.Tracks[leg.ID] = timing.Track{Timescale: timing.VideoTimescale, Video: true}
	}
	if f.Audio {
		options.Tracks[timingshapes.Audio] = timing.Track{Timescale: timing.AudioTimescale}
		options.ReferenceAudio = timingshapes.Audio
	}
	if f.Declared {
		options.FrameRate = f.Rate
	}
	if f.Resumed {
		options.Resumed = func(unit api.MediaUnit) bool { return unit.Discontinuity }
	}
	return options
}

// lawTracks is the feed's tracks and the parameter sets each is packaged with.
func lawTracks(f timingshapes.Feed) []packager.TrackSpec {
	var specs []packager.TrackSpec
	for _, leg := range f.Legs {
		specs = append(specs, packager.TrackSpec{ID: leg.ID, Kind: paramsets.KindVideo,
			Timescale: timing.VideoTimescale, ParamSets: paramSets720})
	}
	if f.Audio {
		specs = append(specs, packager.TrackSpec{ID: timingshapes.Audio, Kind: paramsets.KindAudio,
			Timescale: timing.AudioTimescale, ParamSets: audioParamSets})
	}
	return specs
}

// lawPlace runs a shape through timing.Stage.
func lawPlace(t *testing.T, f timingshapes.Feed) []timing.GridUnit {
	t.Helper()
	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, lawStage(t, f))
	if err != nil {
		t.Fatalf("%s: Stage: %v", f, err)
	}
	go func() {
		defer close(in)
		for _, u := range f.Units() {
			u.Payload = []byte{0x21, 0x22, 0x23}
			in <- u.MediaUnit
		}
	}()
	var placed []timing.GridUnit
	for gu := range out {
		placed = append(placed, gu)
	}
	return placed
}

// lawPackage packages placed units under one policy.
func lawPackage(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, policy packager.Policy) *lawWriter {
	t.Helper()
	w := &lawWriter{segments: map[lawKey]*lawSegment{}}
	media, err := packager.New(packager.Options{
		Writer: w, Tracks: lawTracks(f), Clock: timing.SystemClock{}, Missing: w, Concealed: w,
		GOPPolicy: policy, Conceal: lawConcealer{},
		Logger: slog.New(slog.NewJSONHandler(&w.warned, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		t.Fatalf("packager.New: %v", err)
	}
	for _, gu := range placed {
		if err := media.Push(gu); err != nil {
			t.Fatalf("%s, %s: Push: %v", f, policy, err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("%s, %s: Close: %v", f, policy, err)
	}
	return w
}

// lawExtinfs renders one track's media playlist and reads each listed
// position's EXTINF, in milliseconds as written.
func lawExtinfs(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, w *lawWriter, track api.TrackID) map[int64]time.Duration {
	t.Helper()
	grid := placed[0].Grid.Config()
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	for _, gu := range placed {
		first, last = min(first, gu.Segment), max(last, gu.Segment)
	}
	instant := func(seg int64) time.Time { return timing.InstantOfSegment(grid, seg) }
	var tracks []api.TrackID
	inits := map[api.TrackID]api.InitRef{}
	for _, spec := range lawTracks(f) {
		tracks = append(tracks, spec.ID)
		if spec.ID == track {
			inits[track] = api.InitRef{Track: track, Version: 1, ParamSets: spec.ParamSets, Bandwidth: 1_000_000}
		}
	}
	events := []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: tracks, Opened: instant(first)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: placed[0].Anchor.Published(placed[0].Grid), Opened: instant(first)},
	}
	for _, row := range w.rows {
		row.ConfigID = 1
		events = append(events, row)
	}
	for _, span := range w.missing {
		span.ConfigID = 1
		events = append(events, span)
	}
	in := api.ManifestInput{
		Grid: grid, Inits: inits, Events: events,
		Window:   api.Window{From: instant(first)},
		Protocol: ProtocolMedia, NowMS: instant(last + 1).UnixMilli(),
	}
	body, _, err := api.RenderManifest(in)
	if err != nil {
		t.Fatalf("%s: rendering %s: %v", f, track, err)
	}
	listed := map[int64]time.Duration{}
	var extinf time.Duration
	for _, line := range strings.Split(string(body), "\n") {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			seconds, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
			if err != nil {
				t.Fatalf("EXTINF %q: %v", line, err)
			}
			extinf = time.Duration(math.Round(seconds*1000)) * time.Millisecond
			continue
		}
		if name, ok := strings.CutSuffix(line, ".m4s"); ok && extinf > 0 {
			seg, err := strconv.ParseInt(name[strings.LastIndexByte(name, '/')+1:], 10, 64)
			if err != nil {
				t.Fatalf("segment URI %q: %v", line, err)
			}
			listed[seg], extinf = extinf, 0
		}
	}
	return listed
}

// lawMedia is a written position's media, its samples' durations summed, and
// its last sample's duration, the step into the next position.
func lawMedia(t *testing.T, body []byte, timescale int64) (media, last time.Duration) {
	t.Helper()
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("parsing a media segment: %v", err)
	}
	var ticks, step int64
	for _, segment := range parsed.Segments {
		for _, fragment := range segment.Fragments {
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				ticks += int64(sample.Dur)
				step = int64(sample.Dur)
			}
		}
	}
	at := func(n int64) time.Duration { return time.Duration(n) * time.Second / time.Duration(timescale) }
	return at(ticks), at(step)
}

// lawEXTINFSum is law 8 over one packaged shape, as #1259's runtime check
// reads it (its decisions 3 to 5 and its choice 4): each complete position a
// track's playlist lists beside media holds that media within one frame of its
// EXTINF. A frame is the track's own, or longer where a step straddling one of
// the position's boundaries was (audio, whose frames do not divide d, TIME-4;
// a judged jump's step), up to two. A padded or spliced position's row records
// the head it opened late on, which it is listed at nominal without (media.go):
// it holds from nominal less that shortfall. A position holding units on two
// anchors, a re-anchor's seam, holds more than its span by design and is left
// out (#1259's decision 3). A track the stage refused units of is held to it
// like any other (user, 2026-10-28 on #1256). Each position off its media is a
// violation of its own.
func lawEXTINFSum(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, w *lawWriter) []string {
	t.Helper()
	var out []string
	for _, judged := range lawJudge(t, f, placed, w) {
		if judged.broke != "" {
			out = append(out, judged.broke)
		}
	}
	return out
}

// lawJudged is one position law 8 judges: its row's policy, empty for a
// position with no row, and what it broke, empty when it holds.
type lawJudged struct {
	key    lawKey
	policy api.ConcealPolicy
	broke  string
}

// lawJudge is every position law 8 judges, in lawEXTINFSum's order.
func lawJudge(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, w *lawWriter) []lawJudged {
	t.Helper()
	var out []lawJudged
	anchors := map[lawKey]map[timing.Anchor]bool{}
	for _, gu := range placed {
		key := lawKey{gu.Unit.TrackID, gu.Segment}
		if anchors[key] == nil {
			anchors[key] = map[timing.Anchor]bool{}
		}
		anchors[key][gu.Anchor] = true
	}
	for _, spec := range lawTracks(f) {
		frame := time.Duration(float64(time.Second) * f.LegFrameTicks(spec.ID) / float64(f.Source))
		short := map[int64]time.Duration{}
		policies := map[int64]api.ConcealPolicy{}
		for _, row := range w.rows {
			if row.Track != spec.ID {
				continue
			}
			policies[row.Position] = row.Policy
			if row.Policy != api.ConcealPolicy(packager.PolicyShort) {
				short[row.Position] += row.Shortfall
			}
		}
		var segs []int64
		for key := range w.segments {
			if key.track == spec.ID {
				segs = append(segs, key.seg)
			}
		}
		slices.Sort(segs)
		listed := lawExtinfs(t, f, placed, w, spec.ID)
		var enteredBy time.Duration
		for i, seg := range segs {
			s := w.segments[lawKey{spec.ID, seg}]
			if !s.complete || s.body.Len() == 0 {
				enteredBy = 0
				continue
			}
			media, last := lawMedia(t, s.body.Bytes(), spec.Timescale)
			entered := enteredBy
			if i > 0 && segs[i-1] != seg-1 {
				entered = 0
			}
			enteredBy = last
			// The track's last position is the one the feed's end left open,
			// which Close completes as it stands: a stream that stopped, not a
			// live position.
			extinf, ok := listed[seg]
			if !ok || i == len(segs)-1 || len(anchors[lawKey{spec.ID, seg}]) > 1 {
				continue
			}
			// Each EXTINF is written to the millisecond.
			slack := max(frame, min(max(last, entered), 2*frame)) + time.Millisecond
			judged := lawJudged{key: lawKey{spec.ID, seg}, policy: policies[seg]}
			if media-extinf > slack || extinf-short[seg]-media > slack {
				judged.broke = fmt.Sprintf("%s position %d lists %v of EXTINF over %v of media (frame %v, steps %v and %v, recorded head %v)",
					spec.ID, seg, extinf, media, frame, entered, last, short[seg])
			}
			out = append(out, judged)
		}
	}
	return out
}

// TestExtinfSumMatchesTheMedia is law 8 over every shape the generator emits
// inside the input contract (timingshapes.Feed.Outside; user, 2026-10-28 on
// #1256): the named shapes, the budget's fuzzed shapes across every family,
// and the bound under the make switch.
func TestExtinfSumMatchesTheMedia(t *testing.T) {
	shapes, seed, err := timingshapes.Budget()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ORACLE_SEED=%d ORACLE_SHAPES=%d", seed, shapes)
	all := timingshapes.Named()
	r := rand.New(rand.NewSource(seed))
	for range shapes {
		all = append(all, timingshapes.Fuzz(r, timingshapes.Families[r.Intn(len(timingshapes.Families))]))
	}
	if shapes >= timingshapes.Exhaustive {
		for f := range timingshapes.Bounded() {
			all = append(all, f)
		}
	}
	var law8 timingshapes.Tally
	for _, f := range all {
		if f.Outside() != "" {
			continue
		}
		placed := lawPlace(t, f)
		if len(placed) == 0 {
			continue
		}
		for _, policy := range []packager.Policy{packager.PolicyShort, packager.PolicyPad, packager.PolicySplice} {
			law8.Judge(fmt.Sprintf("%s; %s", f, policy), timingshapes.ExpectedUnder(f, "8", string(policy)),
				lawEXTINFSum(t, f, placed, lawPackage(t, f, placed, policy))...)
		}
	}
	law8.Report(t, "8", "a playlist's EXTINF sum matches the media within one frame", timingshapes.Draw(shapes, seed))
}

// lawCounted is the positions the packager's runtime EXTINF check counted
// (internal/packager/identity.go), read off its WARN lines.
func lawCounted(t *testing.T, w *lawWriter) map[lawKey]bool {
	t.Helper()
	counted := map[lawKey]bool{}
	for line := range bytes.Lines(w.warned.Bytes()) {
		var warned struct {
			Msg      string
			Track    api.TrackID
			Position int64
		}
		if err := json.Unmarshal(line, &warned); err != nil {
			t.Fatalf("a packager WARN line %q: %v", line, err)
		}
		// The wording is held by internal/packager/identity_test.go:138.
		if strings.Contains(warned.Msg, "off the EXTINF") {
			counted[lawKey{warned.Track, warned.Position}] = true
		}
	}
	return counted
}

// TestThePackagerHoldsTheEXTINFThePlaylistLists is J4 of #1488: the packager's
// runtime check states the EXTINF a position's row lists again (identity.go),
// since its charter keeps manifests out of it, so the two statements are held
// together here over the same positions. On every named shape inside the input
// contract, under each GEN-8 policy, the packager counts a position exactly
// when the EXTINF this package lists for it is off its media (law 8). The named
// shapes hold nominal, short, padded and spliced positions, which the test
// requires of them.
func TestThePackagerHoldsTheEXTINFThePlaylistLists(t *testing.T) {
	seen := map[api.ConcealPolicy]int{}
	for _, f := range timingshapes.Named() {
		if f.Outside() != "" {
			continue
		}
		placed := lawPlace(t, f)
		if len(placed) == 0 {
			continue
		}
		for _, policy := range []packager.Policy{packager.PolicyShort, packager.PolicyPad, packager.PolicySplice} {
			w := lawPackage(t, f, placed, policy)
			counted := lawCounted(t, w)
			for _, judged := range lawJudge(t, f, placed, w) {
				seen[judged.policy]++
				if counted[judged.key] != (judged.broke != "") {
					t.Errorf("%s; %s: %s position %d: the packager counted it %v; the playlist: %q",
						f, policy, judged.key.track, judged.key.seg, counted[judged.key], judged.broke)
				}
			}
		}
	}
	for _, policy := range []packager.Policy{"", packager.PolicyShort, packager.PolicyPad, packager.PolicySplice} {
		if seen[api.ConcealPolicy(policy)] == 0 {
			t.Errorf("no judged position has a %q row", policy)
		}
	}
	t.Logf("judged positions by row policy: %v", seen)
}
