// -serve hls: the poster's second mode, a live HLS CMAF origin the lanes control.
//
//	cmafposter -serve hls -listen 127.0.0.1:18400
//	cmafposter -serve hls -bandwidths 5000000,2500000,800000 -fault-404 30
//
// Neither the HLS bridge nor the native hls-pull input can be tested against
// SVT: a lane needs an origin whose every byte and every fault it decides. This
// one is shaped like SVT's (the hls-cmaf-bridge PRD's Problem Statement): a
// master, one media playlist per rendition, several video renditions labelled
// by BANDWIDTH and two audio renditions in one AUDIO group, an EXT-X-MAP per
// track, one `styp sidx moof mdat` segment per position, and
// EXT-X-PROGRAM-DATE-TIME on every segment.
//
// It is the poster's own fixture and its own loop: segment N of a track is the
// fixture's fragment N mod count, its decode times carried forward by whole
// loops from a base on the epoch. The video renditions are the one video track
// labelled differently, and the audio renditions the one audio track, because
// selection reads only the labels and the packager does not care that the
// content is the same.
//
// # The timeline
//
// Media sequence 0 starts at the base, an instant on the 8 s grid
// wallclockBase uses, far enough in the past that the window is full from the
// first request. A segment is listed once its last sample has ended on the wall
// clock, so each media playlist slides by one entry per segment of its own track.
//
// PDT is the epoch time of the segment's shifted tfdt, so the offset a puller
// computes (PDT minus tfdt over the timescale) is zero. On the video track it is
// exact: every segment is 2 s and the base is on the grid. On the audio track it
// is exact to the PDT text's nanosecond and no closer, since the fixture's AAC
// segments are 96256 ticks at 48 kHz (internal/ingest/cmafingest.go's off-grid
// note) and RFC 3339 carries no fraction of a nanosecond.
//
// # Faults
//
// One flag per fault, each named at a media sequence where it has one, and each
// touching every rendition alike:
//
//   - -fault-404 N: segment N answers 404 and is still listed;
//   - -fault-pdt-step K with -fault-pdt-step-at N: from segment N on, PDT is
//     K segment durations later (K negative: earlier), and with
//     -fault-pdt-step-until M only until segment M, where it steps back by K;
//   - -fault-pdt-off-grid N: segment N's PDT is late by -fault-pdt-off-grid-by,
//     half a segment duration unless named: whole ticks off the grid, which the
//     door refuses; a few µs is a fraction of a tick, which the bridge skips;
//   - -fault-no-pdt N: a playlist whose live edge has reached N carries no PDT;
//   - -fault-foreign-host H: the EXT-X-MAP and segment URIs are absolute on
//     host H, which may carry a port to name a host that still serves;
//   - -fault-playlist-bytes B: each media playlist is padded with comment lines
//     past B bytes;
//   - -fault-listing-delay D: each segment is listed D after its last sample
//     ends, as SVT lists one up to 6.6 s after (#1342), and served from its end.
//
// The segment duration a step or an off-grid PDT counts in is the video
// track's own first fragment, which is the grid a channel fed from this origin
// runs on.
//
// # Shapes
//
// Four flags serve a lawful shape a real origin has and the default does not
// (#2446, #2510):
//
//   - -master-redirect P: the master answers 307 to /P/master.m3u8, and every
//     object is served under /P/ only, so a puller that resolves the master's
//     relative rendition URIs against the URL it asked for is answered 404;
//   - -pdt-every N: only a segment whose media sequence is a multiple of N
//     carries EXT-X-PROGRAM-DATE-TIME, as TV5Monde, NPO and S4C stamp (#2360);
//   - -segment-fragments K: each segment is K of the fixture's fragments in a
//     row, its EXTINF their sum; K divides the fixture's fragment count;
//   - -lead-rendition R: video rendition R lists each segment one segment
//     duration before its video siblings, which list it that much later, as a
//     live origin lists one rendition's next segment before the others'
//     (#2501). One segment is the skew at which a puller joining at the newest
//     listed joins R one segment ahead at any instant, not only near a
//     boundary. The audio renditions are listed as without it: with audio
//     skewed too, a PDT-anchored node dropped an a0 and an a1 segment as
//     completed after their position's deadline (lateMs=9) and the channel
//     never went LIVE (#2510; observed once, cause not read).
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
	"github.com/Eyevinn/mp4ff/mp4"
)

