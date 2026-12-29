package channel

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// DEMUX-10's clean announced switch over CMAF-Ingest (dev-1173, T-G5): an encoder
// posts a new CMAF header mid-session whose avcC describes another resolution,
// and its fragments run on with the tfdt they were already counting. The
// decoder's half is internal/ingest's (a changed header opens an epoch); this is
// the channel's half, with the bytes going through the door serve builds and
// the stages a node builds, and a node clock that moves with the media so a
// position nobody delivered would be filled.

const cmafHeaderChangeDocument = `
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: "ch-a": {
	segmentDuration: "2s"
	inputs: main: {
		address: {transport: "cmaf-ingest", path: "/live/ch-a"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
}
`

var cmafHeaderChangeFilled = regexp.MustCompile(
	`(?m)^open_origin_segments_filled_total\{channel="ch-a",track="v720"\} (\d+)$`)
var cmafHeaderChangeReanchors = regexp.MustCompile(
	`(?m)^open_origin_reanchors_total\{[^}]*channel="ch-a"[^}]*\} (\d+)$`)

// TestAChangedCMAFIngestHeaderOnAContinuousTfdtOpensOneConfigurationAndFillsNothing
// posts ten media seconds under the 720p avcC, a header carrying the 1080p one,
// and ten more seconds whose tfdt continues where the first ten stopped; the
// change rides on an IDR, as an encoder's re-configured output does. One new
// Configuration, no re-anchor, the two meeting with no position between them,
// and open_origin_segments_filled_total flat throughout.
func TestAChangedCMAFIngestHeaderOnAContinuousTfdtOpensOneConfigurationAndFillsNothing(t *testing.T) {
	t.Parallel()
	const (
		path      = "/live/ch-a/v720"
		step      = reconfVideoStep // 25 fps at 90 kHz
		rate      = 25
		seconds   = 20
		changedAt = 10 // media second; frame 250 opens a GOP
	)

	clock := timing.NewScriptedClock(sinkEpoch)
	health := monitor.NewHealth(clock)
	log := slog.New(slog.DiscardHandler)
	door, err := ingest.NewCMAFIngestDoor(ingest.CMAFIngestOptions{
		Auth: ingest.CMAFIngestAuth{Mode: ingest.CMAFIngestAuthNone}, Clock: clock, Report: health, Logger: log,
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })

	cfg, err := config.Load(config.FromBytes("config.cue", []byte(cmafHeaderChangeDocument)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	segments := store.NewMemory(store.Options{})
	events := newEvents(t)
	source, sink := Stages(Options{Store: segments, Timeline: events, Health: health, Logger: log})(
		hub.StageOptions{ID: "ch-a", Config: cfg.Channels["ch-a"], Clock: clock})

	ctx, cancel := context.WithCancel(t.Context())
	media, said, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}
	// The sink's input is forwarded and counted, so the node clock moves on only
	// once the sink has taken every unit posted: a clock that ran ahead of a
	// sink still reading would be a loss this test made, not one the switch did.
	in, notes := make(chan api.MediaUnit), make(chan api.SourceEvent)
	var taken atomic.Int64
	go func() {
		defer close(in)
		for unit := range media {
			select {
			case in <- unit:
				taken.Add(1)
			case <-ctx.Done():
			}
		}
	}()
	go func() {
		defer close(notes)
		for note := range said {
			select {
			case notes <- note:
			case <-ctx.Done():
			}
		}
	}()
	drained := make(chan error, 1)
	go func() { drained <- sink(ctx, in, notes) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-drained:
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("the sink never returned after its cancellation")
		}
	})

	post := func(body []byte) int {
		request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		request.RemoteAddr = "127.0.0.1:40000"
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)
		return recorder.Code
	}
	// The branch binds on its own goroutine, so the first header is posted until
	// the door routes it.
	for deadline := time.Now().Add(testsupport.WaitCap(t)); post(cmafHeader(t, reconf720SPS)) != http.StatusOK; {
		if time.Now().After(deadline) {
			t.Fatal("the door did not route the first CMAF header by the test's deadline")
		}
		time.Sleep(time.Millisecond)
	}

	posted := int64(0)
	scrape := func() string {
		metrics := monitor.NewMetrics()
		metrics.RegisterHealth(health)
		response := httptest.NewRecorder()
		promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}).
			ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return response.Body.String()
	}
	for second := range seconds {
		if second == changedAt {
			if code := post(cmafHeader(t, reconf1080SPS)); code != http.StatusOK {
				t.Fatalf("the door answered the changed CMAF header %d", code)
			}
		}
		clock.Advance(time.Second)
		if code := post(cmafFragment(t, uint32(second+1), second*rate, rate, step)); code != http.StatusOK {
			t.Fatalf("the door answered media second %d %d", second, code)
		}
		posted += rate
		for deadline := time.Now().Add(testsupport.WaitCap(t)); taken.Load() < posted; {
			if time.Now().After(deadline) {
				t.Fatalf("the sink has taken %d of the %d units posted at the test's deadline", taken.Load(), posted)
			}
			time.Sleep(time.Millisecond)
		}
	}
	metrics := scrape()

	opened := map[api.ConfigID]bool{}
	rows, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	for _, row := range rows {
		if configuration, ok := row.(api.ConfigurationOpened); ok {
			opened[configuration.ConfigID] = true
		}
	}
	if len(opened) != 2 || !opened[1] || !opened[2] {
		t.Fatalf("the channel opened Configurations %v across one changed CMAF header, want 1 and 2", opened)
	}
	before := storedSegmentsUnderConfig(t, segments, 1, "v720")
	after := storedSegmentsUnderConfig(t, segments, 2, "v720")
	if len(before) == 0 || len(after) == 0 {
		t.Fatalf("Configuration 1 holds %d positions and Configuration 2 %d; the switch has to have content "+
			"on both sides of it to be about", len(before), len(after))
	}
	if last, first := slices.Max(before), slices.Min(after); first != last+1 {
		t.Errorf("Configuration 1 ends at position %d and Configuration 2 begins at %d, want them adjacent: "+
			"the tfdt never broke, so no position lies between them", last, first)
	}

	// The series is absent until the track's first fill, so absent is flat.
	if filled := cmafHeaderChangeFilled.FindStringSubmatch(metrics); filled != nil && filled[1] != "0" {
		t.Errorf("open_origin_segments_filled_total{track=\"v720\"} = %s across a clean CMAF-Ingest switch, want 0",
			filled[1])
	}
	for _, match := range cmafHeaderChangeReanchors.FindAllStringSubmatch(metrics, -1) {
		if n, _ := strconv.Atoi(match[1]); n != 0 {
			t.Errorf("the switch re-anchored the channel (%s); a changed header on a continuous tfdt is a "+
				"new Configuration and not a timeline break", match[0])
		}
	}
}

