package live

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// These hold the teardown sweep's discard arithmetic (dev-769) on a synthetic
// scrape and timeline, without a node.

// timelineLog writes one node log line per event, the way cmd/open-origin's
// logTimeline does.
func timelineLog(t *testing.T, channel string, events ...any) string {
	t.Helper()
	var lines []string
	for _, event := range events {
		var eventType string
		switch event.(type) {
		case api.ConfigurationOpened:
			eventType = "configuration.opened"
		case api.FillerOpened:
			eventType = "filler.opened"
		case api.FillerClosed:
			eventType = "filler.closed"
		case api.IntervalOpened:
			eventType = "interval.opened"
		case api.IntervalClosed:
			eventType = "interval.closed"
		case api.StateChange:
			eventType = "state.change"
		default:
			t.Fatalf("no timeline type for %T", event)
		}
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, `time=2026-10-09T10:00:00.000Z level=INFO msg="timeline event" channel=`+channel+
			` at=2026-10-09T10:00:00Z kind=x type=`+eventType+` event=`+strconv.Quote(string(payload)))
	}
	return strings.Join(lines, "\n") + "\n"
}

// ladderOpened is a Configuration of one AVC and one AAC track on the grid
// given; asc is the AAC track's AudioSpecificConfig.
func ladderOpened(segment, timescale, num, den int64, asc []byte) api.ConfigurationOpened {
	return api.ConfigurationOpened{
		ConfigID: 1,
		Grid:     api.GridConfig{SegmentDuration: segment, Timescale: timescale, FrameRate: api.Rational{Num: num, Den: den}},
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "a-main", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{asc}}},
			{Track: "v720", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}},
			// Derived from v720 and not a declared track: never sized.
			{Track: "v720-iframe", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}},
		},
		Opened: time.Unix(0, 0).UTC(),
	}
}

// aac48k and aac44k1 are AAC-LC stereo AudioSpecificConfigs at 48 and 44.1 kHz.
var aac48k, aac44k1 = []byte{0x11, 0x90}, []byte{0x12, 0x10}

func sinkSeries(track string) string {
	return `open_origin_dropped_units_total{channel="ladder",edge="sink",track="` + track + `"}`
}

func packagerSeries(track string) string {
	return `open_origin_dropped_units_total{channel="ladder",edge="packager",track="` + track + `"}`
}

func readTimeline(t *testing.T, log string) discardTimeline {
	t.Helper()
	timeline, err := readDiscardTimeline(log)
	if err != nil {
		t.Fatal(err)
	}
	return timeline
}

// A position is sized from the grid and the init the node published, per
// track: 2 s at 25 fps is 50 video units, and at 48 kHz 93.75 AAC frames,
// which is 94 since a frame starting inside the position is the position's,
// and 95 with the frame that runs into it (dev-933). Two returns allow each track
// two positions each, and one unit more is a finding naming the series.
func TestADiscardBoundIsTwoPositionsOfEachTrackPerReturn(t *testing.T) {
	log := timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k),
		api.FillerClosed{ConfigID: 1}, api.FillerClosed{ConfigID: 1, Tracks: []api.TrackID{"a-main"}})
	timeline := readTimeline(t, log)
	declared := []quietDeclaration{{match: discards("sink"), reason: "returns", per: eachReturn}}

	atBound := map[string]float64{sinkSeries("v720"): 2 * 2 * 50, sinkSeries("a-main"): 2 * 2 * 95}
	if findings, _ := discardBoundFindings(atBound, timeline, declared); len(findings) != 0 {
		t.Fatalf("two returns' worth was refused: %v", findings)
	}
	over := map[string]float64{sinkSeries("v720"): 2*2*50 + 1, sinkSeries("a-main"): 2 * 2 * 95}
	findings, _ := discardBoundFindings(over, timeline, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], sinkSeries("v720")) || !strings.Contains(findings[0], "bound of 200") {
		t.Fatalf("one unit over two returns' worth of v720: findings %v, want one naming v720 and its bound of 200", findings)
	}
}

