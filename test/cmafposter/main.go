// cmafposter is a DASH-IF CMAF-Ingest Interface 1 encoder, for the live lanes.
//
//	cmafposter -url http://127.0.0.1:18082/live/ch1
//	cmafposter -url ... -shape per-fragment -auth "Bearer token"
//	cmafposter -url ... -oversize 3
//	cmafposter -url http://127.0.0.1:18082/live/ch1 -url http://127.0.0.1:18092/live/ch1
//	cmafposter -serve hls -listen 127.0.0.1:18400   # an HLS CMAF origin instead: serve.go
//	cmafposter -source hls -master <url> -track stream0=video0 -url ...   # a bridge from one: bridge.go
//
// It reads the committed fixture gen.go derives from
// internal/channel/testdata/capture.ts, posts each track's CMAF header and then
// its fragments at the rate their own decode times imply, and loops the fixture
// with each track's decode times carried forward — so a lane that runs for a
// minute sees one continuous timeline rather than a stream that restarts every
// four seconds.
//
// # Why it is a binary and not a test helper
//
// Task dev-159's two-node byte-identity lane needs **one** poster feeding **two**
// nodes, so that the bytes both nodes package are the same bytes by
// construction rather than by two captures that agree. A _test.go helper lives
// inside one test binary and cannot be that. It is also what lets the lane run
// the same encoder a person can run by hand against a node they started
// themselves, which is the difference between a lane and a closed loop.
//
// # How it feeds two nodes
//
// -url is repeatable, and each destination gets its own connection per track
// (§6.2 item 8's SHOULD) fed from the same fixture by the same loop counter, so
// the object bytes the two nodes receive are byte-identical by construction: the
// only thing derived per destination is the URL. They are deliberately *not*
// coupled beyond that — a receiver that refuses a fragment closes its own
// connection and that destination reconnects and carries on, while the other
// keeps streaming, which is what an encoder with two outputs does. If the two
// ever do diverge, that is a fact the lane's per-key digest comparison reports
// rather than one this poster hides.
//
// # What it does and does not implement
//
// Both POST shapes the receiver accepts. `-shape chunked` is a long-running
// chunked POST per track carrying the header and every fragment, which is what
// several deployed encoders do and is *not* what the specification describes;
// `-shape per-fragment` is one POST per object, which is §6.2 item 3's
// normative shape ("a single HTTP POST or PUT request message body MUST contain
// one CMAF segment"). It implements none of §5.3's failure behaviours: it does
// not retry, does not resend after a 400 or a 403, and does not handle
// redirects. A lane wants a feeder whose failures are visible, not one that
// papers over the receiver's.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// destinations is a repeatable -url: one publishing point per node.
type destinations []string

func (d *destinations) String() string { return strings.Join(*d, ",") }

func (d *destinations) Set(value string) error {
	if value == "" {
		return errors.New("a publishing point cannot be empty")
	}
	*d = append(*d, value)
	return nil
}

