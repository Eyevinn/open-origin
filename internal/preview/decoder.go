package preview

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/hi264/pkg/decoder"
	hevcdecoder "github.com/Eyevinn/hi265/pkg/decoder"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Options are the decoder's dependencies. Every one is passed in: nothing here
// constructs a clock or a registry, so a test drives the same object the process
// does.
type Options struct {
	// Cells is the table internal/channel writes IDRs into.
	Cells *Cells

	// Budget is MON-4's hard limit on one decode. New refuses a zero field:
	// there is no value that means "no limit".
	Budget Budget

	// Cadence is how often a channel's preview may cost a decode (MON-4,
	// ADR-0010's "~10 s"). A request inside the window is answered from the
	// cached picture and provokes no decode at all, so the cost of
	// `/preview.jpg` is a function of the number of channels and this number —
	// never of how many operators, dashboards, or scrapers are pointed at it.
	// New refuses zero.
	Cadence time.Duration

	// Clock is what the cadence window and the decode deadline are measured on,
	// so a test can step past either without sleeping — see hardened.
	Clock timing.Scheduler
}

// Picture is one answer to `/preview.jpg`.
type Picture struct {
	// Bytes is the encoded JPEG.
	Bytes []byte

	// At is when the media path delivered the access unit this was decoded from
	// — the age of the *picture*, not of the cached copy of it.
	At time.Time

	// Decoded is whether this call made the one attempt on these bytes, rather
	// than answering from the channel's cached answer. Every outcome of that
	// attempt sets it, failures included, and so do the two that refuse before
	// any decode runs: an `unsupported` codec and a `budget` refusal while
	// waiting for the permit. A caller that acts on a failure once per attempt,
	// not once per request, reads it (#1139).
	Decoded bool
}

// Decoder is MON-4's hardened decode path and the only thing that reads the
// preview cells.
//
// The four properties MON-4 names are each structural here, which is the whole
// reason this type exists rather than a function in internal/monitor:
//
//   - One decode per channel, held by that channel's capacity-one permit. Not a
//     mutex and a comment: a token that a goroutine takes and returns is a thing
//     a reviewer can count, and decoder_test.go counts it at runtime through the
//     work seam. No permit is shared between channels, so one channel's slow
//     decode never refuses another's (user decision on #1604); what bounds the
//     node's decode work is the cadence and the deadline per channel, and
//     admission's per-channel unit for a thumbnails channel (ADR-0010 O6).
//   - A deadline and a pixel budget, the second of them applied to the
//     sequence parameter set before any slice is decoded (budget.go).
//   - A recover on the decoding goroutine's own boundary, so a panic inside
//     hi264 becomes a counted, skipped decode and never reaches the HTTP handler,
//     the channel, or the process.
//   - Skip-on-error with no retry: a failed decode marks *those bytes* tried and
//     the same access unit is never decoded again.
type Decoder struct {
	cells *Cells
	clock timing.Scheduler

	// limits is the cadence and the budget, swapped whole by SetLimits when a
	// reload changes the document's preview block (#534). JPEG loads it once, so
	// a decode finishes on the budget it started with and never on half of each.
	limits atomic.Pointer[limits]

	decodes  prometheus.Counter
	failures *prometheus.CounterVec
	duration prometheus.Histogram

	mu    sync.Mutex
	state map[api.ChannelID]*attempt

	// work is the decode itself, behind a field so that the tests of the
	// machinery around it — the token, the deadline, the recover, the skip —
	// can drive a decode that hangs, panics or fails on demand without having to
	// craft a bitstream that does. Production is decodeByCodec and nothing sets
	// it otherwise outside this package.
	//
	// One field and not one per codec. Which decoder runs is a property of the
	// access unit and is settled inside decodeByCodec; what this seam stands for
	// is "the work", singular, because every property the machinery around it
	// promises — one permit per channel, one deadline, one recover, one decode
	// per poison IDR — is a property of the channel rather than of a codec, and a seam
	// per codec would be four places for one of them to be forgotten.
	work func(*IDR, Budget) ([]byte, error)

	// picture is the same seam for Image, the decode-to-image half a thumbnail
	// tile is made from (#479). Production is pictureByCodec, which is also what
	// work's production encodes, so the decoder behind both is one function.
	//
	// It is a second seam, and that does not reopen the argument above: the
	// permit, the deadline and the recover are not per seam but in hardened,
	// which both entry points run their work through, so there is still one
	// place each property is kept. It is a second field rather than a generic
	// one because work's signature is what the tests of `/preview.jpg` drive it
	// through, and those tests do not change.
	picture func(*IDR, Budget) (*image.NRGBA, error)
}

