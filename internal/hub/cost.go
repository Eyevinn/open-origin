package hub

import (
	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
)

// The cost model (OPS-1). Admission used to count channels, and a count says
// that a four-rung HDR ladder behind three inputs is one channel exactly as a
// single-track SD channel behind one is. That is not a rounding error: it is the
// difference between a node that is comfortable and a node that is thrashing,
// and it grows with every epic that makes a channel able to cost more.
//
// So a channel is priced instead. Weigh turns a ChannelConfig into units, the
// node's budget is node.maxUnits, and a channel that does not fit is refused
// over_budget with the three numbers rather than admitted and left to degrade
// silently — "rejection, not silent degradation" is OPS-1's own phrase.
//
// Three properties hold here and are worth stating because each one is a thing
// the alternatives got wrong:
//
//   - Weigh is pure. It reads the ChannelConfig it is handed and nothing else —
//     no clock, no hub state, no node configuration — so its test is a table and
//     two nodes given the same document agree about what it costs.
//   - No weight number is written anywhere else. The runbook's capacity table is
//     rendered from these constants by cost_test.go's weightTable, and the test
//     around it fails when the committed table disagrees with them — so
//     calibration moves numbers here and pastes what the failure prints, rather
//     than starting a doc sweep.
//   - The units are fluxpackr's own and are not seconds, bytes or cores. They
//     are an ordering over channel shapes: what they have to get right is that a
//     channel costing twice another one weighs about twice as much.
const (
	// Calibrated in task #147 on 2026-09-14, and calibrated in one dimension
	// only. Read this before changing a number.
	//
	// What was measured: `make scale-load` at the epic tip 99ecc1d, on an
	// arm64 Mac, h264_videotoolbox, one 640x360/25 encoder fanned out by
	// hack/tsfeed/legrelay.py. Twenty channels settled at 275.2 MB RSS
	// (0.0048 cores each, 32 fds, 214 goroutines); fifty reached 730.6 MB and
	// were *still climbing* at the eight-minute budget (0.0039 cores each, 62
	// fds, 513 goroutines) — "still climbing" by the settle rule of the day,
	// which could not end a wait on a process that plateaus at its own peak and
	// hands no pages back, and which #150 has since given a second exit and a
	// twelve-minute budget; the fifty-channel figure stays a floor until a lane
	// re-runs under the new one. The fifty-first was refused over_budget
	// {14, 700, 700} — the lane's generated document raises maxChannels to 51 to
	// get that answer, because Admission.Admit reads the count before the budget
	// and a node at the shipped maxChannels: 50 refuses the fifty-first
	// at_capacity without ever consulting maxUnits (admission.go).
	//
	// What that calibrates: the anchor, and nothing else. Every channel that
	// lane runs is the *same* shape — one 3 Mbit/s video track, one audio
	// track, one UDP input, which is ReferenceChannelUnits exactly — so it
	// measures one point in the space these constants order. It says that a
	// reference channel costs roughly 11-13 MB of marginal RSS and four
	// thousandths of a core on that machine, above a node floor of 50-75 MB,
	// and therefore that the shipped defaults (maxChannels 50, maxUnits 700 =
	// fifty reference channels) are sized for a machine with about a gigabyte
	// to spare rather than for one with sixteen.
	//
	// What it does NOT calibrate: every ratio below. Nothing in this lane runs
	// a large video track beside a small one, or an RTP input beside a UDP one,
	// so no measurement here can say whether weightVideoLarge really is four
	// times weightVideoSmall. Those numbers are unchanged from the provisional
	// block, and they are unchanged deliberately: a ratio moved without
	// evidence is worse than a ratio that is honest about being a considered
	// guess. What would settle them is a load lane that runs a *mixed*
	// document — the same channel count at several shapes, compared — which is
	// a lane this repository does not have and which no requirement has yet
	// asked for.
	//
	// Two things stay true whatever the ratios turn out to be, and they are the
	// properties worth protecting: the terms that exist, and that a channel
	// costing twice another one should weigh about twice as much. The units are
	// fluxpackr's own and are not seconds, bytes or cores.
	//
	// One measured caution about the anchor: RSS at fifty channels did not
	// settle inside the lane's budget, where it settled comfortably at twenty,
	// and the fifty-channel figure is therefore a floor. Per-channel RSS is not
	// linear in the channel count on this machine — the fifty-channel point
	// sits above the line through the twenty-channel point and a positive
	// intercept — so maxUnits sized from a twenty-channel measurement will be
	// optimistic at fifty. See docs/internal/archive/m3-node-at-scale-verification.md.

	// weightChannelBase is what a channel costs before any track or input: the
	// supervisor and its restart bookkeeping, the timeline and store
	// bookkeeping, the manifest renderers, the per-channel health cell. A
	// channel with no inputs weighs exactly this rather than zero, because a
	// configured channel with nothing to ingest still occupies all of it.
	//
	// Unmeasured as a *share*: the lane cannot separate this term from the
	// track and input terms, because every channel it runs has one of each.
	weightChannelBase = 4

	// The per-video-track term, bucketed by the bandwidth the track declares.
	//
	// It is bucketed by bandwidth and deliberately not by Track.Resolution, and
	// the reason is not preference. Resolution is documented as read only by the
	// cold start and "empty in the ordinary case"
	// (internal/config/channel.go) — config.formatLeaves exists precisely to
	// record it as a *missing* leaf for the channels that do not declare a
	// format — so a weight bucketed on it would put almost every real channel in
	// the cheapest class and the model would understate exactly the nodes it
	// exists to protect. Bandwidth is required by the schema (#Track in
	// internal/config/schema/input.cue) and is what the manifest already states.
	//
	// The names are the bitrate band and not a resolution class, because the two
	// do not always agree: a 1.8 Mbit/s 720p rendition of a ladder lands in the
	// small bucket, which is right — what the node pays for is bytes through the
	// packager, the store and the origin, not pixels. If a future epic makes
	// resolution mandatory, weightForTrack is the one place to change.
	//
	// Unmeasured ratios. `make scale-load` runs every channel at 3 Mbit/s, which
	// is weightVideoMedium, so the run that calibrated the anchor never priced a
	// small or a large track at all. The 1:2:4 progression is a considered guess
	// and is owed a mixed-document load lane, which nothing has yet asked for.
	weightVideoSmall  = 4
	weightVideoMedium = 8
	weightVideoLarge  = 16

	// The bucket boundaries, in bits per second: below the first is small, below
	// the second is medium, and from there up is large.
	videoMediumFloorBits = 2_500_000
	videoLargeFloorBits  = 9_000_000

	// weightAudio is one audio track. It is small beside a video rendition and
	// not zero: an audio track is its own packager, its own store partition and
	// its own set of segments on the grid.
	//
	// Unmeasured as a ratio, for weightChannelBase's reason: every channel the
	// load lane runs has exactly one audio track, so nothing separates its cost
	// from the video track's or from the floor.
	weightAudio = 1

	// weightThumbnails is a channel with thumbnails: true, which decodes its
	// video IDRs into an image track (PKG-12). It is per channel and not per
	// rendition, because the thumbnails come from one video variant.
	//
	// **Measured by #485**, and the measurement is the provisional unit O6 set
	// (accepted 2026-09-30). The sitting: 2026-10-14, one machine, nothing else
	// running (a Mac15,6, 11 cores, 36 GiB; macOS 27.0.1, Go 1.26.7, ffmpeg 9.0.1),
	// `make calibrate-weights CALIBRATE_TRANSPORT=udp` at one and twenty
	// channels with and without CALIBRATE_THUMBNAILS=1, three runs of the four
	// arms, interleaved. The feed is one GOP-d 720p25 libx264 encode copied to
	// every channel, so each thumbnails channel decodes one 720p IDR into a
	// 320x180 tile every ten seconds. As slopes between the two channel counts,
	// and the thumbnails term as (thumbnails slope − udp slope) ÷ udp slope:
	//
	//	run   udp cores   +thumbs cores   ÷udp     udp RSS   +thumbs RSS   ÷udp
	//	1     0.006772     0.008570       0.266   26.04 MB    38.88 MB     0.493
	//	2     0.006798     0.008816       0.297   25.79 MB    37.26 MB     0.445
	//	3     0.006680     0.008509       0.274   25.95 MB    37.79 MB     0.456
	//
	// Means 0.279 (CPU, sd 0.013) and 0.465 (RSS, sd 0.021). Run 3's
	// twenty-channel thumbnails arm did not settle its RSS, so its 37.79 MB and
	// 0.456 are floors. The evidence is in fluxpackr-evidence, under
	// waves/2026-10-13-epic477/calibration-485.
	//
	// The weight follows the input terms' convention (srt measured 2.21 and got
	// 2): a ratio against the reference transport's arm, the udp channel,
	// priced like an input term, rounded to nearest with a floor of one. The
	// larger ratio rounds to 0, and the floor makes it 1 (user decision on #485,
	// 2026-10-14). That convention under-prices what thumbnails add to a
	// channel's RSS about 6.5 times over: 0.465 of a reference channel would be
	// about 6.5 of ReferenceChannelUnits' 14, and the term is 1. The whole
	// channel is under-priced about 1.37 times: a reference channel with
	// thumbnails weighs 15 against about 20.5 measured. It is per channel and
	// codec-blind; the sitting priced AVC only (HEVC tiles are unmeasured).
	//
	// Both arms of that sitting ran a 20s window, which the loader has refused
	// on a thumbnails channel since #1162: the image playlist's minimum is 94s
	// at 2s. The calibration node keeps the whole window in its RAM ring, so the
	// next sitting derives this term as
	//
	//	(thumbnails slope at W − udp slope at W) ÷ udp slope at 20s
	//
	// with W the thumbnails arm's window, 94s, and both arms of the difference
	// run on it (`CALIBRATE_WINDOW=94s`): the ring's extra 74s, about 28.9 MB a
	// channel at the reference channel's 391 kB/s, is the window's cost and not
	// the image track's. The divisor stays the 20s udp baseline arm (scaleWindow,
	// no CALIBRATE_WINDOW), the reference channel every other term and
	// ReferenceChannelUnits are ratios of; dividing by the 94s arm would put the
	// ring back into the ratio, under-pricing the RSS term about 2.2 times.
	weightThumbnails = 1

	// weightTrackOther is a declared track of a kind this vocabulary has not met
	// yet. The schema permits video and audio today (#Track), so nothing reaches
	// it from a validated document; it exists so that a kind added to the schema
	// costs something rather than silently costing nothing, which is the failure
	// mode this whole file is about.
	weightTrackOther = 1

	// The per-input term, by transport. An input is a socket, a reorder window,
	// a demuxer and a jitter estimator, and what that costs depends on the
	// framing: plain UDP is the cheapest thing this node can be fed, RTP adds
	// the reorder window and the jitter estimate above it.
	//
	// Unmeasured ratio, and since m3-contribution's close-out it is the **only**
	// guess left among the input terms. Every channel the scale lanes run is fed
	// over UDP, so the RTP term has never been priced against it on any node;
	// `make calibrate-weights` would settle it in two arms, and nothing has
	// needed it enough to spend the machine time.
	weightInputUDP = 1
	weightInputRTP = 2

	// The three contribution transports, **measured** by m3-contribution's
	// close-out, which is the epic that landed them (ING-4, ING-5, ING-14). They
	// were priced ahead of their arrival at 3, 3 and 2 with a comment saying so;
	// these are the numbers a sitting produced, and all three moved.
	//
	// **The sitting.** 2026-09-16, on one machine in one sitting, nothing else
	// running: a Mac15,6 (Apple silicon, 11 cores, 36 GiB), macOS 26.6.1 /
	// Darwin 25.6.0 arm64, Go 1.26.7, ffmpeg 9.0.1. Eight arms — each of udp,
	// srt, ertmp and cmaf-ingest at **one channel and at twenty** — run one at a
	// time from a pristine `git archive` copy by `make calibrate-weights`, each
	// after `waitForSettledRSS` and over `scaleCostWindow`, taken from outside
	// the process. Two points per arm and not one, because
	// `measurePerChannelCost` divides the whole process by its channel count and
	// so carries the node's own fixed cost; the weight is the *slope*.
	//
	// **The ladder is the reference channel** — one video track declared at
	// 3 Mbit/s, one audio track at 128 kbit/s, 2 s segments on a 20 s window —
	// so the only thing that differs between two arms is the transport. **The
	// encoder is none:** the three transport-stream arms are fed by one ffmpeg
	// replaying `internal/channel/testdata/capture.ts` (720p25 H.264 + AAC) with
	// `-c copy` to one output per channel, because twenty ffmpegs would measure
	// twenty encoders. The CMAF-Ingest arm cannot share that feeder — Interface 1
	// carries fragments, not a transport stream — so it is one
	// `hack/cmafposter -wallclock` per channel over the committed fixture, which
	// is why its weight is a ratio against the same udp control rather than
	// against the other two arms directly.
	//
	// **The numbers**, as marginal cost per channel over the nineteen channels
	// between the two points, and as ratios against udp's:
	//
	//	arm           RSS/channel   ÷udp    cores/channel   ÷udp
	//	udp             5.026 MB    1.00      0.006390      1.00
	//	srt             5.512 MB    1.10      0.014092      2.21
	//	ertmp           5.890 MB    1.17      0.007868      1.23
	//	cmaf-ingest    12.013 MB    2.39      0.002009      0.31
	//
	// The two-point model checks itself: each arm's implied intercept — the
	// node's own cost, which is what a per-channel figure has subtracted out —
	// comes to 33.86, 35.30, 33.64 and 34.61 MB. Four arms agreeing on the fixed
	// cost within 1.7 MB is what says these slopes are slopes.
	//
	// **The rule for turning two ratios into one integer**, because the two
	// disagree and one of them disagrees by a factor of seven. A weight prices
	// admission, a node runs out of memory *or* of CPU, and the budget has to
	// bind on whichever it exhausts first — so the weight is the **larger of the
	// two ratios, rounded to nearest, with a floor of one**. #147's sanity rule
	// ("a transport that measured twice another's per-channel RSS weighs about
	// twice") is the RSS half of that, and where a weight does not follow RSS the
	// reason is below.
	//
	// **SRT costs 2.2 times udp's CPU and 1.1 times its memory**, so its weight
	// follows the CPU. That is the protocol rather than this build: an SRT
	// connection is AES with a pre-shared key, an ARQ loop and a TSBPD queue, and
	// all three are arithmetic on every packet. It holds almost no more memory
	// than a UDP socket does.
	//
	// **CMAF-Ingest is the mirror image: 2.4 times the memory and under a third
	// of the CPU** — the cheapest arm in the sitting on processor time, and by
	// some distance. Both halves are the transport's shape. There is no
	// transport-stream demux on this path at all: the fragments arrive already
	// packaged, so the PSI parsing, PES reassembly and PCR tracking every other
	// arm pays for simply do not happen. What it pays instead is a long-running
	// chunked POST **per track** with its own read buffers, plus the fragment
	// assembly and the 90 kHz conversion state.
	//
	// **eRTMP measures 1.23 and rounds to 1**, which makes it nominally as cheap
	// as udp, and that is worth stating as a limit of the unit rather than as a
	// finding. Rounding down under-prices an eRTMP input by 23 % of one input
	// term — and an input term is a fourteenth of ReferenceChannelUnits, so about
	// 1.6 % of a channel. Rounding up to 2 would over-price it by 62 % of the
	// term. Nearest is the smaller error, and the honest sentence is that this
	// scale cannot express a fifth of an input.
	//
	// Re-measure with `make calibrate-weights` if a door's buffering changes, and
	// re-measure at the channel count you intend to operate at: per-channel RSS
	// is not linear in the count (docs/runbook.md's capacity section), so a
	// number from twenty channels is a number about twenty channels.
	weightInputSRT        = 2
	weightInputRTMP       = 1
	weightInputCMAFIngest = 2
)