func main() {
	var urls destinations
	flag.Var(&urls, "url", "a publishing point to post to, without a track path; repeatable")
	fixture := flag.String("fixture", "testdata", "the directory holding one subdirectory per track")
	shape := flag.String("shape", "chunked", "chunked (one long-running POST per track) or per-fragment")
	auth := flag.String("auth", "", "an Authorization header value")
	loops := flag.Int("loops", 0, "how many times to post the fixture; 0 is forever")
	oversize := flag.Int("oversize", 0, "post an oversize fragment as the Nth fragment of the first track; 0 is none")
	oversizeBytes := flag.Int("oversize-bytes", 32<<20, "how large the oversize fragment's mdat is")
	pace := flag.Bool("pace", true, "post each fragment at the rate its own decode times imply")
	wallclock := flag.Bool("wallclock", false,
		"count decode times from the Unix epoch, the way an encoder for the inherited anchor must, "+
			"and post each fragment when it ends on the wall clock")
	baseFlag := flag.Int64("base", 0,
		"with -wallclock, count from this many seconds since the epoch instead of now floored to eight seconds; "+
			"a second poster given the first's printed base counts from the same instant (dev-1304)")
	restartTrack := flag.String("restart-track", "",
		"end this track's session once, so it reconnects while the others keep posting")
	restartAfter := flag.Duration("restart-after", 0,
		"how long into the run -restart-track's session ends; zero is never")
	stallTrack := flag.String("stall-track", "",
		"hold this track quiet once, without ending its session, while the others keep posting; "+
			"\"all\" holds every track")
	stallAfter := flag.Duration("stall-after", 0, "how long into the run -stall-track goes quiet")
	stallFor := flag.Duration("stall-for", 0,
		"how long -stall-track stays quiet; the fragments it covers are skipped, as a source that "+
			"missed them would")
	videoTimescale := flag.Uint("video-timescale", 0,
		"rewrite the video track into this mdhd timescale, exactly or not at all; 0 keeps the fixture's")
	perPost := flag.Int("per-post", 1,
		"with -shape per-fragment, how many fragments one POST carries after the header")
	padBytes := flag.Int("pad-bytes", 0,
		"unreferenced bytes appended to every fragment's mdat, to make a fragment that large")
	chunks := flag.Int("chunks", 1,
		"split every fixture fragment into this many CMAF chunks, each posted when its own last sample "+
			"ends: a low-latency encoder's segments, of which only the first chunk opens on a sync sample. "+
			"Not with -oversize, -stall-track or -switch-fixture")
	switchFixture := flag.String("switch-fixture", "",
		"a second fixture: each track it also holds changes to its CMAF header and fragments once, "+
			"mid-session, on the decode time the first had reached")
	switchAfter := flag.Duration("switch-after", 0, "how long into the run -switch-fixture takes over")
	flag.Parse()

	if *serveMode != "" {
		log.Fatalf("cmafposter: %v", serveHLS(*fixture))
	}
	if len(urls) == 0 {
		log.Fatal("cmafposter: -url is required")
	}
	if *source != "" {
		log.Fatalf("cmafposter: %v", runBridge(urls, *auth))
	}
	if *shape != "chunked" && *shape != "per-fragment" {
		log.Fatalf("cmafposter: %q is neither chunked nor per-fragment", *shape)
	}

	tracks, err := readFixture(*fixture)
	if err != nil {
		log.Fatalf("cmafposter: %v", err)
	}
	if *videoTimescale > 0 {
		for i := range tracks {
			if !isVideo(tracks[i].Init) {
				continue
			}
			from := tracks[i].Timescale
			if tracks[i], err = retime(tracks[i], uint32(*videoTimescale)); err != nil {
				log.Fatalf("cmafposter: %v", err)
			}
			log.Printf("cmafposter: track %s retimed from mdhd timescale %d to %d",
				tracks[i].Name, from, tracks[i].Timescale)
		}
	}
	if *chunks > 1 {
		if *oversize > 0 || *stallTrack != "" || *switchFixture != "" {
			log.Fatal("cmafposter: -chunks does not go with -oversize, -stall-track or -switch-fixture")
		}
		for i := range tracks {
			if tracks[i], err = chunk(tracks[i], *chunks); err != nil {
				log.Fatalf("cmafposter: %v", err)
			}
		}
	}
	switchTo := map[string]fixtureTrack{}
	if *switchFixture != "" {
		second, err := readFixture(*switchFixture)
		if err != nil {
			log.Fatalf("cmafposter: %v", err)
		}
		for _, track := range second {
			switchTo[track.Name] = track
		}
	}
	// One base instant for every track and every destination, so the tracks stay
	// in sync with each other and the two nodes receive the same bytes.
	base := int64(0)
	if *wallclock {
		base = chooseBase(*baseFlag, time.Now())
		log.Printf("cmafposter: counting decode times from %d seconds since the epoch", base)
	}

	log.Printf("cmafposter: %d tracks from %s, posting %s to %s",
		len(tracks), *fixture, *shape, strings.Join(urls, " and "))

	var posting sync.WaitGroup
	for _, url := range urls {
		for i := range tracks {
			posting.Add(1)
			go func(url string, track fixtureTrack, first bool) {
				defer posting.Done()
				// One connection per track per destination, which is §6.2
				// item 8's SHOULD, and what makes a track's own failure its
				// own.
				feed := feeder{
					base:          strings.TrimSuffix(url, "/") + "/" + track.Name,
					track:         track,
					shape:         *shape,
					auth:          *auth,
					loops:         *loops,
					pace:          *pace,
					clock:         timing.SystemClock{},
					live:          *wallclock,
					from:          uint64(base) * uint64(track.Timescale),
					oversizeAt:    0,
					oversizeBytes: *oversizeBytes,
					perPost:       *perPost,
					chunks:        *chunks,
					padBytes:      *padBytes,
				}
				if track.Name == *restartTrack && *restartAfter > 0 {
					feed.restartAfter = *restartAfter
				}
				if (track.Name == *stallTrack || *stallTrack == "all") && *stallFor > 0 {
					stallAt := time.Now().Add(*stallAfter)
					feed.stallAt, feed.stallFor = &stallAt, *stallFor
				}
				if to, ok := switchTo[track.Name]; ok {
					feed.swap = &trackSwitch{at: time.Now().Add(*switchAfter), to: to}
				}
				if first {
					feed.oversizeAt = *oversize
				}
				if err := feed.run(); err != nil {
					log.Printf("cmafposter: %s track %s: %v", url, track.Name, err)
				}
			}(url, tracks[i], i == 0)
		}
	}
	posting.Wait()
}

// fixtureTrack is one track's objects, in the order they are posted.
type fixtureTrack struct {
	// Name is the track's directory name, and it is what the receiver routes
	// by: the poster appends it to the publishing point.
	Name string

	// Init is the CMAF header (§6.2 item 2).
	Init []byte

	// Fragments are the media objects, in file-name order.
	Fragments [][]byte

	// Timescale is the header's mdhd timescale, and Duration is the whole
	// fixture's length in it — which is what a loop adds to every decode time.
	Timescale uint32
	Duration  uint64
}