var (
	serveMode  = flag.String("serve", "", "hls serves the fixture as a live HLS CMAF origin instead of posting it")
	listen     = flag.String("listen", "127.0.0.1:0", "with -serve, the address to serve on")
	bandwidths = flag.String("bandwidths", "4000000,2000000,1000000",
		"with -serve, the BANDWIDTH of each video rendition, one rendition per value")
	window = flag.Int("window", 10, "with -serve, how many segments a media playlist lists")

	fault404    = flag.Int64("fault-404", -1, "with -serve, the media sequence whose segment answers 404; -1 is none")
	faultStep   = flag.Int("fault-pdt-step", 0, "with -serve, segments PDT steps by at -fault-pdt-step-at, either way")
	faultStepAt = flag.Int64("fault-pdt-step-at", -1, "with -serve, the media sequence PDT steps at; -1 is none")
	faultStepTo = flag.Int64("fault-pdt-step-until", -1,
		"with -serve, the media sequence PDT steps back at, undoing -fault-pdt-step; -1 is never")
	faultOffGrid = flag.Int64("fault-pdt-off-grid", -1, "with -serve, the media sequence whose PDT is off the grid")
	faultOffBy   = flag.Duration("fault-pdt-off-grid-by", 0,
		"with -serve, how late -fault-pdt-off-grid's PDT is; 0 is half a segment duration")
	faultNoPDT    = flag.Int64("fault-no-pdt", -1, "with -serve, the live edge from which playlists carry no PDT")
	faultForeign  = flag.String("fault-foreign-host", "", "with -serve, a host every map and segment URI names")
	faultPlaylist = flag.Int("fault-playlist-bytes", 0, "with -serve, the size each media playlist is padded past")
	faultListing  = flag.Duration("fault-listing-delay", 0, "with -serve, how long after its end a segment is listed")

	masterRedirect = flag.String("master-redirect", "",
		"with -serve, the path the master answers 307 to, under which every object is served; empty is none")
	pdtEvery   = flag.Int64("pdt-every", 1, "with -serve, carry PDT only on a media sequence that is a multiple of this")
	perSegment = flag.Int("segment-fragments", 1, "with -serve, how many of the fixture's fragments one segment is")
	leadName   = flag.String("lead-rendition", "",
		"with -serve, the video rendition listed one segment before its video siblings, which list it that much later; "+
			"empty is none")
)

// faults are the -fault-* flags. A sequence of -1 is a fault that is off.
type faults struct {
	missing       int64
	stepBy        int
	stepAt        int64
	stepUntil     int64
	offGrid       int64
	offGridBy     time.Duration // 0 is half a segment duration
	noPDT         int64
	foreignHost   string
	playlistBytes int
	listingDelay  time.Duration

	// The shapes (# Shapes); zero is the default shape.
	redirect   string // -master-redirect, without slashes
	pdtEvery   int64  // -pdt-every; 0 or 1 stamps every segment
	perSegment int    // -segment-fragments; 0 or 1 is one fragment a segment
	lead       string // -lead-rendition; empty lists every rendition alike
}

// noFaults is an origin that serves the fixture as it is.
var noFaults = faults{missing: -1, stepAt: -1, stepUntil: -1, offGrid: -1, noPDT: -1}

// rendition is one media playlist: a fixture track under a name and a label.
type rendition struct {
	name      string
	audio     bool
	bandwidth uint32
	track     fixtureTrack
	starts    []uint64   // each segment's own tfdt: its first fragment's
	spans     []uint64   // each segment's own duration: its fragments' summed
	parts     [][][]byte // each segment's fragments, in order
}

// origin is the served state: everything a response is computed from.
type origin struct {
	renditions []rendition
	base       int64         // media sequence 0's start, in seconds since the epoch
	window     int           // how many segments a media playlist lists
	segment    time.Duration // the grid: the video track's first fragment
	faults     faults
	now        func() time.Time
}

