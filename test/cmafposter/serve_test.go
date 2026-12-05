package main

import (
	"bytes"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
)

// testOrigin is the committed fixture served from a base on the 8 s grid, at a
// clock the test moves: 60.5 s past the base, so every window is full.
func testOrigin(t *testing.T, f faults) (*origin, *time.Time) {
	t.Helper()
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	o, err := newOrigin(tracks, []uint32{4_000_000, 2_000_000, 1_000_000}, 10, f)
	if err != nil {
		t.Fatalf("newOrigin: %v", err)
	}
	o.base = 1_760_000_000
	clock := time.Unix(o.base+60, int64(500*time.Millisecond))
	o.now = func() time.Time { return clock }
	return o, &clock
}

func get(t *testing.T, o *origin, path string) (int, []byte) {
	t.Helper()
	recorder := httptest.NewRecorder()
	o.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder.Code, recorder.Body.Bytes()
}

func mustGet(t *testing.T, o *origin, path string) []byte {
	t.Helper()
	code, body := get(t, o, path)
	if code != http.StatusOK {
		t.Fatalf("GET %s answered %d", path, code)
	}
	return body
}

func decodeMedia(t *testing.T, body []byte) *m3u8.MediaPlaylist {
	t.Helper()
	playlist, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), true)
	if err != nil || kind != m3u8.MEDIA {
		t.Fatalf("decoding a media playlist: %v (kind %d)\n%s", err, kind, body)
	}
	return playlist.(*m3u8.MediaPlaylist)
}

func segmentsOf(playlist *m3u8.MediaPlaylist) []*m3u8.MediaSegment {
	var out []*m3u8.MediaSegment
	for _, segment := range playlist.Segments {
		if segment != nil {
			out = append(out, segment)
		}
	}
	return out
}

// sequenceOf is a listed segment's media sequence, read off its URI.
func sequenceOf(t *testing.T, segment *m3u8.MediaSegment) int64 {
	t.Helper()
	name := segment.URI[strings.LastIndex(segment.URI, "/")+1:]
	sequence, err := strconv.ParseInt(strings.TrimSuffix(name, ".m4s"), 10, 64)
	if err != nil {
		t.Fatalf("segment URI %q names no media sequence", segment.URI)
	}
	return sequence
}

