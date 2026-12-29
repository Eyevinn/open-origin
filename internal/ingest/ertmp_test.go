package ingest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"
	"github.com/bluenviron/gortmplib/pkg/message"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/demux/es"
	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// ertmpRig is a door, a router and one branch, wired the way a node wires them.
type ertmpRig struct {
	listener net.Listener
	router   *ertmpRouter
	branch   *branch
	route    *ertmpRoute
	refusals *ertmpRefusalCounter
	clock    *timing.ScriptedClock

	// roots is the pool a client verifies this rig's door against, and nil on
	// a door that terminates no TLS.
	roots *x509.CertPool
}

// ertmpRefusalCounter is the refusal counter's local stand-in: the reasons a
// door reported, in order. dev-156 lands the real series; this is what this
// package can assert about its own calls.
type ertmpRefusalCounter struct {
	mu      sync.Mutex
	reasons []string
}

func (c *ertmpRefusalCounter) DoorRefused(door, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reasons = append(c.reasons, door+"/"+reason)
}

func (c *ertmpRefusalCounter) counted() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.reasons)
}

var _ DoorReporter = (*ertmpRefusalCounter)(nil)

// ertmpLogCapture is a slog handler that keeps every line, so a test can assert what
// a refusal did and did not say.
type ertmpLogCapture struct {
	mu    sync.Mutex
	lines strings.Builder
}

func (c *ertmpLogCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lines.String()
}

func (c *ertmpLogCapture) handler() slog.Handler {
	return slog.NewTextHandler(&ertmpLockedCapture{capture: c}, &slog.HandlerOptions{Level: slog.LevelDebug})
}

type ertmpLockedCapture struct{ capture *ertmpLogCapture }

func (w *ertmpLockedCapture) Write(body []byte) (int, error) {
	w.capture.mu.Lock()
	defer w.capture.mu.Unlock()
	return w.capture.lines.Write(body)
}