// A late return whose IDR stays on its map discards the video ahead of the
// first IDR it delivers, under a GOP when that is the return's first, so its
// event is one position a return, on the same filler.closed rows as the
// return's two (dev-2057).
func TestADiscardBoundIsOnePositionOfEachTrackPerReturnsPartialGOP(t *testing.T) {
	log := timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k), api.FillerClosed{ConfigID: 1})
	timeline := readTimeline(t, log)
	declared := []quietDeclaration{{match: discards("sink"), reason: "a return's partial GOP", per: eachPartialGOP}}

	if findings, _ := discardBoundFindings(map[string]float64{sinkSeries("v720"): 50, sinkSeries("a-main"): 95},
		timeline, declared); len(findings) != 0 {
		t.Fatalf("one return's partial GOP was refused: %v", findings)
	}
	findings, _ := discardBoundFindings(map[string]float64{sinkSeries("v720"): 51, sinkSeries("a-main"): 95}, timeline, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], "bound of 50") {
		t.Fatalf("one unit of v720 past one position: findings %v, want one naming its bound of 50", findings)
	}
}

// The size follows the grid rather than any one lane's: 4 s at 30000/1001
// fps is 120 video units (119.88 rounded up), and at 44.1 kHz 172.27 AAC
// frames, 173, and 174 with the frame that runs into the position. One
// re-anchor allows one position; the channel's own stop closes an Interval
// too, and is no re-anchor.
func TestADiscardBoundIsOnePositionOfEachTrackPerReanchorOnTheChannelsOwnGrid(t *testing.T) {
	log := timelineLog(t, "ladder", ladderOpened(960000, 240000, 30000, 1001, aac44k1),
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalAnchorBroken},
		api.IntervalClosed{ConfigID: 1, IntervalID: 2, Reason: api.IntervalChannelStopped})
	timeline := readTimeline(t, log)
	declared := []quietDeclaration{{match: discards("packager"), reason: "a re-anchor's cut", per: eachReanchor}}

	if findings, _ := discardBoundFindings(map[string]float64{packagerSeries("v720"): 120, packagerSeries("a-main"): 174},
		timeline, declared); len(findings) != 0 {
		t.Fatalf("one re-anchor's position was refused: %v", findings)
	}
	findings, _ := discardBoundFindings(map[string]float64{packagerSeries("v720"): 120, packagerSeries("a-main"): 175},
		timeline, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], "bound of 174") {
		t.Fatalf("a-main one frame past one position at 44.1 kHz: findings %v, want one naming its bound of 174", findings)
	}
}

// A required edge must have moved once its event is on the timeline, and a
// lane whose event never happened fails the requirement rather than passing it
// at zero: a lane declares an edge required because its event discards every
// time, so a run with no such event tested nothing (D9 on dev-955).
func TestARequiredDiscardEdgeMustMoveOnceItsEventHappened(t *testing.T) {
	opened := ladderOpened(480000, 240000, 25, 1, aac48k)
	declared := []quietDeclaration{{match: discards("sink"), reason: "the input returns", per: eachReturn, required: true}}
	quiet := map[string]float64{sinkSeries("v720"): 0, sinkSeries("a-main"): 0}

	returned := readTimeline(t, timelineLog(t, "ladder", opened, api.FillerClosed{ConfigID: 1}))
	findings, _ := discardBoundFindings(quiet, returned, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], "did not move") {
		t.Fatalf("a return with the edge still at zero: findings %v, want one saying the edge did not move", findings)
	}
	if findings, _ := discardBoundFindings(map[string]float64{sinkSeries("v720"): 0, sinkSeries("a-main"): 3},
		returned, declared); len(findings) != 0 {
		t.Fatalf("a return whose edge moved was refused: %v", findings)
	}
	findings, _ = discardBoundFindings(quiet, readTimeline(t, timelineLog(t, "ladder", opened)), declared)
	if len(findings) != 1 || !strings.Contains(findings[0], "no return from filler") {
		t.Fatalf("a lane whose return never happened: findings %v, want one saying no return from filler "+
			"is on its timeline", findings)
	}
}

