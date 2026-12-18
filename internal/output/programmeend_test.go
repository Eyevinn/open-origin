package output

// Where a programme's media stops (decision, user, 2026-11-02, #1532): under
// /programmes/{from}/ no track's media runs past the programme's stated end.
// endAt's trim of a segment's samples presented past an end, and the origin's
// programme paths: a 404 past the programme's last position, that position
// trimmed at To on audio and, when To is off the grid, on video (#1577), on the
// stored path and the regenerated one, with the live paths unchanged. Derived
// tracks too (2026-11-03): the I-frame position's one sample shortened at To,
// and no thumbnail sheet starting at or past To.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// audioTicks is d = 2 s at timing.AudioTimescale, and aacFrame one AAC frame in
// it: a position holds 93.75 frames, so its last frame ends past d·(N+1) unless
// the first one's phase puts it there exactly.
const (
	audioTicks = 2 * timing.AudioTimescale
	aacFrame   = 1024
)

// audioSegment is position seg of a 48 kHz AAC track cut as the packager cuts
// it (TIME-4): every frame whose start is in [d·seg, d·(seg+1)), the first one
// phase ticks after d·seg, in chunks of 23 frames, the first behind a styp.
func audioSegment(t *testing.T, seg, phase int64) []byte {
	t.Helper()
	return trackSegment(t, seg, phase, audioTicks, aacFrame)
}

// videoSegment is position seg of a 25 fps video track at d = 2 s, cut as
// audioSegment's: 50 frames from d·seg (TIME-3).
func videoSegment(t *testing.T, seg int64) []byte {
	t.Helper()
	return trackSegment(t, seg, 0, 2*timing.VideoTimescale, timing.VideoTimescale/25)
}

// trackSegment is position seg of a track whose positions are d ticks and its
// frames frame ticks: every frame whose start is in [d·seg, d·(seg+1)), the
// first one phase ticks after d·seg, in chunks of 23 frames, the first behind
// a styp.
func trackSegment(t *testing.T, seg, phase, d, frame int64) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := mp4.CreateStyp().Encode(&out); err != nil {
		t.Fatalf("encoding styp: %v", err)
	}
	start, end := uint64(d*seg+phase), uint64(d*(seg+1))
	for number := uint32(1); start < end; number++ {
		fragment, err := mp4.CreateFragment(number, 1)
		if err != nil {
			t.Fatalf("CreateFragment: %v", err)
		}
		for range 23 {
			if start >= end {
				break
			}
			fragment.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: uint32(frame), Size: 4},
				DecodeTime: start,
				Data:       []byte{0xde, 0xad, byte(start), byte(start >> 8)},
			})
			start += uint64(frame)
		}
		if err := fragment.Encode(&out); err != nil {
			t.Fatalf("encoding fragment %d: %v", number, err)
		}
	}
	return out.Bytes()
}

// samplesOf is every sample an fMP4 segment holds, in decode order.
func samplesOf(t *testing.T, segment []byte) []mp4.FullSample {
	t.Helper()
	file, err := mp4.DecodeFile(bytes.NewReader(segment))
	if err != nil {
		t.Fatalf("decoding the segment: %v", err)
	}
	var samples []mp4.FullSample
	for _, media := range file.Segments {
		for _, fragment := range media.Fragments {
			full, err := fragment.GetFullSamples(nil)
			if err != nil {
				t.Fatalf("reading fragment %d's samples: %v", fragment.Moof.Mfhd.SequenceNumber, err)
			}
			samples = append(samples, full...)
		}
	}
	return samples
}

// lastEnd is where the last of samples' presentations ends, in its track's ticks.
func lastEnd(samples []mp4.FullSample) uint64 {
	if len(samples) == 0 {
		return 0
	}
	last := samples[len(samples)-1]
	return uint64(last.PresentationTime()) + uint64(last.Dur)
}

// presented is how many samples an audioSegment holds and where the last one's
// presentation ends; each sample's bytes must be the ones its trun names.
func presented(t *testing.T, segment []byte) (samples int, end uint64) {
	t.Helper()
	full := samplesOf(t, segment)
	for _, sample := range full {
		if want := []byte{0xde, 0xad, byte(sample.DecodeTime), byte(sample.DecodeTime >> 8)}; !bytes.Equal(sample.Data, want) {
			t.Errorf("sample at %d carries %x, want %x", sample.DecodeTime, sample.Data, want)
		}
	}
	return len(full), lastEnd(full)
}

