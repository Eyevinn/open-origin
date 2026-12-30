//go:build live

package live

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// The two-node byte-identity lane (ING-14, HA-4's precursor and PKG-15's
// gate).
//
// It is the clear-text precursor of a byte-identity release gate for HA, not
// that gate: it compares what both nodes list, by SHA-256, not a frozen-time
// media-box diff of their stores, and runs under `make live`, not in CI.
// docs/adr/0002-grid-anchor-and-conditional-active-active.md, "What has been
// realised", says what it does and does not close.
//
// One encoder, two nodes that share nothing — separate processes, separate
// stores, separate control and delivery listeners, no clock synchronisation
// between them beyond the machine's own — and the claim is that the bytes they
// serve for a given {configID, track, number} are the same bytes.
//
// **Why that can be true here and cannot be on any other anchor.** The grid
// position of a fragment on this anchor is its own tfdt divided by the segment
// duration: a division of two integers the encoder chose, neither of which
// either node measured. Every other anchor in this build snaps a wall-clock
// arrival down to a grid boundary (ADR-0002), so two nodes agree only while the
// anchoring IDR's arrival does not straddle a boundary — and when it does they
// differ by exactly one segment for the life of the anchor, which is what
// open_origin_channel_anchor_nondeterministic exists to say.
//
// **Four things could still differ, and they are asserted separately so a
// failure names which one moved.** The configID, which is projected from the
// timeline and therefore from the numbering; the init bytes, a pure function of
// the parameter sets; the chunk boundaries inside a segment, exact rational
// arithmetic off the configured chunk target (framesPerChunk); and the
// per-segment tfdt, which TIME-3 has the packager derive as d·N rather than
// accumulate. A raw byte comparison alone would catch all four and say only
// "byte 4096 differs".

// identityTracks are the two tracks the template declares, named for the
// muxer's $RepresentationID$ (see test/live/cmaf-ingest-anchored.cue.tmpl).
var identityTracks = []string{"stream0", "stream1"}

// identityVideoTrack is the one the tfdt = d·N assertion applies to. An audio
// segment starts at the first frame at or past the boundary (TIME-4), so its
// tfdt is inside one frame of d·N rather than on it.
const identityVideoTrack = "stream0"

// identityChannel is the channel both nodes run.
const identityChannel = "ladder"

// identitySegmentTicks is d in the video timescale the packager writes:
// 2 s of internal/timing.VideoTimescale.
const identitySegmentTicks = 2 * 240000

// TestTwoNodesFedByOneEncoderServeByteIdenticalSegments is the in-suite lane:
// long enough to compare a run of positions on both nodes, short enough to sit
// in `make live` beside everything else. The thirty-minute version below is the
// same body with a window, because a lane that only ever runs for thirty
// minutes is a lane nobody runs.
func TestTwoNodesFedByOneEncoderServeByteIdenticalSegments(t *testing.T) {
	t.Parallel()
	runTwoNodeIdentity(t, 0)
}

// TestASegmentSentInChunksIsPackagedAsTheSameBytes feeds one node the fixture's
// segments whole and the other the same segments in four chunks, counted from
// the same instant, and holds what they serve byte-identical. Only a segment's
// first chunk is on the grid and opens on a sync sample. The door used to refuse
// the others off-grid while the channel said LIVE, so its video held the first
// chunk of every segment and nothing else.
func TestASegmentSentInChunksIsPackagedAsTheSameBytes(t *testing.T) {
	t.Parallel()
	for name, shape := range map[string][]string{
		"in one long request":        {"-shape", "chunked"},
		"in one request per segment": {"-shape", "per-fragment", "-per-post", "4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			left := newHarness(t, "cmaf-ingest-anchored")
			right := newHarness(t, "cmaf-ingest-anchored")
			// The base two posters started at once would choose, unless an
			// eight-second boundary fell between them (dev-1304).
			timeline := []string{"-wallclock", "-base", strconv.FormatInt(time.Now().Unix()/8*8, 10)}
			left.startCMAFIngestFeed(timeline...)
			right.startCMAFIngestFeed(slices.Concat(timeline, shape, []string{"-chunks", "4"})...)
			assertTwoFeedsIdentical(t, left, right)
		})
	}
}