// readFixture reads one subdirectory per track.
func readFixture(dir string) ([]fixtureTrack, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var tracks []fixtureTrack
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		track, err := readTrack(filepath.Join(dir, entry.Name()), entry.Name())
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, track)
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("%s holds no track directories", dir)
	}
	return tracks, nil
}

func readTrack(dir, name string) (fixtureTrack, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fixtureTrack{}, err
	}
	track := fixtureTrack{Name: name}
	var fragments []string
	for _, entry := range entries {
		switch {
		case entry.IsDir():
			continue
		case entry.Name() == "init.cmf":
			if track.Init, err = os.ReadFile(filepath.Join(dir, entry.Name())); err != nil {
				return fixtureTrack{}, err
			}
		case filepath.Ext(entry.Name()) == ".cmf":
			fragments = append(fragments, entry.Name())
		}
	}
	if track.Init == nil {
		return fixtureTrack{}, fmt.Errorf("%s holds no init.cmf", dir)
	}
	sort.Strings(fragments)
	for _, name := range fragments {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fixtureTrack{}, err
		}
		track.Fragments = append(track.Fragments, body)
	}
	if len(track.Fragments) == 0 {
		return fixtureTrack{}, fmt.Errorf("%s holds no fragments", dir)
	}

	if track.Timescale, err = initTimescale(track.Init); err != nil {
		return fixtureTrack{}, fmt.Errorf("%s: %w", dir, err)
	}
	if track.Duration, err = fixtureDuration(track.Fragments); err != nil {
		return fixtureTrack{}, fmt.Errorf("%s: %w", dir, err)
	}
	return track, nil
}

// initTimescale reads the mdhd timescale out of a CMAF header.
func initTimescale(header []byte) (uint32, error) {
	file, err := mp4.DecodeFile(bytes.NewReader(header))
	if err != nil {
		return 0, err
	}
	if file.Moov == nil || len(file.Moov.Traks) != 1 {
		return 0, errors.New("a CMAF header carries no single track")
	}
	trak := file.Moov.Traks[0]
	if trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Mdhd.Timescale == 0 {
		return 0, errors.New("a CMAF header declares no mdhd timescale")
	}
	return trak.Mdia.Mdhd.Timescale, nil
}

// fixtureDuration is the whole fixture's length in the track's own timescale:
// the last fragment's decode time plus its own duration, minus the first
// fragment's.
//
// It is what a loop adds, and it is measured rather than assumed because the
// muxer's segment boundaries are where the encoder put them: a fixture whose
// loop offset were the nominal segment duration times the fragment count would
// drift by whatever the last fragment is short or long by, and the receiver
// would see a timeline that jumps once per loop.
func fixtureDuration(fragments [][]byte) (uint64, error) {
	first, err := decodeTime(fragments[0])
	if err != nil {
		return 0, err
	}
	last, err := decodeTime(fragments[len(fragments)-1])
	if err != nil {
		return 0, err
	}
	span, err := fragmentDuration(fragments[len(fragments)-1])
	if err != nil {
		return 0, err
	}
	return last + span - first, nil
}

func parseFragment(body []byte) (*mp4.Fragment, error) {
	file, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(file.Segments) == 0 || len(file.Segments[0].Fragments) == 0 {
		return nil, errors.New("the object carries no fragment")
	}
	fragment := file.Segments[0].Fragments[0]
	if fragment.Moof == nil || fragment.Moof.Traf == nil || fragment.Moof.Traf.Tfdt == nil {
		return nil, errors.New("the fragment carries no tfdt")
	}
	return fragment, nil
}

func decodeTime(body []byte) (uint64, error) {
	fragment, err := parseFragment(body)
	if err != nil {
		return 0, err
	}
	return fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime(), nil
}

// fragmentDuration is the sum of the fragment's own sample durations.
func fragmentDuration(body []byte) (uint64, error) {
	fragment, err := parseFragment(body)
	if err != nil {
		return 0, err
	}
	traf := fragment.Moof.Traf
	var total uint64
	for _, trun := range traf.Truns {
		for _, sample := range trun.Samples {
			duration := sample.Dur
			if duration == 0 && traf.Tfhd.HasDefaultSampleDuration() {
				duration = traf.Tfhd.DefaultSampleDuration
			}
			total += uint64(duration)
		}
	}
	if total == 0 {
		return 0, errors.New("the fragment's samples carry no durations")
	}
	return total, nil
}