// TestEndAtDropsTheFramesPresentedPastTheEnd: endAt keeps every sample that
// presents within the end and drops the ones that run past it, a whole chunk
// with them when it is left empty, and returns a segment that ends on time
// unchanged.
func TestEndAtDropsTheFramesPresentedPastTheEnd(t *testing.T) {
	const seg = 7
	end := uint64(audioTicks * (seg + 1))
	for _, tc := range []struct {
		name          string
		phase         int64
		stored, kept  int
		unchanged     bool
		wantLastStart uint64
	}{
		// 94 frames, the last of a 2-frame chunk 756 ticks over.
		{name: "last frame of a chunk", phase: 500, stored: 94, kept: 93},
		// 93 frames, the last alone in its chunk 232 ticks over.
		{name: "a chunk of one frame", phase: 1000, stored: 93, kept: 92},
		// 93 frames, the last ending on d·(N+1).
		{name: "ends on the boundary", phase: 768, stored: 93, kept: 93, unchanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := audioSegment(t, seg, tc.phase)
			if samples, _ := presented(t, stored); samples != tc.stored {
				t.Fatalf("fixture holds %d frames, want %d", samples, tc.stored)
			}
			got, err := endAt(stored, end, false)
			if err != nil {
				t.Fatalf("endAt: %v", err)
			}
			samples, last := presented(t, got)
			if samples != tc.kept {
				t.Errorf("kept %d frames, want %d", samples, tc.kept)
			}
			if last > end || last+aacFrame <= end {
				t.Errorf("the last frame ends at %d, want within one frame at or before %d", last, end)
			}
			if tc.unchanged && !bytes.Equal(got, stored) {
				t.Errorf("a segment that ends on time came back changed")
			}
		})
	}
}

// reorderedSegment is position seg of a 25 fps video track at d = 2 s with
// two B-frames between anchors, in decode order I0 P3 B1 B2 P6 B4 B5 … P48
// B46 B47 P49, on signed composition offsets so presentation starts at d·seg
// (TIME-3), cut into fragments of chunks samples each, the rest in the last.
func reorderedSegment(t *testing.T, seg int64, chunks ...int) []byte {
	t.Helper()
	const frames, frame = 50, int(timing.VideoTimescale / 25)
	order := []int{0}
	for anchor := 3; anchor < frames; anchor += 3 {
		order = append(order, anchor, anchor-2, anchor-1)
	}
	order = append(order, frames-1)
	var out bytes.Buffer
	if err := mp4.CreateStyp().Encode(&out); err != nil {
		t.Fatalf("encoding styp: %v", err)
	}
	base := uint64(2 * timing.VideoTimescale * seg)
	for number, k := uint32(1), 0; k < len(order); number++ {
		fragment, err := mp4.CreateFragment(number, 1)
		if err != nil {
			t.Fatalf("CreateFragment: %v", err)
		}
		size := len(order) - k
		if int(number) <= len(chunks) {
			size = min(size, chunks[number-1])
		}
		for range size {
			decode := base + uint64(k*frame)
			fragment.AddFullSample(mp4.FullSample{
				Sample: mp4.Sample{
					Flags: mp4.NonSyncSampleFlags, Dur: uint32(frame), Size: 4,
					CompositionTimeOffset: int32((order[k] - k) * frame),
				},
				DecodeTime: decode,
				Data:       []byte{0xde, 0xad, byte(decode), byte(decode >> 8)},
			})
			k++
		}
		if err := fragment.Encode(&out); err != nil {
			t.Fatalf("encoding fragment %d: %v", number, err)
		}
	}
	return out.Bytes()
}