// ReferenceChannelUnits is what the ordinary live channel these weights are
// written around costs: one HD video rendition, one audio track and one UDP
// input, plus the per-channel floor.
//
// It is the unit node.maxUnits' built-in default is expressed in —
// internal/config/schema/defaults.cue sets fifty of them — so a node of this
// shape reaches maxChannels and maxUnits at the same channel, and a node of
// heavier channels reaches the budget first. cost_test.go asserts both halves
// of that: that Weigh of such a channel really is this number, and that the
// schema default really is fifty times it.
const ReferenceChannelUnits = weightChannelBase + weightVideoMedium + weightAudio + weightInputUDP

// Weigh prices one channel, in units.
//
// It is a pure function of the ChannelConfig: the same document weighs the same
// on every node and at every instant, which is what lets the hub compare a
// running channel's weight against the one it is about to have without asking
// anything but the two configurations.
func Weigh(cfg config.ChannelConfig) int {
	units := weightChannelBase
	if cfg.Thumbnails {
		units += weightThumbnails
	}
	for _, name := range cfg.InputNames() {
		input := cfg.Inputs[name]
		units += weightForTransport(input.Address.Transport)
		for _, track := range input.Tracks {
			units += weightForTrack(track)
		}
	}
	return units
}

// weightForTrack prices one declared elementary stream.
func weightForTrack(track config.Track) int {
	switch track.Kind {
	case "video":
		switch {
		case track.Bandwidth >= videoLargeFloorBits:
			return weightVideoLarge
		case track.Bandwidth >= videoMediumFloorBits:
			return weightVideoMedium
		default:
			return weightVideoSmall
		}
	case "audio":
		return weightAudio
	default:
		return weightTrackOther
	}
}