// serveHLS is -serve's entry point.
func serveHLS(fixture string) error {
	if *serveMode != "hls" {
		return fmt.Errorf("-serve %q: the one mode is hls", *serveMode)
	}
	tracks, err := readFixture(fixture)
	if err != nil {
		return err
	}
	var labels []uint32
	for _, field := range strings.Split(*bandwidths, ",") {
		value, err := strconv.ParseUint(strings.TrimSpace(field), 10, 32)
		if err != nil || value == 0 {
			return fmt.Errorf("-bandwidths: %q is not a positive bit rate", field)
		}
		labels = append(labels, uint32(value))
	}
	o, err := newOrigin(tracks, labels, *window, faults{
		missing: *fault404, stepBy: *faultStep, stepAt: *faultStepAt, stepUntil: *faultStepTo, offGrid: *faultOffGrid,
		offGridBy: *faultOffBy,
		noPDT:     *faultNoPDT, foreignHost: *faultForeign, playlistBytes: *faultPlaylist, listingDelay: *faultListing,
		redirect: strings.Trim(*masterRedirect, "/"), pdtEvery: *pdtEvery, perSegment: *perSegment,
		lead: *leadName,
	})
	if err != nil {
		return err
	}
	// Far enough back that the window is full at the first request, and on the
	// 8 s grid, so every video boundary is on a 1, 2, 4 or 8 s grid.
	var longest time.Duration
	for _, r := range o.renditions {
		for _, span := range r.spans {
			longest = max(longest, ticks(span, r.track.Timescale))
		}
	}
	lead := int64(math.Ceil(float64(o.window+1)*longest.Seconds()/8)) * 8
	o.base = wallclockBase() - lead

	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Printf("cmafposter: serving HLS at http://%s/master.m3u8, media sequence 0 at %d s since the epoch",
		listener.Addr(), o.base)
	return http.Serve(listener, o.handler())
}

// newOrigin labels the fixture's video track once per bandwidth and its audio
// track twice, in one AUDIO group.
func newOrigin(tracks []fixtureTrack, labels []uint32, window int, f faults) (*origin, error) {
	if window < 1 {
		return nil, errors.New("-window must list at least one segment")
	}
	var video, audio *fixtureTrack
	for i := range tracks {
		if isVideo(tracks[i].Init) {
			video = &tracks[i]
		} else {
			audio = &tracks[i]
		}
	}
	if video == nil || audio == nil || len(tracks) != 2 {
		return nil, errors.New("-serve hls needs a fixture of one video track and one audio track")
	}
	if f.pdtEvery < 0 {
		return nil, errors.New("-pdt-every must be positive")
	}
	per := max(f.perSegment, 1)
	if len(video.Fragments)%per != 0 || len(audio.Fragments)%per != 0 {
		return nil, fmt.Errorf("-segment-fragments %d does not divide the fixture's fragment count", per)
	}
	o := &origin{window: window, faults: f, now: time.Now}
	add := func(name string, isAudio bool, bandwidth uint32, track fixtureTrack) error {
		r := rendition{name: name, audio: isAudio, bandwidth: bandwidth, track: track}
		for i, body := range track.Fragments {
			start, err := decodeTime(body)
			if err != nil {
				return err
			}
			span, err := fragmentDuration(body)
			if err != nil {
				return err
			}
			if i%per != 0 {
				last := len(r.spans) - 1
				r.spans[last] += span
				r.parts[last] = append(r.parts[last], body)
				continue
			}
			r.starts, r.spans, r.parts = append(r.starts, start), append(r.spans, span), append(r.parts, [][]byte{body})
		}
		o.renditions = append(o.renditions, r)
		return nil
	}
	for i, bandwidth := range labels {
		if err := add(fmt.Sprintf("video%d", i), false, bandwidth, *video); err != nil {
			return nil, err
		}
	}
	for i := range 2 {
		if err := add(fmt.Sprintf("audio%d", i), true, 0, *audio); err != nil {
			return nil, err
		}
	}
	o.segment = ticks(o.renditions[0].spans[0], video.Timescale)
	if r, ok := o.rendition(f.lead); f.lead != "" && (!ok || r.audio) {
		return nil, fmt.Errorf("-lead-rendition %q names no video rendition", f.lead)
	}
	return o, nil
}