// TestEndAtCutsReorderedVideoAtADecodeOrderPrefix (#1577): on video with
// B-frames the cut is the decode-order prefix before the first frame presented
// past the end, so what is kept decodes, presents with no hole from the
// position's start, ends by the end and at most the two B-frames between
// anchors short of it. A chunk cut inside a reorder group (an anchor in one
// fragment, its B-frames in the next) is cut the same way.
func TestEndAtCutsReorderedVideoAtADecodeOrderPrefix(t *testing.T) {
	const seg, frame = 7, int(timing.VideoTimescale / 25)
	start := uint64(2 * timing.VideoTimescale * seg)
	for _, tc := range []struct {
		name   string
		to     int // the end, in frames past the position's start
		chunks []int
		kept   int
	}{
		{name: "end on an anchor's end", to: 25, chunks: []int{23}, kept: 25},
		{name: "end one frame into a reorder group", to: 26, chunks: []int{23}, kept: 25},
		{name: "end two frames into a reorder group", to: 27, chunks: []int{23}, kept: 25},
		// P24 closes the first fragment and presents past the end; its B22
		// alone is the second and B23 opens the third, both before it.
		{name: "a chunk cut inside the reorder group", to: 24, chunks: []int{23, 1}, kept: 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := reorderedSegment(t, seg, tc.chunks...)
			end := start + uint64(tc.to*frame)
			got, err := endAt(stored, end, false)
			if err != nil {
				t.Fatalf("endAt: %v", err)
			}
			kept, all := samplesOf(t, got), samplesOf(t, stored)
			if len(kept) != tc.kept {
				t.Errorf("kept %d frames, want %d", len(kept), tc.kept)
			}
			presents := map[uint64]bool{}
			for i, sample := range kept {
				if sample.DecodeTime != all[i].DecodeTime {
					t.Fatalf("frame %d decodes at %d, want the decode-order prefix's %d", i, sample.DecodeTime, all[i].DecodeTime)
				}
				if ends := uint64(sample.PresentationTime()) + uint64(sample.Dur); ends > end {
					t.Errorf("a frame presents to %d, %d ticks past the end", ends, ends-end)
				}
				presents[uint64(sample.PresentationTime())] = true
			}
			for i := range kept {
				if at := start + uint64(i*frame); !presents[at] {
					t.Errorf("no kept frame presents at frame %d: the kept frames have a hole", i)
				}
			}
			if short := tc.to - len(kept); short < 0 || short > 2 {
				t.Errorf("the kept frames end %d frames short of the end, want 0 to 2", short)
			}
		})
	}
}

// TestEndAtKeepsTheBytesBeforeWhatItTrims: endAt encodes only the fragment it
// trims, and every byte before it is the stored segment's, the prft the
// packager puts after the styp included (#1564). A segment left with no sample
// keeps its styp and prft.
func TestEndAtKeepsTheBytesBeforeWhatItTrims(t *testing.T) {
	const seg = 7
	plain := audioSegment(t, seg, 500)
	styp := int(mp4.CreateStyp().Size())
	var prft bytes.Buffer
	if err := mp4.CreatePrftBox(1, 0, 1, mp4.NTP64(1), uint64(audioTicks*seg)).Encode(&prft); err != nil {
		t.Fatalf("encoding prft: %v", err)
	}
	stored := append(append(append([]byte{}, plain[:styp]...), prft.Bytes()...), plain[styp:]...)
	file, err := mp4.DecodeFile(bytes.NewReader(stored))
	if err != nil {
		t.Fatalf("decoding the fixture: %v", err)
	}
	fragments := file.Segments[0].Fragments
	lastMoof := int(fragments[len(fragments)-1].Moof.StartPos)

	trimmed, err := endAt(stored, uint64(audioTicks*(seg+1)), false)
	if err != nil {
		t.Fatalf("endAt: %v", err)
	}
	if bytes.Equal(trimmed, stored) || !bytes.HasPrefix(trimmed, stored[:lastMoof]) {
		t.Errorf("the trimmed segment does not keep the %d stored bytes before its last fragment", lastMoof)
	}
	empty, err := endAt(stored, uint64(audioTicks*seg), false)
	if err != nil {
		t.Fatalf("endAt: %v", err)
	}
	if head := stored[:styp+prft.Len()]; !bytes.Equal(empty, head) {
		t.Errorf("a segment with no sample left is %d bytes, want its %d-byte styp and prft", len(empty), len(head))
	}
}