// Events of different kinds add, each at its own size, and one declaration of
// the edge with no event leaves its size unchecked: the lane has a cause the
// timeline cannot count.
func TestDiscardBoundsAddAcrossEventsAndAnUnboundedDeclarationLiftsThem(t *testing.T) {
	timeline := readTimeline(t, timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k),
		api.FillerClosed{ConfigID: 1}, api.StateChange{ChannelID: "ladder", State: "STOPPED"}))
	bounded := []quietDeclaration{
		{match: discards("sink"), reason: "a return", per: eachReturn},
		{match: discards("sink"), reason: "a restart", per: eachPipelineEnd},
	}
	values := map[string]float64{sinkSeries("v720"): 3 * 50}
	if findings, _ := discardBoundFindings(values, timeline, bounded); len(findings) != 0 {
		t.Fatalf("a return and a pipeline end allow three positions: %v", findings)
	}
	values[sinkSeries("v720")]++
	if findings, _ := discardBoundFindings(values, timeline, bounded); len(findings) != 1 {
		t.Fatalf("one unit past a return and a pipeline end: findings %v, want one", findings)
	}
	unbounded := append(bounded, quietDeclaration{match: discards("sink"), reason: "a handover pushed"})
	if findings, _ := discardBoundFindings(values, timeline, unbounded); len(findings) != 0 {
		t.Fatalf("an edge declared at any amount was bounded: %v", findings)
	}
}

// A series the timeline cannot size is a finding, not a pass: a bound that
// cannot be read is not held.
func TestADiscardSeriesNoConfigurationSizesIsAFinding(t *testing.T) {
	timeline := readTimeline(t, timelineLog(t, "ladder", api.FillerClosed{ConfigID: 1}))
	declared := []quietDeclaration{{match: discards("sink"), reason: "a return", per: eachReturn}}
	findings, _ := discardBoundFindings(map[string]float64{sinkSeries("v720"): 1}, timeline, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], "cannot be read") {
		t.Fatalf("an unsized series: findings %v, want one saying its bound cannot be read", findings)
	}
}

// Live-wins drops on sink only the returning feed's media for a position the
// fill wrote, so a return is required to move sink only when the span closed
// past the anchor of the Interval it closed under (dev-913). The two returns are
// two recorded runs' shapes, at d = 2 s: in the first the udp-rtp return
// re-anchored at :44 before the fill's tick could claim the position from :44,
// so the span closed at :44 and sink stayed at 0; in the second the fill ticked 1 ms
// before its re-anchor at :28 and wrote that position, so the span closed at
// :30 and sink moved 144.
func TestAReturnIsRequiredToDiscardOnlyWhereTheFillWroteAPositionItOwns(t *testing.T) {
	at := func(seconds int) time.Time { return time.Date(2026, 10, 9, 19, 47, seconds, 0, time.UTC) }
	interval := func(id api.IntervalID, anchor int) api.IntervalOpened {
		return api.IntervalOpened{ConfigID: 1, IntervalID: id, Anchor: api.TimingAnchor{PTS: 341120, At: at(anchor)}}
	}
	for _, c := range []struct {
		name   string
		events []any
		want   bool
	}{
		{"re-anchored before the fill's tick (d237858e)", []any{interval(1, 30), api.FillerOpened{ConfigID: 1, From: at(38)},
			interval(2, 44), api.FillerClosed{ConfigID: 1, To: at(44)}}, false},
		{"the fill wrote the re-anchor's position (c12cfbc8)", []any{interval(1, 10), api.FillerOpened{ConfigID: 1, From: at(20)},
			interval(2, 28), api.FillerClosed{ConfigID: 1, To: at(30)}}, true},
		{"returned under the Interval it left", []any{interval(1, 30), api.FillerOpened{ConfigID: 1, From: at(38)},
			api.FillerClosed{ConfigID: 1, To: at(44)}}, true},
		// The SRT outage arm (dev-1280): the return re-anchored at :02, before the
		// fill's first position at :04, and owned it, so the span closed at its
		// own start. A span of no positions wrote nothing.
		{"an empty span, the anchor before its start (dev-1280)", []any{interval(1, 0), api.FillerOpened{ConfigID: 1, From: at(4)},
			interval(2, 2), api.FillerClosed{ConfigID: 1, To: at(4)}}, false},
		{"a track leaving the span is not its close", []any{interval(1, 30), api.FillerOpened{ConfigID: 1, From: at(38)},
			api.FillerClosed{ConfigID: 1, To: at(42), Tracks: []api.TrackID{"a-main"}}, interval(2, 44),
			api.FillerClosed{ConfigID: 1, To: at(44)}}, false},
	} {
		got, err := fillWroteReturnPosition(timelineLog(t, "ladder", c.events...), "ladder")
		if err != nil || got != c.want {
			t.Errorf("%s: the fill wrote a position the return owns = %t (%v), want %t", c.name, got, err, c.want)
		}
	}
	if _, err := fillWroteReturnPosition(timelineLog(t, "ladder", interval(1, 30)), "ladder"); err == nil {
		t.Error("a log with no filler span closed was read as one")
	}
	if _, err := fillWroteReturnPosition(timelineLog(t, "other", interval(1, 30), api.FillerClosed{ConfigID: 1, To: at(44)}), "ladder"); err == nil {
		t.Error("another channel's span was read as the ladder's")
	}
}