// waitForERTMPRefusal polls until the door has counted the reason, which is how
// every wait in this package is written: an observed fact on a deadline, never
// a sleep standing in for one.
func waitForERTMPRefusal(t *testing.T, rig *ertmpRig, want string) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		if slices.Contains(rig.refusals.counted(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the door counted %v, want %s", rig.refusals.counted(), want)
}

func waitForAnyERTMPRefusal(t *testing.T, rig *ertmpRig) string {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		if counted := rig.refusals.counted(); len(counted) > 0 {
			return counted[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the door counted no refusal")
	return ""
}

// newERTMPRig binds a door on loopback and registers one input's route.
func newERTMPRig(t *testing.T, app, key string, republish string, tracks []demux.TrackBinding) *ertmpRig {
	t.Helper()
	return newERTMPRigWith(t, ertmpRigOptions{app: app, key: key, republish: republish, tracks: tracks})
}

func newERTMPRigWithLog(
	t *testing.T, app, key string, republish string, tracks []demux.TrackBinding, capture *ertmpLogCapture,
) *ertmpRig {
	t.Helper()
	return newERTMPRigWith(t, ertmpRigOptions{
		app: app, key: key, republish: republish, tracks: tracks, capture: capture,
	})
}

// newERTMPRigOn is the rig on a clock of the caller's choosing. Every test that
// needs the branch's own redial delay to elapse uses the system one, because
// scripting that delay away would script away the thing under test.
func newERTMPRigOn(
	t *testing.T, clock timing.Scheduler, channel api.ChannelID,
	app, key, republish string, tracks []demux.TrackBinding,
) *ertmpRig {
	t.Helper()
	return newERTMPRigWith(t, ertmpRigOptions{
		clock: clock, channel: channel, app: app, key: key, republish: republish, tracks: tracks,
		// The branch registers its own route on its first dial, and it
		// registers it in the package-level table because api.IngestSource's
		// frozen constructor has nowhere to hand one down. So a test that
		// starts a branch shares that table with the door, and keeps out of
		// every other test's way by naming its own channel.
		packageRoutes: true,
	})
}

// newERTMPRigTLS wraps the door's listener the way internal/output's bind wraps
// a door that declared a #TLS block, and nothing else changes.
func newERTMPRigTLS(t *testing.T, over bool, app, key string, tracks []demux.TrackBinding) *ertmpRig {
	t.Helper()
	return newERTMPRigWith(t, ertmpRigOptions{
		app: app, key: key, republish: "refuse", tracks: tracks, tls: over,
	})
}

type ertmpRigOptions struct {
	clock         timing.Scheduler
	channel       api.ChannelID
	app, key      string
	republish     string
	tracks        []demux.TrackBinding
	capture       *ertmpLogCapture
	tls           bool
	packageRoutes bool

	// keys, if set, is the door's key table in place of the one app and key
	// make, so a test can rotate it; delivering is the router's test hook
	// (ertmpRouter.delivering). Both are set before the door serves.
	keys       func() []ERTMPKey
	delivering func()

	// draining is the door's ERTMPDoorOptions.Draining, nil for a node that
	// never drains.
	draining func() bool

	// limits are the door's bounds. The zero value is no limit, which is what
	// every test that is not about a bound wants.
	limits Limits

	// idleTimeout is the door's patience with an admitted publisher that has
	// stopped sending. Zero is no bound, which is what every test that is not
	// about the idle clock wants — and what this door had before dev-236.
	idleTimeout time.Duration

	// readHeaderTimeout and writeTimeout are the door's other two deadlines
	// (dev-285). Zero is no bound, which is what every test not about them wants.
	readHeaderTimeout, writeTimeout time.Duration

	// wrap, if set, wraps the door's listener, so a test can see what the door
	// does to the connections it accepts.
	wrap func(net.Listener) net.Listener

	// owner is the context the rig registers its route under, and the test's
	// own when nil. A test about a restarted channel hands it one it can end.
	owner context.Context
}

func newERTMPRigWith(t *testing.T, o ertmpRigOptions) *ertmpRig {
	t.Helper()

	clock := o.clock
	scripted, _ := clock.(*timing.ScriptedClock)
	if clock == nil {
		scripted = timing.NewScriptedClock(epoch)
		clock = scripted
	}
	refusals := &ertmpRefusalCounter{}
	router := newERTMPRouter()
	if o.packageRoutes {
		router = ertmpRoutes
	}
	if o.delivering != nil {
		router.delivering = o.delivering
	}
	channel := o.channel
	if channel == "" {
		channel = "one"
	}
	logger := slog.New(slog.DiscardHandler)
	if o.capture != nil {
		logger = slog.New(o.capture.handler())
	}

	keys := o.keys
	if keys == nil {
		keys = func() []ERTMPKey {
			return []ERTMPKey{{Channel: channel, Input: "main", App: o.app, Key: []byte(o.key),
				Digest: CredentialDigest([]byte(o.key))}}
		}
	}
	accept, err := NewERTMPDoor(ERTMPDoorOptions{
		Keys:              keys,
		Limits:            o.limits,
		IdleTimeout:       o.idleTimeout,
		ReadHeaderTimeout: o.readHeaderTimeout,
		WriteTimeout:      o.writeTimeout,
		Clock:             clock,
		Report:            refusals,
		Logger:            logger,
		Routes:            router,
		Draining:          o.draining,
	})
	if err != nil {
		t.Fatalf("building the rtmp door: %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a loopback rtmp door: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var roots *x509.CertPool
	if o.tls {
		var certificate tls.Certificate
		certificate, roots = ertmpLoopbackCertificate(t)
		listener = tls.NewListener(listener, &tls.Config{
			Certificates: []tls.Certificate{certificate},
			MinVersion:   tls.VersionTLS12,
		})
	}
	served := listener
	if o.wrap != nil {
		served = o.wrap(listener)
	}
	go func() { _ = accept(served) }()

	b := newBranch(CompositeOptions{
		Channel:   channel,
		Clock:     clock,
		Heartbeat: time.Hour,
		Edge:      "ingest-demux",
	}, InputSpec{
		Name:      "main",
		Address:   Address{Transport: TransportERTMP, App: o.app, Republish: o.republish},
		Tracks:    o.tracks,
		Limits:    demux.DefaultLimits(),
		Timescale: ERTMPTimescale,
	}, logger, dialERTMP)

	rig := &ertmpRig{
		listener: listener,
		router:   router,
		branch:   b,
		refusals: refusals,
		clock:    scripted,
		roots:    roots,
	}
	if !o.packageRoutes {
		// The route the branch would register on its first dial, registered
		// here so a test can wait on it without starting the branch.
		owner := o.owner
		if owner == nil {
			owner = t.Context()
		}
		route, err := router.await(owner, b)
		if err != nil {
			t.Fatalf("registering the rig's route: %v", err)
		}
		rig.route = route
	}
	return rig
}

// publishERTMPOver publishes to the rig, over TLS when the rig's door
// terminates it.
func publishERTMPOver(t *testing.T, rig *ertmpRig, feed ertmpFeed) error {
	t.Helper()
	if rig.roots == nil {
		return publishERTMP(t, rig.listener.Addr(), "live", "the-key", feed)
	}
	return publishERTMPTLS(t, rig.listener.Addr(), "live", "the-key", feed, rig.roots)
}

// ertmpLoopbackCertificate mints a self-signed certificate for 127.0.0.1, so a test
// can negotiate real TLS without a fixture on disk.
func ertmpLoopbackCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	encoded, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("signing the certificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(encoded)
	if err != nil {
		t.Fatalf("parsing the certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{encoded}, PrivateKey: key, Leaf: parsed}, roots
}

// open waits for the door to route a publisher to this rig's branch and builds
// the session, which is what dialERTMP does on the branch's own goroutine.
func (r *ertmpRig) open(ctx context.Context) (session, error) {
	return awaitERTMPPublisher(ctx, r.branch, r.route)
}

// drain produces until it has n units or the session fails.
func drainERTMP(t *testing.T, open session, n int) []api.MediaUnit {
	t.Helper()
	var units []api.MediaUnit
	for len(units) < n {
		if err := open.produce(t.Context(), &units); err != nil {
			t.Fatalf("producing after %d units: %v", len(units), err)
		}
	}
	return units
}

// A publish becomes api.MediaUnits with no transport stream in the path: the
// timestamps are the publisher's milliseconds, the arrival stamp is the
// injected clock's, RandomAccess is read off the bitstream, and the parameter
// sets ride on the one unit that opens their epoch.
func TestAPublishBecomesAccessUnitsInMilliseconds(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: videoTrack, Kind: demux.KindVideo},
		{ID: audioTrack, Kind: demux.KindAudio},
	})

	published := make(chan error, 1)
	go func() {
		published <- publishERTMP(t, rig.listener.Addr(), "live", "the-key",
			ertmpFeed{frames: 100, stepMS: 40, audio: true})
	}()

	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()

	// No transport stream anywhere: the session is the access-unit half of the
	// seam, which is what "never touches internal/demux" means on this path.
	if _, ts := open.(*tsSession); ts {
		t.Fatal("an eRTMP publish produced a transport-stream session; this transport frames " +
			"access units and a demux.Session in the path would be inventing a PCR to throw away")
	}
	unitSess, ok := open.(*unitSession)
	if !ok {
		t.Fatalf("an eRTMP publish produced a %T, want the access-unit session", open)
	}
	if _, isERTMP := unitSess.producer.(*ertmpProducer); !isERTMP {
		t.Fatalf("the session's producer is a %T", unitSess.producer)
	}

	units := drainERTMP(t, open, 40)

	var video, audio []api.MediaUnit
	for _, unit := range units {
		switch unit.TrackID {
		case videoTrack:
			video = append(video, unit)
		case audioTrack:
			audio = append(audio, unit)
		default:
			t.Fatalf("a unit arrived on the undeclared track %q", unit.TrackID)
		}
	}
	if len(video) < 10 || len(audio) < 10 {
		t.Fatalf("the publish produced %d video and %d audio units, want at least ten of each",
			len(video), len(audio))
	}

	// Milliseconds, and the publisher's own: 40 ms apart at 25 fps.
	for i := 1; i < len(video); i++ {
		if step := video[i].DTS - video[i-1].DTS; step != 40 {
			t.Fatalf("video unit %d steps %d ticks from the one before it, want 40 — "+
				"the producer keeps the publisher's milliseconds", i, step)
		}
	}
	for _, unit := range audio {
		if unit.DTS != unit.PTS {
			t.Errorf("an audio unit has DTS %d and PTS %d; an audio frame has no reordering "+
				"to describe", unit.DTS, unit.PTS)
		}
		if !unit.RandomAccess {
			t.Error("an audio unit is not a random-access point")
		}
	}

	// The arrival stamp is the injected clock's and nothing else (NFR-5). The
	// clock is scripted and never advanced, so a stamp read from time.Now()
	// would be a wall-clock instant.
	for _, unit := range units {
		if !unit.ArrivalTS.Equal(epoch) {
			t.Fatalf("a unit's ArrivalTS is %s, want the scripted clock's %s", unit.ArrivalTS, epoch)
		}
	}

	// RandomAccess off the bitstream: every 25th frame is an IDR.
	for i, unit := range video {
		if want := (unit.DTS/40)%25 == 0; unit.RandomAccess != want {
			t.Fatalf("video unit %d at %d ms has RandomAccess %t, want %t — the IDR cadence is "+
				"the publisher's", i, unit.DTS, unit.RandomAccess, want)
		}
	}

	// The epoch opens once, on the first unit of each track, and on no other.
	assertOneERTMPEpoch(t, video, "video")
	assertOneERTMPEpoch(t, audio, "audio")

	if err := open.close(); err != nil {
		t.Errorf("closing the session: %v", err)
	}
	select {
	case err := <-published:
		// The publisher's write fails once the session is closed, which is the
		// expected end and not a failure of this test.
		_ = err
	case <-time.After(testsupport.WaitCap(t)):
		t.Error("the publisher did not finish")
	}
}

// assertOneERTMPEpoch holds api.MediaUnit's rule: ParamSets is non-nil exactly on
// the unit that opens the epoch.
func assertOneERTMPEpoch(t *testing.T, units []api.MediaUnit, kind string) {
	t.Helper()
	if len(units) == 0 {
		t.Fatalf("no %s units to check the epoch on", kind)
	}
	if units[0].ParamSets == nil {
		t.Fatalf("the first %s unit carries no parameter sets; the epoch has to open on one", kind)
	}
	if len(units[0].ParamSets.Records) == 0 {
		t.Fatalf("the opening %s epoch carries no records", kind)
	}
	for i, unit := range units[1:] {
		if unit.ParamSets != nil {
			t.Fatalf("%s unit %d also carries parameter sets; the sets ride on the one unit that "+
				"opens their epoch and are nil on every other", kind, i+1)
		}
	}
}

// TestAnAC3PublishBecomesUnitsAndADac3Epoch is the carrying half of the ac-3
// the door advertises (dev-283): each syncframe published is a unit on the
// declared audio track, and the epoch opens on the first with the dac3 the
// transport-stream path derives from the same syncframe, so the track reaches
// the packager identically whichever door it came in by.
//
// It passes the track gate and never the connect gate: gortmplib's client sends
// a fourCcList only when it is playing, and ffmpeg publishing over flv sends
// none (see the note above ertmp.go's TransportERTMP), so no publisher this
// repository can run reaches the connect gate.
func TestAnAC3PublishBecomesUnitsAndADac3Epoch(t *testing.T) {
	frame := make([]byte, 768)
	// 48 kHz, 192 kbps, bsid 8, stereo: es/ac3_test.go's ac3Frame.
	copy(frame, []byte{0x0B, 0x77, 0x00, 0x00, 0x14, 0x40, 0x40})
	var parsed []api.MediaUnit
	want, err := es.NewAC3(1<<20).Parse(pes.Frame{HasPTS: true, Payload: frame}, &parsed)
	if err != nil {
		t.Fatalf("the transport-stream parser refused the fixture: %v", err)
	}

	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: videoTrack, Kind: demux.KindVideo},
		{ID: audioTrack, Kind: demux.KindAudio},
	})
	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key",
			ertmpFeed{frames: 100, stepMS: 40, audio: true, ac3: frame})
	}()
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()

	var audio []api.MediaUnit
	for _, unit := range drainERTMP(t, open, 40) {
		if unit.TrackID == audioTrack {
			audio = append(audio, unit)
		}
	}
	if len(audio) < 10 {
		t.Fatalf("the publish produced %d audio units, want at least ten", len(audio))
	}
	for i, unit := range audio {
		if !bytes.Equal(unit.Payload, frame) {
			t.Fatalf("audio unit %d is not the syncframe published", i)
		}
	}
	assertOneERTMPEpoch(t, audio, "audio")
	got := audio[0].ParamSets
	if got.Codec != api.CodecAC3 || len(got.Records) != 1 || !bytes.Equal(got.Records[0], want.Records[0]) {
		t.Errorf("the AC-3 epoch is %s %x, want %s %x", got.Codec, got.Records, want.Codec, want.Records)
	}
}