// limits is what SetLimits swaps: the two knobs a document's preview block sets,
// with the defaults already applied.
type limits struct {
	cadence time.Duration
	budget  Budget
}

// attempt is one channel's cached answer and what it was decoded from.
type attempt struct {
	// answered is when the cached answer was produced, on the injected clock.
	// Zero means no request has been answered yet.
	answered time.Time

	// tried is the IDR.Seq of the last access unit a decode was *started* on. It
	// is written before the decode runs, so a panic, a timeout and a plain error
	// all leave the same mark: MON-4's rule is that a failed decode marks those
	// bytes tried, and bytes that hung the decoder are the ones it matters most
	// for.
	tried uint64

	// answered above says when; this says whether. The two are not the same
	// question, because tried is written before the decode and answered is
	// written after it — so between those two instants a second caller finds an
	// access unit already marked tried and a cached answer that does not exist
	// yet. Without this flag that caller would be handed the zero Picture with a
	// nil error, which the HTTP surface would serve as a 200 with an empty body:
	// an operator shown a blank image for a channel that is working.
	have bool

	picture Picture
	err     error

	// permit is the channel's one decode permit, which its `/preview.jpg`
	// decodes and its thumbnail tiles share (#1604). It is taken by the caller
	// and released by the decoding goroutine, never the other way round: a
	// caller that has given up on a slow decode must not let a second one start
	// beside it, and the goroutine is the only thing that knows the first has
	// actually stopped. A decode still running when Forget drops the attempt
	// returns the permit it took.
	permit chan struct{}
}

// errDecodeInFlight is what a second caller gets while the first one's decode of
// the same access unit is still running. It is a refusal and not a wait: waiting
// would queue callers behind a decode that may be about to hit its deadline, and
// the next cadence tick is a few seconds away with an answer for everybody.
var errDecodeInFlight = &Failure{
	Reason: ReasonBudget,
	Detail: "a decode of this channel's newest access unit is already running",
}

// errCancelled is the caller giving up before there was a picture: a browser
// navigating away from the operator page, a scrape that timed out, an operator
// closing the tab.
//
// It is the one failure this package neither counts nor caches, and the reason is
// that it is the only one that is not a fact about the bytes. Everything else
// JPEG records is something the next caller would find out for itself; a
// cancellation is something one caller did. Counting it would move
// failures_total{reason="budget"} when somebody closes a tab, and caching it
// would answer every other caller — and the operator page, through Status — with
// "the request was cancelled" for the rest of the cadence period, about a request
// that was not theirs.
//
// It is deliberately not a Failure. A Failure carries a MON-12 label, and there
// is no label for this because there is no series it belongs in.
//
// The tried mark is left standing, which is the half that is not an oversight.
// Rolling it back would be the generous reading — the decode was never finished
// for anybody, so let the next tick try again — and it is the one thing here that
// would be unsafe. The cadence window is what bounds this node's decode load, and
// a cancellation refreshes neither the window nor the answer; a caller that
// cancelled in a loop would then drive one decode per request over the channel's
// permit, which is the abuse case MON-4's throttle exists to close. So the
// bytes stay marked, and until the cell moves this channel answers
// errDecodeInFlight — true while the goroutine is still on them, and a 503 an
// operator retries either way once it is not.
var errCancelled = errors.New("preview: the request was cancelled")