// TestTwoNodesStayByteIdenticalForTheWholeWindow is the thirty-minute
// measurement, opt-in through `make contribution-soak` for the reason every
// long lane in this package is opt-in.
//
// It compares continuously rather than at the end, and it has to: the template
// declares a twenty-second window, so a position that is not compared while it
// is listed is a position that has rolled out of both nodes' playlists by the
// time the run finishes.
func TestTwoNodesStayByteIdenticalForTheWholeWindow(t *testing.T) {
	if os.Getenv("CONTRIBUTION_SOAK") != "1" {
		t.Skip("the two-node identity soak runs only through make contribution-soak")
	}
	window := 30 * time.Minute
	if raw := os.Getenv("CONTRIBUTION_SOAK_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			t.Fatalf("CONTRIBUTION_SOAK_SECONDS=%q is not a positive number of seconds", raw)
		}
		window = time.Duration(seconds) * time.Second
	}
	runTwoNodeIdentity(t, window)
}

// segmentKey is the store key the comparison is over: the three components that
// name one segment on one node, and the whole claim is that they name the same
// bytes on both.
type segmentKey struct {
	configID string
	track    string
	number   int64
}

func (k segmentKey) String() string {
	return fmt.Sprintf("{configID %s, track %s, number %d}", k.configID, k.track, k.number)
}

// runTwoNodeIdentity starts two nodes behind one poster and compares every
// position both of them list, for at least one pass and for window if one is
// given.
func runTwoNodeIdentity(t *testing.T, window time.Duration) {
	left := newHarness(t, "cmaf-ingest-anchored")
	right := newHarness(t, "cmaf-ingest-anchored")
	nodes := map[string]*Harness{"left": left, "right": right}

	// One poster, two destinations: the object bytes each node receives are the
	// same bytes from the same fixture in the same process, so a difference in
	// what they serve cannot be a difference in what arrived. It is started
	// against the left harness because that is what owns its lifetime; the
	// right node is already up, since newHarness returns after its node has
	// answered.
	// -wallclock is what makes this a live channel rather than a 1970 one, and
	// it is what a conforming encoder for this anchor does: the position of a
	// fragment here is its own tfdt over d against a grid whose origin is the
	// Unix epoch, so an encoder that counts from zero puts the channel's live
	// edge in 1970 — measured on this lane's first run as `the deadline backstop
	// did not catch up ... in 100000 checks` and a restart every eight seconds.
	// It also posts each fragment when it ends on the wall clock, so the feed
	// trails the grid by one fragment wherever in its eight-second bucket the
	// poster started. Posting from the bucket's start put it up to eight seconds
	// behind, past the deadline backstop, and each node then completed audio
	// positions short on its own poll phase (dev-328).
	left.startCMAFIngestFeed("-url", right.cmafIngestURL(), "-wallclock")

	for name, node := range nodes {
		waitForLiveChannel(t, node, identityChannel, identityTracks...)
		t.Logf("%s node is LIVE on %v", name, identityTracks)
	}

	// The anchor, on both, before anything is compared: a 0 here is the channel
	// running on the encoder's own tfdt, and a 1 would mean the bytes below
	// agree by luck rather than by construction.
	for name, node := range nodes {
		assertAnchorIsDeterministic(t, name, node)
	}

	var (
		seen     = map[string]map[segmentKey]string{"left": {}, "right": {}}
		compared = map[segmentKey]string{}
		deadline = time.Now().Add(window)
		rounds   = 0
		misses   = 0
		lastMiss string
	)
	for {
		rounds++
		// A round that could not read a playlist is a round that compared
		// nothing, and that is the harness rather than the nodes: both clients
		// carry a two-second timeout, and this lane runs two nodes and a poster
		// beside whatever else `make live` is running at LIVE_PARALLEL. Only a
		// run of them means anything — and the run that did, on this lane's
		// second attempt, was a node restarting every eight seconds and never
		// answering at all.
		//
		// Ten in a row, which is twenty seconds of a node answering nothing. The
		// deadline below is the other backstop: a run that reads playlists and
		// still compares too little fails there with the same words.
		if reason := compareRound(t, nodes, seen, compared); reason != "" {
			misses, lastMiss = misses+1, reason
			if misses >= 10 {
				t.Fatalf("ten consecutive rounds could not read both nodes' playlists; the last "+
					"said: %s", lastMiss)
			}
		} else {
			misses = 0
		}
		if time.Now().After(deadline) && len(compared) >= 3*len(identityTracks) {
			break
		}
		if time.Since(deadline) > 3*time.Minute {
			t.Fatalf("after %s and %d rounds only %d segments were comparable on both nodes "+
				"(last playlist trouble: %q)", window+3*time.Minute, rounds, len(compared), lastMiss)
		}
		time.Sleep(2 * time.Second)
	}

	// The key sets, with the edges trimmed. A node's playlist is read at an
	// instant, and the two reads are not the same instant, so the newest and
	// oldest position of each track can legitimately be on one node's playlist
	// and not yet (or no longer) on the other's. Every key between those is a
	// key both nodes must have had.
	assertKeySetsAgree(t, seen)

	// The right node first and the feed owner last, and the order is not
	// cosmetic. The poster runs under `go run`, so the process the harness
	// signals is the compiler's and the poster itself is its child holding the
	// same stdout — and cmd.Wait therefore does not return until the *child*
	// exits. A poster that can still reach a live node never exits, so closing
	// the feed owner while the other node is still up hangs the teardown
	// forever (measured: this lane's third run, 5 minutes in stopProcess with
	// one node still serving). With the other node already stopped the poster's
	// POSTs fail, it gives up after its own bounded retries, and the teardown
	// completes.
	assertNoDoorRefusals(t, "right", right)
	assertNoDoorRefusals(t, "left", left)
	// The quiet sweep is inside Close: no refusals, no implausible timestamps,
	// no dropped units, no unexpected warning, on either node.
	right.Close()
	left.Close()

	// The Configurations and the positions, by name, because this is the line
	// the verification record quotes: HA-4's claim is about a {configID, track,
	// number} key, so the run has to say which configIDs and which numbers it
	// actually compared.
	for _, name := range []string{"left", "right"} {
		t.Logf("%s node: configID(s) %s, positions %s",
			name, strings.Join(configIDsIn(seen[name]), ","), extentOf(seen[name]))
	}
	t.Logf("byte-identity over %d round(s): %d keys compared on both nodes, %d seen left, "+
		"%d seen right", rounds, len(compared), len(seen["left"]), len(seen["right"]))
}