// A publisher whose audio changes mid-publish opens a new audio epoch, which is
// what the transport-stream door does (dev-1144). The AC-3 half goes from 2.0 to
// 5.1; the AAC half re-sends the config in force at frame 25, which must open
// nothing, and announces a 44.1 kHz config in the legacy audio tag at frame 50.
func TestAMidPublishAudioChangeOpensAnEpoch(t *testing.T) {
	stereo := make([]byte, 768)
	copy(stereo, []byte{0x0B, 0x77, 0x00, 0x00, 0x14, 0x40, 0x40})
	surround := make([]byte, 768)
	copy(surround, []byte{0x0B, 0x77, 0x00, 0x00, 0x14, 0x40, 0xE1})
	asc441 := ertmpTestASC()
	asc441.SampleRate = 44100

	for _, tc := range []struct {
		name string
		feed ertmpFeed
		want func(t *testing.T) []byte
	}{
		{"AC-3", ertmpFeed{frames: 100, stepMS: 40, audio: true, ac3: stereo, ac3Change: surround, audioChangeAt: 50},
			func(t *testing.T) []byte {
				record, err := ac3Record(surround)
				if err != nil {
					t.Fatal(err)
				}
				return record
			}},
		{"AAC", ertmpFeed{frames: 100, stepMS: 40, audio: true, aacChange: asc441, audioChangeAt: 50, aacRepeat: true},
			func(t *testing.T) []byte {
				sets, err := ertmpAACEpoch(&codecs.MPEG4Audio{Config: asc441})
				if err != nil {
					t.Fatal(err)
				}
				return sets.Records[0]
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
				{ID: videoTrack, Kind: demux.KindVideo},
				{ID: audioTrack, Kind: demux.KindAudio},
			})
			go func() {
				_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", tc.feed)
			}()
			open, err := rig.open(t.Context())
			if err != nil {
				t.Fatalf("awaiting the publish: %v", err)
			}
			defer func() { _ = open.close() }()

			var epochs []api.MediaUnit
			for _, unit := range drainERTMP(t, open, 150) {
				if unit.TrackID == audioTrack && unit.ParamSets != nil {
					epochs = append(epochs, unit)
				}
			}
			if len(epochs) != 2 {
				t.Fatalf("the publish opened %d audio epochs, want two: the opening one and the change", len(epochs))
			}
			if got := epochs[1].ParamSets.Records[0]; !bytes.Equal(got, tc.want(t)) {
				t.Errorf("the second audio epoch is %x, want %x", got, tc.want(t))
			}
		})
	}
}

// The extended audio tags carry an AAC config too, and the tap reads them: a
// sequence start, and one wrapped for track zero. Another track's is not this
// door's, and an access unit is no config.
func TestTheTapReadsAnExtendedAACConfigForTrackZero(t *testing.T) {
	asc441 := ertmpTestASC()
	asc441.SampleRate = 44100
	start := &message.AudioExSequenceStart{FourCC: message.FourCCMP4A, AACConfig: asc441}
	want, err := ertmpAACEpoch(&codecs.MPEG4Audio{Config: asc441})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		msg  message.Message
		open bool
	}{
		"a sequence start":      {start, true},
		"a multitrack, track 0": {&message.AudioExMultitrack{TrackID: 0, Wrapped: start}, true},
		"a multitrack, track 1": {&message.AudioExMultitrack{TrackID: 1, Wrapped: start}, false},
		"an access unit": {&message.Audio{
			Codec: message.CodecMPEG4Audio, AACType: message.AudioAACTypeAU, AU: []byte{1},
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := &ertmpProducer{}
			p.audioEpoch, _ = ertmpAACEpoch(&codecs.MPEG4Audio{Config: ertmpTestASC()})
			tap := &ertmpSequenceTap{
				Conn:    &ertmpOneMessageConn{msg: tc.msg},
				on:      func(*message.VideoExSequenceStart) { t.Error("an audio message reached the video callback") },
				onAudio: p.onAudioConfig,
			}
			if _, err := tap.Read(); err != nil {
				t.Fatal(err)
			}
			if opened := sameParamSets(p.pendingAudio, want); opened != tc.open {
				t.Errorf("pending audio epoch %v, want a 44.1 kHz epoch opened: %v", p.pendingAudio, tc.open)
			}
		})
	}
}

// A second SPS, differing only in the bytes that describe the picture: the same
// encoder's 640x480 output, for the mid-stream parameter-set change.
var ertmpTestSPS480 = []byte{
	0x67, 0x42, 0xc0, 0x1e, 0xda, 0x02, 0x80, 0xf6, 0xc0, 0x44, 0x00, 0x00,
	0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xc8, 0x3c, 0x58, 0xba, 0x80,
}

// The parameter sets reach internal/paramsets unmodified and every reader a
// manifest needs accepts them.
//
// It is asserted here and not left to the packager because this is where a
// refusal is still cheap: a sequence header no reader can size a picture from
// is a publish the door must refuse, and finding that out three stages later
// means finding it out from an init segment.
func TestTheSequenceHeadersRecordsAreWhatParamsetsAccepts(t *testing.T) {
	sets, err := ertmpVideoEpoch(api.CodecAVC, [][]byte{ertmpTestSPS, ertmpTestPPS})
	if err != nil {
		t.Fatalf("the AVC sequence header: %v", err)
	}
	if sets.Codec != api.CodecAVC {
		t.Errorf("the epoch's codec is %q, want %q", sets.Codec, api.CodecAVC)
	}
	// The records are the bitstream's bytes, in the bitstream's order: two
	// epochs are the same epoch only when their records are equal as an
	// ordered sequence, so a producer that reordered them would mint a
	// Configuration on a stream that had not changed.
	if len(sets.Records) != 2 ||
		!bytes.Equal(sets.Records[0], ertmpTestSPS) || !bytes.Equal(sets.Records[1], ertmpTestPPS) {
		t.Fatalf("the epoch's records are %v, want the SPS then the PPS unmodified", sets.Records)
	}

	sps, pps, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the epoch: %v", err)
	}
	if len(sps) != 1 || len(pps) != 1 {
		t.Fatalf("the split gives %d SPS and %d PPS, want one of each", len(sps), len(pps))
	}
	width, height, err := paramsets.VideoDimensions(*sets)
	if err != nil {
		t.Fatalf("sizing the picture: %v", err)
	}
	if width != 320 || height != 240 {
		t.Errorf("the picture is %dx%d, want 320x240 — the fixture is ffmpeg's own 320x240 encode",
			width, height)
	}
	codec, err := paramsets.VideoCodecString(*sets)
	if err != nil {
		t.Fatalf("describing the codec: %v", err)
	}
	if !strings.HasPrefix(codec, "avc1.") {
		t.Errorf("the codec string is %q, want an avc1 one", codec)
	}

	audio, err := ertmpAACEpoch(&codecs.MPEG4Audio{Config: ertmpTestASC()})
	if err != nil {
		t.Fatalf("the AAC sequence header: %v", err)
	}
	name, rate, channels, err := paramsets.AudioCodecString(*audio)
	if err != nil {
		t.Fatalf("describing the audio: %v", err)
	}
	if name != "mp4a.40.2" || rate != 48000 || channels != 2 {
		t.Errorf("the audio is %q at %d Hz on %d channels, want mp4a.40.2 at 48000 on 2",
			name, rate, channels)
	}
}

// A sequence header that carries no parameter set, or one internal/paramsets
// refuses, is refused here — by name, at the door, before a channel is on air.
func TestASequenceHeaderNoReaderCanUseIsRefusedAtTheDoor(t *testing.T) {
	for _, no := range []struct {
		what    string
		codec   api.CodecID
		records [][]byte
	}{
		{"no records at all", api.CodecAVC, nil},
		{"a sequence header with no SPS", api.CodecAVC, [][]byte{ertmpTestPPS}},
		{"a sequence header with no PPS", api.CodecAVC, [][]byte{ertmpTestSPS}},
		{"an SPS paramsets refuses", api.CodecAVC, [][]byte{{0x67, 0x00, 0x00}, ertmpTestPPS}},
		{"an HEVC header with no VPS", api.CodecHEVC, [][]byte{{0x42, 0x01}, {0x44, 0x01}}},
		{"a record past the bound", api.CodecAVC, [][]byte{make([]byte, maxERTMPParamSet+1)}},
	} {
		t.Run(no.what, func(t *testing.T) {
			if sets, err := ertmpVideoEpoch(no.codec, no.records); err == nil {
				t.Fatalf("%s was accepted as %v", no.what, sets.Records)
			}
		})
	}
}