// shiftDecodeTime rewrites a fragment's tfdt by an offset and returns the new
// bytes.
//
// The tfdt and nothing else. The trun's durations are relative and the mdat is
// untouched, so the samples a receiver decodes out of a shifted fragment are
// byte-identical to the ones it decodes out of the original — which is what
// makes looping the fixture a continuation of the encoder's timeline rather
// than a second stream.
func shiftDecodeTime(body []byte, by uint64) ([]byte, error) {
	if by == 0 {
		return body, nil
	}
	fragment, err := parseFragment(body)
	if err != nil {
		return nil, err
	}
	tfdt := fragment.Moof.Traf.Tfdt
	tfdt.SetBaseMediaDecodeTime(tfdt.BaseMediaDecodeTime() + by)

	var out bytes.Buffer
	if err := fragment.Encode(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// oversizeFragment is one fragment whose mdat declares more bytes than any
// receiver's per-fragment budget, for the lane measurement that the door
// refuses it and the channel keeps producing positions.
//
// It is a real moof followed by an mdat header declaring the size and then the
// bytes, so the receiver refuses it on the declared size and not on a
// malformation — which is the bound under test rather than the decoder.
func oversizeFragment(body []byte, size int) ([]byte, error) {
	at := bytes.Index(body, []byte("mdat"))
	if at < 4 {
		return nil, errors.New("the fragment has no mdat")
	}
	out := append([]byte{}, body[:at-4]...)
	out = append(out,
		byte(uint32(size+8)>>24), byte(uint32(size+8)>>16),
		byte(uint32(size+8)>>8), byte(uint32(size+8)),
		'm', 'd', 'a', 't')
	return append(out, bytes.Repeat([]byte{0xa5}, size)...), nil
}

// padMdat appends n bytes to a fragment's mdat, which must be its last box, and
// grows the mdat's size by as much.
//
// The bytes are referenced by no sample: the trun's data offsets count from the
// moof, so every sample a receiver decodes is the one it decoded before, and
// the fragment is n bytes larger on the wire and in the receiver's budget.
func padMdat(body []byte, n int) ([]byte, error) {
	if n == 0 {
		return body, nil
	}
	for at := 0; at+8 <= len(body); {
		size := int(binary.BigEndian.Uint32(body[at:]))
		if size < 8 {
			return nil, fmt.Errorf("a box at byte %d declares %d bytes", at, size)
		}
		if string(body[at+4:at+8]) == "mdat" && at+size == len(body) {
			out := append(append([]byte{}, body...), make([]byte, n)...)
			binary.BigEndian.PutUint32(out[at:], uint32(size+n))
			return out, nil
		}
		at += size
	}
	return nil, errors.New("the fragment does not end in an mdat")
}

// isVideo reports whether a CMAF header's one track is a video track.
func isVideo(header []byte) bool {
	file, err := mp4.DecodeFile(bytes.NewReader(header))
	if err != nil || file.Moov == nil || len(file.Moov.Traks) != 1 {
		return false
	}
	trak := file.Moov.Traks[0]
	return trak.Mdia != nil && trak.Mdia.Hdlr != nil && trak.Mdia.Hdlr.HandlerType == "vide"
}

// retime rewrites one track into another mdhd timescale: the header's mdhd and
// any edit that displaces media, and every fragment's tfdt, default and
// per-sample durations and composition offsets.
//
// Exactly or not at all. A value that is not a whole number of the new ticks is
// refused rather than rounded, because a rounded fixture is a different stream
// and a lane run on it would measure the rounding (dev-551's lane posts the
// fixture's 25 fps video at 12800, ffmpeg's mp4 muxer's timescale for it).
func retime(track fixtureTrack, to uint32) (fixtureTrack, error) {
	from := uint64(track.Timescale)
	scale := func(value uint64) (uint64, error) {
		if value*uint64(to)%from != 0 {
			return 0, fmt.Errorf("track %s: %d ticks of %d is not a whole number of ticks of %d",
				track.Name, value, from, to)
		}
		return value * uint64(to) / from, nil
	}

	file, err := mp4.DecodeFile(bytes.NewReader(track.Init))
	if err != nil {
		return track, err
	}
	trak := file.Moov.Traks[0]
	trak.Mdia.Mdhd.Timescale = to
	if trak.Edts != nil {
		for _, elst := range trak.Edts.Elst {
			for i := range elst.Entries {
				if elst.Entries[i].MediaTime > 0 {
					scaled, err := scale(uint64(elst.Entries[i].MediaTime))
					if err != nil {
						return track, err
					}
					elst.Entries[i].MediaTime = int64(scaled)
				}
			}
		}
	}
	var header bytes.Buffer
	if err := file.Init.Encode(&header); err != nil {
		return track, err
	}

	fragments := make([][]byte, 0, len(track.Fragments))
	for _, body := range track.Fragments {
		fragment, err := parseFragment(body)
		if err != nil {
			return track, err
		}
		traf := fragment.Moof.Traf
		tfdt, err := scale(traf.Tfdt.BaseMediaDecodeTime())
		if err != nil {
			return track, err
		}
		traf.Tfdt.SetBaseMediaDecodeTime(tfdt)
		if traf.Tfhd.HasDefaultSampleDuration() {
			duration, err := scale(uint64(traf.Tfhd.DefaultSampleDuration))
			if err != nil {
				return track, err
			}
			traf.Tfhd.DefaultSampleDuration = uint32(duration)
		}
		for _, trun := range traf.Truns {
			for i := range trun.Samples {
				duration, err := scale(uint64(trun.Samples[i].Dur))
				if err != nil {
					return track, err
				}
				trun.Samples[i].Dur = uint32(duration)
				offset := trun.Samples[i].CompositionTimeOffset
				magnitude, err := scale(uint64(max(offset, -offset)))
				if err != nil {
					return track, err
				}
				if offset < 0 {
					trun.Samples[i].CompositionTimeOffset = -int32(magnitude)
				} else {
					trun.Samples[i].CompositionTimeOffset = int32(magnitude)
				}
			}
		}
		var out bytes.Buffer
		if err := fragment.Encode(&out); err != nil {
			return track, err
		}
		fragments = append(fragments, out.Bytes())
	}

	duration, err := scale(track.Duration)
	if err != nil {
		return track, err
	}
	track.Init, track.Fragments, track.Timescale, track.Duration = header.Bytes(), fragments, to, duration
	return track, nil
}

// chunk splits each of a track's fragments into n, in decode order and as
// evenly as the sample count goes. The samples keep their bytes, times and
// flags, so only the first chunk of a video fragment opens on its sync sample.
func chunk(track fixtureTrack, n int) (fixtureTrack, error) {
	header, err := mp4.DecodeFile(bytes.NewReader(track.Init))
	if err != nil {
		return track, err
	}
	if header.Moov == nil || header.Moov.Mvex == nil {
		return track, fmt.Errorf("track %s: the CMAF header carries no mvex", track.Name)
	}
	var chunks [][]byte
	for _, body := range track.Fragments {
		fragment, err := parseFragment(body)
		if err != nil {
			return track, err
		}
		samples, err := fragment.GetFullSamples(header.Moov.Mvex.Trex)
		if err != nil {
			return track, err
		}
		if len(samples) < n {
			return track, fmt.Errorf("track %s: a fragment of %d samples does not make %d chunks",
				track.Name, len(samples), n)
		}
		for i := range n {
			part, err := mp4.CreateFragment(uint32(len(chunks)+1), fragment.Moof.Traf.Tfhd.TrackID)
			if err != nil {
				return track, err
			}
			for _, sample := range samples[i*len(samples)/n : (i+1)*len(samples)/n] {
				part.AddFullSample(sample)
			}
			var out bytes.Buffer
			if err := part.Encode(&out); err != nil {
				return track, err
			}
			chunks = append(chunks, out.Bytes())
		}
	}
	track.Fragments = chunks
	return track, nil
}

// feeder posts one track.
// wallclockBase is the instant the wall-clock mode counts from: now, floored to
// a multiple of wallclockAlign seconds.
//
// **Why it has to be aligned at all.** On the inherited anchor a fragment's grid
// position is its own tfdt over d, and the door refuses a *video* boundary that
// is not a whole multiple of d (ingest.RefusedOffGrid) — rightly, since no
// anchor can place one. An unaligned base would shift every boundary off the
// grid by the same residue and the video track would be refused fragment by
// fragment.
//
// Eight seconds, which is a multiple of the fixture's own four-second loop and
// of any 1, 2, 4 or 8 second grid. A channel with a six-second grid would need a
// different alignment; this is a lane feeder and not an encoder, and the
// scenarios it feeds are all on 2 s.
//
// **The floor puts the base up to eight seconds in the past, so the base is not
// where posting starts** (see feeder.live). Posting fragment 0 at once made the
// timeline trail the grid by however far into its bucket the poster started,
// and past the packager's deadline backstop (d·(N+3)) that meant every audio
// position was completed short before its media arrived — and a byte-identity
// difference between two nodes whenever an arrival fell between their deadline
// checks (dev-328).
func wallclockBase() int64 { return alignedBase(time.Now()) }

func alignedBase(now time.Time) int64 {
	const wallclockAlign = 8
	return now.Unix() / wallclockAlign * wallclockAlign
}

// chooseBase is the -base flag when it is given, else now's aligned base. Two
// posters started either side of a bucket boundary derive bases one bucket
// apart; handing the second the first's makes them equal by construction (dev-1304).
func chooseBase(flagged int64, now time.Time) int64 {
	if flagged != 0 {
		return flagged
	}
	return alignedBase(now)
}

type feeder struct {
	base          string
	track         fixtureTrack
	shape         string
	auth          string
	loops         int
	pace          bool
	oversizeAt    int
	oversizeBytes int

	// swap is -switch-fixture's change of header, shared by every session of
	// the track so a reconnect after it posts the second header, not the first.
	swap *trackSwitch

	// perPost is how many fragments one per-fragment POST carries after the
	// header, and padBytes how many unreferenced bytes each fragment's mdat is
	// padded by. Together they are §6.2 item 3's POST of a whole segment sent
	// as several CMAF chunks, at a size a contribution bitrate reaches (dev-553).
	perPost  int
	padBytes int

	// chunks is how many of the track's fragments make one segment (-chunks),
	// one or zero for the fixture's own. A session starts on a segment.
	chunks int

	// from is added to every decode time this track posts, in the track's own
	// timescale: zero for the fixture's own timeline, and the wall clock for an
	// encoder feeding the inherited anchor (see wallclockBase).
	from uint64

	// live is -wallclock's posting schedule: the feeder behaves as an encoder
	// capturing the fixture in real time. It starts at the fragment being
	// captured now (liveFrom) and posts each fragment at the instant its last
	// sample ends on the wall clock (endOf), so its timeline trails the grid by
	// one fragment and no more — and by the same amount at the thirtieth minute
	// as at the first, because the schedule is absolute rather than a sleep per
	// fragment whose overshoot accumulates (dev-328).
	live bool

	// restartAfter ends this track's session once, that long into the run, so
	// that run reconnects it while every other track keeps posting on the
	// connection it already has.
	//
	// It is the one seam a lane cannot otherwise produce on purpose. A flap or
	// a kill takes the whole encoder, and which of its tracks the door
	// readmits first is decided by an attempt table — so the case where *one*
	// track's timeline moves and the channel's does not (dev-233) could only be
	// waited for, never scripted. What it imitates is exactly what a receiver
	// closing one POST does to a real encoder: §6.2 item 5 has the source
	// establish a new connection, and this poster carries on from the fragment
	// after the one that failed, which steps that track's decode times forward
	// by a fragment while every other track's carry on unbroken.
	restartAfter time.Duration

	// restartAt is the instant each walks to before ending the session, set by
	// run from restartAfter. Zero is a session that runs to its own end.
	restartAt time.Time

	// stallAt is the instant this track goes quiet for stallFor, once, without
	// ending its session: a chunked POST that stops sending bytes, or a
	// per-fragment source that stops opening requests, which is one late
	// rendition on a pulled ladder (dev-1271). A pointer, because each is handed
	// a copy and the stall happens once across reconnects; nil or zero is no
	// stall.
	stallAt  *time.Time
	stallFor time.Duration

	// clock is what the pace waits on, both the default one and -wallclock's:
	// the real clock in production, and a test scripts it so the schedule is asserted
	// on the instants the feeder chose, not on how fast the machine ran (dev-1433).
	clock timing.Scheduler
}

// waitUntil blocks until the feeder's clock reaches at. The wait is a one-shot
// ticker on that clock, the shape internal/hub/reconcile.go uses for a timer.
func (f feeder) waitUntil(at time.Time) {
	clock := f.clock
	wait := at.Sub(clock.Now())
	if wait <= 0 {
		return
	}
	ticker := clock.NewTicker(wait)
	defer ticker.Stop()
	<-ticker.Ticks()
}

// endOf is the wall-clock instant fragment index ends on this track's own
// timeline: when an encoder capturing it live would have its last sample, and
// so the earliest it could post it.
func (f feeder) endOf(index int) (time.Time, error) {
	count := len(f.track.Fragments)
	original := f.track.Fragments[index%count]
	at, err := decodeTime(original)
	if err != nil {
		return time.Time{}, err
	}
	span, err := fragmentDuration(original)
	if err != nil {
		return time.Time{}, err
	}
	ticks := f.from + uint64(index/count)*f.track.Duration + at + span
	scale := uint64(f.track.Timescale)
	return time.Unix(int64(ticks/scale), int64(ticks%scale*uint64(time.Second)/scale)), nil
}

// segmentFrom is the first fragment at or after index that opens a segment: where
// an encoder that sends segments as chunks can start, or start again.
func (f feeder) segmentFrom(index int) int {
	if f.chunks <= 1 {
		return index
	}
	return (index + f.chunks - 1) / f.chunks * f.chunks
}

// liveFrom is the fragment being captured at now: the first whose end has not
// passed, and that opens a segment. The ones before it are the past of an encoder that was already
// running, and posting them would put the timeline behind the grid by however
// far into its eight-second bucket wallclockBase floored now. After a
// -switch-fixture has taken effect it counts on the switched track.
func (f feeder) liveFrom(now time.Time) (int, error) {
	if f.swap != nil && f.swap.done {
		f.track, f.from = f.swap.to, f.swap.from
	}
	for index := 0; ; index++ {
		end, err := f.endOf(index)
		if err != nil {
			return 0, err
		}
		if !end.Before(now) {
			return f.segmentFrom(index), nil
		}
	}
}

// trackSwitch is one track's -switch-fixture: at its instant the track's CMAF
// header and fragments become to's, carried on from the decode time the old
// fragments had reached, which is an encoder changing its output mid-stream
// without a break in its timeline (dev-1648). from is the offset to's decode times
// take, once done.
type trackSwitch struct {
	at   time.Time
	to   fixtureTrack
	done bool
	from uint64
}

// continuing is the offset that puts to's first fragment where the old track's
// fragment index would have started. The timescales must agree: the door
// refuses a second header that changes it (RefusedTimescaleChanged).
func (s *trackSwitch) continuing(f feeder, index int) (uint64, error) {
	if s.to.Timescale != f.track.Timescale {
		return 0, fmt.Errorf("track %s counts in %d and its switch fixture in %d",
			f.track.Name, f.track.Timescale, s.to.Timescale)
	}
	count := len(f.track.Fragments)
	at, err := decodeTime(f.track.Fragments[index%count])
	if err != nil {
		return 0, err
	}
	first, err := decodeTime(s.to.Fragments[0])
	if err != nil {
		return 0, err
	}
	reached := f.from + uint64(index/count)*f.track.Duration + at
	if reached < first {
		return 0, fmt.Errorf("track %s reached %d and its switch fixture starts at %d",
			f.track.Name, reached, first)
	}
	return reached - first, nil
}

// errRestartScripted ends a session because -restart-after said to.
var errRestartScripted = errors.New("the scripted restart instant passed")

// maxFeederAttempts bounds the reconnects one track will make.
//
// Twenty, which is enough for a lane that refuses one fragment on purpose and
// few enough that a poster aimed at the wrong URL stops rather than hammering
// it. §5.3 item 8 has a real source retry "N times" with N configurable and
// then stop and log; this is that, with N fixed because a lane is not a
// deployment.
const maxFeederAttempts = 20

// retryDelay is how long a track waits before reconnecting. §5.3 item 1 puts a
// source's connection timeout "on the order of a segment duration (e.g. 1-6
// seconds)", and a reconnect that is faster than that is a reconnect loop.
const retryDelay = time.Second

// run feeds one track, reconnecting as §6.2 item 5 requires.
//
// **The reconnect is not politeness, it is what makes the oversize measurement
// mean anything.** A receiver that refuses a fragment closes the connection, so
// a poster that gave up there would stop feeding that track — and a lane
// asserting "the channel keeps producing" would then be measuring the *filler*
// rather than the encoder, and would depend on the refusal landing after the
// channel had gone live. An encoder carries on: §6.2 item 5 says it "MUST
// establish a new connection" on termination and MAY resend the segment the
// error occurred in, and §6.2 item 6 says it retransmits the CMAF header.
//
// The fragment that failed is skipped rather than resent, which is the one place
// this differs from what a real encoder may do, and it is deliberate: the lane
// refuses that fragment on purpose, so resending it would refuse it again for
// ever.
func (f feeder) run() error {
	from := 0
	if f.live {
		var err error
		if from, err = f.liveFrom(f.clock.Now()); err != nil {
			return err
		}
	}
	began := f.clock.Now()
	restarted := false
	for attempt := range maxFeederAttempts {
		if f.restartAfter > 0 && !restarted {
			f.restartAt = began.Add(f.restartAfter)
		}
		next, err := f.session(from)
		if f.restartAfter > 0 && !restarted && err != nil {
			// The scripted end of the session, not a failure of the run: log
			// it as what it is and reconnect exactly as a real source does.
			restarted = true
			f.restartAt = time.Time{}
			log.Printf("cmafposter: track %s: ending its session %s in, on purpose, at fragment %d",
				f.track.Name, f.restartAfter, next)
			from = f.segmentFrom(next + 1)
			continue
		}
		if err == nil {
			return nil
		}
		log.Printf("cmafposter: track %s: attempt %d ended at fragment %d: %v",
			f.track.Name, attempt+1, next, err)
		from = f.segmentFrom(next + 1)
		time.Sleep(retryDelay)
	}
	return fmt.Errorf("track %s gave up after %d attempts", f.track.Name, maxFeederAttempts)
}

// session is one connection's worth of posting, from a fragment index.
func (f feeder) session(from int) (int, error) {
	if f.shape == "per-fragment" {
		return f.perFragment(from)
	}
	return f.chunked(from)
}

// chunked is the long-running shape: one POST per track, carrying the header
// and then every fragment, with no Content-Length.
//
// The body is a pipe so the request is sent as it is written, which is what
// makes this a live feed rather than a buffer the receiver gets all at once.
func (f feeder) chunked(from int) (int, error) {
	reader, writer := io.Pipe()
	request, err := http.NewRequest(http.MethodPost, f.base, reader)
	if err != nil {
		return from, err
	}
	// No Content-Length: the length is unknown at the start of transmission,
	// which is §6.2 item 4's own condition for chunked transfer encoding.
	request.ContentLength = -1
	if f.auth != "" {
		request.Header.Set("Authorization", f.auth)
	}

	done := make(chan error, 1)
	go func() {
		// A receiver that answers before the body ends (a 408 on a stalled
		// POST) releases the writer rather than leaving it blocked on a pipe
		// nobody reads.
		defer func() { _ = reader.Close() }()
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = response.Body.Close() }()
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode >= 400 {
			done <- fmt.Errorf("the receiver answered %s", response.Status)
			return
		}
		done <- nil
	}()

	reached, err := f.each(from, func(body []byte) error {
		_, err := writer.Write(body)
		return err
	})
	_ = writer.Close()
	if postErr := <-done; postErr != nil && err == nil {
		err = postErr
	}
	return reached, err
}

// perFragment is §6.2 item 3's shape: one request per object, on a persistent
// connection (§5.2 item 19).
//
// With perPost above one, the fragments after the header are gathered that many
// to a POST, which is one request per segment of several chunks.
func (f feeder) perFragment(from int) (int, error) {
	var (
		header  = true
		said    bool
		pending []byte
		held    int
	)
	return f.each(from, func(body []byte) error {
		segment := !header && f.perPost > 1
		if segment {
			pending, held = append(pending, body...), held+1
			if held < f.perPost {
				return nil
			}
			body, pending, held = pending, nil, 0
		}
		header = false
		request, err := http.NewRequest(http.MethodPost, f.base, bytes.NewReader(body))
		if err != nil {
			return err
		}
		if f.auth != "" {
			request.Header.Set("Authorization", f.auth)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return err
		}
		defer func() { _ = response.Body.Close() }()
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode >= 400 {
			return fmt.Errorf("the receiver answered %s for %d bytes", response.Status, len(body))
		}
		if segment && !said {
			// Once, for the lane: the first segment POST, and what it got.
			said = true
			log.Printf("cmafposter: track %s: a POST of %d fragments and %d bytes was answered %s",
				f.track.Name, f.perPost, len(body), response.Status)
		}
		return nil
	})
}

// each walks the fixture: the header first (§6.2 item 2), then the fragments,
// looping with each track's decode times carried forward and pacing at the rate
// the fragments' own durations imply.
// each walks the fixture from a fragment index: the header first (§6.2 item 2
// and item 6's retransmission), then the fragments, looping with the track's
// decode times carried forward and pacing at the rate the fragments' own
// durations imply.
//
// It returns the index it reached, so a reconnect continues rather than
// restarting the timeline — which is the whole point of a reconnect on this
// protocol.
func (f feeder) each(from int, post func([]byte) error) (int, error) {
	if f.swap != nil && f.swap.done {
		f.track, f.from = f.swap.to, f.swap.from
	}
	if err := post(f.track.Init); err != nil {
		return from, fmt.Errorf("posting the CMAF header: %w", err)
	}

	count := len(f.track.Fragments)
	// The default pace is a schedule, not a sleep per fragment: each fragment's
	// wait runs to a deadline its own duration moves forward, so a post's cost
	// and a sleep's overshoot are absorbed rather than added to every fragment
	// after it. A sleep per fragment fell behind the fixture's own clock at a
	// different rate per track, and open_origin_av_drift_seconds ramped past A17's
	// threshold on a healthy channel (dev-1035).
	deadline := f.clock.Now()
	for index := from; f.loops == 0 || index < f.loops*count; index++ {
		if f.stallAt != nil && !f.stallAt.IsZero() && !f.clock.Now().Before(*f.stallAt) {
			*f.stallAt = time.Time{}
			log.Printf("cmafposter: track %s: going quiet for %s at fragment %d, on purpose",
				f.track.Name, f.stallFor, index+1)
			f.waitUntil(f.clock.Now().Add(f.stallFor))
			// The fragments the silence covered are skipped, so the track
			// comes back on its own timeline where the wall clock now is.
			for quiet := time.Duration(0); quiet < f.stallFor; index++ {
				span, err := fragmentDuration(f.track.Fragments[index%count])
				if err != nil {
					return index, err
				}
				quiet += time.Duration(span) * time.Second / time.Duration(f.track.Timescale)
			}
			deadline = f.clock.Now()
			index--
			continue
		}
		if f.swap != nil && !f.swap.done && !time.Now().Before(f.swap.at) {
			offset, err := f.swap.continuing(f, index)
			if err != nil {
				return index, err
			}
			log.Printf("cmafposter: track %s: switching to a second CMAF header at fragment %d, on purpose",
				f.track.Name, index+1)
			f.swap.done, f.swap.from = true, offset
			f.track, f.from = f.swap.to, offset
			if err := post(f.track.Init); err != nil {
				return index, fmt.Errorf("posting the second CMAF header: %w", err)
			}
			count, index = len(f.track.Fragments), -1
			continue
		}
		original := f.track.Fragments[index%count]
		body, err := shiftDecodeTime(original, f.from+uint64(index/count)*f.track.Duration)
		if err != nil {
			return index, err
		}
		if body, err = padMdat(body, f.padBytes); err != nil {
			return index, err
		}
		if f.oversizeAt > 0 && index+1 == f.oversizeAt {
			big, err := oversizeFragment(body, f.oversizeBytes)
			if err != nil {
				return index, err
			}
			log.Printf("cmafposter: track %s: posting an oversize fragment of %d bytes as number %d",
				f.track.Name, len(big), index+1)
			if err := post(big); err != nil {
				// Expected: the receiver refuses it and closes the connection.
				// run reconnects and carries on from the next fragment, which
				// is what §6.2 item 5 asks of a source and what makes "the
				// channel keeps producing" a statement about the encoder.
				return index, fmt.Errorf("the oversize fragment was refused: %w", err)
			}
			continue
		}
		if f.live && f.pace {
			end, err := f.endOf(index)
			if err != nil {
				return index, err
			}
			f.waitUntil(end)
		}
		if !f.restartAt.IsZero() && !f.clock.Now().Before(f.restartAt) {
			return index, errRestartScripted
		}
		if err := post(body); err != nil {
			return index, fmt.Errorf("posting fragment %d: %w", index+1, err)
		}
		if f.pace && !f.live {
			span, err := fragmentDuration(original)
			if err != nil {
				return index, err
			}
			deadline = deadline.Add(time.Duration(span) * time.Second / time.Duration(f.track.Timescale))
			f.waitUntil(deadline)
		}
	}
	return count * f.loops, nil
}