// Criterion 1: a master of N video renditions and two audio renditions in one
// group, and media playlists that slide by one segment per segment duration
// with PDT on every segment.
func TestTheOriginServesAMasterAndMediaPlaylistsThatSlideOneSegmentPerSegment(t *testing.T) {
	o, clock := testOrigin(t, noFaults)

	playlist, kind, err := m3u8.DecodeFrom(bytes.NewReader(mustGet(t, o, "/master.m3u8")), true)
	if err != nil || kind != m3u8.MASTER {
		t.Fatalf("decoding the master: %v (kind %d)", err, kind)
	}
	master := playlist.(*m3u8.MasterPlaylist)
	var labels []uint32
	for _, variant := range master.Variants {
		labels = append(labels, variant.Bandwidth)
		if variant.Audio != "audio" {
			t.Errorf("variant %s names AUDIO group %q, want audio", variant.URI, variant.Audio)
		}
	}
	if len(labels) != 3 || labels[0] != 4_000_000 || labels[1] != 2_000_000 || labels[2] != 1_000_000 {
		t.Errorf("the master lists video BANDWIDTHs %v, want the three -bandwidths", labels)
	}
	alternatives := master.GetAllAlternatives()
	if len(alternatives) != 2 {
		t.Fatalf("the master lists %d EXT-X-MEDIA, want two audio renditions", len(alternatives))
	}
	for _, alternative := range alternatives {
		if alternative.Type != "AUDIO" || alternative.GroupId != "audio" || alternative.URI == "" {
			t.Errorf("EXT-X-MEDIA %+v is not an audio rendition in group audio", alternative)
		}
	}

	for _, r := range o.renditions {
		path := "/" + r.name + "/media.m3u8"
		raw := mustGet(t, o, path)
		// RFC 8216 §7: a media playlist with EXT-X-MAP and no I-frames-only
		// tag is version 6 or later.
		if !bytes.Contains(raw, []byte("\n#EXT-X-VERSION:6\n")) {
			t.Errorf("%s: the playlist with EXT-X-MAP is not version 6:\n%s", r.name, raw)
		}
		before := decodeMedia(t, raw)
		for _, segment := range segmentsOf(before) {
			if math.Round(segment.Duration) > float64(before.TargetDuration) {
				t.Errorf("%s: EXTINF %v rounds past EXT-X-TARGETDURATION %d", r.name, segment.Duration,
					before.TargetDuration)
			}
		}
		*clock = clock.Add(ticks(r.spans[0], r.track.Timescale))
		after := decodeMedia(t, mustGet(t, o, path))

		if after.SeqNo != before.SeqNo+1 {
			t.Errorf("%s: one segment duration moved the media sequence from %d to %d, want one step",
				r.name, before.SeqNo, after.SeqNo)
		}
		was, is := segmentsOf(before), segmentsOf(after)
		if len(was) != 10 || len(is) != 10 {
			t.Fatalf("%s: the playlists list %d and %d segments, want the window's 10", r.name, len(was), len(is))
		}
		for i := range 9 {
			if was[i+1].URI != is[i].URI || !was[i+1].ProgramDateTime.Equal(is[i].ProgramDateTime) {
				t.Errorf("%s: entry %d did not slide by one", r.name, i)
			}
		}
		for _, segment := range append(was, is[9]) {
			if segment.ProgramDateTime.IsZero() {
				t.Errorf("%s: segment %s carries no PDT", r.name, segment.URI)
			}
		}
		if step := is[9].ProgramDateTime.Sub(was[9].ProgramDateTime); step != ticks(r.spans[0], r.track.Timescale) &&
			step != ticks(r.spans[0], r.track.Timescale)+time.Nanosecond {
			t.Errorf("%s: the new live edge's PDT is %v after the old one's", r.name, step)
		}
		want := "video/mp4"
		if r.audio {
			want = "audio/mp4"
		}
		for _, object := range []string{"init.mp4", is[9].URI} {
			recorder := httptest.NewRecorder()
			o.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/"+r.name+"/"+object, nil))
			if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != want {
				t.Errorf("%s: %s answered %d as %q, want 200 as %q", r.name, object, recorder.Code,
					recorder.Header().Get("Content-Type"), want)
			}
		}
		// A segment whose last sample has not ended is not served yet.
		if code, _ := get(t, o, "/"+r.name+"/"+strconv.FormatInt(sequenceOf(t, is[9])+1, 10)+".m4s"); code != http.StatusNotFound {
			t.Errorf("%s: the segment past the live edge answered %d", r.name, code)
		}
		*clock = clock.Add(-ticks(r.spans[0], r.track.Timescale))
	}
}

// boxes is the type of each top-level box, in order.
func boxes(t *testing.T, body []byte) []string {
	t.Helper()
	var out []string
	for at := 0; at+8 <= len(body); {
		size := int(uint32(body[at])<<24 | uint32(body[at+1])<<16 | uint32(body[at+2])<<8 | uint32(body[at+3]))
		if size < 8 {
			t.Fatalf("a box at byte %d declares %d bytes", at, size)
		}
		out = append(out, string(body[at+4:at+8]))
		at += size
	}
	return out
}

// sidxEarliest is the sidx's earliest_presentation_time.
func sidxEarliest(t *testing.T, body []byte) uint64 {
	t.Helper()
	at := bytes.Index(body, []byte("sidx")) + 4
	if at < 8 {
		t.Fatal("the segment carries no sidx")
	}
	if body[at] == 0 {
		return uint64(body[at+12])<<24 | uint64(body[at+13])<<16 | uint64(body[at+14])<<8 | uint64(body[at+15])
	}
	var v uint64
	for _, b := range body[at+12 : at+20] {
		v = v<<8 | uint64(b)
	}
	return v
}