// TestAParameterSetRecordIsBoundByWhatAnAvcCCanCarry (dev-2677): eRTMP bounds one
// parameter-set record by paramsets.MaxRecord, the 16-bit length an avcC or hvcC
// writes, the bound internal/demux/es holds a transport stream's to
// (TestATransportStreamParameterSetIsBoundByWhatAnAvcCCanCarry). A record at the
// bound is taken; one past it, and one at the 1 MiB this door held alone until
// dev-2677, are refused. Each is an SPS the readers take, padded, so only the bound
// decides.
func TestAParameterSetRecordIsBoundByWhatAnAvcCCanCarry(t *testing.T) {
	if paramsets.MaxRecord != 65535 {
		t.Fatalf("paramsets.MaxRecord is %d; ISO/IEC 14496-15's 16-bit length field carries 65535", paramsets.MaxRecord)
	}
	for _, each := range []struct {
		size  int
		taken bool
	}{
		{paramsets.MaxRecord, true},
		{paramsets.MaxRecord + 1, false},
		{1 << 20, false},
	} {
		sps := append(bytes.Clone(ertmpTestSPS), make([]byte, each.size-len(ertmpTestSPS))...)
		_, err := ertmpVideoEpoch(api.CodecAVC, [][]byte{sps, ertmpTestPPS})
		if taken := err == nil; taken != each.taken {
			t.Errorf("an SPS record of %d bytes: taken %t (%v), want %t under the %d-byte bound",
				each.size, taken, err, each.taken, paramsets.MaxRecord)
		}
	}
}

// An in-band sequence header that repeats the epoch in force opens nothing, and
// one that changes it opens exactly one new epoch on the next coded picture.
//
// Both halves, because an OBS-class encoder re-sends its SPS on every key frame
// and a producer that opened a Configuration for each one would cost a player a
// discontinuity every two seconds (ADR-0004).
func TestAnInBandSequenceHeaderOpensAnEpochOnlyWhenItChanges(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: videoTrack, Kind: demux.KindVideo},
	})

	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{
			frames: 200, stepMS: 40,
			// The same sets again at frame 60, then a real change at 120.
			changeTo: ertmpTestSPS, changeAt: 60,
			changeAgainTo: ertmpTestSPS480, changeAgainAt: 120,
		})
	}()

	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()

	units := drainERTMP(t, open, 150)
	var epochs []int64
	for _, unit := range units {
		if unit.ParamSets != nil {
			epochs = append(epochs, unit.DTS)
		}
	}
	if len(epochs) != 2 {
		t.Fatalf("the publish opened %d epochs at %v ms, want two: the opening one and the "+
			"320x240 → 640x480 change. A repeat of the sets in force opens nothing", len(epochs), epochs)
	}
	if epochs[0] != 0 {
		t.Errorf("the first epoch opens at %d ms, want 0", epochs[0])
	}
	if epochs[1] < 120*40 {
		t.Errorf("the second epoch opens at %d ms, want the change at %d ms or just after",
			epochs[1], 120*40)
	}

	// And it is a real reconfiguration: the picture is a different size.
	for _, unit := range units {
		if unit.ParamSets == nil || unit.DTS == 0 {
			continue
		}
		width, height, err := paramsets.VideoDimensions(*unit.ParamSets)
		if err != nil {
			t.Fatalf("sizing the changed picture: %v", err)
		}
		if width != 640 || height != 480 {
			t.Errorf("the second epoch describes %dx%d, want 640x480", width, height)
		}
	}
}

// An extended sequence header this door cannot use is refused by name, and the
// refusal is mid-publish rather than at the gate: the channel stays on air
// under the init it already has.
//
// The codec check is the one worth stating. A publish binds its callbacks, its
// NAL reading and its epoch's record order when the track is bound, so an
// announcement that changes codec mid-publish is a Configuration this door
// cannot mint — and the alternative to refusing it is an hvcC assembled out of
// AVC parameter sets.
func TestAnExtendedSequenceHeaderTheDoorCannotUseIsRefusedByName(t *testing.T) {
	for _, no := range []struct {
		what  string
		codec api.CodecID
		tag   *message.VideoExSequenceStart
	}{
		{"an hvc1 header on an AVC track", api.CodecAVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCHEVC}},
		{"an avc1 header on an HEVC track", api.CodecHEVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCAVC}},
		{"an hvc1 header carrying no configuration", api.CodecHEVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCHEVC}},
		{"an avc1 header carrying no configuration", api.CodecAVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCAVC}},
		{"an av01 header, which the FourCC gate already refused", api.CodecHEVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCAV1}},
		{"a vp09 header, likewise", api.CodecHEVC,
			&message.VideoExSequenceStart{FourCC: message.FourCCVP9}},
	} {
		t.Run(no.what, func(t *testing.T) {
			sets, err := ertmpExtendedSequenceHeader(no.codec, no.tag)
			if err == nil {
				t.Fatalf("%s was accepted as %v", no.what, sets.Records)
			}
			if sets != nil {
				t.Errorf("%s was refused and also returned %v", no.what, sets.Records)
			}
		})
	}
}

// The same rule over the *extended* path, which is the one the library's reader
// cannot see (dev-167).
//
// The test above drives legacy FLV video messages end to end — gortmplib's
// Writer announces an AVC track at track zero as a legacy sequence header and
// writes its access units as message.Video — so it says nothing at all about a
// FourCC publisher. Reader.Read's switch has no VideoExSequenceStart case, so
// on the extended path the announcement is read off the socket, matched against
// nothing, and discarded: an OBS-class HEVC encoder that reconfigures goes on
// air under the old init until the next publish, which is MEDIA-2.
//
// So this publishes hvc1, where every video message is extended, and asserts
// the epoch the tap opens. It is a profile change, Main to Main 10, and the
// assertion is on the codec string rather than the picture size because the two
// captures are both 640x360: a size assertion would pass on a producer that had
// simply kept the opening epoch.
func TestAnExtendedSequenceHeaderOpensAnEpochOnlyWhenItChanges(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: videoTrack, Kind: demux.KindVideo},
	})

	go func() {
		_ = publishERTMPHEVC(t, rig.listener.Addr(), "live", "the-key", ertmpHEVCFeed{
			frames: 200, stepMS: 40,
			announce: map[int]*codecs.H265{
				// The sets in force again at frame 60, then a real change at
				// 120 — both halves, because an encoder re-announces on a
				// reconnect or a bitrate step and a producer that opened a
				// Configuration for each one would cost a player a
				// discontinuity it did not need.
				60:  {VPS: ertmpTestHEVCVPS, SPS: ertmpTestHEVCSPS, PPS: ertmpTestHEVCPPS},
				120: {VPS: ertmpTestHEVC10VPS, SPS: ertmpTestHEVC10SPS, PPS: ertmpTestHEVC10PPS},
			},
		})
	}()

	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()

	units := drainERTMP(t, open, 150)
	var epochs []api.MediaUnit
	for _, unit := range units {
		if unit.ParamSets != nil {
			epochs = append(epochs, unit)
		}
	}
	if len(epochs) != 2 {
		var at []int64
		for _, unit := range epochs {
			at = append(at, unit.DTS)
		}
		t.Fatalf("the publish opened %d epochs at %v ms, want two: the opening announcement and "+
			"the Main → Main 10 change at %d ms. One epoch means the extended sequence header "+
			"was never observed at all (dev-167); three means an announcement that changed nothing "+
			"opened one — the repeat at %d ms, or the opening one the rewindable connection "+
			"replays", len(epochs), at, 120*40, 60*40)
	}
	if epochs[0].DTS != 0 {
		t.Errorf("the first epoch opens at %d ms, want 0", epochs[0].DTS)
	}
	if epochs[1].DTS < 120*40 {
		t.Errorf("the second epoch opens at %d ms, want the change at %d ms or just after",
			epochs[1].DTS, 120*40)
	}

	// And it is a real reconfiguration, by the reader that decides whether a
	// manifest can name the codec at all.
	first, err := paramsets.VideoCodecString(*epochs[0].ParamSets)
	if err != nil {
		t.Fatalf("describing the opening epoch: %v", err)
	}
	second, err := paramsets.VideoCodecString(*epochs[1].ParamSets)
	if err != nil {
		t.Fatalf("describing the changed epoch: %v", err)
	}
	if !strings.HasPrefix(first, "hvc1.1.") {
		t.Errorf("the opening epoch is %q, want a Main (hvc1.1.) one", first)
	}
	if !strings.HasPrefix(second, "hvc1.2.") {
		t.Errorf("the changed epoch is %q, want a Main 10 (hvc1.2.) one", second)
	}

	// The records are the announcement's own bytes, in the order every epoch
	// comparison is against: VPS, SPS, PPS.
	want := [][]byte{ertmpTestHEVC10VPS, ertmpTestHEVC10SPS, ertmpTestHEVC10PPS}
	if len(epochs[1].ParamSets.Records) != 3 {
		t.Fatalf("the changed epoch carries %d records, want three", len(epochs[1].ParamSets.Records))
	}
	for i, record := range epochs[1].ParamSets.Records {
		if !bytes.Equal(record, want[i]) {
			t.Errorf("the changed epoch's record %d is %x, want %x", i, record, want[i])
		}
	}
}