// compareRound reads both nodes' playlists once and compares every position
// they both list that has not been compared yet.
//
// It returns why it compared nothing, or "" when it read both nodes. A playlist
// this harness could not read is not a disagreement between the nodes, so the
// caller retries rather than failing — see the miss counter there.
func compareRound(
	t *testing.T, nodes map[string]*Harness,
	seen map[string]map[segmentKey]string, compared map[segmentKey]string,
) string {
	t.Helper()

	positions := map[string]map[string][]Position{}
	for name, node := range nodes {
		positions[name] = map[string][]Position{}
		for _, track := range identityTracks {
			found, _, err := channelPositions(node, identityChannel, track)
			if err != nil {
				return fmt.Sprintf("the %s node's %s playlist: %v", name, track, err)
			}
			positions[name][track] = found
			for _, position := range found {
				seen[name][segmentKey{
					configID: configIDOf(t, position.URI),
					track:    track,
					number:   position.Number,
				}] = position.URI
			}
		}
	}

	for _, track := range identityTracks {
		leftSide, rightSide := positions["left"][track], positions["right"][track]
		byLeft, byRight := byNumber(leftSide), byNumber(rightSide)
		for _, number := range sharedPositions(leftSide, rightSide) {
			leftPosition, rightPosition := byLeft[number], byRight[number]

			// (1) The configID. It is projected from the timeline, so two nodes
			// that numbered the same media differently would differ here first
			// — and every store key and every URL carries it, so a difference
			// here is a difference in every key that follows.
			leftConfig, rightConfig := configIDOf(t, leftPosition.URI), configIDOf(t, rightPosition.URI)
			if leftConfig != rightConfig {
				t.Fatalf("%s position %d: the nodes are under different Configurations (%s against "+
					"%s). The configID is projected from the numbering, so this is the first of the "+
					"four equalities to break", track, number, leftConfig, rightConfig)
			}
			key := segmentKey{configID: leftConfig, track: track, number: number}
			if _, done := compared[key]; done {
				continue
			}

			// (2) The init bytes, which are a pure function of the parameter
			// sets: two nodes whose inits differed would be two nodes whose
			// segments cannot be compared at all.
			if leftPosition.Init != "" && rightPosition.Init != "" {
				leftInit, haveLeft := fetchSegment(t, nodes["left"], leftPosition.Init)
				rightInit, haveRight := fetchSegment(t, nodes["right"], rightPosition.Init)
				if haveLeft && haveRight && !bytes.Equal(leftInit, rightInit) {
					t.Fatalf("%s: the init segments differ (%d against %d bytes, first difference "+
						"at %d)", key, len(leftInit), len(rightInit),
						firstDifference(leftInit, rightInit))
				}
			}

			leftBytes, haveLeft := fetchSegment(t, nodes["left"], leftPosition.URI)
			rightBytes, haveRight := fetchSegment(t, nodes["right"], rightPosition.URI)
			if !haveLeft || !haveRight {
				// The position rolled out of one node's window between the
				// playlist read and this fetch. Not compared, not recorded, and
				// not a failure: the window is twenty seconds and the two reads
				// are not the same instant. If it is the *last* word on this
				// key, the key-set comparison at the end is what notices.
				continue
			}
			if len(leftBytes) == 0 {
				t.Fatalf("%s is empty on the left node", key)
			}

			// (3) The chunk boundaries, read out of the bytes before the bytes
			// are compared: framesPerChunk is exact rational arithmetic off the
			// configured chunk target, so a divergence here is arithmetic and
			// not content — and it is the difference a raw comparison would
			// report as "byte 4096 differs".
			leftShape, rightShape := chunkShape(t, key, leftBytes), chunkShape(t, key, rightBytes)
			if leftShape != rightShape {
				t.Fatalf("%s: the chunk boundaries differ — left %s, right %s", key, leftShape, rightShape)
			}

			// (4) The tfdt, which TIME-3 derives as d·N rather than
			// accumulating from decode times: on the video track it is exactly
			// the boundary, which is the number both nodes compute from the
			// encoder's own tfdt.
			if track == identityVideoTrack {
				if tfdt := videoTfdt(t, key, leftBytes); tfdt != uint64(number*identitySegmentTicks) {
					t.Fatalf("%s declares tfdt %d, want d·N = %d", key, tfdt,
						number*identitySegmentTicks)
				}
			}

			// And the bytes, by digest, so the first divergent key is named
			// rather than the first divergent byte of an unnamed segment.
			leftDigest, rightDigest := digestOf(leftBytes), digestOf(rightBytes)
			if leftDigest != rightDigest {
				t.Fatalf("%s is NOT byte-identical: %d bytes digesting %s on the left and %d bytes "+
					"digesting %s on the right, first difference at byte %d. One encoder fed both "+
					"nodes, so a difference here is the packager and not the feed\nleft:\n%s\nright:\n%s",
					key, len(leftBytes), leftDigest, len(rightBytes), rightDigest,
					firstDifference(leftBytes, rightBytes), boxTree(leftBytes), boxTree(rightBytes))
			}
			compared[key] = leftDigest
		}
	}
	return ""
}