// cmafHeader is a one-track CMAF header whose avcC carries sps.
func cmafHeader(t *testing.T, sps []byte) []byte {
	t.Helper()
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(90000, "video", "und")
	if err := trak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{reconfPPS}, true); err != nil {
		t.Fatalf("avc1: %v", err)
	}
	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		t.Fatalf("encoding a header: %v", err)
	}
	return out.Bytes()
}

// cmafFragment is one moof+mdat of n frames from frame first, each one
// length-prefixed NAL, an IDR where a two-second GOP opens.
func cmafFragment(t *testing.T, sequence uint32, first, n int, step uint64) []byte {
	t.Helper()
	frag, err := mp4.CreateFragment(sequence, 1)
	if err != nil {
		t.Fatalf("creating a fragment: %v", err)
	}
	for i := first; i < first+n; i++ {
		sample := mp4.Sample{Flags: 0x02000000, Dur: uint32(step)}
		nal := byte(0x65)
		if i%reconfGOP != 0 {
			nal, sample.Flags = 0x41, 0x01010000
		}
		data := binary.BigEndian.AppendUint32(nil, 5)
		data = binary.BigEndian.AppendUint32(append(data, nal), uint32(i))
		sample.Size = uint32(len(data))
		frag.AddFullSample(mp4.FullSample{Sample: sample, DecodeTime: uint64(i) * step, Data: data})
	}
	var out bytes.Buffer
	if err := frag.Encode(&out); err != nil {
		t.Fatalf("encoding a fragment: %v", err)
	}
	return out.Bytes()
}