// Gate one: a publisher that declares a codec this build cannot carry is
// refused before the connection is accepted, by name, and counted.
//
// The list is only ever sent by a *player* in this build (see the floor test),
// which is what makes this fixture possible at all — and the refusal is the
// right one either way: a contribution door that accepted a connection
// declaring av01 would have accepted it on the strength of a codec it cannot
// package.
func TestAConnectDeclaringARefusedCodecIsRefusedBeforeItIsAccepted(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", nil)

	client := &gortmplib.Client{
		URL:     mustParseRTMP(t, rig.listener, "/live", "the-key"),
		Publish: false,
	}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err == nil {
		client.Close()
		t.Fatal("a connect declaring av01 was accepted")
	}

	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedUnsupportedCodec)
	// And never as a play: the connect gate is before the action, so the
	// refusal names the codec and not the direction.
	for _, counted := range rig.refusals.counted() {
		if counted == "ertmp/"+RefusedPlay {
			t.Error("the connect gate counted a play refusal; it refuses before the action is read")
		}
	}
}

// Gate two: a publisher that declared nothing and sends a codec this build
// cannot carry is refused at the track, under the same reason, with the codec
// named.
//
// The four are asserted together with the four that are admitted, because the
// property is the switch's exhaustiveness: a gortmplib bump that adds a codec
// falls through to a default that refuses, and one that removes a case fails to
// compile.
func TestATrackCodecThisBuildCannotCarryIsRefusedAtTheTrack(t *testing.T) {
	for _, no := range []struct {
		name  string
		codec codecs.Codec
	}{
		{"av01", &codecs.AV1{}},
		{"vp09", &codecs.VP9{}},
		{"Opus", &codecs.Opus{}},
		{"fLaC", &codecs.FLAC{}},
		{".mp3", &codecs.MPEG1Audio{}},
		{"g711", &codecs.G711{}},
		{"lpcm", &codecs.LPCM{}},
	} {
		t.Run(no.name, func(t *testing.T) {
			producer, counted := ertmpTrackGate(t)
			err := producer.bind([]*gortmplib.Track{{Codec: no.codec}})
			if err == nil {
				t.Fatalf("a %s track was admitted", no.name)
			}
			if !strings.Contains(err.Error(), no.name) {
				t.Errorf("the refusal is %q and does not name %s; the operator's next question "+
					"is which codec their encoder sent", err, no.name)
			}
			if got := counted(); len(got) != 1 || got[0] != "ertmp/"+RefusedUnsupportedCodec {
				t.Errorf("the track gate counted %v, want one %s refusal", got, RefusedUnsupportedCodec)
			}
		})
	}

	for _, yes := range []struct {
		name  string
		codec codecs.Codec
	}{
		{"avc1", &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}},
		{"mp4a", &codecs.MPEG4Audio{Config: ertmpTestASC()}},
		{"ac-3", &codecs.AC3{SampleRate: 48000, ChannelCount: 2}},
	} {
		t.Run(yes.name, func(t *testing.T) {
			producer, counted := ertmpTrackGate(t)
			if err := producer.bind([]*gortmplib.Track{{Codec: yes.codec}}); err != nil {
				t.Fatalf("a %s track was refused: %v", yes.name, err)
			}
			if got := counted(); len(got) != 0 {
				t.Errorf("an admitted %s track counted %v", yes.name, got)
			}
		})
	}
}

// A second stream of a kind is refused by name and counted rather than matched
// by arrival order. Enhanced RTMP multitrack has no pid to disambiguate with,
// so guessing which of two video streams is the ladder's is not something this
// build does.
func TestASecondStreamOfAKindIsRefusedByName(t *testing.T) {
	for _, pair := range []struct {
		kind   string
		tracks []*gortmplib.Track
	}{
		{"video", []*gortmplib.Track{
			{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}},
			{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}},
		}},
		{"audio", []*gortmplib.Track{
			{Codec: &codecs.MPEG4Audio{Config: ertmpTestASC()}},
			{Codec: &codecs.MPEG4Audio{Config: ertmpTestASC()}},
		}},
	} {
		t.Run(pair.kind, func(t *testing.T) {
			producer, counted := ertmpTrackGate(t)
			err := producer.bind(pair.tracks)
			if err == nil {
				t.Fatalf("two %s streams were admitted", pair.kind)
			}
			if !strings.Contains(err.Error(), "second "+pair.kind) {
				t.Errorf("the refusal is %q and does not say which kind arrived twice", err)
			}
			if got := counted(); len(got) != 1 || got[0] != "ertmp/"+RefusedTracks {
				t.Errorf("the refusal counted %v, want one %s", got, RefusedTracks)
			}
		})
	}
}

// ertmpTrackGate builds a producer with no reader and no publish behind it: the
// track switch on its own, which is what these tests drive.
func ertmpTrackGate(t *testing.T) (*ertmpProducer, func() []string) {
	t.Helper()
	refusals := &ertmpRefusalCounter{}
	b := newBranch(CompositeOptions{
		Channel: "one", Clock: timing.NewScriptedClock(epoch), Heartbeat: time.Hour,
	}, InputSpec{
		Name:    "main",
		Address: Address{Transport: TransportERTMP, App: "live"},
		Tracks: []demux.TrackBinding{
			{ID: videoTrack, Kind: demux.KindVideo},
			{ID: audioTrack, Kind: demux.KindAudio},
		},
	}, slog.New(slog.DiscardHandler), dialERTMP)

	return &ertmpProducer{
		branch:    b,
		clock:     b.options.Clock,
		publisher: &ertmpPublisher{refused: func(reason string) { refusals.DoorRefused(TransportERTMP, reason) }},
	}, refusals.counted
}

// The stream key is a bearer credential: a publish that does not present the
// declared one is rejected at publish, counted, and logged without the key.
func TestAWrongStreamKeyIsRejectedAtPublishAndNeverLogged(t *testing.T) {
	const secret = "the-only-real-key"
	var lines ertmpLogCapture
	rig := newERTMPRigWithLog(t, "live", secret, "refuse", nil, &lines)

	if err := publishERTMP(t, rig.listener.Addr(), "live", "a-guess", ertmpFeed{frames: 1, stepMS: 40}); err != nil {
		t.Logf("the publisher's own error, which is expected: %v", err)
	}
	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedStreamKey)
	waitForLogLine(t, &lines, "matches no input on this app")

	text := lines.text()
	if !strings.Contains(text, "live") {
		t.Errorf("the refusal does not name the app; the log is:\n%s", text)
	}
	// OPS-5: not the declared key, and not the presented one either — a log
	// that echoed what was tried is a log that leaks a dictionary.
	for _, leak := range []string{secret, "a-guess"} {
		if strings.Contains(text, leak) {
			t.Errorf("the refusal log contains %q; a stream key never reaches a log line (OPS-5)\n%s",
				leak, text)
		}
	}
}

// A play on a contribution door is refused by name. The door takes
// contribution; delivery is internal/output's, on another port entirely
// (SEC-1).
func TestAPlayOnTheContributionDoorIsRefused(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", nil)

	// A client that declares no codec list, so gate one lets it through to the
	// action — which is what makes this the play refusal and not the codec one.
	client := &gortmplib.Client{URL: mustParseRTMP(t, rig.listener, "/live", "the-key"), Publish: false}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	_ = client.Initialize(ctx)
	client.Close()

	// gortmplib's player always declares the nine, so the connect gate is the
	// one that fires for it. What this asserts is that one of the two did.
	counted := waitForAnyERTMPRefusal(t, rig)
	if counted != "ertmp/"+RefusedUnsupportedCodec && counted != "ertmp/"+RefusedPlay {
		t.Errorf("a play was counted as %q, want a codec or a play refusal", counted)
	}
}