func cancelled(where string) error { return fmt.Errorf("%w %s", errCancelled, where) }

// New builds the node's decoder. There is one per process, holding one decode
// permit per channel: two of these would be two permits for each channel.
func New(o Options) *Decoder {
	if o.Clock == nil {
		o.Clock = timing.SystemClock{}
	}
	d := &Decoder{
		cells:   o.Cells,
		clock:   o.Clock,
		state:   map[api.ChannelID]*attempt{},
		work:    decodeByCodec,
		picture: pictureByCodec,
		decodes: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "preview",
			Name:      "decodes_total",
			Help:      "Preview decodes actually run, which is at most one per channel per cadence period.",
		}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "preview",
			Name:      "failures_total",
			Help:      "Preview decodes refused or failed, by channel and cause.",
			// reason has four possible values and nothing from the bitstream,
			// which is attacker-controlled. channel is an id MON-12 bounds and
			// validates, of a channel the node runs: monitor answers 404 for any
			// other before asking, and Forget drops its series (#1604).
		}, []string{"channel", "reason"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "open_origin",
			Subsystem: "preview",
			Name:      "decode_duration_milliseconds",
			Help:      "Time one preview decode took, whether it succeeded or failed.",
			// The interesting region is the tens-to-hundreds of milliseconds a
			// real intra frame costs, with the top bucket at the default budget
			// so an overrun is visible as the +Inf bucket filling.
			Buckets: []float64{10, 25, 50, 100, 250, 500, 1000, 2000},
		}),
	}
	d.SetLimits(o.Cadence, o.Budget)
	return d
}

// SetLimits replaces the cadence and the budget, and is safe beside JPEG and
// Status. Every generation's install calls it (#534), so a reload that changes
// the preview block applies it to the next request. A decode already running
// finishes under the budget it started with, and a picture already cached is
// judged against the new cadence from now on.
//
// It panics on a cadence, deadline or pixel budget that is not positive, as New
// does through it. The loader refuses each (checkDurations, preview.cue's
// maxPixels floor), so a zero here is a caller that passed no preview block, and
// a zero cadence would otherwise make every request a decode.
func (d *Decoder) SetLimits(cadence time.Duration, budget Budget) {
	if cadence <= 0 || budget.Deadline <= 0 || budget.MaxPixels <= 0 {
		panic(fmt.Sprintf("preview: cadence %s, deadline %s and maxPixels %d must all be positive: "+
			"pass the document's preview block", cadence, budget.Deadline, budget.MaxPixels))
	}
	d.limits.Store(&limits{cadence: cadence, budget: budget})
}

// Forget drops a channel's cached answer, beside Cells.Forget for the same
// channel (hub.Options.Forget, #572), so the table of answers is the size of the
// channels the node runs rather than of every id it was ever asked for (#579). A
// decode still running for it writes into an attempt nothing reads, and its
// failure is not counted (fail).
func (d *Decoder) Forget(channel api.ChannelID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.state, channel)
	d.failures.DeletePartialMatch(prometheus.Labels{"channel": string(channel)})
}

// attemptOf is channel's attempt, made on first use. d.mu must be held.
func (d *Decoder) attemptOf(channel api.ChannelID) *attempt {
	state := d.state[channel]
	if state == nil {
		state = &attempt{permit: make(chan struct{}, 1)}
		d.state[channel] = state
	}
	return state
}

// Collectors are the series this decoder exports, for the registry
// internal/monitor owns.
func (d *Decoder) Collectors() []prometheus.Collector {
	return []prometheus.Collector{d.decodes, d.failures, d.duration}
}