// An eRTMP return's discards are bounded on both edges they can land on,
// wherever the return binds (dev-933). Each shape is a reading measured at
// d = 2 s, 25 fps, 48 kHz, and ffmpeg's first audio frame presents one frame
// ahead of its first IDR, so it is cut with the return's first position:
//   - the fill wrote the position the return binds in: sink v720 50, a-main 95
//     (the go-away lane, 5 of 5 runs on ffmpeg 6.1.1, 3 of 3 on dev-928);
//   - the return bound in the position the fill left open, which the packager
//     cut: packager a-main 95 (the go-away lane, 9 of 10 on ffmpeg 9.0.1),
//     over the 94 a bound by starts alone allowed, and v720 within its 50;
//   - a cold-start join into a position the fill wrote: sink v720 50, a-main 94;
//   - a join into a position the fill had not reached: nothing (dev-921).
//
// The audio frame past one position is a finding on either edge.
func TestAnERTMPReturnsDiscardsAreBoundedWhereverItBinds(t *testing.T) {
	timeline := readTimeline(t, timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k),
		api.FillerClosed{ConfigID: 1}, api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalAnchorBroken}))
	declared := []quietDeclaration{
		{match: discards("sink"), reason: "the return's media for a position the fill wrote", per: eachReturn},
		{match: discards("packager"), reason: "the return's first position, cut", per: eachReanchor},
	}
	edges := func(sinkV, sinkA, packagerV, packagerA float64) map[string]float64 {
		return map[string]float64{sinkSeries("v720"): sinkV, sinkSeries("a-main"): sinkA,
			packagerSeries("v720"): packagerV, packagerSeries("a-main"): packagerA}
	}
	for _, c := range []struct {
		name   string
		values map[string]float64
	}{
		{"into a position the fill wrote", edges(50, 95, 0, 0)},
		{"into the position the fill left open, cut on packager", edges(0, 0, 50, 95)},
		{"a join into a position the fill wrote", edges(50, 94, 0, 0)},
		{"a join into a position the fill had not reached", edges(0, 0, 0, 0)},
	} {
		if findings, _ := discardBoundFindings(c.values, timeline, declared); len(findings) != 0 {
			t.Errorf("%s: findings %v, want none", c.name, findings)
		}
	}
	findings, _ := discardBoundFindings(edges(0, 0, 50, 96), timeline, declared)
	if len(findings) != 1 || !strings.Contains(findings[0], packagerSeries("a-main")) || !strings.Contains(findings[0], "bound of 95") {
		t.Fatalf("a-main one frame past a cut position and its leading frame: findings %v, want one naming its bound of 95", findings)
	}
}