// The routing pair is the app and the last path element, and a path with room
// for only one of them is not a routing pair.
func TestThePublishPathIsAnAppAndAStreamKey(t *testing.T) {
	for _, want := range []struct {
		path string
		app  string
		key  string
		bad  bool
	}{
		{path: "/live/secret", app: "live", key: "secret"},
		{path: "live/secret", app: "live", key: "secret"},
		{path: "/live/eu/secret", app: "live/eu", key: "secret"},
		{path: "/live", bad: true},
		{path: "/", bad: true},
		{path: "", bad: true},
		{path: "/live/", bad: true},
		{path: "//secret", bad: true},
	} {
		app, key, err := splitPublishPath(want.path)
		if want.bad {
			if err == nil {
				t.Errorf("%q was read as the app %q and a stream key", want.path, app)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", want.path, err)
			continue
		}
		if app != want.app || string(key) != want.key {
			t.Errorf("%q is the app %q and the key %q, want %q and %q",
				want.path, app, key, want.app, want.key)
		}
	}
}

// Under republish: "refuse" a second publisher on a live routing key is
// rejected and counted, and the incumbent is untouched. A stolen stream key
// must not be able to take a live channel off air.
func TestASecondPublisherIsRefusedWhenTheInputRefusesARepublish(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: videoTrack, Kind: demux.KindVideo},
	})

	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 400, stepMS: 40})
	}()
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the first publish: %v", err)
	}
	defer func() { _ = open.close() }()
	before := drainERTMP(t, open, 30)

	// The second publisher presents the right key and is refused anyway.
	if err := publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 1, stepMS: 40}); err != nil {
		t.Logf("the second publisher's own error, which is expected: %v", err)
	}
	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedRepublish)

	// The incumbent is still producing, and from where it left off.
	after := drainERTMP(t, open, 10)
	if after[0].DTS <= before[len(before)-1].DTS {
		t.Errorf("the incumbent's timeline went backwards over the refused republish: %d then %d",
			before[len(before)-1].DTS, after[0].DTS)
	}
}

// Under republish: "replace" the incumbent is closed with SourceLost and the
// replacement emits api.SourceRepublished — which internal/channel consumes as
// a re-anchor and not a reconfiguration, because the new publisher's clock is a
// different one (TIME-8, MEDIA-2).
//
// The clock is the system one here and deliberately: the branch's own redial
// delay is what the replacement waits out, and scripting it would be scripting
// away the thing the test is about.
func TestASecondPublisherReplacesTheFirstAndTheBranchReAnchors(t *testing.T) {
	rig := newERTMPRigOn(t, timing.SystemClock{}, "replaced", "live", "the-key", "replace",
		[]demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}})

	units, err := rig.branch.Start(t.Context())
	if err != nil {
		t.Fatalf("starting the branch: %v", err)
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range units {
		}
	}()

	// **The incumbent publishes until this test releases it, and that is the
	// whole of dev-174.** It used to publish a fixed 400 frames — sixteen seconds
	// of media, written as fast as the socket accepts it, so typically well
	// under a second — and when it drained before the replacement connected
	// there was no incumbent to replace: the door admitted the second publisher
	// as a *fresh* publish, `republished` was false, and the branch reported a
	// plain SourceReconnected. Measured at 5 failures in 50 under -race, every
	// one of them `[connected lost reconnected]`. The fixture was racing the
	// precondition it asserts about, which is why the assertion below is
	// unchanged: nothing was ever observed out of order.
	incumbent := make(chan struct{})
	waitForERTMPRoute(t, rig.branch) // the same race as the disconnect test's (dev-2433)
	go publishERTMPUntil(t, rig.listener.Addr(), "live", "the-key", incumbent)
	kinds := collectERTMPEvents(t, rig, nil, api.SourceConnected)

	// The replacement arrives while the incumbent is still publishing, which is
	// the only state under which "replace" means anything.
	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 400, stepMS: 40})
	}()
	kinds = append(kinds, collectERTMPEvents(t, rig, nil, api.SourceReconnected)...)
	close(incumbent)

	// The incumbent went away first, the replacement was announced as a
	// republish, and the branch then reported the reconnect.
	//
	// The order is asserted exactly, and it is deterministic rather than
	// fortunate: all four events are emitted by this one branch's own run
	// goroutine, in program order — session emits Connected, run emits Lost
	// after produce fails, awaitERTMPPublisher emits Republished, and session
	// emits Reconnected. There is no second branch and no composite relay in
	// this test, so there is nothing for the two middle events to race.
	wantOrder := []api.SourceEventKind{
		api.SourceConnected, api.SourceLost, api.SourceRepublished, api.SourceReconnected,
	}
	var seen []api.SourceEventKind
	for _, event := range kinds {
		if event.Kind == api.SourceHeartbeat {
			continue
		}
		seen = append(seen, event.Kind)
	}
	if len(seen) != len(wantOrder) || !slices.Equal(seen, wantOrder) {
		hint := ""
		if !slices.Contains(seen, api.SourceRepublished) {
			// The shape dev-174 was: not a reordering but a missing event, and it
			// means the incumbent was already gone when the replacement
			// arrived — so the door admitted a fresh publish, correctly, and
			// this test measured nothing.
			hint = " — no republished at all, so the incumbent had already left and the second " +
				"publisher was admitted as a fresh publish; that is the door behaving correctly " +
				"and the fixture failing to hold an incumbent open (dev-174)"
		}
		t.Fatalf("the replace produced %v, want %v%s", seen, wantOrder, hint)
	}
	// OPS-5: the republish names the app and the input and never the key.
	for _, event := range kinds {
		if event.Kind != api.SourceRepublished {
			continue
		}
		if !strings.Contains(event.Detail, "live") || !strings.Contains(event.Detail, "main") {
			t.Errorf("the republish detail is %q, want the app and the input", event.Detail)
		}
		if strings.Contains(event.Detail, "the-key") {
			t.Errorf("the republish detail contains the stream key: %q", event.Detail)
		}
	}

	if err := rig.branch.Close(); err != nil {
		t.Fatalf("closing the branch: %v", err)
	}
	<-drained
}

// A disconnect is an immediate SourceLost — not one that waits for a heartbeat
// boundary, because a TCP close is observed synchronously — and the next
// accepted publish of the same key is a SourceReconnected.
func TestADisconnectIsAnImmediateSourceLostAndTheNextPublishIsAReconnect(t *testing.T) {
	rig := newERTMPRigOn(t, timing.SystemClock{}, "reconnected", "live", "the-key", "refuse",
		[]demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}})

	units, err := rig.branch.Start(t.Context())
	if err != nil {
		t.Fatalf("starting the branch: %v", err)
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range units {
		}
	}()

	// The branch registers its route on its own goroutine after Start returns,
	// and a publish that arrives first is refused as RefusedRoute, correctly:
	// no input is waiting yet (dev-2433).
	waitForERTMPRoute(t, rig.branch)

	// The heartbeat is an hour away, so a SourceLost that arrived on one would
	// never arrive at all inside this test.
	first := publishERTMPInBackground(t, rig, ertmpFeed{frames: 60, stepMS: 40})
	if events := collectERTMPEvents(t, rig, first, api.SourceConnected); len(events) == 0 {
		t.Fatal("the first publish was never connected")
	}

	// The publisher above finishes its sixty frames and closes, which is the
	// disconnect.
	lost := collectERTMPEvents(t, rig, first, api.SourceLost)
	if len(lost) == 0 {
		t.Fatal("a disconnect produced no SourceLost")
	}
	if last := lost[len(lost)-1]; last.Err == nil {
		t.Error("the SourceLost carries no cause; an operator cannot act on a bare loss")
	}

	next := publishERTMPInBackground(t, rig, ertmpFeed{frames: 60, stepMS: 40})
	if events := collectERTMPEvents(t, rig, next, api.SourceReconnected); len(events) == 0 {
		t.Fatal("the next publish of the same key was not a reconnect")
	}

	if err := rig.branch.Close(); err != nil {
		t.Fatalf("closing the branch: %v", err)
	}
	<-drained
}