// inputWeights is the per-input term by transport, keyed by the spelling
// internal/ingest registers each reader under.
//
// The keys are ingest's constants and not literals because a literal was wrong
// here once: this table said "rtmp" for a transport spelled "ertmp", so every
// eRTMP input fell through to the UDP weight, and nothing noticed because the
// two weights happen to be equal (#457). The import adds nothing to what this
// package links — internal/config already imports internal/ingest for its
// transport registry — and it is a spelling, not a stage: nothing here learns
// what a reader does. TestEveryImplementedTransportHasItsOwnWeight holds the
// keys to the registry in both directions.
var inputWeights = map[string]int{
	ingest.TransportUDP:        weightInputUDP,
	ingest.TransportRTP:        weightInputRTP,
	ingest.TransportSRT:        weightInputSRT,
	ingest.TransportERTMP:      weightInputRTMP,
	ingest.TransportCMAFIngest: weightInputCMAFIngest,
}

// weightForTransport prices one input's framing.
//
// The default is the UDP weight rather than zero, for the reason
// weightTrackOther exists: a transport this build has not met should cost
// something, because the alternative is a node that admits an unbounded number
// of them.
func weightForTransport(transport string) int {
	if weight, known := inputWeights[transport]; known {
		return weight
	}
	return weightInputUDP
}

// Occupancy is how much of the node's two budgets a set of channel states is
// using: how many channels are up, and how many units they weigh.
//
// Both numbers come from one walk of one snapshot, so the two gates can never
// disagree about which channels are running. A rejected channel counts for
// neither — it was never admitted — and every other lifecycle counts for both,
// failed included: a failed channel still holds what it was admitted with,
// because the operator's fix is to repair it, not to have the node quietly hand
// its capacity to another channel.
//
// It is exported because internal/monitor's node gauges read exactly the number
// the gate does. A second summation there would be a second answer to "how full
// is this node", which is the shape of defect this package keeps meeting.
func Occupancy(states []State) (running, used int) {
	for _, state := range states {
		if state.Lifecycle == LifecycleRejected {
			continue
		}
		running++
		used += state.Weight
	}
	return running, used
}