// ticks converts a count of a timescale's ticks into a duration, exactly to
// the nanosecond below.
func ticks(value uint64, timescale uint32) time.Duration {
	scale := uint64(timescale)
	return time.Duration(value/scale)*time.Second + time.Duration(value%scale*uint64(time.Second)/scale)
}

// decodeTimeOf is segment sequence's shifted tfdt, and shiftOf what was added
// to the fixture's own.
func (o *origin) decodeTimeOf(r rendition, sequence int64) (at, shift uint64) {
	count := int64(len(r.starts))
	shift = uint64(o.base)*uint64(r.track.Timescale) + uint64(sequence/count)*r.track.Duration
	return shift + r.starts[sequence%count], shift
}

// edge is the last segment whose last sample has ended at now, or -1.
func (o *origin) edge(r rendition, now time.Time) int64 {
	scale := uint64(r.track.Timescale)
	if now.Unix() < o.base {
		return -1
	}
	elapsed := uint64(now.Unix()-o.base)*scale + uint64(now.Nanosecond())*scale/uint64(time.Second)
	count := int64(len(r.starts))
	sequence := max(int64(elapsed/r.track.Duration)-1, 0) * count
	for {
		at, _ := o.decodeTimeOf(r, sequence)
		if at+r.spans[sequence%count]-uint64(o.base)*scale > elapsed {
			return sequence - 1
		}
		sequence++
	}
}

// programDateTime is segment sequence's PDT: its shifted tfdt on the epoch,
// moved by whichever PDT fault names it.
func (o *origin) programDateTime(r rendition, sequence int64) time.Time {
	at, _ := o.decodeTimeOf(r, sequence)
	pdt := time.Unix(0, 0).Add(ticks(at, r.track.Timescale))
	if o.faults.stepAt >= 0 && sequence >= o.faults.stepAt && (o.faults.stepUntil < 0 || sequence < o.faults.stepUntil) {
		pdt = pdt.Add(time.Duration(o.faults.stepBy) * o.segment)
	}
	if sequence == o.faults.offGrid {
		by := o.faults.offGridBy
		if by == 0 {
			by = o.segment / 2
		}
		pdt = pdt.Add(by)
	}
	return pdt.UTC()
}

// root is the path every object is served under: /, or -master-redirect's.
func (o *origin) root() string {
	if o.faults.redirect == "" {
		return "/"
	}
	return "/" + o.faults.redirect + "/"
}

func (o *origin) handler() http.Handler {
	mux := http.NewServeMux()
	root := o.root()
	if root != "/" {
		mux.HandleFunc("GET /master.m3u8", func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, root+"master.m3u8", http.StatusTemporaryRedirect)
		})
	}
	mux.HandleFunc("GET "+root+"master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write(o.master())
	})
	mux.HandleFunc("GET "+root+"{rendition}/{object}", func(w http.ResponseWriter, req *http.Request) {
		r, ok := o.rendition(req.PathValue("rendition"))
		if !ok {
			http.NotFound(w, req)
			return
		}
		object := req.PathValue("object")
		var body []byte
		switch {
		case object == "media.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			body = o.media(r)
		case object == "init.mp4":
			w.Header().Set("Content-Type", mediaType(r))
			body = r.track.Init
		case strings.HasSuffix(object, ".m4s"):
			w.Header().Set("Content-Type", mediaType(r))
			sequence, err := strconv.ParseInt(strings.TrimSuffix(object, ".m4s"), 10, 64)
			if err != nil || sequence < 0 || sequence > o.edge(r, o.now()) || sequence == o.faults.missing {
				http.NotFound(w, req)
				return
			}
			if body, err = o.segmentOf(r, sequence); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(body)
	})
	return mux
}

// mediaType is the type a CMAF track's objects are served as (RFC 8216 §3.3).
func mediaType(r rendition) string {
	if r.audio {
		return "audio/mp4"
	}
	return "video/mp4"
}

func (o *origin) rendition(name string) (rendition, bool) {
	for _, r := range o.renditions {
		if r.name == name {
			return r, true
		}
	}
	return rendition{}, false
}