// JPEG answers one request.
//
// The order of the three refusals is the design. The cadence window is checked
// first, so a burst of requests inside one period costs nothing at all — not a
// lock held across a decode, not a queued decode, nothing. The cell is read next,
// so a channel with no picture yet is a cheap ErrNoIDR. The tried mark is checked
// last, and it is what turns a permanently malformed IDR into exactly one decode:
// the bytes that failed are never handed to the decoder a second time, and the
// next cadence tick looks at whatever the cell holds *then*.
//
// Every answer this reaches is recorded as the channel's, failures included,
// with one exception: a cancellation belongs to the caller that cancelled and is
// neither counted nor cached (errCancelled).
func (d *Decoder) JPEG(ctx context.Context, channel api.ChannelID) (Picture, error) {
	current := d.limits.Load()
	d.mu.Lock()
	state := d.attemptOf(channel)

	if state.have && d.clock.Since(state.answered) < current.cadence {
		picture, err := state.picture, state.err
		d.mu.Unlock()
		return picture, err
	}

	latest := d.cells.Latest(channel)
	if latest == nil {
		state.answer(d.clock.Now(), Picture{}, ErrNoIDR)
		d.mu.Unlock()
		return Picture{}, ErrNoIDR
	}

	if latest.Seq == state.tried {
		// These exact bytes have already been through the decoder once. The
		// window is refreshed so the *next* tick asks again, but nothing is
		// decoded now: MON-4's no-retry-loop rule is that a malformed access
		// unit costs one decode while it is the newest one, not one per tick.
		if !state.have {
			// The first caller is still inside the decode of these very bytes.
			d.mu.Unlock()
			return Picture{}, errDecodeInFlight
		}
		state.answered = d.clock.Now()
		picture, err := state.picture, state.err
		d.mu.Unlock()
		return picture, err
	}
	state.tried = latest.Seq
	d.mu.Unlock()

	image, err := hardened(ctx, d, channel, state, latest, current.budget, d.work, true)
	if errors.Is(err, errCancelled) {
		// Neither cached nor counted, and the cadence window is not refreshed
		// either: see errCancelled. The next caller asks the same question of
		// the same cell and gets its own answer.
		return Picture{}, err
	}

	picture := Picture{}
	if err == nil {
		picture = Picture{Bytes: image, At: latest.At}
	}

	d.mu.Lock()
	state.answer(d.clock.Now(), picture, err)
	d.mu.Unlock()

	// The cached copy keeps Decoded false, so only this caller sees it set.
	picture.Decoded = true
	return picture, err
}

// Status is what `/preview.jpg` would answer for this channel, without decoding
// anything: nil when a picture is expected, and otherwise the same error JPEG
// would have returned.
//
// It exists because a page that renders every channel's preview as a bare
// <img> teaches an operator to ignore a broken-image icon, and 422 and 503 are
// both *normal* answers on a healthy node — a channel that started two seconds
// ago has no IDR, and an HEVC channel never will (ADR-0010, ADR-0014). Each
// needs its own sentence on the page, and a page cannot write one from a status
// code it never sees.
//
// It takes no permit, runs no decode and starts no cadence window, which is the
// property that makes it safe to call once per channel per page render. That
// costs it one thing, stated rather than hidden: for a channel whose cadence
// window has expired it can only say that the *bytes* are decodable, not that
// the decode will succeed. A decode that then fails leaves the <img> broken for
// one refresh, and the page's next render reads the cached failure here and
// explains it. The alternative — decoding from the page render — would put the
// channel's decode permit on the page's critical path and answer the same
// question a refresh later anyway.
func (d *Decoder) Status(channel api.ChannelID) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	// The cached answer first, for the reason JPEG checks it first: inside the
	// cadence window it *is* the answer, including when it is a failure.
	if state := d.state[channel]; state != nil && state.have && d.clock.Since(state.answered) < d.limits.Load().cadence {
		return state.err
	}
	latest := d.cells.Latest(channel)
	if latest == nil {
		return ErrNoIDR
	}
	return supported(latest.Codec)
}

