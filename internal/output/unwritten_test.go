package output

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// gappedSegments is the positions a media playlist lists under EXT-X-GAP.
func gappedSegments(playlist string) map[int64]bool {
	out := map[int64]bool{}
	gap := false
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "#EXT-X-GAP" {
			gap = true
			continue
		}
		if listed := listedSegments(line); len(listed) == 1 {
			out[listed[0]] = gap
			gap = false
		}
	}
	return out
}

// handingOver is a store session that hands over the given runs once.
type handingOver struct {
	api.SegmentWriteSession
	runs []store.Unwritten
}

func (h *handingOver) Unwritten() []store.Unwritten {
	runs := h.runs
	h.runs = nil
	return runs
}

// TestASpanTheTimelineRefusesIsLogged: the store hands a run over once, so a
// span whose rows do not append is gone, and a later process lists those
// positions with no gap mark. It is logged, naming the span (dev-2577 r1 N2).
func TestASpanTheTimelineRefusesIsLogged(t *testing.T) {
	clk := timing.NewScriptedClock(originEpoch)
	events := timeline.New()
	var logged strings.Builder
	o := programmeOptions(events, clk, 1, nil)
	o.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	writer := programmeWriterWith(t, o)
	writer.segments = &handingOver{SegmentWriteSession: writer.segments,
		runs: []store.Unwritten{{Track: api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, From: 10, To: 15}}}
	if err := events.Close(); err != nil {
		t.Fatal(err)
	}
	writer.recordUnwritten()
	if !strings.Contains(logged.String(), `level=WARN msg="a missing span for positions the volume did not keep `+
		`could not be appended to the timeline; it is not tried again, so a later process lists them with no gap `+
		`mark" configID=1 track=v720 from=10 to=15`) {
		t.Errorf("the refused span is not logged:\n%s", logged.String())
	}
}

// TestARefusedPositionTheRingLetGoIsAGapToTheNextProcess is dev-2523 at the
// writer. The quota refuses packs while the ring serves their positions; once
// it lets them go, this process's floor stops listing them, but the next one,
// a restart or a takeover's taker reading this log, has no floor over the
// hole: it would list them and answer each 404. The writer logs each as a
// closed missing span as the ring lets it go (dev-2523), so that process lists
// them under EXT-X-GAP, and every other position as media.
func TestARefusedPositionTheRingLetGoIsAGapToTheNextProcess(t *testing.T) {
	const written = 40
	_, events, reporter := spilledChannel(t, written)

	// The positions of each refused partition below the ring's hot tail of two,
	// where the run's last position is.
	const k = 5 // partitions of 10 s at d = 2 s
	last := firstSegment + written - 1
	ringFrom := (last/k - 1) * k
	refused := map[int64]bool{}
	for _, partition := range reporter.refusals() {
		for seg := partition * k; seg < (partition+1)*k; seg++ {
			refused[seg] = seg < ringFrom
		}
	}

	rows := map[api.SegmentsMissing]int{}
	for _, event := range records(t, events) {
		if missing, ok := event.(api.SegmentsMissing); ok {
			if missing.Detected.IsZero() || missing.To <= missing.From || !missing.Unkept {
				t.Errorf("missing span %+v: want a non-empty span the volume did not keep, with a Detected instant",
					missing)
			}
			rows[missing]++
		}
	}
	var marked []int64
	for span, n := range rows {
		if n != 2 {
			t.Errorf("span [%d,%d) is under %d rows, want 2: one row is a span still open", span.From, span.To, n)
		}
		for seg := span.From; seg < span.To; seg++ {
			marked = append(marked, seg)
		}
	}
	slices.Sort(marked)
	var want []int64
	for seg, gone := range refused {
		if gone {
			want = append(want, seg)
		}
	}
	slices.Sort(want)
	if len(want) == 0 {
		t.Fatalf("no refused partition left the ring (refused %v): this fixture tests nothing", reporter.refusals())
	}
	if !slices.Equal(marked, want) {
		t.Errorf("the log marks %v missing, want %v: the refused positions the ring let go", marked, want)
	}

	// The next process: this log over a store with no floor and none of these
	// bytes, as a restart's is before its first roll.
	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return spillWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	viewAt := originEpoch.Add(written * 2 * time.Second)
	body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	listedGone := 0
	for seg, gap := range gappedSegments(string(body)) {
		gone := refused[seg]
		if gone {
			listedGone++
		}
		if gap != gone {
			t.Errorf("position %d is listed with gap=%v, want gap=%v: refused and let go by the ring is %v",
				seg, gap, gone, gone)
		}
	}
	if listedGone == 0 {
		t.Fatalf("the next process's playlist lists no refused position the ring let go:\n%s", body)
	}
	t.Logf("the playlist lists %d refused positions the ring let go", listedGone)
}