// Criterion 2: every served segment is `styp sidx moof mdat` on every loop,
// its tfdt and sidx carried forward across the fixture's loop, its samples the
// fixture's own.
func TestServedSegmentsKeepTheirShapeAndCarryDecodeTimesAcrossTheLoop(t *testing.T) {
	o, _ := testOrigin(t, noFaults)
	for _, name := range []string{"video0", "audio0"} {
		r, _ := o.rendition(name)
		count := int64(len(r.track.Fragments))
		var previous uint64
		for sequence := range 3 * count {
			original := r.track.Fragments[sequence%count]
			served := mustGet(t, o, "/"+name+"/"+strconv.FormatInt(sequence, 10)+".m4s")
			if got := strings.Join(boxes(t, served), " "); got != "styp sidx moof mdat" {
				t.Errorf("%s segment %d is %q, want styp sidx moof mdat", name, sequence, got)
			}
			at := mustDecodeTime(t, served)
			if sequence > 0 && at != previous+r.spans[(sequence-1)%count] {
				t.Errorf("%s segment %d starts at %d, want the one before's end, %d",
					name, sequence, at, previous+r.spans[(sequence-1)%count])
			}
			previous = at
			if got, want := sidxEarliest(t, served)-at, sidxEarliest(t, original)-mustDecodeTime(t, original); got != want {
				t.Errorf("%s segment %d: sidx earliest_presentation_time is tfdt+%d, the fixture's is tfdt+%d",
					name, sequence, got, want)
			}
			if !bytes.Equal(served[:24], original[:24]) {
				t.Errorf("%s segment %d: the styp is not the fixture's", name, sequence)
			}
			if samplesOf(t, served) != samplesOf(t, original) {
				t.Errorf("%s segment %d: the samples are not the fixture's", name, sequence)
			}
		}
	}
}

// Criterion 2: PDT is the epoch time of the segment's shifted tfdt, so the PDT
// offset is zero. On video it is exact and every segment starts on the epoch's
// 2 s grid. On audio, whose 96256-tick segments start between nanoseconds, it is
// exact to the PDT text's nanosecond: the offset is a whole number of ticks
// (zero) within that resolution, which is #1244's decision.
func TestPDTIsTheShiftedDecodeTimeOnTheEpoch(t *testing.T) {
	o, _ := testOrigin(t, noFaults)
	for _, name := range []string{"video0", "audio0"} {
		r, _ := o.rendition(name)
		scale := big.NewInt(int64(r.track.Timescale))
		exact := 0
		listed := segmentsOf(decodeMedia(t, mustGet(t, o, "/"+name+"/media.m3u8")))
		for _, segment := range listed {
			at := mustDecodeTime(t, mustGet(t, o, "/"+name+"/"+segment.URI))
			// tfdt·10⁹ − PDT·timescale, in ns·ticks: zero when exact, and under
			// one timescale (one nanosecond) when the PDT text truncates.
			residue := new(big.Int).Mul(new(big.Int).SetUint64(at), big.NewInt(int64(time.Second)))
			residue.Sub(residue, new(big.Int).Mul(big.NewInt(segment.ProgramDateTime.UnixNano()), scale))
			if residue.Sign() < 0 || residue.Cmp(scale) >= 0 {
				t.Errorf("%s %s: PDT %s is %s ns·ticks off its tfdt %d, more than the text's nanosecond",
					name, segment.URI, segment.ProgramDateTime.Format(time.RFC3339Nano), residue, at)
			}
			if residue.Sign() == 0 {
				exact++
			}
			if !r.audio {
				if residue.Sign() != 0 {
					t.Errorf("%s %s: the video PDT is not exactly its tfdt", name, segment.URI)
				}
				if grid := r.spans[0]; at%grid != 0 {
					t.Errorf("%s %s: tfdt %d is not on the epoch's %d-tick grid", name, segment.URI, at, grid)
				}
			}
		}
		t.Logf("%s: %d of %d PDTs are exact", name, exact, len(listed))
	}
}