// collectERTMPEvents reads the rig's branch's events until it sees want, and
// returns everything it read including it. published is the result of the
// publish the wait is on, or nil: a publish that failed delivers nothing more,
// so the wait ends there and names the failure and the door's refusals, rather
// than sitting out the run's whole cap on a dropped error (dev-2433).
func collectERTMPEvents(
	t *testing.T, rig *ertmpRig, published <-chan error, want api.SourceEventKind,
) []api.SourceEvent {
	t.Helper()
	var seen []api.SourceEvent
	deadline := time.After(testsupport.WaitCap(t))
	for {
		select {
		case event, open := <-rig.branch.Events():
			if !open {
				t.Fatalf("the branch's events closed before %s; saw %v", want, ertmpKindsOf(seen))
			}
			seen = append(seen, event)
			if event.Kind == want {
				return seen
			}
		case err := <-published:
			if err != nil {
				t.Fatalf("the publish failed before %s: %v; saw %v; the door refused %v",
					want, err, ertmpKindsOf(seen), rig.refusals.counted())
			}
			published = nil
		case <-deadline:
			t.Fatalf("no %s inside the deadline; saw %v; the door refused %v",
				want, ertmpKindsOf(seen), rig.refusals.counted())
		}
	}
}

// publishERTMPInBackground publishes feed to the rig on its own goroutine and
// delivers the publish's result, once.
func publishERTMPInBackground(t *testing.T, rig *ertmpRig, feed ertmpFeed) <-chan error {
	t.Helper()
	published := make(chan error, 1)
	go func() { published <- publishERTMPOver(t, rig, feed) }()
	return published
}

// waitForERTMPRoute polls until b's route is in the package-level table with a
// live owner. A route an earlier run of the same test left behind is owned by a
// context that has ended, and a publish handed to it waits on a branch that no
// longer reads.
func waitForERTMPRoute(t *testing.T, b *branch) {
	t.Helper()
	id := ertmpRouteID{channel: b.options.Channel, input: b.input.Name}
	registered := func() bool {
		ertmpRoutes.mu.Lock()
		defer ertmpRoutes.mu.Unlock()
		route, held := ertmpRoutes.routes[id]
		return held && route.owner.Err() == nil
	}
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		if registered() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the branch never registered its route %s", id)
}

func ertmpKindsOf(events []api.SourceEvent) []api.SourceEventKind {
	kinds := make([]api.SourceEventKind, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// RTMPS is the door's #TLS block and nothing of this package's: the accept loop
// is handed a listener internal/output has already wrapped, so it cannot tell
// the difference — and a door with no tls block accepts plaintext exactly as
// the public listener does.
//
// The wrap here is tls.NewListener over the same listener, which is literally
// what internal/output's bind performs, so what this asserts is the indifference
// rather than a second implementation of the wrap.
func TestTheDoorAcceptsPlaintextAndRTMPSAlike(t *testing.T) {
	for _, over := range []string{"plaintext", "tls"} {
		t.Run(over, func(t *testing.T) {
			rig := newERTMPRigTLS(t, over == "tls", "live", "the-key",
				[]demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}})

			go func() {
				_ = publishERTMPOver(t, rig, ertmpFeed{frames: 200, stepMS: 40})
			}()
			open, err := rig.open(t.Context())
			if err != nil {
				t.Fatalf("awaiting the publish over %s: %v", over, err)
			}
			defer func() { _ = open.close() }()

			units := drainERTMP(t, open, 20)
			if units[0].ParamSets == nil {
				t.Error("the opening unit over " + over + " carries no parameter sets")
			}
			for i := 1; i < len(units); i++ {
				if step := units[i].DTS - units[i-1].DTS; step != 40 {
					t.Fatalf("unit %d over %s steps %d ticks, want 40", i, over, step)
				}
			}
		})
	}
}

// A panic in one connection's handler costs that connection and nothing else:
// the door keeps accepting and the next publish is routed (NFR-4, ING-12). It
// is the same rule branch.run applies one layer down, and it is proved here
// because the accept loop is the one place in this package with no loop above
// it to recover into.
func TestAPanicInOneConnectionLeavesTheDoorAccepting(t *testing.T) {
	refusals := &ertmpRefusalCounter{}
	router := newERTMPRouter()
	limiter, err := NewLimiter(TransportERTMP, Limits{}, timing.NewScriptedClock(epoch), refusals)
	if err != nil {
		t.Fatalf("building the limiter: %v", err)
	}

	var panicked, served atomic.Int64
	door := &ertmpDoor{
		keys: func() []ERTMPKey {
			return []ERTMPKey{{Channel: "one", Input: "main", App: "live", Key: []byte("the-key"),
				Digest: CredentialDigest([]byte("the-key"))}}
		},
		limiter: limiter,
		report:  refusals,
		log:     slog.New(slog.DiscardHandler),
		routes:  router,
	}
	real := door.serve
	door.handle = func(conn net.Conn) {
		if panicked.Add(1) == 1 {
			panic("an adversarial handshake")
		}
		served.Add(1)
		real(conn)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a loopback rtmp door: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	stopped := make(chan error, 1)
	go func() { stopped <- door.accept(listener) }()

	// The connection that panics.
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	_ = conn.Close()

	// The door is still accepting, and the second connection is served.
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for served.Load() == 0 && time.Now().Before(deadline) {
		second, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatalf("the door stopped accepting after a panic: %v", err)
		}
		_ = second.Close()
		time.Sleep(10 * time.Millisecond)
	}
	if served.Load() == 0 {
		t.Fatal("the door accepted no connection after one panicked")
	}

	// And it returns when the listener closes, which is the AcceptLoop
	// contract (dev-155).
	_ = listener.Close()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("the accept loop returned %v on a deliberate close, want nil", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the accept loop did not return when its listener closed")
	}
}

// The door's connection bound is the limiter's, wired here and demonstrated
// here: the second connection is refused under the limiter's own reason while
// the first is still held.
func TestTheDoorsConnectionBoundRefusesAndIsCountedByTheLimiter(t *testing.T) {
	refusals := &ertmpRefusalCounter{}
	accept, err := NewERTMPDoor(ERTMPDoorOptions{
		Keys: func() []ERTMPKey {
			return []ERTMPKey{{Channel: "one", Input: "main", App: "live", Key: []byte("the-key"),
				Digest: CredentialDigest([]byte("the-key"))}}
		},
		Limits: Limits{Connections: 1},
		Clock:  timing.NewScriptedClock(epoch),
		Report: refusals,
		Logger: slog.New(slog.DiscardHandler),
		Routes: newERTMPRouter(),
	})
	if err != nil {
		t.Fatalf("building the rtmp door: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a loopback rtmp door: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = accept(listener) }()

	// One connection that says nothing: it holds its slot through the whole
	// handshake deadline, which is what the bound is protecting.
	held, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	defer func() { _ = held.Close() }()

	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		second, err := net.Dial("tcp", listener.Addr().String())
		if err == nil {
			_ = second.Close()
		}
		if slices.Contains(refusals.counted(), "ertmp/"+RefusedConnections) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the door counted %v, want a %s refusal past its bound of one",
		refusals.counted(), RefusedConnections)
}

// The door's byte bound protects the parser, and it is wired to the bytes this
// transport actually reads (dev-163's limit-case table found it wired to nothing).
//
// **The refusal has to happen before the parse, which is why it is a reader and
// not a check.** The cost this bound protects is the cost of parsing — a
// publisher sending faster than its declared bitrate spends this node's CPU in
// gortmplib's message reader, not on the wire — so a bound applied after a
// message was decoded would be a bound that pays the cost it exists to refuse.
// It sits between the socket and ServerConn's own reader, which is the same
// place srt.go puts it (before the demux and before the meter) and the same
// place cmafread.go's budgetReader does.
//
// The clock is scripted and never advances, so the token bucket never refills:
// exactly BytesPerSecond bytes pass and the next read is refused. That makes
// these two tests arithmetic rather than timing, which is the only way a rate
// bound is worth asserting in a unit test at all.

// TestAPublisherOverTheDoorsByteBoundIsCutOffBeforeItIsParsed is the over case.
//
// A kilobyte does not cover the RTMP handshake, so the refusal lands during it
// and no publisher is ever routed — which is the strongest form of "the bytes
// never reached the producer": there was no producer, so no callback could have
// fired.
func TestAPublisherOverTheDoorsByteBoundIsCutOffBeforeItIsParsed(t *testing.T) {
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		limits: Limits{BytesPerSecond: 1024},
	})

	if err := publishERTMP(t, rig.listener.Addr(), "live", "the-key",
		ertmpFeed{frames: 100, stepMS: 40}); err == nil {
		t.Error("a publisher over the door's byte bound completed its publish")
	}

	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedBytes)

	// No publisher reached the branch, so nothing could have been mapped into a
	// MediaUnit: the refusal is upstream of OnDataH26x by construction and not
	// by a check somebody has to remember.
	select {
	case routed := <-rig.route.arrivals:
		routed.hangUp()
		t.Fatal("a publisher over the byte bound was routed to an input; the bound is upstream of " +
			"the parse and a publish that got this far had already been parsed")
	default:
	}
}