// TestAProgrammesPathsServeNoMediaPastItsEnd is #1532 (decision, user,
// 2026-11-02): under /programmes/{from}/ no track's media runs past the
// programme's stated end. A position at or past To's is a 404, by number and
// by time, and the last audio position drops the frame that runs over To; on
// the grid, video's last position is served as stored. The live paths answer
// as they did. The path alone decides the cut (#1626): it holds once the
// programme's From, and then its To, has fallen below the window's floor,
// where its document is a 404 (OUT-12) but a player that loaded it earlier
// still requests its segments.
func TestAProgrammesPathsServeNoMediaPastItsEnd(t *testing.T) {
	_, written := fixture(t)
	whole := programmeAt(0, 8*time.Second, "Whole")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	last, past := firstSegment+3, firstSegment+4
	stored := audioSegment(t, last, 500)
	write := func(track api.TrackID, seg int64, body []byte) {
		segment, err := written.writer.BeginSegment(track, seg)
		if err != nil {
			t.Fatalf("BeginSegment %s %d: %v", track, seg, err)
		}
		if err := segment.Append(body); err != nil {
			t.Fatalf("Append %s %d: %v", track, seg, err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete %s %d: %v", track, seg, err)
		}
	}
	write("a-main", last, stored)
	write("v720", last, []byte("later-segment-bytes"))
	write("a-main", past, []byte("later-segment-bytes"))
	write("v720", past, []byte("later-segment-bytes"))

	clock := timing.NewScriptedClock(originEpoch.Add(14 * time.Second))
	origin, err := NewOrigin(OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    clock,
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	// The view instant at each step: both ends in the window, at To + 3·d, from
	// which a refusal is answered at once (#1899); From below the floor (M2's
	// third view, +1m4s); To below it as well.
	for _, view := range []struct {
		name string
		at   time.Duration
	}{
		{"in the window", 14 * time.Second},
		{"From below the floor", 64 * time.Second},
		{"To below the floor", 69 * time.Second},
	} {
		t.Run(view.name, func(t *testing.T) {
			clock.Advance(originEpoch.Add(view.at).Sub(clock.Now()))
			servesNoMediaPastItsEnd(t, origin, whole, last, past, stored)
		})
	}
}

// servesNoMediaPastItsEnd is TestAProgrammesPathsServeNoMediaPastItsEnd's
// answers at the origin's clock: whole's positions past its last are a 404 on
// its path and 200 on the live path, and its last audio position is trimmed
// at To on its path and stored on the live path.
func servesNoMediaPastItsEnd(t *testing.T, origin *Origin, whole api.ProgrammeEntry, last, past int64, stored []byte) {
	t.Helper()
	live := func(rest string) string { return "/channels/ch-a/1/" + rest }
	programme := func(rest string) string { return programmePath(whole, "1/"+rest) }
	videoTime := func(seg int64) string { return decimal(2 * timing.VideoTimescale * seg) }

	for _, path := range []string{
		programme("v720/" + decimal(past) + ".m4s"),
		programme("a-main/" + decimal(past) + ".m4s"),
		programme("v720/time/" + videoTime(past) + ".m4s"),
	} {
		if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 past the programme's end: %q", path, response.Code, body)
		}
	}
	for _, path := range []string{
		live("v720/" + decimal(past) + ".m4s"),
		live("a-main/" + decimal(past) + ".m4s"),
		live("v720/time/" + videoTime(past) + ".m4s"),
		programme("v720/" + decimal(last) + ".m4s"),
	} {
		if body, response := get(t, origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %q", path, response.Code, body)
		}
	}

	end := uint64(audioTicks * past)
	body, response := get(t, origin, programme("a-main/"+decimal(last)+".m4s"))
	if response.Code != http.StatusOK {
		t.Fatalf("GET the programme's last audio position = %d: %q", response.Code, body)
	}
	if samples, ends := presented(t, body); samples != 93 || ends > end {
		t.Errorf("the programme's last audio position holds %d frames ending %d ticks past To, want 93 ending by To",
			samples, int64(ends)-int64(end))
	}
	if got := response.Header().Get("Content-Length"); got != decimal(int64(len(body))) {
		t.Errorf("Content-Length = %q, want %d", got, len(body))
	}
	if body, _ := get(t, origin, live("a-main/"+decimal(last)+".m4s")); !bytes.Equal(body, stored) {
		t.Errorf("the live path's last audio position is not the stored segment")
	}
}

// TestAProgrammeOffTheGridServesNoMediaPastTo is #1577 (decision, user,
// 2026-11-02, option A): with To off the grid the position holding it is the
// programme's last, served trimmed at To on video as well as audio, and the
// position after it is a 404. The live path's position is the stored segment.
// The path alone decides the cut (#1626): it holds with the programme's From,
// and then its To, below the window's floor.
func TestAProgrammeOffTheGridServesNoMediaPastTo(t *testing.T) {
	_, written := fixture(t)
	offGrid := programmeAt(2*time.Second, 9*time.Second, "Off the grid")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(offGrid); err != nil {
		t.Fatalf("Append: %v", err)
	}
	last, past := firstSegment+4, firstSegment+5
	stored := map[api.TrackID][]byte{"v720": videoSegment(t, last), "a-main": audioSegment(t, last, 500)}
	for track, body := range stored {
		for i, bytes := range [][]byte{body, []byte("later-segment-bytes")} {
			seg := last + int64(i)
			segment, err := written.writer.BeginSegment(track, seg)
			if err != nil {
				t.Fatalf("BeginSegment %s %d: %v", track, seg, err)
			}
			if err := segment.Append(bytes); err != nil {
				t.Fatalf("Append %s %d: %v", track, seg, err)
			}
			if err := segment.Complete(); err != nil {
				t.Fatalf("Complete %s %d: %v", track, seg, err)
			}
		}
	}
	clock := timing.NewScriptedClock(originEpoch.Add(15 * time.Second))
	origin, err := NewOrigin(OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    clock,
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	programme := func(rest string) string { return programmePath(offGrid, "1/"+rest) }

	// In the window at To + 3·d, from which a refusal is answered at once
	// (#1899), then with From below the floor, then with To below it.
	for _, at := range []time.Duration{15 * time.Second, 66 * time.Second, 70 * time.Second} {
		clock.Advance(originEpoch.Add(at).Sub(clock.Now()))
		for _, path := range []string{
			programme("v720/" + decimal(past) + ".m4s"),
			programme("a-main/" + decimal(past) + ".m4s"),
			programme("v720/time/" + decimal(2*timing.VideoTimescale*past) + ".m4s"),
		} {
			if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
				t.Errorf("at +%v: GET %s = %d, want 404 past the position holding To: %q", at, path, response.Code, body)
			}
		}
		for track, c := range map[api.TrackID]struct {
			timescale, frame int64
			frames           int
		}{
			// 25 frames of 9600 ticks present in [8 s, 9 s).
			"v720": {timescale: timing.VideoTimescale, frame: timing.VideoTimescale / 25, frames: 25},
			// From 500 ticks past 8 s, 46 frames of 1024 end by 9 s.
			"a-main": {timescale: timing.AudioTimescale, frame: aacFrame, frames: 46},
		} {
			to := uint64(c.timescale * (2*firstSegment + 9))
			body, response := get(t, origin, programme(string(track)+"/"+decimal(last)+".m4s"))
			if response.Code != http.StatusOK {
				t.Fatalf("at +%v: GET the programme's last %s position = %d: %q", at, track, response.Code, body)
			}
			if samples, ends := presented(t, body); samples != c.frames || ends > to || ends+uint64(c.frame) <= to {
				t.Errorf("at +%v: the position holding To on %s holds %d frames ending %d ticks from To, want %d ending within a frame by To",
					at, track, samples, int64(ends)-int64(to), c.frames)
			}
			if live, _ := get(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(last)+".m4s"); !bytes.Equal(live, stored[track]) {
				t.Errorf("at +%v: the live path's %s position is not the stored segment", at, track)
			}
		}
	}
}

// TestAProgrammesDerivedTracksServeNothingPastAnOffGridTo (decision, user,
// 2026-11-03, #1577): #1532's rule holds for derived tracks too. On a
// programme path the I-frame position holding an off-grid To has its one
// sample shortened at To, so the body matches the EXTINF its playlist lists,
// and a thumbnail sheet starting at or past To is a 404, GET and HEAD. The
// live path answers as it did.
func TestAProgrammesDerivedTracksServeNothingPastAnOffGridTo(t *testing.T) {
	const iframes, thumbs = api.TrackID("v720-iframe"), api.TrackID("v720-thumbs")
	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel: "ch-a", ConfigID: 1, Store: segments, Timeline: events, Checkpoints: events,
		Clock:  timing.NewScriptedClock(originEpoch),
		Grid:   grid,
		Tracks: []api.TrackID{"a-main", "v720", iframes, thumbs},
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
			{Ref: api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets}, Data: []byte("audio-init-bytes")},
			{Ref: api.InitRef{Track: iframes, Version: 1, ParamSets: videoParamSets}, Data: []byte("iframe-init-bytes")},
			{Ref: api.InitRef{Track: thumbs, Version: 1, ParamSets: slateParamSets}, Data: []byte("thumbnail-init-bytes")},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	offGrid := programmeAt(2*time.Second, 9*time.Second, "Off the grid")
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(offGrid); err != nil {
		t.Fatalf("Append: %v", err)
	}
	write := func(track api.TrackID, seg int64, body []byte) {
		t.Helper()
		segment, err := writer.BeginSegment(track, seg)
		if err != nil {
			t.Fatalf("BeginSegment %s %d: %v", track, seg, err)
		}
		if err := segment.Append(body); err != nil {
			t.Fatalf("Append %s %d: %v", track, seg, err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete %s %d: %v", track, seg, err)
		}
	}
	// The I-frame position holding To, one sample of d from d·N.
	last, d := firstSegment+4, 2*timing.VideoTimescale
	stored := trackSegment(t, last, 0, d, d)
	write(iframes, last, stored)
	// The sheet holding To, and the one after it, which starts past To.
	span := timing.SheetSpan(grid)
	holding := last / span
	write(thumbs, timing.SheetPosition(grid, holding), []byte("sheet-holding-to"))
	write(thumbs, timing.SheetPosition(grid, holding+1), []byte("sheet-past-to"))

	clock := timing.NewScriptedClock(originEpoch.Add(15 * time.Second))
	origin, err := NewOrigin(OriginOptions{
		Store: segments, Timeline: events,
		Clock:  clock,
		Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	programme := func(rest string) string { return programmePath(offGrid, "1/"+rest) }
	live := func(rest string) string { return "/channels/ch-a/1/" + rest }

	sheet := func(path string) []int {
		var codes []int
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, httptest.NewRequest(method, path, nil))
			codes = append(codes, response.Code)
		}
		return codes
	}
	// The path alone decides the cut (#1626): in the window at To + 3·d, from
	// which a refusal is answered at once (#1899), then with From below the
	// floor, then with To below it as well.
	to := uint64(timing.VideoTimescale * (2*firstSegment + 9))
	for _, at := range []time.Duration{15 * time.Second, 66 * time.Second, 70 * time.Second} {
		clock.Advance(originEpoch.Add(at).Sub(clock.Now()))
		body, response := get(t, origin, programme(string(iframes)+"/"+decimal(last)+".m4s"))
		if response.Code != http.StatusOK {
			t.Fatalf("at +%v: GET the programme's I-frame position holding To = %d: %q", at, response.Code, body)
		}
		if samples := samplesOf(t, body); len(samples) != 1 || lastEnd(samples) != to {
			t.Errorf("at +%v: the I-frame position holding To holds %d samples ending %d ticks from To, want its one sample ending at To",
				at, len(samples), int64(lastEnd(samples))-int64(to))
		}
		if body, _ := get(t, origin, live(string(iframes)+"/"+decimal(last)+".m4s")); !bytes.Equal(body, stored) {
			t.Errorf("at +%v: the live path's I-frame position is not the stored segment", at)
		}
		for path, want := range map[string]int{
			programme(string(thumbs) + "/" + decimal(holding) + ".jpg"):   http.StatusOK,
			programme(string(thumbs) + "/" + decimal(holding+1) + ".jpg"): http.StatusNotFound,
			live(string(thumbs) + "/" + decimal(holding+1) + ".jpg"):      http.StatusOK,
		} {
			if got := sheet(path); got[0] != want || got[1] != want {
				t.Errorf("at +%v: GET and HEAD %s = %v, want %d", at, path, got, want)
			}
		}
	}
}

// TestAProgrammesLastFilledAudioPositionEndsAtItsEnd is the trim on the
// regenerated path: audio filling across a programme's To (input lost at its
// end) is slate regenerated from the log, and on the programme's path its last
// position drops the frames presented past To, as a stored one does. The live
// path's regeneration is unchanged.
func TestAProgrammesLastFilledAudioPositionEndsAtItsEnd(t *testing.T) {
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	t.Cleanup(func() { _ = appender.Close() })

	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	last, past := spanFrom+1, spanFrom+2
	filled := api.ProgrammeEntry{
		ProgrammeID: "ch-a/filled", Title: "Filled",
		From: timing.InstantOfSegment(grid, spanFrom), To: timing.InstantOfSegment(grid, past),
	}
	for _, event := range []api.TimelineEvent{
		api.ConfigurationOpened{
			ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"a-main", "v720"},
			Inits: []api.InitRef{
				{Track: "v720", Version: 1, ParamSets: slateParamSets},
				{Track: "a-main", Version: 1, ParamSets: audioParamSets},
			},
			Opened: originEpoch,
		},
		api.FillerOpened{ConfigID: 1, From: timing.InstantOfSegment(grid, spanFrom), Tracks: []api.TrackID{"a-main"}},
		filled,
	} {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append(%T): %v", event, err)
		}
	}
	origin := boundView(t, events, slate.New(slate.Options{}), timing.InstantOfSegment(grid, past+2))

	end := uint64(audioTicks * past)
	livePath := "/channels/ch-a/1/a-main/" + decimal(last) + ".m4s"
	live, response := get(t, origin, livePath)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %q", livePath, response.Code, live)
	}
	regenerated := samplesOf(t, live)
	if lastEnd(regenerated) <= end {
		t.Fatalf("the regenerated position ends at %d, by To's %d: this fixture cannot see a trim", lastEnd(regenerated), end)
	}

	programmePath := "/channels/ch-a/programmes/" + filled.From.Format(time.RFC3339) + "/1/a-main/" + decimal(last) + ".m4s"
	body, response := get(t, origin, programmePath)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %q", programmePath, response.Code, body)
	}
	trimmed := samplesOf(t, body)
	if ends := lastEnd(trimmed); ends > end || len(trimmed) != len(regenerated)-1 {
		t.Errorf("the programme's last filled audio position holds %d of %d frames ending %d ticks past To, want one fewer ending by To",
			len(trimmed), len(regenerated), int64(ends)-int64(end))
	}
	if got := response.Header().Get("Content-Length"); got != decimal(int64(len(body))) {
		t.Errorf("Content-Length = %q, want %d", got, len(body))
	}
}