// fetchSegment reads one media or init segment, and reports false when the node
// no longer has it: a 404 on a position the playlist listed a moment ago is the
// window rolling, which is this scenario's own twenty seconds and not a fault.
// Any other status is.
func fetchSegment(t *testing.T, h *Harness, target string) ([]byte, bool) {
	t.Helper()

	body, status, err := h.get(h.public, target)
	switch {
	case err != nil:
		// A read this harness could not complete says nothing about the bytes.
		t.Logf("GET %s: %v (not compared)", target, err)
		return nil, false
	case status == 404:
		return nil, false
	case status != 200:
		t.Fatalf("GET %s = %d", target, status)
	}
	return body, true
}

// assertKeySetsAgree holds the two nodes to the same {configID, track, number}
// set, with each track's oldest and newest position on each node exempt: the
// two playlists are read at two instants a few milliseconds apart, and a
// position that appeared or rolled off between the two reads is the harness
// observing, not the nodes disagreeing.
func assertKeySetsAgree(t *testing.T, seen map[string]map[segmentKey]string) {
	t.Helper()

	trimmed := map[string]map[segmentKey]bool{}
	for name, keys := range seen {
		lowest, highest := map[string]int64{}, map[string]int64{}
		for key := range keys {
			if current, ok := lowest[key.track]; !ok || key.number < current {
				lowest[key.track] = key.number
			}
			if current, ok := highest[key.track]; !ok || key.number > current {
				highest[key.track] = key.number
			}
		}
		trimmed[name] = map[segmentKey]bool{}
		for key := range keys {
			if key.number == lowest[key.track] || key.number == highest[key.track] {
				continue
			}
			trimmed[name][key] = true
		}
	}

	var onlyLeft, onlyRight []string
	for key := range trimmed["left"] {
		if !trimmed["right"][key] {
			onlyLeft = append(onlyLeft, key.String())
		}
	}
	for key := range trimmed["right"] {
		if !trimmed["left"][key] {
			onlyRight = append(onlyRight, key.String())
		}
	}
	sort.Strings(onlyLeft)
	sort.Strings(onlyRight)
	if len(onlyLeft) > 0 || len(onlyRight) > 0 {
		t.Fatalf("the nodes' key sets differ: %d only on the left (first %v), %d only on the right "+
			"(first %v). Both nodes were fed the same objects by one poster, so a key one of them "+
			"never had is a segment it did not package",
			len(onlyLeft), first(onlyLeft), len(onlyRight), first(onlyRight))
	}
	if len(trimmed["left"]) < len(identityTracks) {
		t.Fatalf("only %d interior key(s) were observed; the comparison has nothing to stand on",
			len(trimmed["left"]))
	}
	t.Logf("key sets agree: %d interior keys on each node (left saw %d, right saw %d including edges)",
		len(trimmed["left"]), len(seen["left"]), len(seen["right"]))
}