// pdtLines removes every EXT-X-PROGRAM-DATE-TIME line, for comparing what a
// PDT fault leaves alone.
func pdtLines(body []byte) string {
	var kept []string
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// sameMaster: no fault touches the master.
func sameMaster(t *testing.T, clean, faulty *origin) {
	t.Helper()
	if !bytes.Equal(mustGet(t, clean, "/master.m3u8"), mustGet(t, faulty, "/master.m3u8")) {
		t.Error("the fault changed the master")
	}
}

// edgeOf is a rendition's live edge on a clean origin.
func edgeOf(t *testing.T, o *origin, name string) int64 {
	t.Helper()
	r, _ := o.rendition(name)
	return o.edge(r, o.now())
}

// -fault-404: the named segment answers 404 on every rendition, is still
// listed, and nothing else changes.
func TestTheFault404AnswersOneSegmentNotFound(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	missing := edgeOf(t, clean, "video0") - 2
	f := noFaults
	f.missing = missing
	faulty, _ := testOrigin(t, f)
	sameMaster(t, clean, faulty)
	for _, r := range clean.renditions {
		path := "/" + r.name + "/media.m3u8"
		if !bytes.Equal(mustGet(t, clean, path), mustGet(t, faulty, path)) {
			t.Errorf("%s: -fault-404 changed the playlist", r.name)
		}
		for sequence := missing - 1; sequence <= missing+1; sequence++ {
			segment := "/" + r.name + "/" + strconv.FormatInt(sequence, 10) + ".m4s"
			code, body := get(t, faulty, segment)
			switch {
			case sequence == missing && code != http.StatusNotFound:
				t.Errorf("%s: segment %d answered %d, want 404", r.name, sequence, code)
			case sequence != missing && (code != http.StatusOK || !bytes.Equal(body, mustGet(t, clean, segment))):
				t.Errorf("%s: segment %d answered %d or other bytes", r.name, sequence, code)
			}
		}
	}
}

// pdtShifts is how far each listed segment's PDT moved between the clean and
// the faulted playlist, by media sequence, after checking nothing but PDT lines
// differ.
func pdtShifts(t *testing.T, clean, faulty *origin, name string) map[int64]time.Duration {
	t.Helper()
	path := "/" + name + "/media.m3u8"
	was, is := mustGet(t, clean, path), mustGet(t, faulty, path)
	if pdtLines(was) != pdtLines(is) {
		t.Fatalf("%s: the fault changed more than PDT lines:\n%s\n---\n%s", name, was, is)
	}
	shifts := map[int64]time.Duration{}
	before, after := segmentsOf(decodeMedia(t, was)), segmentsOf(decodeMedia(t, is))
	for i := range before {
		shifts[sequenceOf(t, before[i])] = after[i].ProgramDateTime.Sub(before[i].ProgramDateTime)
	}
	return shifts
}

// -fault-pdt-step: from the named segment on, PDT is K segment durations later
// or earlier, on every rendition; before it, and everything but PDT, unchanged.
func TestTheFaultPDTStepMovesPDTByWholeSegmentsFromItsSequence(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	for _, row := range []struct{ k, until int }{{2, 0}, {-1, 0}, {-2, 2}} {
		k := row.k
		f := noFaults
		f.stepBy, f.stepAt = k, edgeOf(t, clean, "video0")-4
		if row.until > 0 {
			// -fault-pdt-step-until: the step undone two segments on.
			f.stepUntil = f.stepAt + int64(row.until)
		}
		faulty, _ := testOrigin(t, f)
		sameMaster(t, clean, faulty)
		for _, r := range clean.renditions {
			for sequence, shift := range pdtShifts(t, clean, faulty, r.name) {
				want := time.Duration(0)
				if sequence >= f.stepAt && (f.stepUntil < 0 || sequence < f.stepUntil) {
					want = time.Duration(k) * 2 * time.Second
				}
				if shift != want {
					t.Errorf("step %d: %s segment %d's PDT moved %v, want %v", k, r.name, sequence, shift, want)
				}
			}
		}
	}
}

// -fault-pdt-off-grid: the named segment's PDT is late, on every rendition, and
// no other PDT moves. By default by half a segment, whole ticks off the grid
// (the door's off-grid refusal); with -fault-pdt-off-grid-by 5µs by a fraction
// of a tick on both tracks (#1244's skip, past the PDT text's nanosecond).
func TestTheFaultPDTOffGridMovesOneSegmentsPDTOffTheGrid(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	for _, by := range []time.Duration{0, 5 * time.Microsecond} {
		f := noFaults
		f.offGrid, f.offGridBy = edgeOf(t, clean, "video0")-3, by
		faulty, _ := testOrigin(t, f)
		sameMaster(t, clean, faulty)
		late := by
		if by == 0 {
			late = time.Second // half the fixture's 2 s segment
		}
		for _, r := range clean.renditions {
			whole := int64(late) * int64(r.track.Timescale)
			if (by == 0) != (whole%int64(time.Second) == 0) {
				t.Errorf("-fault-pdt-off-grid-by %v: %v is %d/10⁹ ticks of %d, want a fraction only when named",
					by, late, whole, r.track.Timescale)
			}
			for sequence, shift := range pdtShifts(t, clean, faulty, r.name) {
				want := time.Duration(0)
				if sequence == f.offGrid {
					want = late
				}
				if shift != want {
					t.Errorf("by %v: %s segment %d's PDT moved %v, want %v", by, r.name, sequence, shift, want)
				}
			}
		}
	}
}

// -fault-no-pdt: a playlist whose live edge has not reached the named sequence
// is the clean one; one that has carries no PDT and is otherwise the clean one.
func TestTheFaultNoPDTDropsEveryPDTOnceTheEdgeReachesItsSequence(t *testing.T) {
	clean, clock := testOrigin(t, noFaults)
	f := noFaults
	f.noPDT = edgeOf(t, clean, "video0") + 1
	faulty, faultyClock := testOrigin(t, f)
	sameMaster(t, clean, faulty)
	path := "/video0/media.m3u8"
	if !bytes.Equal(mustGet(t, clean, path), mustGet(t, faulty, path)) {
		t.Error("a playlist short of -fault-no-pdt's sequence changed")
	}
	*clock = clock.Add(2 * time.Second)
	*faultyClock = *clock
	was, is := mustGet(t, clean, path), mustGet(t, faulty, path)
	if bytes.Contains(is, []byte("#EXT-X-PROGRAM-DATE-TIME")) {
		t.Errorf("a playlist past -fault-no-pdt's sequence carries PDT:\n%s", is)
	}
	if pdtLines(was) != string(is) {
		t.Errorf("-fault-no-pdt changed more than PDT lines:\n%s\n---\n%s", was, is)
	}
}

// -fault-foreign-host: the EXT-X-MAP and every segment URI are absolute on the
// named host, and the playlist is otherwise the clean one.
func TestTheFaultForeignHostNamesItInEverySegmentURI(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.foreignHost = "elsewhere.example"
	faulty, _ := testOrigin(t, f)
	sameMaster(t, clean, faulty)
	for _, r := range clean.renditions {
		path := "/" + r.name + "/media.m3u8"
		was := strings.Split(string(mustGet(t, clean, path)), "\n")
		is := strings.Split(string(mustGet(t, faulty, path)), "\n")
		if len(was) != len(is) {
			t.Fatalf("%s: -fault-foreign-host changed the line count", r.name)
		}
		foreign := 0
		for i := range was {
			if strings.HasSuffix(was[i], ".m4s") {
				foreign++
				was[i] = "http://elsewhere.example/" + r.name + "/" + was[i]
			}
			if was[i] == `#EXT-X-MAP:URI="init.mp4"` {
				foreign++
				was[i] = `#EXT-X-MAP:URI="http://elsewhere.example/` + r.name + `/init.mp4"`
			}
			if was[i] != is[i] {
				t.Errorf("%s line %d is %q, want %q", r.name, i, is[i], was[i])
			}
		}
		if foreign != 11 {
			t.Errorf("%s: %d URIs named the foreign host, want the map and the window's 10", r.name, foreign)
		}
	}
}

// -fault-playlist-bytes: each media playlist is padded with comment lines past
// the named size, and is otherwise the clean one.
func TestTheFaultPlaylistBytesPadsEveryMediaPlaylistPastItsSize(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.playlistBytes = 4096
	faulty, _ := testOrigin(t, f)
	sameMaster(t, clean, faulty)
	for _, r := range clean.renditions {
		path := "/" + r.name + "/media.m3u8"
		was, is := mustGet(t, clean, path), mustGet(t, faulty, path)
		if len(was) > f.playlistBytes {
			t.Fatalf("%s: the clean playlist is already %d bytes", r.name, len(was))
		}
		if len(is) <= f.playlistBytes {
			t.Errorf("%s: the padded playlist is %d bytes, want past %d", r.name, len(is), f.playlistBytes)
		}
		if !bytes.HasPrefix(is, was) ||
			strings.ReplaceAll(string(is[len(was):]), "# padding past -fault-playlist-bytes\n", "") != "" {
			t.Errorf("%s: the padding is not comment lines after the clean playlist", r.name)
		}
		decodeMedia(t, is) // and a parser still reads it
	}
}

// -fault-listing-delay: every media playlist is the one a prompt origin listed
// the delay earlier, while each segment is served from its end, so a segment
// that has ended but is not yet listed is already fetchable (#1342).
func TestTheFaultListingDelayListsEverySegmentThatMuchLater(t *testing.T) {
	const delay = 2400 * time.Millisecond
	f := noFaults
	f.listingDelay = delay
	faulty, now := testOrigin(t, f)
	earlier, clock := testOrigin(t, noFaults)
	*clock = now.Add(-delay)
	sameMaster(t, earlier, faulty)
	for _, r := range faulty.renditions {
		path := "/" + r.name + "/media.m3u8"
		if !bytes.Equal(mustGet(t, earlier, path), mustGet(t, faulty, path)) {
			t.Errorf("%s: the delayed playlist is not the one listed %v earlier", r.name, delay)
		}
		listed := edgeOf(t, earlier, r.name)
		if ended := faulty.edge(r, *now); ended <= listed {
			t.Fatalf("%s: no segment ended in the %v the listing trails by", r.name, delay)
		}
		segment := "/" + r.name + "/" + strconv.FormatInt(listed+1, 10) + ".m4s"
		if code, _ := get(t, faulty, segment); code != http.StatusOK {
			t.Errorf("%s: segment %d, ended but not yet listed, answered %d", r.name, listed+1, code)
		}
	}
}

// -lead-rendition: the named rendition and the audio list what a clean origin
// lists now, and every video sibling what it listed one segment duration
// earlier, so the leader's newest listed segment is one past each sibling's
// (#2510).
func TestTheLeadRenditionListsEachSegmentOneSegmentBeforeItsSiblings(t *testing.T) {
	const lead = "video1"
	f := noFaults
	f.lead = lead
	skewed, now := testOrigin(t, f)
	clean, _ := testOrigin(t, noFaults)
	earlier, clock := testOrigin(t, noFaults)
	*clock = now.Add(-skewed.segment)
	sameMaster(t, clean, skewed)
	for _, r := range skewed.renditions {
		path := "/" + r.name + "/media.m3u8"
		want := earlier
		if r.name == lead || r.audio {
			want = clean
		}
		if !bytes.Equal(mustGet(t, want, path), mustGet(t, skewed, path)) {
			t.Errorf("%s: the playlist is not the one a clean origin listed then", r.name)
		}
		if r.name == lead || r.audio {
			continue
		}
		listed := edgeOf(t, earlier, r.name)
		if code, _ := get(t, skewed, "/"+r.name+"/"+strconv.FormatInt(listed+1, 10)+".m4s"); code != http.StatusOK {
			t.Errorf("%s: segment %d, ended but not yet listed, answered %d", r.name, listed+1, code)
		}
	}
	tracks, err := readFixture("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"video9", "audio0"} {
		f.lead = name
		if _, err := newOrigin(tracks, []uint32{4_000_000}, 10, f); err == nil {
			t.Errorf("-lead-rendition %s, no video rendition, was taken", name)
		}
	}
}

// -master-redirect: the master answers 307 to its path, and every object,
// the master included, is the clean origin's there and only there (#2446).
func TestTheMasterRedirectServesEveryObjectOnlyUnderItsPath(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.redirect = "token"
	o, _ := testOrigin(t, f)
	recorder := httptest.NewRecorder()
	o.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/master.m3u8", nil))
	if recorder.Code != http.StatusTemporaryRedirect || recorder.Header().Get("Location") != "/token/master.m3u8" {
		t.Fatalf("the master answered %d to %q, want 307 to /token/master.m3u8", recorder.Code,
			recorder.Header().Get("Location"))
	}
	for _, path := range []string{"/master.m3u8", "/video0/media.m3u8", "/video0/init.mp4", "/audio1/20.m4s"} {
		if !bytes.Equal(mustGet(t, o, "/token"+path), mustGet(t, clean, path)) {
			t.Errorf("/token%s is not the clean origin's %s", path, path)
		}
		if path == "/master.m3u8" {
			continue
		}
		if code, _ := get(t, o, path); code != http.StatusNotFound {
			t.Errorf("%s, outside the redirect's path, answered %d, want 404", path, code)
		}
	}
}

// -pdt-every N: a segment carries its clean PDT when its media sequence is a
// multiple of N and none otherwise, its URI and EXTINF unchanged (#2446).
func TestPDTEveryStampsOnlyTheMultiplesOfN(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.pdtEvery = 3
	o, _ := testOrigin(t, f)
	for _, r := range o.renditions {
		want := segmentsOf(decodeMedia(t, mustGet(t, clean, "/"+r.name+"/media.m3u8")))
		got := segmentsOf(decodeMedia(t, mustGet(t, o, "/"+r.name+"/media.m3u8")))
		if len(got) != len(want) {
			t.Fatalf("%s lists %d segments, the clean origin %d", r.name, len(got), len(want))
		}
		stamped := 0
		for i, segment := range got {
			sequence := sequenceOf(t, segment)
			pdt := time.Time{}
			if sequence%3 == 0 {
				pdt, stamped = want[i].ProgramDateTime, stamped+1
			}
			if segment.URI != want[i].URI || segment.Duration != want[i].Duration || !segment.ProgramDateTime.Equal(pdt) {
				t.Errorf("%s segment %d is %s %v %v, want %s %v %v", r.name, sequence, segment.URI, segment.Duration,
					segment.ProgramDateTime, want[i].URI, want[i].Duration, pdt)
			}
		}
		if stamped == 0 || stamped == len(got) {
			t.Errorf("%s stamps %d of its %d segments, want some and not all", r.name, stamped, len(got))
		}
	}
}

// -segment-fragments K: segment N is the clean origin's K·N to K·N+K−1, its
// bytes in a row, its EXTINF their sum and its PDT the first's (#2446).
func TestSegmentFragmentsJoinsTheFixturesFragmentsIntoOneSegment(t *testing.T) {
	clean, _ := testOrigin(t, noFaults)
	f := noFaults
	f.perSegment = 2
	o, _ := testOrigin(t, f)
	if want := 2 * clean.segment; o.segment != want {
		t.Errorf("the grid is %v, want two of the fixture's %v", o.segment, clean.segment)
	}
	for _, r := range o.renditions {
		cleanR, _ := clean.rendition(r.name)
		listed := segmentsOf(decodeMedia(t, mustGet(t, o, "/"+r.name+"/media.m3u8")))
		if len(listed) == 0 {
			t.Fatalf("%s lists no segment", r.name)
		}
		for _, segment := range listed[len(listed)-3:] {
			n := sequenceOf(t, segment)
			first, second := strconv.FormatInt(2*n, 10), strconv.FormatInt(2*n+1, 10)
			joined := append(mustGet(t, clean, "/"+r.name+"/"+first+".m4s"),
				mustGet(t, clean, "/"+r.name+"/"+second+".m4s")...)
			if !bytes.Equal(mustGet(t, o, "/"+r.name+"/"+strconv.FormatInt(n, 10)+".m4s"), joined) {
				t.Errorf("%s segment %d is not the clean origin's %s and %s in a row", r.name, n, first, second)
			}
			span := ticks(cleanR.spans[0]+cleanR.spans[1], r.track.Timescale)
			if got := time.Duration(math.Round(segment.Duration * float64(time.Second))); got-span > time.Microsecond ||
				span-got > time.Microsecond {
				t.Errorf("%s segment %d's EXTINF is %v, want the two fragments' %v", r.name, n, got, span)
			}
			if pdt := clean.programDateTime(cleanR, 2*n); !segment.ProgramDateTime.Equal(pdt) {
				t.Errorf("%s segment %d's PDT is %v, want the first fragment's %v", r.name, n, segment.ProgramDateTime, pdt)
			}
		}
	}
}
