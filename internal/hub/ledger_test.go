package hub_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The door-to-segment ledger (#894, retro wave 3's R8). internal/channel's
// conservation test balances from channel entry to stored segments, and the
// door ledgers in internal/ingest balance at the door; two of wave 3's three
// uncounted drops (#887, #885) were in the seam between them. This one runs the
// whole path a CMAF-Ingest POST takes: the door, the composite's branches and
// leg forwarders, the hub's pipeline, the channel's sink, the packager and the
// store, each built the way serve builds it.
//
// Every sample POSTed carries a tag, conservation_test.go's scheme: "FXPK" and
// a big-endian serial. Nothing below the door reads a sample's bytes as media,
// so the stored segments say which samples were published. A POST the door
// answers 200 delivered every sample of its fragment, each of which is then
// buffered, forwarded, or counted by the door's own deliver or Close; a POST it
// refuses delivered none. So the fed set is the samples of every POST answered
// 200, and, per track:
//
//	fed − published = Σ open_origin_dropped_units_total{edge, track} over every edge
//
// and every tag a segment holds was fed and is held once. The two legs of a
// redundant pair carry one piece of content, so they carry one tag per sample:
// the arbiter's discarding the leg it is not forwarding is not a loss, and the
// union is what was fed.
//
// The limit, which is the lead's decision on #894: no counter names the unit it
// dropped (every reporter takes an edge, a track and a count), so the ledger
// cannot attribute a tag to a drop. It is net per track and shape: a unit
// counted twice and a unit lost uncounted on the same track in the same shape
// cancel, and this test cannot see them. A duplicate or a phantom it sees, per
// tag.
//
// What it reaches only by chance: the hub pipeline's drain after the sink
// returns (#885). Pipeline.Run cancels the context before it drains, and the
// only sender into the sink's input is the leg forwarder, whose send selects
// on that context. A forwarder parked on its send wakes on the cancellation,
// so its unit is the door edge's (#887), and the drain receives only from a
// forwarder that enters its select after the cancellation, which is a
// scheduling race: reverting #885's count turned "stop under backpressure"
// red in 2 of 85 runs, by one unit each, and left every other shape green.
// The hub's own test drives that drain deterministically, with a source that
// finishes its sends after the sink has returned
// (TestWhatAStopDiscardsFromTheSinksInputIsCounted).

const ledgerChannel = "ch-a"

var ledgerMagic = []byte("FXPK")

// The parameter sets the CMAF-Ingest door's own tests build from:
// internal/channel/testdata/capture.ts's, as ffmpeg's dash muxer wrote them.
const (
	ledgerSPS = "6764001facb402802dd808800000030080000019078c1950"
	ledgerPPS = "68ef3cb0"
)

const (
	ledgerVideo api.TrackID = "v720"
	ledgerAudio api.TrackID = "a-main"

	videoTimescale = 90000
	audioTimescale = 48000
	videoStep      = 3600 // 25 fps
	audioStep      = 1024 // one AAC frame
	videoRate      = 25
	gop            = 50 // an IDR every two seconds, on the grid
)

var bothTracks = []api.TrackID{ledgerVideo, ledgerAudio}

// ledgerDocument is a one-channel document on the CMAF-Ingest door. gopPolicy
// is short because pad covers a broken GOP with P_Skips synthesised from the
// last picture's slice bytes, and the tag rides in those bytes, so under pad a
// synthesised picture reads as its tag published again; short publishes only
// what arrived, which is what a ledger of arrived units reads.
func ledgerDocument(fields string, inputs ...string) string {
	return `
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: "` + ledgerChannel + `": {
	segmentDuration: "2s"
	filler: gopPolicy: "short"
	` + fields + `
	inputs: {` + strings.Join(inputs, "\n") + `}
}
`
}

func ledgerInput(name, path, role string, tracks ...api.TrackID) string {
	declared := map[api.TrackID]string{
		ledgerVideo: `{name: "v720", kind: "video", bandwidth: 3_000_000}`,
		ledgerAudio: `{name: "a-main", kind: "audio", bandwidth: 128_000}`,
	}
	var list []string
	for _, track := range tracks {
		list = append(list, declared[track])
	}
	return `"` + name + `": {
		address: {transport: "cmaf-ingest", path: "` + path + `"}
		role: "` + role + `"
		tracks: [` + strings.Join(list, ", ") + `]
	}`
}

func loadLedgerDocument(t *testing.T, document string) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	return cfg
}