// assertAnchorIsDeterministic reads the ADR-0002 gauge on one node: present,
// labelled with the source the document declared, and 0 — and then the same
// fact on the operator's other surface, /api/streams.
func assertAnchorIsDeterministic(t *testing.T, name string, h *Harness) {
	t.Helper()

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("%s node's metrics: %v", name, err)
	}
	want := fmt.Sprintf(
		`open_origin_channel_anchor_nondeterministic{channel=%q,source="cmaf-ingest-tfdt"} 0`,
		identityChannel)
	if !strings.Contains(string(body), want) {
		t.Fatalf("the %s node does not export %s — the channel declared the deterministic anchor "+
			"and a 1 (or an absence) here means it is not running on it (docs/runbook.md A25)\n%s",
			name, want, body)
	}

	// The true half of dev-248. This is the one live scenario whose document
	// declares `anchorSource: cmaf-ingest-tfdt`, so it is the one whose inputs
	// should say the node reads the grid rather than estimating it. The
	// arrival-anchored lane asserts the false half over the identical door
	// (cmafingest_live_test.go), and the pair is what makes this field a
	// reading about the timing stage rather than a restatement of the
	// transport's name.
	readout, streams, err := streamsChannel(h, identityChannel)
	if err != nil {
		t.Fatalf("the %s node's /api/streams: %v\n%s", name, err, streams)
	}
	if len(readout.Inputs) != 1 {
		t.Fatalf("the %s node renders %d inputs for %s, want the one it declares:\n%s",
			name, len(readout.Inputs), identityChannel, streams)
	}
	if input := readout.Inputs[0]; !input.TimelineInherited {
		t.Errorf("the %s node says timeline_inherited=false for its %s input on a channel "+
			"anchored on the encoder's own timeline, whose grid it does not estimate at all "+
			"(ING-14, dev-248):\n%s", name, input.Transport, streams)
	}
}

// assertNoDoorRefusals holds the two refusals this anchor adds to zero. An
// off-grid fragment or one that does not open on a sync sample is refused at the
// door by design; the poster's fixture is the committed capture, whose IDRs land
// on every second-multiple boundary, so a refusal here is a defect in the
// receiver's arithmetic and not an encoder behaving badly.
func assertNoDoorRefusals(t *testing.T, name string, h *Harness) {
	t.Helper()

	for _, reason := range []string{"off-grid", "not-sync-start"} {
		metric := fmt.Sprintf(`open_origin_ingest_refusals_total{reason=%q,transport="cmaf-ingest"}`, reason)
		value, present, body, err := h.metric(metric)
		if err != nil {
			t.Fatalf("%s node's metrics: %v", name, err)
		}
		if present && value != 0 {
			t.Fatalf("the %s node refused %v fragment(s) as %s\n%s", name, value, reason, body)
		}
	}
}