// TestARefusedPositionTheRingStillHeldAtTheEndIsAGapToTheNextProcess is dev-2576's
// first case at a drain (dev-2576): the process ends with the ring's hot tail in
// RAM, so a refused position there is never let go, and the next process would
// list it with no gap mark and answer it 404. The writer closes, the last
// commit runs, and what the tier still holds unwritten is logged then as closed
// spans the volume did not keep: the next process lists every refused position
// under EXT-X-GAP, and every other one as media.
func TestARefusedPositionTheRingStillHeldAtTheEndIsAGapToTheNextProcess(t *testing.T) {
	const written = 40
	_, spill, writer, events, reporter := spilledRun(t, written)
	const k = 5 // partitions of 10 s at d = 2 s
	ringFrom := ((firstSegment+written-1)/k - 1) * k
	refused, held := map[int64]bool{}, 0
	for _, partition := range reporter.refusals() {
		for seg := partition * k; seg < (partition+1)*k && seg < firstSegment+written; seg++ {
			refused[seg] = true
			if seg >= ringFrom {
				held++
			}
		}
	}
	if held == 0 {
		t.Fatalf("no refused position is in the ring's hot tail (refused %v): this fixture tests nothing",
			reporter.refusals())
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}
	if err := MarkUnwritten(events, spill.Unwritten(), originEpoch.Add(written*2*time.Second)); err != nil {
		t.Fatalf("MarkUnwritten: %v", err)
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return spillWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(originEpoch.Add(written*2*time.Second)))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	listedHeld := 0
	for seg, gap := range gappedSegments(string(body)) {
		if refused[seg] && seg >= ringFrom {
			listedHeld++
		}
		if gap != refused[seg] {
			t.Errorf("position %d is listed with gap=%v, want gap=%v: refused by the volume is %v",
				seg, gap, refused[seg], refused[seg])
		}
	}
	if listedHeld == 0 {
		t.Fatalf("the next process's playlist lists no refused position the ring still held:\n%s", body)
	}
	t.Logf("the playlist lists %d refused positions the ring still held at the end", listedHeld)
}

// secondAppendRefused is a timeline whose append sessions refuse their second
// Append as a moved term does, after the first has landed.
type secondAppendRefused struct{ api.Timeline }

func (r secondAppendRefused) OpenAppend(ctx context.Context, scope api.WriteScope) (api.TimelineAppender, error) {
	session, err := r.Timeline.OpenAppend(ctx, scope)
	if err != nil {
		return nil, err
	}
	return &refusingSecond{TimelineAppender: session}, nil
}

type refusingSecond struct {
	api.TimelineAppender
	appends int
}

func (s *refusingSecond) Append(event api.TimelineEvent) error {
	if s.appends++; s.appends == 2 {
		return api.ErrStaleTerm
	}
	return s.TimelineAppender.Append(event)
}

// TestAnUnkeptSpanMissingItsSecondRowIsNotExtended is dev-2664: MarkUnwritten
// appends an unkept span's two rows separately, so a term that moves between
// them leaves the span one row. It is closed by construction, and the next
// process lists exactly its positions under EXT-X-GAP, not every position after
// it up to the backstop's frontier as it would a span the packager left open.
func TestAnUnkeptSpanMissingItsSecondRowIsNotExtended(t *testing.T) {
	const written = 40
	_, _, writer, events, _ := spilledRun(t, written)
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	marked := map[int64]bool{}
	before := 0
	for _, event := range records(t, events) {
		if missing, ok := event.(api.SegmentsMissing); ok {
			before++
			for seg := missing.From; seg < missing.To; seg++ {
				marked[seg] = true
			}
		}
	}

	viewAt := originEpoch.Add(written * 2 * time.Second)
	from, to := firstSegment+written-15, firstSegment+written-13
	run := store.Unwritten{Track: api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, From: from, To: to}
	if err := MarkUnwritten(secondAppendRefused{events}, []store.Unwritten{run}, viewAt); !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("MarkUnwritten = %v, want the refused second row's ErrStaleTerm", err)
	}
	after := 0
	for _, event := range records(t, events) {
		if _, ok := event.(api.SegmentsMissing); ok {
			after++
		}
	}
	if after != before+1 {
		t.Fatalf("the log holds %d missing rows after MarkUnwritten, want %d: the span's first row alone", after, before+1)
	}
	for seg := from; seg < to; seg++ {
		marked[seg] = true
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return spillWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	listedAfter := 0
	for seg, gap := range gappedSegments(string(body)) {
		if seg >= to && !marked[seg] {
			listedAfter++
		}
		if gap != marked[seg] {
			t.Errorf("position %d is listed with gap=%v, want gap=%v", seg, gap, marked[seg])
		}
	}
	if listedAfter == 0 {
		t.Fatalf("the playlist lists no unmarked position after the span: this fixture tests nothing:\n%s", body)
	}
}