// master lists every video rendition as a variant and both audio renditions as
// one AUDIO group every variant names.
func (o *origin) master() []byte {
	playlist := m3u8.NewMasterPlaylist()
	var group []*m3u8.Alternative
	for _, r := range o.renditions {
		if r.audio {
			group = append(group, &m3u8.Alternative{
				Type: "AUDIO", GroupId: "audio", Name: r.name, URI: r.name + "/media.m3u8",
				Default: len(group) == 0, Autoselect: true,
			})
		}
	}
	for _, r := range o.renditions {
		if !r.audio {
			playlist.Append(r.name+"/media.m3u8", nil, m3u8.VariantParams{
				Bandwidth: r.bandwidth, Audio: "audio", Alternatives: group,
			})
		}
	}
	return playlist.Encode().Bytes()
}

// media is a rendition's playlist at now: the window up to the live edge.
func (o *origin) media(r rendition) []byte {
	delay := o.faults.listingDelay
	if o.faults.lead != "" && r.name != o.faults.lead && !r.audio {
		delay += o.segment
	}
	edge := o.edge(r, o.now().Add(-delay))
	first := max(edge-int64(o.window)+1, 0)
	playlist, err := m3u8.NewMediaPlaylist(uint(o.window), uint(o.window))
	if err != nil {
		panic(err) // the window is at least one, which is NewMediaPlaylist's one refusal
	}
	playlist.SetWritePrecision(-1) // every EXTINF exact, the audio's 2.005333… included
	prefix := ""
	if o.faults.foreignHost != "" {
		prefix = "http://" + o.faults.foreignHost + o.root() + r.name + "/"
	}
	playlist.SetDefaultMap(prefix+"init.mp4", 0, 0)
	// RFC 8216 §7: EXT-X-MAP outside an I-frames-only playlist needs version 6;
	// hls-m3u8 raises it to 5 only.
	playlist.SetVersion(6)
	playlist.SeqNo = uint64(first)
	withPDT := o.faults.noPDT < 0 || edge < o.faults.noPDT
	for sequence := first; sequence <= edge; sequence++ {
		uri := prefix + strconv.FormatInt(sequence, 10) + ".m4s"
		count := int64(len(r.spans))
		if err := playlist.Append(uri, ticks(r.spans[sequence%count], r.track.Timescale).Seconds(), ""); err != nil {
			panic(err) // the window holds exactly window segments
		}
		if withPDT && sequence%max(o.faults.pdtEvery, 1) == 0 {
			_ = playlist.SetProgramDateTime(o.programDateTime(r, sequence))
		}
	}
	out := playlist.Encode().Bytes()
	for len(out) <= o.faults.playlistBytes {
		out = append(out, "# padding past -fault-playlist-bytes\n"...)
	}
	return out
}

// segmentOf is segment sequence's bytes: the fixture's fragment with its tfdt
// and its sidx's earliest_presentation_time carried forward.
func (o *origin) segmentOf(r rendition, sequence int64) ([]byte, error) {
	_, shift := o.decodeTimeOf(r, sequence)
	var out []byte
	for _, part := range r.parts[sequence%int64(len(r.parts))] {
		body, err := shiftSegment(part, shift)
		if err != nil {
			return nil, err
		}
		out = append(out, body...)
	}
	return out, nil
}

// shiftSegment is shiftDecodeTime for a served segment: the same tfdt shift,
// and the styp and sidx kept, the sidx's earliest_presentation_time moved by as
// much. shiftDecodeTime re-encodes the fragment alone and so drops both from
// the second loop on, which the poster's receiver does not mind and an HLS
// puller reading SVT's segment shape would.
func shiftSegment(body []byte, by uint64) ([]byte, error) {
	if by == 0 {
		return body, nil
	}
	file, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(file.Segments) != 1 || len(file.Segments[0].Fragments) != 1 {
		return nil, errors.New("a served segment carries exactly one fragment")
	}
	segment := file.Segments[0]
	for _, sidx := range segment.Sidxs {
		sidx.EarliestPresentationTime += by
		if sidx.EarliestPresentationTime > math.MaxUint32 {
			sidx.Version = 1
		}
	}
	tfdt := segment.Fragments[0].Moof.Traf.Tfdt
	if tfdt == nil {
		return nil, errors.New("the fragment carries no tfdt")
	}
	tfdt.SetBaseMediaDecodeTime(tfdt.BaseMediaDecodeTime() + by)
	var out bytes.Buffer
	if err := segment.Encode(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