// countedLog is a channel timeline whose whole-log reads are counted.
type countedLog struct {
	ChannelTimeline
	reads int
}

func (l *countedLog) QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error) {
	l.reads++
	return l.ChannelTimeline.QueryChannel(channel, from, to)
}

// TestAProgrammePathReadsTheLogOncePerRequest is #1627 (decision, user,
// 2026-11-11): a programme path's segment or sheet GET reads the channel's log
// once, addressed by $Number$ or $Time$, before the programme's last position,
// at it and past it. The row's To and the path's grid come from that one read,
// whose cost grows with the log.
func TestAProgrammePathReadsTheLogOncePerRequest(t *testing.T) {
	const d = 2 * time.Second
	channel := sheetFixture(t, d, 2, 0)
	grid := api.GridConfig{
		SegmentDuration:   timing.TicksIn(d, timing.VideoTimescale),
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	// The programme ends on the grid where the second sheet starts.
	inside, past := channel.sheets[0], channel.sheets[1]
	end := past * channel.span
	whole := api.ProgrammeEntry{
		ProgrammeID: api.ProgrammeID("ch-a/" + originEpoch.Format(time.RFC3339)),
		From:        originEpoch, To: timing.InstantOfSegment(grid, end), Title: "Whole",
	}
	appender, err := channel.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	log := &countedLog{ChannelTimeline: channel.events}
	origin, err := NewOrigin(OriginOptions{
		Store: channel.segments, Timeline: log,
		Clock:  timing.NewScriptedClock(whole.To.Add(3 * d)),
		Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	video := func(seg int64) string { return "1/v720/" + decimal(seg) + ".m4s" }
	videoTime := func(seg int64) string { return "1/v720/time/" + decimal(seg*grid.SegmentDuration) + ".m4s" }
	sheet := func(s int64) string { return "1/" + string(thumbsTrack) + "/" + decimal(s) + ".jpg" }
	for _, request := range []struct {
		document string
		code     int
	}{
		{video(end - 2), http.StatusOK},
		{video(end - 1), http.StatusOK},
		{video(end), http.StatusNotFound},
		{videoTime(end - 2), http.StatusOK},
		{videoTime(end), http.StatusNotFound},
		{sheet(inside), http.StatusOK},
		{sheet(past), http.StatusNotFound},
	} {
		path := programmePath(whole, request.document)
		log.reads = 0
		if body, response := get(t, origin, path); response.Code != request.code {
			t.Errorf("GET %s = %d, want %d: %q", path, response.Code, request.code, body)
		}
		if log.reads != 1 {
			t.Errorf("GET %s read the channel's log %d times, want once", path, log.reads)
		}
	}
}