// Image decodes one of channel's access units to a picture, for a thumbnail
// tile (PKG-12, #479), under the whole of MON-4's boundary: the channel's decode
// permit, the pixel budget read off the sequence parameter set before any slice,
// the deadline, and the recover. It runs through hardened, the same code JPEG's
// decode does, so a channel's tile and its preview can never decode at once.
//
// What it does not share with JPEG is everything about a channel, and each
// difference is deliberate:
//
//   - The caller hands it the access unit. There is no cell, no cadence window
//     and no cached answer, because a tile is one grid position's picture and
//     not the newest one.
//   - Skip-on-error is the caller's, and it holds by construction: Image never
//     retries, and the thumbnail stage asks once per position, so a malformed
//     IDR costs one decode and one blank tile.
//   - It moves none of the open_origin_preview_* series (decided on #479). Those
//     keep meaning `/preview.jpg`, as their help text says; tile failures are
//     counted by the thumbnail stage under the same Reason values.
//
// The budget is the one SetLimits last stored, read once, as JPEG reads it.
func (d *Decoder) Image(ctx context.Context, channel api.ChannelID, idr *IDR) (*image.NRGBA, error) {
	budget := d.limits.Load().budget
	d.mu.Lock()
	state := d.attemptOf(channel)
	d.mu.Unlock()
	return hardened(ctx, d, channel, state, idr, budget, d.picture, false)
}

// answer records a channel's cached answer. Picture and error are written
// together with the flag that says one exists, because "there is an answer" and
// "this is the answer" being separate assignments is exactly how the empty 200
// above became possible.
func (a *attempt) answer(at time.Time, picture Picture, err error) {
	a.answered, a.picture, a.err, a.have = at, picture, err, true
}

// hardened runs one unit of work under the whole of MON-4's budget, for either
// entry point: JPEG's work, which produces bytes, and Image's, which produces a
// picture, behind channel's permit. counted says whether it moves the
// open_origin_preview_* series, which only `/preview.jpg`'s decodes do (see Image).
//
// The deadline is a one-shot ticker on the injected clock, as the cadence is
// (user decision, 2026-11-09, #1433). On the node that clock is the real one, so
// the deadline still bounds real compute; under a scripted clock a test fires it
// by advancing, and a decode's verdict no longer depends on how fast the machine
// running the test is. The 2 s default keeps its measured derivation (budget.go).
//
// One deadline covers the whole attempt — the wait for the permit and the
// decode behind it — so a request can never take longer than the budget however
// busy the channel is. When it expires the caller stops waiting and the
// goroutine keeps the permit until it actually returns. That is the deliberate
// trade: a decode that overran cannot be joined by a second one, so the worst
// case is that this channel's previews and tiles stop until the first finishes,
// with the budget counter saying so, and never that a stuck decode is
// multiplied by every request behind it. Nothing in the media path is touched
// either way.
func hardened[T any](ctx context.Context, d *Decoder, channel api.ChannelID, state *attempt,
	latest *IDR, budget Budget, work func(*IDR, Budget) (T, error), counted bool,
) (T, error) {
	var none T
	permit := state.permit
	fail := func(err error) error {
		if !counted {
			return err
		}
		return d.fail(channel, state, err)
	}

	// Before the permit, not behind it. A codec with no in-process decoder is a
	// standing answer, and standing answers must not queue behind the channel's
	// decode slot on every cadence tick.
	if err := supported(latest.Codec); err != nil {
		return none, fail(err)
	}

	deadline := d.clock.NewTicker(budget.Deadline)
	defer deadline.Stop()

	select {
	case permit <- struct{}{}:
	case <-ctx.Done():
		return none, cancelled("waiting for the channel's decode permit")
	case <-deadline.Ticks():
		return none, fail(failed(ReasonBudget,
			"another decode held the channel's decode permit for the whole %s budget", budget.Deadline))
	}

	done := make(chan outcome[T], 1)
	go func() {
		// LIFO, so this runs last: the permit is returned only once the
		// goroutine has genuinely stopped, panic included.
		defer func() { <-permit }()

		// Counted where the work starts and not where the caller collects it: a
		// decode that overran the deadline still ran, and a counter that only
		// saw the ones somebody waited for would under-report exactly the case
		// this budget exists for.
		if counted {
			d.decodes.Inc()
		}

		defer func() {
			if recovered := recover(); recovered != nil {
				// The panic ends here and nowhere else. It does not reach the
				// HTTP handler, it does not reach the channel, and it does not
				// take the node down; it becomes a counted, skipped decode.
				failure := failed(ReasonPanic, "the decoder panicked: %v", recovered)
				failure.Codec = latest.Codec
				done <- outcome[T]{err: failure}
			}
		}()

		started := time.Now()
		result, err := work(latest, budget)
		if counted {
			d.duration.Observe(float64(time.Since(started)) / float64(time.Millisecond))
		}
		// Buffered, so this send cannot block even when the caller gave up on
		// the deadline and stopped listening. An unbuffered channel here would
		// leak the goroutine and the permit with it.
		done <- outcome[T]{result: result, err: err}
	}()

	select {
	case result := <-done:
		if result.err != nil {
			return none, fail(result.err)
		}
		return result.result, nil
	case <-ctx.Done():
		return none, cancelled("while the decode ran")
	case <-deadline.Ticks():
		return none, fail(failed(ReasonBudget,
			"the decode did not finish inside the %s budget", budget.Deadline))
	}
}