// A switch is the node's WARN line, not a timeline row, and it sizes a
// declaration per switch (dev-964). The one-encoder pair's run that found it had
// two cycles, neither failover filled, and a switch-back left 1 v720 unit on
// ts-ingest: no return from filler is on that timeline, but four switches are.
func TestADiscardDeclaredPerSwitchIsBoundedByTheSwitchesTheNodeLogged(t *testing.T) {
	switched := func(from, to string) string {
		return `time=2026-10-09T10:00:01.000Z level=WARN msg="the channel switched input" channel=ladder from=` +
			from + ` to=` + to + " switchBack=preferred\n"
	}
	log := timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k)) +
		switched("main", "backup") + switched("backup", "main") + switched("main", "backup") + switched("backup", "main")
	timeline := readTimeline(t, log)
	tsIngest := func(track string) string {
		return `open_origin_dropped_units_total{channel="ladder",edge="ts-ingest",track="` + track + `"}`
	}
	measured := map[string]float64{tsIngest("v720"): 1, tsIngest("a-main"): 0}
	perSwitch := []quietDeclaration{{match: discards("ts-ingest"), reason: "a switch-back's hole", per: eachSwitch}}
	if findings, _ := discardBoundFindings(measured, timeline, perSwitch); len(findings) != 0 {
		t.Fatalf("1 v720 unit across four logged switches was refused: %v", findings)
	}
	over := map[string]float64{tsIngest("v720"): 4*50 + 1, tsIngest("a-main"): 0}
	findings, _ := discardBoundFindings(over, timeline, perSwitch)
	if len(findings) != 1 || !strings.Contains(findings[0], "bound of 200") {
		t.Fatalf("one unit past four switches' positions of v720: findings %v, want one naming its bound of 200", findings)
	}
	perReturn := []quietDeclaration{{match: discards("ts-ingest"), reason: "a switch-back's hole", per: eachReturn}}
	if findings, _ := discardBoundFindings(measured, timeline, perReturn); len(findings) != 1 || !strings.Contains(findings[0], "bound of 0") {
		t.Fatalf("the same unit per return from filler, with none on the timeline: findings %v, want dev-964's bound of 0", findings)
	}
}

// A lane that loses units at the demux declares that edge, and the declaration
// permits nothing else in the family: the merge below the demux, demux-trunk,
// is swept under the family's own name, which expectsCounterToMove refuses, so
// a drop there is red in every lane (dev-1034).
func TestADemuxDeclarationPermitsItsEdgeAndNeverTheMergeBelowIt(t *testing.T) {
	demux := `open_origin_dropped_units_total{channel="ladder",edge="ingest-demux",track=""}`
	trunk := `open_origin_dropped_units_total{channel="ladder",edge="demux-trunk",track=""}`
	declared := []quietDeclaration{{match: discards("ingest-demux"), reason: "a cut leaves the demux half a PES packet"}}
	if _, permitted := declarationFor(declared, sweptAs(demux)); !permitted {
		t.Errorf("%s is swept as %s, which the lane's ingest-demux declaration does not permit", demux, sweptAs(demux))
	}
	if _, permitted := declarationFor(declared, sweptAs(trunk)); permitted {
		t.Errorf("%s is permitted by the lane's ingest-demux declaration", trunk)
	}
	if got := sweptAs(trunk); got != "open_origin_dropped_units_total" {
		t.Errorf("%s is swept as %s, want the family's own name, which no lane may declare", trunk, got)
	}
}

// A bound or a requirement reads an edge's per-track series, and ingest-demux
// has only its track="" one, so a bounded declaration there would hold nothing:
// declareDiscards refuses it (boundable), and lets every edge with tracks be
// bounded.
func TestADemuxDeclarationIsNeverBoundedSinceItsOneSeriesIsNoTracks(t *testing.T) {
	moved := map[string]float64{`open_origin_dropped_units_total{channel="ladder",edge="ingest-demux",track=""}`: 7}
	if _, present := droppedOn(moved, "ladder", "ingest-demux"); present {
		t.Fatalf("droppedOn reads ingest-demux's track=\"\" series, so a bound there could hold something")
	}
	for _, edge := range discardEdges {
		if want := edge != "ingest-demux"; boundable(edge) != want {
			t.Errorf("boundable(%q) = %t, want %t", edge, boundable(edge), want)
		}
	}
}