// tagKey names one sample of one encoder run: the legs of a pair post the same
// sample under the same tag.
type tagKey struct {
	track      api.TrackID
	run, index int
}

// ledger is one shape's node and its tags.
type ledger struct {
	t        *testing.T
	clock    *timing.ScriptedClock // the node's: the hub, the stages, the health
	arrival  *timing.ScriptedClock // the door's, which stamps each unit's arrival
	door     *ingest.CMAFIngestDoor
	health   *monitor.Health
	segments *store.Memory
	channels *hub.Hub
	cancel   context.CancelFunc

	mu      sync.Mutex
	tags    map[tagKey]uint32
	track   map[uint32]api.TrackID // every tag handed out, and its track
	fed     map[uint32]bool        // the tags of every POST answered 200
	retired map[api.TrackID]map[string]int
}

// newLedger starts a hub over document with the stages serve builds, on a
// node clock that stands still unless a shape moves it: the door stamps
// arrivals from a clock of its own, which the feed advances, as the channel
// tests feed units stamped on a timeline of their own to a sink whose clock
// stands still.
func newLedger(t *testing.T, document string) *ledger {
	t.Helper()
	start := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	clock, arrival := timing.NewScriptedClock(start), timing.NewScriptedClock(start)
	health := monitor.NewHealth(clock)
	log := slog.New(slog.DiscardHandler)
	door, err := ingest.NewCMAFIngestDoor(ingest.CMAFIngestOptions{
		Auth:   ingest.CMAFIngestAuth{Mode: ingest.CMAFIngestAuthNone},
		Clock:  arrival,
		Report: health,
		Logger: log,
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	segments := store.NewMemory(store.Options{})

	l := &ledger{
		t: t, clock: clock, arrival: arrival, door: door, health: health, segments: segments,
		tags: map[tagKey]uint32{}, track: map[uint32]api.TrackID{}, fed: map[uint32]bool{},
		retired: map[api.TrackID]map[string]int{},
	}
	stages := channel.Stages(channel.Options{Store: segments, Timeline: events, Health: health, Logger: log})
	l.channels = hub.New(hub.Options{
		Config: loadLedgerDocument(t, document),
		Clock:  clock,
		Logger: log,
		Stages: func(o hub.StageOptions) (hub.Source, hub.Sink) {
			l.retire(o.Config)
			return stages(o)
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	l.cancel = cancel
	l.channels.Start(ctx)
	t.Cleanup(l.stop)
	return l
}

// retire keeps the drop counts of every track the stages about to be built no
// longer declare. Health.Open retires a removed track's series when the new
// stages open the channel, which is this builder's next step, so they are read
// here or never.
func (l *ledger) retire(cfg config.ChannelConfig) {
	declared := map[api.TrackID]bool{}
	for _, input := range cfg.Inputs {
		for _, track := range input.Tracks {
			declared[api.TrackID(track.Name)] = true
		}
	}
	dropped := l.dropped()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, track := range bothTracks {
		if !declared[track] && len(dropped[track]) > 0 {
			l.retired[track] = dropped[track]
		}
	}
}

// stop stops the hub the way a node's drain does, with the node clock running
// meanwhile: a graceful stop waits for the open position's boundary, which on
// a fed-out channel only the clock brings.
func (l *ledger) stop() {
	l.t.Helper()
	ctx, release := context.WithTimeout(context.Background(), testsupport.WaitCap(l.t))
	defer release()
	stopped := make(chan error, 1)
	go func() { stopped <- l.channels.Stop(ctx) }()
	for {
		select {
		case err := <-stopped:
			if err != nil {
				l.t.Errorf("Stop: %v", err)
			}
			l.cancel()
			return
		case <-time.After(time.Millisecond):
			l.clock.Advance(20 * time.Millisecond)
		}
	}
}

func (l *ledger) tag(key tagKey) []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	tag, ok := l.tags[key]
	if !ok {
		tag = uint32(len(l.tags) + 1)
		l.tags[key] = tag
		l.track[tag] = key.track
	}
	return binary.BigEndian.AppendUint32(slices.Clone(ledgerMagic), tag)
}

func ledgerTagOf(b []byte) uint32 { return binary.BigEndian.Uint32(b[len(ledgerMagic):]) }

// post sends one body to a track's URL and returns the status.
func (l *ledger) post(path string, track api.TrackID, body []byte) int {
	request := httptest.NewRequest(http.MethodPost, path+"/"+string(track), bytes.NewReader(body))
	request.RemoteAddr = "127.0.0.1:40000"
	recorder := httptest.NewRecorder()
	l.door.ServeHTTP(recorder, request)
	return recorder.Code
}

// header is one track's CMAF header. With edits, the video's carries the edit
// list a reordering encoder writes (#899) and the audio's one that skips a
// priming frame (#903).
func header(t *testing.T, track api.TrackID, edits bool) []byte {
	t.Helper()
	init := mp4.CreateEmptyInit()
	var skip int64
	if track == ledgerVideo {
		trak := init.AddEmptyTrack(videoTimescale, "video", "und")
		sps, _ := hex.DecodeString(ledgerSPS)
		pps, _ := hex.DecodeString(ledgerPPS)
		if err := trak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true); err != nil {
			t.Fatalf("avc1: %v", err)
		}
		skip = videoStep
	} else {
		trak := init.AddEmptyTrack(audioTimescale, "audio", "en")
		if err := trak.SetAACDescriptor(2, audioTimescale); err != nil {
			t.Fatalf("mp4a: %v", err)
		}
		skip = audioStep
	}
	if edits {
		edts := &mp4.EdtsBox{}
		edts.AddChild(&mp4.ElstBox{Entries: []mp4.ElstEntry{{MediaTime: skip, MediaRateInteger: 1}}})
		init.Moov.Traks[0].AddChild(edts)
	}
	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		t.Fatalf("encoding a header: %v", err)
	}
	return out.Bytes()
}

// feeder is one encoder posting to one input, a media second at a time: the
// video's fragment, then the audio's, as separate POSTs (§6.2 item 8).
type feeder struct {
	l      *ledger
	path   string
	tracks []api.TrackID
	// burst is media seconds per second of arrival; zero leaves the arrival
	// clock to another feeder, as the second leg of a pair does.
	burst int
	// edits is a reordering encoder with its edit lists (#899, #903).
	edits bool
	// wall moves the node clock with the arrival clock, for a shape whose
	// verdict is the node's clock's: the arbiter declares a silent leg lost
	// against it.
	wall bool
	// chunks is fragments per media second: one is an encoder posting a
	// second at a time, videoRate one posting each frame as it is coded.
	chunks int

	run      int // the encoder run: a restart counts from zero again
	sequence uint32
	second   int // the next media second
	base     int // the media second this run's decode times count from
}

// bind posts each track's CMAF header until the door routes it: the branch
// binds on its own goroutine once the hub has started the channel, and binds
// again after a rebuild.
func (f *feeder) bind() {
	f.l.t.Helper()
	for _, track := range f.tracks {
		body := header(f.l.t, track, f.edits)
		for deadline := time.Now().Add(testsupport.WaitCap(f.l.t)); ; {
			code := f.l.post(f.path, track, body)
			if code == http.StatusOK {
				break
			}
			if !time.Now().Before(deadline) {
				f.l.t.Fatalf("the door answered %s's header on %s %d until the test's deadline", track, f.path, code)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// restart is the encoder starting again: a new run, counting from zero.
func (f *feeder) restart() {
	f.run++
	f.base = f.second
	f.bind()
}

// advance moves the clocks this feeder drives across a span of media.
func (f *feeder) advance(media time.Duration) {
	if f.burst == 0 {
		return
	}
	step := media / time.Duration(f.burst)
	f.l.arrival.Advance(step)
	if f.wall {
		f.l.clock.Advance(step)
	}
}

// postChunk posts chunk c of the current media second: one fragment per
// track, a chunks-th of the second each.
func (f *feeder) postChunk(c int) bool {
	chunks := max(f.chunks, 1)
	f.advance(time.Second / time.Duration(chunks))
	s := f.second - f.base
	for _, track := range f.tracks {
		at := func(c int) int { return s*videoRate + c*videoRate/chunks }
		if track == ledgerAudio {
			at = func(c int) int {
				return ((s*chunks+c)*audioTimescale/chunks + audioStep - 1) / audioStep
			}
		}
		f.sequence++
		body, tags := f.fragment(track, at(c), at(c+1)-at(c))
		if f.l.post(f.path, track, body) != http.StatusOK {
			return false
		}
		f.l.mu.Lock()
		for _, tag := range tags {
			f.l.fed[tag] = true
		}
		f.l.mu.Unlock()
	}
	return true
}

// postSecond posts the current media second and moves to the next; false if
// the door refused a POST. The encoder has moved on either way, so a refused
// second is not posted again under the same tags.
func (f *feeder) postSecond() bool {
	defer func() { f.second++ }()
	for c := range max(f.chunks, 1) {
		if !f.postChunk(c) {
			return false
		}
	}
	return true
}

func (f *feeder) postSeconds(n int) {
	f.l.t.Helper()
	for range n {
		if !f.postSecond() {
			f.l.t.Fatalf("the door refused media second %d on %s", f.second-1, f.path)
		}
	}
}

// flood posts media seconds on its own goroutine until upTo or the door's first
// refusal, which is the channel stopping under it; the returned wait returns
// once it has.
func (f *feeder) flood(upTo int) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for f.second < upTo && f.postSecond() {
		}
	}()
	return func() { <-done }
}

// presentation is where the sample decoded at index k of a GOP presents, in
// samples, for a reordering encoder: I0 P3 B1 B2 P6 B4 B5 …, its last sample a
// P presented in place so the GOP closes on its boundary.
func presentation(k int) int {
	if k == 0 || (k-1)/3 >= (gop-1)/3 {
		return k
	}
	group := 3 * ((k - 1) / 3)
	return group + []int{3, 1, 2}[(k-1)%3]
}

// fragment builds one moof+mdat of tagged samples. A video sample is one
// length-prefixed NAL, an IDR when it opens a GOP, so the door's NAL walk reads
// a well-formed sample; an audio sample is the tag alone.
func (f *feeder) fragment(track api.TrackID, first, n int) ([]byte, []uint32) {
	frag, err := mp4.CreateFragment(f.sequence, 1)
	if err != nil {
		f.l.t.Errorf("creating a fragment: %v", err)
	}
	step := uint64(audioStep)
	if track == ledgerVideo {
		step = videoStep
	}
	var tags []uint32
	for i := first; i < first+n; i++ {
		tag := f.l.tag(tagKey{track: track, run: f.run, index: i})
		tags = append(tags, ledgerTagOf(tag))
		sample := mp4.Sample{Flags: 0x02000000, Dur: uint32(step)}
		data := tag
		if track == ledgerVideo {
			nal := byte(0x65)
			if i%gop != 0 {
				nal, sample.Flags = 0x41, 0x01010000
			}
			if f.edits {
				// Shifted one sample on so no offset is negative; the edit
				// list in the header takes the shift back (#899).
				sample.CompositionTimeOffset = int32((presentation(i%gop) + 1 - i%gop) * videoStep)
			}
			data = binary.BigEndian.AppendUint32(nil, uint32(1+len(tag)))
			data = append(append(data, nal), tag...)
		}
		sample.Size = uint32(len(data))
		frag.AddFullSample(mp4.FullSample{Sample: sample, DecodeTime: uint64(i) * step, Data: data})
	}
	var out bytes.Buffer
	if err := frag.Encode(&out); err != nil {
		f.l.t.Errorf("encoding a fragment: %v", err)
	}
	return out.Bytes(), tags
}

// published is every tag a stored segment of any Configuration holds, with how
// many times each was seen.
func (l *ledger) published() map[uint32]int {
	seen := map[uint32]int{}
	for config := api.ConfigID(1); config <= 16; config++ {
		for _, track := range bothTracks {
			ref := api.TrackRef{Channel: ledgerChannel, ConfigID: config, Track: track}
			for _, seg := range l.segments.SegmentNumbers(ref) {
				r, size, err := l.segments.Read(ref, seg)
				if err != nil {
					continue
				}
				body, _ := io.ReadAll(io.NewSectionReader(r, 0, size))
				for {
					at := bytes.Index(body, ledgerMagic)
					if at < 0 || at+len(ledgerMagic)+4 > len(body) {
						break
					}
					seen[ledgerTagOf(body[at:])]++
					body = body[at+len(ledgerMagic)+4:]
				}
			}
		}
	}
	return seen
}

var droppedSeries = regexp.MustCompile(
	`(?m)^open_origin_dropped_units_total\{channel="` + ledgerChannel + `",edge="([^"]*)",track="([^"]*)"\} (\d+)$`)

var trunkDepth = regexp.MustCompile(
	`(?m)^open_origin_queue_depth\{channel="` + ledgerChannel + `",edge="demux-trunk"\} (\d+)$`)

// scrape is /metrics as a node serves it.
func (l *ledger) scrape() string {
	metrics := monitor.NewMetrics()
	metrics.RegisterHealth(l.health)
	response := httptest.NewRecorder()
	promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}).
		ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return response.Body.String()
}

// caughtUp waits until no leg forwarder is blocked on the trunk for three
// scrapes running: the sink has taken what was posted, so the node clock can
// move on without a delivering leg reading as silent to the arbiter because
// its units are queued behind a slow sink, which a run under the race
// detector otherwise makes of this rig.
func (l *ledger) caughtUp() {
	l.t.Helper()
	for idle, deadline := 0, time.Now().Add(testsupport.WaitCap(l.t)); idle < 3; {
		if m := trunkDepth.FindStringSubmatch(l.scrape()); m != nil && m[1] == "0" {
			idle++
		} else {
			idle = 0
		}
		if !time.Now().Before(deadline) {
			l.t.Fatal("a leg forwarder was still blocked on the trunk at the test's deadline")
		}
		time.Sleep(time.Millisecond)
	}
}

// dropped is open_origin_dropped_units_total as /metrics serves it, by track and
// edge.
func (l *ledger) dropped() map[api.TrackID]map[string]int {
	out := map[api.TrackID]map[string]int{}
	for _, m := range droppedSeries.FindAllStringSubmatch(l.scrape(), -1) {
		n, _ := strconv.Atoi(m[3])
		if n == 0 {
			continue
		}
		track := api.TrackID(m[2])
		if out[track] == nil {
			out[track] = map[string]int{}
		}
		out[track][m[1]] += n
	}
	return out
}

// drained waits until the feed has stopped moving through the node: the tags
// published and the units counted unchanged for half a second. The sink still
// holds its open position then, which the stop concludes.
func (l *ledger) drained() {
	l.t.Helper()
	progress := func() int {
		n := len(l.published())
		for _, edges := range l.dropped() {
			for _, d := range edges {
				n += d
			}
		}
		return n
	}
	last, since := progress(), time.Now()
	for deadline := time.Now().Add(testsupport.WaitCap(l.t)); time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		if now := progress(); now != last {
			last, since = now, time.Now()
		} else if time.Since(since) > 500*time.Millisecond {
			return
		}
	}
	l.t.Fatal("the feed was still moving through the node at the test's deadline")
}

// awaitSegments waits until the store holds n segments of the track.
func (l *ledger) awaitSegments(track api.TrackID, n int) {
	l.t.Helper()
	ref := api.TrackRef{Channel: ledgerChannel, ConfigID: 1, Track: track}
	for deadline := time.Now().Add(testsupport.WaitCap(l.t)); len(l.segments.SegmentNumbers(ref)) < n; {
		if !time.Now().Before(deadline) {
			l.t.Fatalf("%s holds %d segments at the test's deadline, want %d",
				track, len(l.segments.SegmentNumbers(ref)), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// balance asserts the ledger of a shape whose channel has stopped, and returns
// the drop counts it read.
func (l *ledger) balance() map[api.TrackID]map[string]int {
	l.t.Helper()
	dropped := l.dropped()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.fed) == 0 {
		l.t.Fatal("the door took no sample, so the ledger would hold of nothing")
	}
	for track, edges := range l.retired {
		if dropped[track] == nil {
			dropped[track] = map[string]int{}
		}
		for edge, n := range edges {
			dropped[track][edge] += n
		}
	}
	seen := l.published()
	for _, tag := range slices.Sorted(maps.Keys(seen)) {
		if !l.fed[tag] {
			l.t.Errorf("a stored segment holds tag %d, which no POST answered 200 delivered", tag)
		}
		if seen[tag] > 1 {
			l.t.Errorf("tag %d (%s) is published %d times", tag, l.track[tag], seen[tag])
		}
	}
	if trackless := dropped[""]; len(trackless) > 0 {
		l.t.Errorf("units were counted on no track, so no track's balance can hold them: %v", trackless)
	}
	for _, track := range bothTracks {
		fed, published := 0, 0
		for tag := range l.fed {
			if l.track[tag] == track {
				fed++
				if seen[tag] > 0 {
					published++
				}
			}
		}
		counted := 0
		for _, n := range dropped[track] {
			counted += n
		}
		if fed-published != counted {
			l.t.Errorf("%s: fed %d, published %d, counted %d %v: %d neither published nor counted "+
				"(negative: counted twice); fed and not published, as run:samples: %s",
				track, fed, published, counted, dropped[track], fed-published-counted,
				l.unpublished(track, seen))
		} else {
			l.t.Logf("%s: fed %d, published %d, counted %v", track, fed, published, dropped[track])
		}
	}
	return dropped
}

// unpublished renders the samples of track that were fed and not published,
// as runs of sample indexes, which is the most the ledger can say about where
// a drop it cannot attribute fell.
func (l *ledger) unpublished(track api.TrackID, seen map[uint32]int) string {
	var keys []tagKey
	for key, tag := range l.tags {
		if key.track == track && l.fed[tag] && seen[tag] == 0 {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b tagKey) int {
		if a.run != b.run {
			return a.run - b.run
		}
		return a.index - b.index
	})
	var spans []string
	for i := 0; i < len(keys); {
		j := i
		for j+1 < len(keys) && keys[j+1].run == keys[i].run && keys[j+1].index == keys[j].index+1 {
			j++
		}
		spans = append(spans, strconv.Itoa(keys[i].run)+":"+strconv.Itoa(keys[i].index)+"-"+strconv.Itoa(keys[j].index))
		i = j + 1
	}
	return strings.Join(spans, " ")
}

// TestEveryAdmittedUnitIsPublishedOrCountedFromTheDoorToTheSegment is the
// ledger, one subtest per event shape whose drop wave 3 counted, on the
// CMAF-Ingest door. Each shape is red without the count it names: #887's on
// the first two, #869's on the restart, #885's only when its race lands.
func TestEveryAdmittedUnitIsPublishedOrCountedFromTheDoorToTheSegment(t *testing.T) {
	const path, backup = "/live/" + ledgerChannel, "/live/" + ledgerChannel + "-backup"
	single := ledgerDocument("", ledgerInput("main", path, "active", bothTracks...))

	// A graceful stop while the feed outruns the sink: the sink finishes its
	// position and returns, and what the door, the branch and the leg
	// forwarder still hold is counted on the door's edge (#766, #887).
	t.Run("stop under backpressure", func(t *testing.T) {
		l := newLedger(t, single)
		f := &feeder{l: l, path: path, tracks: bothTracks, burst: 4}
		f.bind()
		f.postSeconds(6)
		wait := f.flood(120)
		l.awaitSegments(ledgerVideo, 4)
		l.stop()
		wait()
		l.balance()
	})

	// The pipeline cancelled with units queued above the sink, rather than
	// asked to finish its position: the sink returns on the cancellation, and
	// the forwarder's unit is the door edge's (#887).
	t.Run("pipeline cancelled with units queued", func(t *testing.T) {
		l := newLedger(t, single)
		f := &feeder{l: l, path: path, tracks: bothTracks, burst: 4}
		f.bind()
		f.postSeconds(6)
		wait := f.flood(120)
		l.awaitSegments(ledgerVideo, 4)
		l.cancel()
		l.stop()
		wait()
		l.balance()
	})

	// #869's shape on this door: an unpaced burst runs the grid ahead of
	// arrival, the encoder restarts from zero and re-anchors behind what the
	// burst published, and the packager refuses each resumed unit for a
	// settled position.
	t.Run("unpaced burst then restart onto an earlier timeline", func(t *testing.T) {
		l := newLedger(t, single)
		f := &feeder{l: l, path: path, tracks: bothTracks, burst: 4}
		f.bind()
		f.postSeconds(16)
		f.restart()
		f.burst = 1
		f.postSeconds(6)
		l.drained()
		l.stop()
		if n := l.dropped()[ledgerVideo][ingest.CMAFIngestEdge]; n != 0 {
			t.Fatalf("the stop came before the feed drained (%d video units still at the door), "+
				"so this shape measured the door and not the packager", n)
		}
		l.balance()
	})

	// A redundant pair carrying one piece of content, a frame per fragment:
	// the active's network drops eight seconds, the standby takes the channel
	// once the active is down, and the active, back, takes it again after the
	// hysteresis. At the default thresholds the switch lands on the door's 5 s
	// silence threshold, past the 4 s loss timeout, and the shape is red
	// unless continuity holds the standby's units that long (#920).
	t.Run("failover and switch-back on a redundant pair", func(t *testing.T) {
		l := newLedger(t, ledgerDocument(`switchBack: "preferred"`,
			ledgerInput("main", path, "active", bothTracks...),
			ledgerInput("backup", backup, "standby", bothTracks...)))
		active := &feeder{l: l, path: path, tracks: bothTracks, burst: 1, wall: true, chunks: videoRate}
		standby := &feeder{l: l, path: backup, tracks: bothTracks, chunks: videoRate}
		active.bind()
		standby.bind()
		// One media second on the legs named, a chunk at a time and in
		// lockstep, as one encoder's output fanned out over two paths
		// arrives. The active drives both clocks whether or not its network
		// delivers, and the sink catches up before the node clock moves on.
		second := func(legs ...*feeder) {
			for c := range videoRate {
				if !slices.Contains(legs, active) {
					active.advance(time.Second / videoRate)
				}
				for _, leg := range legs {
					if !leg.postChunk(c) {
						t.Fatalf("the door refused media second %d on %s", leg.second, leg.path)
					}
				}
			}
			active.second++
			standby.second++
			l.caughtUp()
		}
		for s := range 30 {
			if s >= 8 && s < 16 {
				second(standby)
			} else {
				second(active, standby)
			}
		}
		l.drained()
		l.stop()
		l.balance()
	})

	// A rendition removed by a reconcile under a flowing feed: the channel is
	// rebuilt without the audio track, the encoder's audio POSTs are refused
	// from then on, and it re-sends its video header to the rebuilt branch.
	t.Run("removed rendition", func(t *testing.T) {
		l := newLedger(t, single)
		f := &feeder{l: l, path: path, tracks: bothTracks, burst: 1}
		f.bind()
		f.postSeconds(6)
		l.drained()
		wait := f.flood(60)
		ctx, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
		defer release()
		l.channels.Reconcile(ctx, loadLedgerDocument(t,
			ledgerDocument("", ledgerInput("main", path, "active", ledgerVideo))))
		wait()
		f.tracks = []api.TrackID{ledgerVideo}
		f.bind()
		f.postSeconds(6)
		l.drained()
		l.stop()
		l.balance()
	})

	// A reordering encoder with its edit lists, to the stream's end: the
	// CMAF-Ingest door's #899 and #903 move every timestamp it delivers, and
	// nothing it moves may be lost.
	t.Run("reordered video and edit lists, stream end", func(t *testing.T) {
		l := newLedger(t, single)
		f := &feeder{l: l, path: path, tracks: bothTracks, burst: 1, edits: true}
		f.bind()
		f.postSeconds(12)
		l.drained()
		l.stop()
		l.balance()
	})
}