// TestAPublisherInsideTheDoorsByteBoundIsAdmitted is the inside case, and it is
// the half that would catch a bound wired the wrong way round: a reader that
// refused legitimate traffic, or one that counted the door's own handshake
// writes against the peer's budget, fails here rather than in production.
func TestAPublisherInsideTheDoorsByteBoundIsAdmitted(t *testing.T) {
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		tracks: []demux.TrackBinding{
			{ID: videoTrack, Kind: demux.KindVideo},
			{ID: audioTrack, Kind: demux.KindAudio},
		},
		limits: Limits{BytesPerSecond: 1 << 20},
	})

	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key",
			ertmpFeed{frames: 100, stepMS: 40, audio: true})
	}()

	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("a publish inside the door's byte bound was not admitted: %v", err)
	}
	defer func() { _ = open.close() }()

	units := drainERTMP(t, open, 20)
	if len(units) < 20 {
		t.Fatalf("a publish inside the bound produced %d units", len(units))
	}
	for _, counted := range rig.refusals.counted() {
		if counted == "ertmp/"+RefusedBytes {
			t.Errorf("a publish inside the door's byte bound was refused: %v", rig.refusals.counted())
		}
	}
}

// ertmpUncarriableASC is the AudioSpecificConfig dev-177 taught internal/paramsets
// to refuse: two bytes, object type 2 (AAC-LC) at 48 kHz with **channel
// configuration 0**, which says "the channel layout is in the bitstream" and is
// therefore a layout this build's audio cannot describe.
//
// The same two bytes are dev-177's own committed fuzz seed
// (internal/paramsets/testdata/fuzz/FuzzParamSets/aac-asc-with-no-channel-configuration),
// and mediacommon round-trips them exactly — Unmarshal gives ChannelConfig 0 and
// Marshal gives the two bytes back — so this is what an encoder sending it puts
// on the wire and not an approximation of it.
func ertmpUncarriableASC() *mpeg4audio.AudioSpecificConfig {
	return &mpeg4audio.AudioSpecificConfig{
		Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 48000, ChannelConfig: 0,
	}
}

// A sequence header internal/paramsets refuses is counted, not merely dropped
// (dev-178).
//
// The connection was always closed correctly: the error travelled bind →
// newERTMPProducer, which hangs up and releases the route.
// What was missing is the accounting — publisher.refuse is the only path that
// moves open_origin_ingest_refusals_total, and none of these three returns called
// it. An operator whose encoder sent HE-AAC saw the publish drop with no counter
// and no line saying why, which is the failure mode a door refusing by name
// exists to prevent.
//
// All three are asserted and not only the audio one dev-177 created, because the
// shape is the same in all three and a fix that counted one of them would leave
// the other two exactly as quiet.
func TestASequenceHeaderTheReaderRefusesIsCountedAtTheTrackGate(t *testing.T) {
	for _, no := range []struct {
		what  string
		codec codecs.Codec
		names string
	}{
		{
			what:  "an AAC config with no channel configuration",
			codec: &codecs.MPEG4Audio{Config: ertmpUncarriableASC()},
			names: "mp4a",
		},
		{
			what:  "an SPS no reader can size a picture from",
			codec: &codecs.H264{SPS: []byte{0x67, 0x00, 0x00}, PPS: ertmpTestPPS},
			names: "avc1",
		},
		{
			what:  "an HEVC sequence header with no VPS",
			codec: &codecs.H265{SPS: []byte{0x42, 0x01}, PPS: []byte{0x44, 0x01}},
			names: "hvc1",
		},
	} {
		t.Run(no.what, func(t *testing.T) {
			producer, counted := ertmpTrackGate(t)
			err := producer.bind([]*gortmplib.Track{{Codec: no.codec}})
			if err == nil {
				t.Fatalf("%s was admitted", no.what)
			}
			// The reader's own words reach the caller: an operator reading this
			// has to be able to act on it, and "the sequence header is bad" is
			// not something anyone can act on.
			if !strings.Contains(err.Error(), "sequence header") {
				t.Errorf("the refusal is %q and does not say it is about the sequence header", err)
			}
			// The reason is the CMAF-Ingest door's for this same fact, and it
			// was RefusedUnsupportedCodec until dev-180 — which is the label the
			// *other* door spends on a codec it has no packager for.
			if got := counted(); len(got) != 1 || got[0] != "ertmp/"+RefusedInitUnpackageable {
				t.Errorf("%s counted %v, want one %s — the connection was always dropped; the "+
					"counter is what was missing (dev-178)", no.what, got, RefusedInitUnpackageable)
			}
		})
	}
}

// And at the door, end to end: the publish is refused, counted, and no producer
// is ever built — so nothing downstream of the gate saw the track.
//
// **The publisher is routed, and it has to be.** The track gate is behind the
// handshake and runs on the *branch's* goroutine, inside newERTMPProducer, so
// the door's job is to hand the connection over and the refusal happens after
// it. What must never exist is a producer: the dial returns an error, so there
// is no session, no callback is ever wired, and no MediaUnit can be mapped.
// That is the assertion below, and it is the honest one for this gate — a test
// that demanded the publisher never reach the branch would be asserting that
// gate two is gate one.
//
// Audio only, because the audio config is the subject and a video track would
// only add a second thing that could refuse first.
func TestAPublisherWhoseAudioConfigTheReaderRefusesIsCountedAndNeverRouted(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: audioTrack, Kind: demux.KindAudio},
	})

	go publishERTMPAudio(t, rig.listener.Addr(), ertmpUncarriableASC())

	// The dial is what runs the gate, and it fails: no session, so no producer
	// and no callback.
	open, err := rig.open(t.Context())
	if err == nil {
		_ = open.close()
		t.Fatal("a publish whose AudioSpecificConfig no reader here can use produced a session")
	}
	if !strings.Contains(err.Error(), "sequence header") {
		t.Errorf("the dial failed with %q, want the sequence header named", err)
	}

	waitForERTMPRefusal(t, rig, "ertmp/"+RefusedInitUnpackageable)
}

// publishERTMPAudio publishes one AAC track under config to the rig's routing
// pair, for four seconds of frames: twice gortmplib's analyze period, so the
// reader reaches its tracks and the gate runs at all. A nil config publishes no
// track and leaves as soon as the publish is accepted. Every failure is the
// ordinary end, since the door is expected to refuse what this sends.
func publishERTMPAudio(t testing.TB, addr net.Addr, config *mpeg4audio.AudioSpecificConfig) {
	target, err := url.Parse("rtmp://" + addr.String() + "/live#the-key")
	if err != nil {
		return
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		return
	}
	defer client.Close()
	if config == nil {
		return
	}

	audio := &gortmplib.Track{Codec: &codecs.MPEG4Audio{Config: config}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{audio}}
	if err := writer.Initialize(); err != nil {
		return
	}
	for frame := 0; frame < 200; frame++ {
		at := time.Duration(frame) * 20 * time.Millisecond
		if err := writer.WriteMPEG4Audio(audio, at, bytes.Repeat([]byte{0x21}, 16)); err != nil {
			return
		}
	}
}

// publishERTMPUntil publishes video frames to the door until done closes or a
// write fails, which is what a test needs when the *incumbent* is the fixture:
// a publisher that runs out of frames stops being an incumbent, and a door that
// then admits the next publisher as a fresh publish is a door behaving
// correctly while the test measures nothing (dev-174).
//
// A write failure is the ordinary end and is not reported: once a replacement
// has taken the route, this publisher's connection has been hung up and its
// next write is supposed to fail.
func publishERTMPUntil(t *testing.T, addr net.Addr, app, key string, done <-chan struct{}) {
	t.Helper()

	target, err := url.Parse("rtmp://" + addr.String() + "/" + app + "#" + key)
	if err != nil {
		return
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		return
	}
	defer client.Close()

	video := &gortmplib.Track{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{video}}
	if err := writer.Initialize(); err != nil {
		return
	}

	for frame := 0; ; frame++ {
		select {
		case <-done:
			return
		default:
		}
		at := time.Duration(frame) * 40 * time.Millisecond
		au := [][]byte{ertmpSliceNAL(byte(frame))}
		if frame%25 == 0 {
			au = [][]byte{ertmpIDRNAL(byte(frame))}
		}
		if err := writer.WriteH264(video, at, at, au); err != nil {
			return
		}
	}
}