// Only a stage's discard edge has no track="" series (dev-768): ingest-demux's one
// series and ts-ingest's allowlist series are track="", and the sweep holds
// them as their edges' rather than as a drop that lost its track.
func TestATracklessSeriesIsAFindingOnlyOnAStageEdge(t *testing.T) {
	for series, want := range map[string]string{
		`open_origin_dropped_units_total{channel="ladder",edge="ingest-demux",track=""}`: "",
		`open_origin_dropped_units_total{channel="ladder",edge="ts-ingest",track=""}`:    "",
		`open_origin_dropped_units_total{channel="ladder",edge="demux-trunk",track=""}`:  "",
		`open_origin_dropped_units_total{channel="ladder",edge="sink",track=""}`:         "sink",
		`open_origin_dropped_units_total{channel="ladder",edge="sink",track="v1080"}`:    "",
	} {
		if got := trackless(series); got != want {
			t.Errorf("trackless(%s) = %q, want %q", series, got, want)
		}
	}
}

// A channel's re-anchors are summed over cause and held against its own
// declaration (dev-1674): undeclared at zero, bounded at one an event, required at
// exactly one, and any amount unbounded.
func TestReanchorsAreHeldPerChannelAgainstTheLanesOwnEvents(t *testing.T) {
	scrape := func(timeline, rebind float64) map[string]float64 {
		return map[string]float64{
			`open_origin_reanchors_total{cause="timeline",channel="ladder"}`: timeline,
			`open_origin_reanchors_total{cause="rebind",channel="ladder"}`:   rebind,
			`open_origin_reanchors_total{cause="timeline",channel="other"}`:  0,
		}
	}
	declared := func(times int, per discardEvent, required bool) []quietDeclaration {
		return []quietDeclaration{{match: reanchorsFamily + ":ladder", reason: "a restart", per: per, times: times, required: required}}
	}
	for _, row := range []struct {
		name         string
		values       map[string]float64
		declarations []quietDeclaration
		findings     int
	}{
		{"undeclared and still", scrape(0, 0), nil, 0},
		{"undeclared and moved, summed over cause", scrape(0, 1), nil, 1},
		{"bounded, within", scrape(1, 1), declared(2, "encoder restart", false), 0},
		{"bounded, over", scrape(2, 1), declared(2, "encoder restart", false), 1},
		{"bounded, none", scrape(0, 0), declared(2, "encoder restart", false), 0},
		{"required, exact", scrape(2, 0), declared(2, "encoder restart", true), 0},
		{"required, short", scrape(1, 0), declared(2, "encoder restart", true), 1},
		{"any amount", scrape(40, 3), declared(0, "", false), 0},
	} {
		if findings, _ := reanchorFindings(row.values, row.declarations); len(findings) != row.findings {
			t.Errorf("%s: %d finding(s) %q, want %d", row.name, len(findings), findings, row.findings)
		}
	}
}

// The sweep's lifecycle arm reads the node's own trace line (dev-1674): a failure
// with a reason, which slog quotes, and one without, which it does not, each
// for its channel; a channel's other lifecycles are not failures.
func TestTheLifecycleArmReadsAFailedChannelOffItsTraceLine(t *testing.T) {
	log := strings.Join([]string{
		`time=2026-11-07T00:51:05.984Z level=INFO msg="channel trace" at=2026-11-07T00:51:05Z channel=steady kind=lifecycle detail=running`,
		`time=2026-11-07T00:51:07.788Z level=ERROR msg="channel trace" at=2026-11-07T00:51:07Z channel=ladder kind=lifecycle detail="failed (track v1080: GOP 1.668333333s does not divide segmentDuration 2.002s)"`,
		`time=2026-11-07T00:51:08.000Z level=INFO msg="channel trace" at=2026-11-07T00:51:08Z channel=steady kind=source detail=connected`,
		`time=2026-11-07T00:51:09.000Z level=ERROR msg="channel trace" at=2026-11-07T00:51:09Z channel=gop kind=lifecycle detail=failed`,
	}, "\n")
	var failed []string
	for _, m := range failedLifecycle.FindAllStringSubmatch(log, -1) {
		failed = append(failed, m[1])
	}
	if want := []string{"ladder", "gop"}; !slices.Equal(failed, want) {
		t.Errorf("failedLifecycle read %q, want %q", failed, want)
	}
}