type outcome[T any] struct {
	result T
	err    error
}

// fail counts a `/preview.jpg` failure under its channel and bounded reason and
// returns the error unchanged. Anything that is not one of this package's
// Failures is counted as a decode error rather than given a label of its own,
// because the label set is closed. A failure whose attempt Forget has dropped
// is not counted: the decode outlived its channel, and counting it would export
// the removed channel's series again for the life of the process.
func (d *Decoder) fail(channel api.ChannelID, state *attempt, err error) error {
	reason := ReasonDecode
	var failure *Failure
	if errors.As(err, &failure) {
		reason = failure.Reason
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state[channel] == state {
		d.failures.WithLabelValues(string(channel), string(reason)).Inc()
	}
	return err
}

// decoderFor is the codec selection, and it is the single list this package keeps
// of which codecs it can decode. supported reads it to answer before the permit
// is taken; pictureByCodec reads it to do the work behind the permit. A codec
// with no entry has no in-process decoder, which is a standing answer rather than
// a failure of these bytes.
//
// Returning the function rather than a bool is what keeps the two readers
// honest: there is no way to be in the gate's list and absent from the work's.
func decoderFor(codec api.CodecID) func(*IDR, Budget) (*image.NRGBA, error) {
	switch codec {
	case api.CodecAVC:
		return pictureAVC
	case api.CodecHEVC:
		return pictureHEVC
	default:
		return nil
	}
}

// decodeByCodec is what the work seam holds in production: the picture for the
// access unit's own codec, encoded as `/preview.jpg`'s JPEG.
func decodeByCodec(latest *IDR, budget Budget) ([]byte, error) {
	return encoded(pictureByCodec(latest, budget))
}

// pictureByCodec is what the picture seam holds in production, and what
// decodeByCodec encodes: the decoder for the access unit's own codec.
//
// The selection is made here, inside the goroutine that carries the deadline and
// the recover, rather than where the permit is taken. That is deliberate — every
// hardened property has to hold for whichever decoder runs, and a selection made
// outside the boundary would be a line of code the boundary does not cover.
func pictureByCodec(latest *IDR, budget Budget) (*image.NRGBA, error) {
	decode := decoderFor(latest.Codec)
	if decode == nil {
		// Unreachable through JPEG and Image, which ask supported before the
		// permit, and reachable through a direct call: the fuzz target drives
		// this seam, and so does anything that constructs an IDR by hand.
		return nil, noDecoderFor(latest.Codec)
	}
	return decode(latest, budget)
}

// encoded is the second step of `/preview.jpg`'s work: the picture the first
// step decoded, as JPEG, or the first step's failure unchanged.
func encoded(picture *image.NRGBA, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	return writeJPEG(picture)
}

// pictureAVC is the work for an AVC channel: admit the bytes under the budget,
// reconstruct one frame, render it.
//
// A fresh hi264 decoder per call, deliberately. It carries parameter-set maps and
// a reference frame, and reusing one across channels would let a crafted stream on
// one channel decide how another channel's picture is reconstructed — for the sake
// of an allocation that is a rounding error beside the frame it produces.
//
// DecodeAVC and not DecodeIDRAVC: the second decodes *every* IDR in the buffer and
// appends a frame for each, so a crafted access unit carrying a thousand slices
// would allocate a thousand pictures inside a budget that only measured one. The
// first returns after the first IDR, which is the only one a preview wants anyway.
func pictureAVC(latest *IDR, budget Budget) (*image.NRGBA, error) {
	sample, _, err := budget.admit(latest)
	if err != nil {
		return nil, err
	}

	picture, err := decoder.New().DecodeAVC(sample)
	if err != nil {
		return nil, failed(ReasonDecode, "decoding the access unit: %s", err)
	}
	if picture == nil {
		return nil, failed(ReasonDecode, "the decoder returned no picture and no error")
	}
	return pictureOf(picture, colourOf(latest)), nil
}

// pictureHEVC is the same work for an HEVC channel, under the same four
// properties and in the same order: the permit is already held, the budget is
// read off the sequence parameter set before any slice is touched, the deadline
// and the recover are on the goroutine this runs on, and these bytes are already
// marked tried.
//
// A fresh hi265 decoder per call, for pictureAVC's stated reason and one more of
// its own. It carries VPS, SPS and PPS maps keyed by id and a reference frame,
// so reusing one across channels would let a crafted stream on one channel decide
// how another's picture is reconstructed; and a parameter set that arrived on a
// previous access unit would silently stand in for one this access unit does not
// carry, which is exactly the case admit refuses to decode.
//
// DecodeNALUs and not an Annex-B call: the cell holds an access unit framed in
// four-byte length prefixes, admit has already walked it into NAL units, and
// converting to a byte stream and back would hand hi265 bytes the budget never
// measured. The NAL list starts with the epoch's parameter-set records because
// framedSample puts them there, which is what DecodeNALUs needs and why the cell
// is unchanged for HEVC.
//
// One frame comes back because admit refused anything declaring more than one
// picture; frames[0] is therefore the picture, not the first of several.
func pictureHEVC(latest *IDR, budget Budget) (*image.NRGBA, error) {
	_, nalus, err := budget.admit(latest)
	if err != nil {
		return nil, err
	}

	frames, err := hevcdecoder.New().DecodeNALUs(nalus)
	if err != nil {
		return nil, failed(ReasonDecode, "decoding the access unit: %s", err)
	}
	if len(frames) == 0 || frames[0] == nil {
		return nil, failed(ReasonDecode, "the decoder returned no picture and no error")
	}
	return hevcPictureOf(frames[0], colourOf(latest)), nil
}

// UnsupportedCodec reports whether an error is a picture no decoder here can
// reconstruct, which is the one failure the HTTP surface answers differently:
// 422, naming what is unsupported, because no retry and no restart will change
// the answer (ADR-0010, ADR-0014).
func UnsupportedCodec(err error) bool {
	var failure *Failure
	return errors.As(err, &failure) && failure.Reason == ReasonUnsupported
}