// chunkShape is a segment's internal shape as the arithmetic decides it: how
// many CMAF chunks it holds and how many samples each one carries.
//
// It is compared before the bytes so that a chunk-boundary divergence — the one
// thing in this pipeline derived from a *duration* rather than from the
// encoder's integers — is named as itself.
func chunkShape(t *testing.T, key segmentKey, body []byte) string {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s: re-parsing %d bytes: %v", key, len(body), err)
	}
	if len(parsed.Segments) != 1 {
		t.Fatalf("%s parsed as %d segments", key, len(parsed.Segments))
	}
	var shape []string
	for _, fragment := range parsed.Segments[0].Fragments {
		samples := 0
		if fragment.Moof != nil && fragment.Moof.Traf != nil {
			for _, trun := range fragment.Moof.Traf.Truns {
				samples += int(trun.SampleCount())
			}
		}
		shape = append(shape, strconv.Itoa(samples))
	}
	return fmt.Sprintf("%d chunk(s) of [%s] sample(s)", len(shape), strings.Join(shape, " "))
}

// videoTfdt is the first fragment's declared decode time, which for a video
// segment is TIME-3's d·N.
func videoTfdt(t *testing.T, key segmentKey, body []byte) uint64 {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s: re-parsing %d bytes: %v", key, len(body), err)
	}
	if len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatalf("%s carries no fragment", key)
	}
	fragment := parsed.Segments[0].Fragments[0]
	if fragment.Moof == nil || fragment.Moof.Traf == nil || fragment.Moof.Traf.Tfdt == nil {
		t.Fatalf("%s's first fragment carries no tfdt", key)
	}
	return fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime()
}

// boxTree is a segment's fragments as a mismatch report needs them (dev-328): per
// moof, its sequence number, its tfdt, each trun's sample count and the first and
// last sample's decode time, and the sum of the sample sizes. Two nodes that
// packaged different samples into one position differ in these lines before they
// differ anywhere else.
func boxTree(body []byte) string {
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		return fmt.Sprintf("  (re-parsing %d bytes: %v)", len(body), err)
	}
	var lines []string
	for _, segment := range parsed.Segments {
		for i, fragment := range segment.Fragments {
			if fragment.Moof == nil || fragment.Moof.Traf == nil || fragment.Moof.Traf.Tfdt == nil {
				lines = append(lines, fmt.Sprintf("  moof %d: no traf/tfdt", i))
				continue
			}
			traf := fragment.Moof.Traf
			at := traf.Tfdt.BaseMediaDecodeTime()
			line := fmt.Sprintf("  moof %d seq %d tfdt %d:", i, fragment.Moof.Mfhd.SequenceNumber, at)
			for _, trun := range traf.Truns {
				first, last, size := at, at, uint64(0)
				for j, sample := range trun.Samples {
					duration := sample.Dur
					if duration == 0 && traf.Tfhd.HasDefaultSampleDuration() {
						duration = traf.Tfhd.DefaultSampleDuration
					}
					if j == len(trun.Samples)-1 {
						last = at
					}
					at += uint64(duration)
					size += uint64(sample.Size)
				}
				line += fmt.Sprintf(" trun %d samples, decode %d..%d, %d bytes;",
					trun.SampleCount(), first, last, size)
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// configIDOf reads the Configuration out of a segment URI, which is where every
// store key carries it: /channels/<channel>/<configID>/<track>/<number>.m4s.
func configIDOf(t *testing.T, uri string) string {
	t.Helper()

	parts := strings.Split(strings.Trim(path.Clean(uri), "/"), "/")
	for i, part := range parts {
		if part == "channels" && i+2 < len(parts) {
			return parts[i+2]
		}
	}
	t.Fatalf("%q carries no configID", uri)
	return ""
}

// configIDsIn lists the Configurations a node served over the run, sorted.
func configIDsIn(keys map[segmentKey]string) []string {
	seen := map[string]bool{}
	for key := range keys {
		seen[key.configID] = true
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// extentOf is the position range a node served per track, for the record.
func extentOf(keys map[segmentKey]string) string {
	lowest, highest := map[string]int64{}, map[string]int64{}
	for key := range keys {
		if current, ok := lowest[key.track]; !ok || key.number < current {
			lowest[key.track] = key.number
		}
		if current, ok := highest[key.track]; !ok || key.number > current {
			highest[key.track] = key.number
		}
	}
	var out []string
	for _, track := range identityTracks {
		out = append(out, fmt.Sprintf("%s %d..%d", track, lowest[track], highest[track]))
	}
	return strings.Join(out, ", ")
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:8])
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
