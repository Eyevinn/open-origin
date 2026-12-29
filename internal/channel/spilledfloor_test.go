package channel

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The ConfigID a restarted node mints, and the two answers it has to give.
//
// nextConfigID projects the numbering out of the timeline, and in the standalone
// profile that log lives in the process: a restarted node reads an empty one,
// concludes the channel has never run, and answers ConfigID 1 — whatever the
// operator edited in between, and however much of the previous run's media is
// still on the volume under `1/`. That is dev-40, and the fix is a floor read back
// off the spill directory's own names.
//
// Both tests below run over a real segdir because the floor is a fact about a
// directory, and both feed real media through the sink because slate is written
// to the ring and to nothing below it — a channel that only ever filled spills
// nothing, so it could not collide with anything and would prove nothing here.
//
// internal/store's TestTheHighestSpilledConfigIDIsReadBackFromTheDirectoryNames
// is the other half: that the floor read off those names is the right number.
// This file is about which of the sink's two answers it is allowed to raise.

// spilledStore is the tier chain a standalone node with segdir configured runs:
// a RAM ring over a local disk tier on a directory the caller keeps across
// restarts. Both objects are rebuilt per run, because a restart rebuilds both —
// the directory is the only thing that crosses the boundary, which is the whole
// question these tests ask.
func spilledStore(t *testing.T, dir string) *store.Memory {
	t.Helper()

	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: sinkSegment}
	}
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill(%s): %v", dir, err)
	}
	return store.NewMemory(store.Options{WriteThrough: spill, Retention: retention})
}

// spilledNamespaces is the ConfigID directory names segdir holds for the
// fixture's channel, sorted.
//
// It reads the directory rather than asking the tier, for the reason
// internal/store's own sweep tests spell their paths out: the names *are* the
// durable record this behaviour rests on, and a helper that asked the product
// where it thinks it wrote would agree with a run that wrote somewhere else.
//
// Directories only. A namespace is a directory — packPath writes one per
// ConfigID — and the channel's resumption record (`.configuration`, dev-116) is a
// regular file sitting beside them, describing the numbering rather than being
// one of its numbers. Listing it here would make every count below one higher
// than the namespaces it is asking about.
func spilledNamespaces(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(filepath.Join(dir, "ch-a"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the spilled namespaces of ch-a: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

// spilledPacks is every pack under one of the fixture channel's namespaces, by
// path and by content digest. Comparing two of these across a restart is how a
// test asks the question the defect answers wrongly: did the second run write
// into the first run's namespace?
//
// The digest and not merely the file list, because Spill.createLocked opens a
// pack path with O_TRUNC. A reused namespace does not add files beside the
// previous run's — it destroys them in place, which is a pre-restart URL
// answering 200 over a pack rebuilt for a different grid.
func spilledPacks(t *testing.T, dir, configID string) map[string]string {
	t.Helper()

	out := map[string]string{}
	root := filepath.Join(dir, "ch-a", configID)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		body, readErr := os.ReadFile(path) //nolint:gosec // a path this test just walked under its own t.TempDir
		if readErr != nil {
			return readErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		out[rel] = fmt.Sprintf("%x", sha256.Sum256(body))
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("walking %s: %v", root, err)
	}
	return out
}

// editedTrunkRun is runTrunkOn with one field of the declaration changed before
// the sink is built. It exists because the restart that matters here is one an
// operator edited across, and sinkOptions is otherwise fixed.
func editedTrunkRun(t *testing.T, segments *store.Memory, events *timeline.InProcess,
	base time.Time, adjust func(*SinkOptions)) trunkRun {

	t.Helper()

	options := sinkOptions(segments, events, base)
	adjust(&options)
	sink := NewSink(options)

	media, sourceEvents, err := syntheticSource(readFixture(t), base)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// TestAStandaloneRestartMintsAboveTheNamespacesOnTheVolume is dev-40's defect,
// closed.
//
// TestARestartWithAnEditedDeclarationMintsANewConfiguration (coldstart_test.go)
// states the same contract over a log that *survived*, which is HA-1's profile
// and not the default one. This is the gap between that test's premise and the
// standalone profile: the second run below projects an empty log, concludes the
// channel has never run, and — before the floor — answered ConfigID 1 over a
// segdir already holding the first run's packs under `1/`. One namespace would
// then describe two grids, and ADR-0004's whole reason for a configID would be
// gone.
//
// The harm is asserted as bytes as well as as a number, because the number alone
// is a claim about the projection while the bytes are what a player is served.
// The first run's namespace is digested before the restart and required to be
// untouched after it: Spill.createLocked truncates, so a reused namespace does
// not merely crowd the previous run's packs, it overwrites them under URLs a
// player and a CDN are still holding.
//
// The declaration is edited by its segment duration, for the reason the
// surviving-log test gives: it is the arm of ADR-0004's comparison that
// renumbers every position, and the field an operator is most likely to type.
func TestAStandaloneRestartMintsAboveTheNamespacesOnTheVolume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	first := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}
	if names := spilledNamespaces(t, dir); len(names) != 1 || names[0] != "1" {
		t.Fatalf("the first run left namespaces %v on the volume, want exactly [1]; with nothing "+
			"spilled there is nothing for the restart to collide with and this test asserts "+
			"nothing", names)
	}
	before := spilledPacks(t, dir, "1")
	if len(before) == 0 {
		t.Fatalf("the first run spilled no packs under namespace 1; the collision this test is " +
			"about needs media on the volume")
	}

	// The restart. A new process is a new in-process log — empty, whatever the
	// first run recorded in it — a new tier chain, and the same directory.
	edited := func(o *SinkOptions) { o.SegmentDuration = 2 * sinkSegment }
	second := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch.Add(20*time.Second), edited)

	if got := second.ConfigID(); got <= first.ConfigID() {
		t.Errorf("the restarted run opened Configuration %d over a segdir already holding "+
			"namespace %d; an empty log cannot tell a restarted node what numbering the volume is "+
			"already using, so the floor has to come off the directory names (dev-40)",
			got, first.ConfigID())
	}
	if after := spilledPacks(t, dir, "1"); !maps.Equal(before, after) {
		t.Errorf("namespace 1 held %d packs before the restart and %d after it, and their bytes "+
			"are not the same; the restarted run wrote its own grid into the previous run's "+
			"namespace, which is a pre-restart URL answering 200 with the wrong bytes for that "+
			"position (ADR-0004)", len(before), len(after))
	}
	if names := spilledNamespaces(t, dir); len(names) != 2 {
		t.Errorf("the volume holds namespaces %v after the restart, want two: the previous run's, "+
			"left where it was, and the edited declaration's own", names)
	}
}

// TestARestartOverASurvivingLogResumesItsConfigIDDespiteTheFloor is the negative
// case, and it is what makes the test above mean anything.
//
// The floor raises every ConfigID the sink *mints*. It must not raise one the
// sink *resumes*: the same declaration continuing is not a new Configuration,
// and the packs under its namespace are its own — written by this declaration,
// on this grid, at these positions. A floor applied there would move a channel
// nobody edited into a fresh namespace on every restart, strand a whole window
// of media under a number no manifest mentions again, and repeal the property
// synthesise's doc comment names in as many words: a restart stores the same
// init under the same ConfigID rather than minting a namespace every time the
// process comes up.
//
// TestARestartReusesTheConfigurationRatherThanMintingOne (sink_test.go) already
// asserts the resumption and would pass whether or not a floor existed — it runs
// over a bare store.Memory, so there is no segdir for one to be read from. This
// is the same claim with the floor present and pointing the other way: namespace
// 1 is on the volume, the log says the Configuration in force is 1, and the
// answer is still 1.
func TestARestartOverASurvivingLogResumesItsConfigIDDespiteTheFloor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	events := newEvents(t)

	first := editedTrunkRun(t, spilledStore(t, dir), events, sinkEpoch, func(*SinkOptions) {})
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}
	if names := spilledNamespaces(t, dir); len(names) != 1 || names[0] != "1" {
		t.Fatalf("the first run left namespaces %v on the volume, want exactly [1]; with no floor "+
			"on the volume this test cannot tell a resumption from an accident", names)
	}

	// The same log, because this is the profile the projection was written for:
	// a restart over a timeline that outlived the process (HA-1).
	second := editedTrunkRun(t, spilledStore(t, dir), events, sinkEpoch.Add(20*time.Second),
		func(*SinkOptions) {})

	if got := second.ConfigID(); got != first.ConfigID() {
		t.Errorf("the restarted run opened Configuration %d and the first opened %d, over a segdir "+
			"holding namespace %d; a restart of a channel nobody edited must reuse the namespace "+
			"(ADR-0004), so the floor raises what is minted and never what is resumed",
			got, first.ConfigID(), first.ConfigID())
	}
	if names := spilledNamespaces(t, dir); len(names) != 1 || names[0] != "1" {
		t.Errorf("the volume holds namespaces %v after the restart, want exactly [1]; a resumed "+
			"Configuration that opened a second namespace has stranded the window the first one "+
			"spilled", names)
	}
}

// TestAStandaloneRestartResumesItsNamespaceWhenNothingChanged is the third leg,
// and it is the one the two tests above left out.
//
// They are the two halves of the *floor*: an edited declaration over an empty
// log must mint above the volume, and an unedited one over a *surviving* log
// must not be raised at all. Between them sits the case the standalone profile
// actually runs, and it was answered wrongly for as long as the floor existed:
// an unedited declaration over an *empty* log. The projection cannot tell it
// from a channel that has never run, so the mint path was taken, the floor
// raised it, and a node nobody had touched came back under a namespace no
// manifest referenced — the whole of the previous window stranded on the volume,
// once per restart (dev-116).
//
// What makes the resumption decidable without a log is a record beside segdir:
// the latest ConfigurationOpened, which api.TimingLockAt turns back into exactly
// the `prior` the in-process projection would have produced, so `matches` runs
// on the same evidence it always did.
//
// The claim is three readings and not one number. The ConfigID says the
// projection agreed; the namespace count says nothing was minted behind its
// back; and the first run's packs, digested before the restart and required to
// be identical after it, say the resumed run wrote *beside* them rather than
// over them — Spill.createLocked opens a pack path with O_TRUNC, so a resumption
// that collided with its own previous partitions would be the stranding
// exchanged for a corruption.
func TestAStandaloneRestartResumesItsNamespaceWhenNothingChanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	first := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}
	before := spilledPacks(t, dir, "1")
	if len(before) == 0 {
		t.Fatalf("the first run spilled no packs under namespace 1; with nothing on the volume " +
			"there is no window for a restart to strand and this test asserts nothing")
	}

	// The restart, and the whole of the difference from the test above: the same
	// declaration, a new process — a new in-process log, empty, and a new tier
	// chain over the same directory.
	second := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch.Add(20*time.Second),
		func(*SinkOptions) {})

	if got := second.ConfigID(); got != first.ConfigID() {
		t.Errorf("the restarted run opened Configuration %d and the first opened %d, over a "+
			"segdir holding namespace %d and a resumption record describing it; nothing about "+
			"the declaration changed, so this is the same Configuration continuing and the whole "+
			"of the previous window is otherwise stranded under a number no manifest mentions "+
			"again (dev-116)", got, first.ConfigID(), first.ConfigID())
	}
	if names := spilledNamespaces(t, dir); len(names) != 1 || names[0] != "1" {
		t.Errorf("the volume holds namespaces %v after the restart, want exactly [1]; a second "+
			"namespace is the stranding itself — the bytes under the first one are still served "+
			"by URL and nothing published points at them", names)
	}
	after := spilledPacks(t, dir, "1")
	for path, digest := range before {
		if after[path] != digest {
			t.Errorf("the pack at %s is not the bytes the first run committed there; a resumed "+
				"run must write beside its own previous partitions and never over them, because "+
				"Spill.createLocked truncates and a pre-restart URL would then answer 200 with "+
				"the wrong bytes", path)
		}
	}
}

// TestARestartOverAPopulatedVolumeWithNoUsableRecordMintsAboveItsNamespaces is
// OUT-8's last clause at the channel level: a volume that holds no record that
// can be resumed mints, and mints above the namespaces already on it, leaving
// the previous run's packs where they were. internal/store's
// TestAMissingOrCorruptResumptionRecordIsAbsentRatherThanAFailure holds the read;
// this holds what the sink does with it. The two arms differ in what is said: a
// corrupt record is warned about, at every start until somebody removes it, and
// a missing one is silent, because it is what a first start looks like
// (resumptionRecord).
func TestARestartOverAPopulatedVolumeWithNoUsableRecordMintsAboveItsNamespaces(t *testing.T) {
	t.Parallel()
	const warning = "the resumption record beside segdir could not be used"

	for _, arm := range []struct {
		name     string
		spoil    func(t *testing.T, record string)
		wantWarn int
	}{
		{"corrupt", func(t *testing.T, record string) {
			t.Helper()
			if err := os.WriteFile(record, []byte(`{"type":`), 0o600); err != nil {
				t.Fatalf("corrupting %s: %v", record, err)
			}
		}, 1},
		{"missing", func(t *testing.T, record string) {
			t.Helper()
			if err := os.Remove(record); err != nil {
				t.Fatalf("removing %s: %v", record, err)
			}
		}, 0},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			first := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
			if got := first.ConfigID(); got != 1 {
				t.Fatalf("the first run wrote under Configuration %d, want 1", got)
			}
			before := spilledPacks(t, dir, "1")
			if len(before) == 0 {
				t.Fatalf("the first run spilled no packs under namespace 1; the volume has to be " +
					"populated for this test to ask anything")
			}
			arm.spoil(t, filepath.Join(dir, "ch-a", ".configuration"))

			logged := &restartMintLog{}
			second := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch.Add(20*time.Second),
				func(o *SinkOptions) {
					o.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
				})

			if got := second.ConfigID(); got != 2 {
				t.Errorf("a restart over namespace 1 with the record %s opened Configuration %d, "+
					"want 2: a volume with no record that can be resumed mints, above the "+
					"namespaces on it (OUT-8)", arm.name, got)
			}
			if names := spilledNamespaces(t, dir); len(names) != 2 {
				t.Errorf("the volume holds namespaces %v after the restart, want two: the previous "+
					"run's, left where it was, and the minted one", names)
			}
			if after := spilledPacks(t, dir, "1"); !maps.Equal(before, after) {
				t.Errorf("namespace 1's packs changed across a restart that minted above it")
			}
			if got := strings.Count(logged.String(), warning); got != arm.wantWarn {
				t.Errorf("the restart over a %s record logged %q %d times, want %d: a corrupt "+
					"record is said, a missing one is a first start and silent:\n%s",
					arm.name, warning, got, arm.wantWarn, logged.String())
			}
		})
	}
}

// restartMintLog is a log sink a test reads back after the run, guarded
// because the sink's goroutines write to it.
type restartMintLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *restartMintLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *restartMintLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestADeclarationThatChangesAndChangesBackMintsAThirdNamespace is the record's
// bound, and the property that keeps it from being a way to reuse a ConfigID.
//
// The record describes the *highest* namespace on the volume and nothing else.
// A ladder edited to B and edited back to A therefore does not go home to
// namespace 1: the record names B's namespace, A does not match it, and the
// answer is above the volume rather than back into it. Anything else would put
// two runs of A either side of a run of B in one namespace, under segment
// numbers that are wall-clock arithmetic and therefore interleave — which is the
// collision ADR-0004's numbering exists to make impossible.
func TestADeclarationThatChangesAndChangesBackMintsAThirdNamespace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	edited := func(o *SinkOptions) { o.SegmentDuration = 2 * sinkSegment }

	a := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch, func(*SinkOptions) {})
	b := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch.Add(20*time.Second), edited)
	again := editedTrunkRun(t, spilledStore(t, dir), newEvents(t), sinkEpoch.Add(40*time.Second),
		func(*SinkOptions) {})

	if a.ConfigID() != 1 || b.ConfigID() != 2 {
		t.Fatalf("the first two runs opened Configurations %d and %d, want 1 and 2", a.ConfigID(), b.ConfigID())
	}
	if got := again.ConfigID(); got != 3 {
		t.Errorf("a declaration edited away and edited back opened Configuration %d, want 3; the "+
			"record describes the highest namespace on the volume, and a declaration that does "+
			"not match it mints above it rather than returning to a namespace whose positions "+
			"interleave with its own", got)
	}
	if names := spilledNamespaces(t, dir); len(names) != 3 {
		t.Errorf("the volume holds namespaces %v, want three: a ConfigID this scheme has spent "+
			"is never spent again", names)
	}
}

// spillingStore is spilledStore as a whole node starts it, which is what the
// tests below need and the four above do not: the tier chain *and* the startup
// sweep, in cmd/open-origin's own order, with the disk tier handed back so a test
// can also do the thing a node does on the way out — seal the open packs (dev-57),
// which is what makes the last partition a run wrote readable by the next
// process at all.
//
// The sweep runs on every start and not only on a restart, because that is
// where the segdir marker is written: a volume with no marker is adopted and
// nothing under it is ever kept, so a first run that skipped it would leave a
// second run with no packs to resume from and this file's premise would be
// silently false.
func spillingStore(t *testing.T, dir string) (*store.Memory, *store.Spill) {
	t.Helper()

	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: sinkSegment}
	}
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill(%s): %v", dir, err)
	}
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{"ch-a"}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	return store.NewMemory(store.Options{WriteThrough: spill, Retention: retention}), spill
}

// resumedStore is the hot tier of a node coming back over a populated volume.
func resumedStore(t *testing.T, dir string) *store.Memory {
	t.Helper()

	segments, _ := spillingStore(t, dir)
	return segments
}

// sealed is what a run leaves on the volume when it stops on purpose: every
// open pack footered, which is what makes the partition it was writing readable
// by the next process at all (dev-57).
func sealed(t *testing.T, spill *store.Spill) {
	t.Helper()

	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}
}

// producedSpan is the lowest and highest grid position one run wrote for a
// track, read off the store it wrote into. It is the independent oracle for
// what the volume holds: nothing was evicted in a fixture this short, so every
// position the ring holds is a position the sealed packs hold too.
func producedSpan(t *testing.T, run trunkRun, track api.TrackID) (low, high int64) {
	t.Helper()

	numbers := run.segments.SegmentNumbers(api.TrackRef{
		Channel: "ch-a", ConfigID: run.ConfigID(), Track: track,
	})
	if len(numbers) == 0 {
		t.Fatalf("the run wrote no positions for %s", track)
	}
	return numbers[0], numbers[len(numbers)-1]
}

// missingSpans is every closed api.SegmentsMissing span the log holds for one
// track, as [From,To) pairs, deduplicated — the packager records a span with
// two rows and so does a seeded one, so the pairs are what the renderers
// actually project rather than the rows.
func missingSpans(t *testing.T, run trunkRun, track api.TrackID) [][2]int64 {
	t.Helper()

	seen := map[[2]int64]bool{}
	var spans [][2]int64
	for _, event := range run.timelineEvents(t) {
		missing, ok := event.(api.SegmentsMissing)
		if !ok || missing.Track != track {
			continue
		}
		span := [2]int64{missing.From, missing.To}
		if !seen[span] {
			seen[span] = true
			spans = append(spans, span)
		}
	}
	return spans
}

// handoverOf is the grid position the log says this Configuration's numbering
// takes over at: the position its earliest Interval anchored to, read the one
// way both renderers read it.
func handoverOf(t *testing.T, run trunkRun) int64 {
	t.Helper()

	position, found := timing.AnchoredAt(run.timelineEvents(t), run.ConfigID(), run.grid(t).Config())
	if !found {
		t.Fatalf("the log holds no Interval for Configuration %d", run.ConfigID())
	}
	return position
}

// TestAResumedRestartRebuildsTheAdvertisedWindowFromTheVolume is dev-119.
//
// After dev-116 a restart that resumes its namespace has the previous run's packs
// under the live ConfigID: decodable by anyone holding a URL, and listed by
// nobody — both manifests restart at the live edge and refill one segment per
// duration. The positions are on the volume, in the packs' own indexes, so the
// run that resumes can say what it inherited: its Configuration hands over at
// the lowest position the volume holds, each track's watermark is seeded at the
// highest, and the outage between them is a closed SegmentsMissing span, which
// is what internal/hls renders as EXT-X-GAP and internal/dash as a timeline
// break. Nothing new is rendered; the window is stated rather than refilled.
//
// The restart lands 20 s on, which is two partitions at this fixture's d — the
// ordinary case, where the run opens a partition of its own.
// TestAResumedRestartLandingInTheSamePartitionWritesBesideItsOwnPack is the
// other one.
func TestAResumedRestartRebuildsTheAdvertisedWindowFromTheVolume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)

	second := editedTrunkRun(t, resumedStore(t, dir), newEvents(t),
		sinkEpoch.Add(20*time.Second), func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d and the first opened %d; this test is "+
			"about what a *resumed* namespace advertises", second.ConfigID(), first.ConfigID())
	}

	var adoptedLow int64 = -1
	for _, track := range declaredFixtureTracks() {
		low, _ := producedSpan(t, first, track.id)
		if adoptedLow < 0 || low < adoptedLow {
			adoptedLow = low
		}
	}
	if got := handoverOf(t, second); got != adoptedLow {
		t.Errorf("the resumed Configuration hands over at position %d and the volume holds media "+
			"from %d; a playlist is floored at the handover and an MPD's depth is clamped by it, so "+
			"a handover at the live edge is the whole previous window listed by nobody (dev-119)",
			got, adoptedLow)
	}

	firstLive := handoverOf(t, second)
	for _, track := range declaredFixtureTracks() {
		_, high := producedSpan(t, first, track.id)
		low, _ := producedSpan(t, second, track.id)
		firstLive = low

		want := [2]int64{high + 1, low}
		spans := missingSpans(t, second, track.id)
		found := false
		for _, span := range spans {
			if span == want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: the log holds missing spans %v, and none of them is %v — the outage "+
				"between the last position the volume holds and the first this run produced. "+
				"Without it the window is advertised over positions that 404 rather than over "+
				"positions marked a gap", track.id, spans, want)
		}
	}
	if firstLive <= adoptedLow {
		t.Fatalf("the restarted run produced from position %d, at or below the adopted low %d; "+
			"this test's premise is that a restart begins above what it inherited", firstLive, adoptedLow)
	}
}

// TestAMintedRestartStillStartsAtTheLiveEdge is the negative case, and it is
// what keeps the test above from being a rule about restarts in general.
//
// An edited declaration mints a namespace of its own. There is nothing under it
// on the volume, the previous run's packs belong to a Configuration this one is
// not, and both manifests correctly begin where this process began — which is
// exactly what OUT-8 said about every restart before dev-119 and goes on saying
// about this one.
func TestAMintedRestartStillStartsAtTheLiveEdge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)

	edited := func(o *SinkOptions) { o.SegmentDuration = 2 * sinkSegment }
	second := editedTrunkRun(t, resumedStore(t, dir), newEvents(t),
		sinkEpoch.Add(20*time.Second), edited)
	if second.ConfigID() == first.ConfigID() {
		t.Fatalf("an edited declaration reused Configuration %d", second.ConfigID())
	}

	low, _ := producedSpan(t, second, "v720")
	if got := handoverOf(t, second); got != low {
		t.Errorf("a minted Configuration hands over at %d and produced from %d; a mint inherits "+
			"nothing, so it takes its numbering over where its own first position is", got, low)
	}
	for _, track := range declaredFixtureTracks() {
		if spans := missingSpans(t, second, track.id); len(spans) != 0 {
			t.Errorf("%s: a minted Configuration recorded missing spans %v; there is no window "+
				"behind it to declare holes in", track.id, spans)
		}
	}
}

// TestAResumedRestartLandingInTheSamePartitionWritesBesideItsOwnPack is the
// case the three tests above dodge by restarting 20 s later.
//
// A node killed mid-partition is restarted seconds later, into the partition it
// was writing. That is where createLocked used to open the previous run's own
// pack with O_TRUNC — which dev-116 measured and accepted, because nothing
// published referenced those positions. dev-119 publishes them, so the same
// truncate would take listed media off the volume: a position advertised in
// both manifests, fetched, and 404ing. The resumed run writes beside it.
func TestAResumedRestartLandingInTheSamePartitionWritesBesideItsOwnPack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	before := spilledPacks(t, dir, "1")
	if len(before) == 0 {
		t.Fatalf("the first run sealed no packs under namespace 1; with nothing on the volume " +
			"there is no pack for the restart to land on")
	}

	// Inside the partition the first run's last position is in, and above it: a
	// partition is max(10s, 5·d) wide and the fixture is four positions long, so
	// a restart four positions on lands in the same partition on the position
	// after the last one the first run wrote.
	second := editedTrunkRun(t, resumedStore(t, dir), newEvents(t),
		sinkEpoch.Add(4*sinkSegment), func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d and the first opened %d",
			second.ConfigID(), first.ConfigID())
	}

	for _, track := range declaredFixtureTracks() {
		_, high := producedSpan(t, first, track.id)
		low, _ := producedSpan(t, second, track.id)
		switch {
		case partitionOfPosition(high) != partitionOfPosition(low):
			t.Fatalf("%s: the first run ended in partition %d and the second opened in partition "+
				"%d; this test's premise is that they are the same one", track.id,
				partitionOfPosition(high), partitionOfPosition(low))
		case low <= high:
			t.Fatalf("%s: the second run opened at position %d, at or below the first run's last "+
				"position %d; a restart resumes above what it inherited", track.id, low, high)
		}
	}

	for path, digest := range before {
		if after := spilledPacks(t, dir, "1"); after[path] != digest {
			t.Errorf("the pack at %s is not the bytes the first run committed there; the resumed "+
				"run landed in its partition and overwrote it, and every position in it is now "+
				"advertised by both manifests and answers 404", path)
		}
	}
}

// partitionOfPosition is the partition a grid position belongs to at the
// fixture's d — internal/store's own arithmetic, restated here because the
// constant is what makes "the same partition" a premise a test can assert
// rather than hope for: max(10s, 5·d) of positions.
func partitionOfPosition(seg int64) int64 {
	width := int64(10 * time.Second / sinkSegment)
	if five := int64(5); five > width {
		width = five
	}
	return seg / width
}

// TestTheInheritedWindowStatesEveryShapeAVolumeCanBeIn is the arithmetic dev-119
// rests on, over the four shapes a volume produces rarely and a table produces
// at will.
//
// The two that are not the ordinary case are the ones worth writing down. A
// rendition whose own packs start higher than the window does — a quota that
// refused one leg's pack, a leg an operator added mid-run — carries a gap from
// the window's start up to its own media rather than shortening the window for
// everyone, because the window is listed for every rendition at once. A
// rendition with nothing on the volume at all is the same rule at its limit.
func TestTheInheritedWindowStatesEveryShapeAVolumeCanBeIn(t *testing.T) {
	t.Parallel()
	tracks := []api.TrackID{"v720", "a-main"}
	held := map[api.TrackID][]int64{
		// A hole in the middle of what this track committed: 103 and 104 are in
		// no pack, which is a partition a quota refused or a crash lost.
		"v720": {100, 101, 102, 105, 106},
	}

	resumed := inheritedWindow(tracks, held, 100, 110)

	if got, want := resumed.PackagedThrough, map[api.TrackID]int64{"v720": 106}; !maps.Equal(got, want) {
		t.Errorf("the inherited watermarks are %v, want %v — a track with nothing on the volume "+
			"claims nothing, and a track with media claims its highest position", got, want)
	}
	want := []output.Hole{
		{Track: "v720", From: 103, To: 105},
		{Track: "v720", From: 107, To: 110},
		{Track: "a-main", From: 100, To: 110},
	}
	if !slices.Equal(resumed.Holes, want) {
		t.Errorf("the inherited holes are %v, want %v — the hole inside this track's own media, "+
			"the outage up to where this run begins, and the whole window for the rendition the "+
			"volume holds nothing of", resumed.Holes, want)
	}
}

// TestAWindowInheritedWithNoOutageStatesNoHole is the case a rolling deploy
// actually produces, and the one the arithmetic has to be careful about: a
// graceful stop seals the partition it was filling (dev-57), so the previous run's
// last position is committed and this run's first is the next one. There is no
// outage, and a half-open span with To == From would be a gap over nothing —
// which internal/timing reads as a span still open and extends to the frontier,
// putting EXT-X-GAP over every position this run is about to produce.
func TestAWindowInheritedWithNoOutageStatesNoHole(t *testing.T) {
	t.Parallel()
	resumed := inheritedWindow([]api.TrackID{"v720"},
		map[api.TrackID][]int64{"v720": {100, 101, 102}}, 100, 103)

	if len(resumed.Holes) != 0 {
		t.Errorf("a window that runs straight into this run's first position states holes %v, "+
			"want none", resumed.Holes)
	}
	if got := resumed.PackagedThrough["v720"]; got != 102 {
		t.Errorf("the inherited watermark is %d, want 102", got)
	}
}

// TestAResumedRestartGapsARenditionTheVolumeDoesNotHold is the same decision
// over a real sink and a real volume: the pack holding one rendition's whole
// share of the window is removed between the runs — a quota that refused it, or
// a disk that lost it — and the restart must advertise the window it still has
// with that rendition marked a gap, rather than shortening the window for the
// renditions that are intact.
func TestAResumedRestartGapsARenditionTheVolumeDoesNotHold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)

	removed := 0
	for path := range spilledPacks(t, dir, "1") {
		if !strings.HasPrefix(path, "v720/") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, "ch-a", "1", path)); err != nil {
			t.Fatalf("removing %s: %v", path, err)
		}
		removed++
	}
	if removed == 0 {
		t.Fatalf("the first run left no v720 pack to remove; this test's premise is a rendition " +
			"the volume no longer holds")
	}

	second := editedTrunkRun(t, resumedStore(t, dir), newEvents(t),
		sinkEpoch.Add(20*time.Second), func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d and the first opened %d",
			second.ConfigID(), first.ConfigID())
	}

	audioLow, _ := producedSpan(t, first, "a-main")
	if got := handoverOf(t, second); got != audioLow {
		t.Errorf("the resumed Configuration hands over at %d and the only rendition the volume "+
			"still holds begins at %d; one leg's missing packs must not move the window the other "+
			"legs can serve", got, audioLow)
	}
	videoLow, _ := producedSpan(t, second, "v720")
	want := [2]int64{audioLow, videoLow}
	if spans := missingSpans(t, second, "v720"); !slices.Contains(spans, want) {
		t.Errorf("v720's missing spans are %v, and none of them is %v — the whole of the window "+
			"this rendition has nothing on the volume for. Without it the playlist lists positions "+
			"that 404 on one leg of the ladder and play on the others", spans, want)
	}
	if spans := missingSpans(t, second, "a-main"); slices.Contains(spans, want) {
		t.Errorf("a-main carries v720's gap %v as its own; a floor is per track and so is a hole "+
			"(%v)", want, spans)
	}
}

// TestARestartOverASurvivingLogDoesNotRebuildItsWindowFromTheVolume is the
// rebuild's other negative case, and the one the resumption test above cannot
// see: its fixture seals nothing, so a rebuild that fired there would have had
// nothing to seed and would have passed unnoticed.
//
// The rebuild is for the profile where the log died with the process. Over a
// log that survived (HA-1) the same packs sit under the same ConfigID, and
// nextConfigID resumes it by matching `prior` — deliberately *not* as
// `resumed` — because every row that describes the window is already on the
// log: the first ConfigurationOpened wins and the earliest Interval states the
// handover. A second copy seeded off the packs would state twice what is
// stated once (ADR-0004's second 2026-09-11 addendum), and a renderer would
// then read two handovers for one Configuration.
//
// Because the log survived, handoverOf(second) reads the first run's Interval
// whether or not the second run seeded anything, so the claim is about the
// rows the second run *added*: its own Interval anchors where this process
// began rather than being pulled back to the volume's oldest position, and the
// only span it records is the outage the restart itself is — never a hole read
// off a pack index, which is what a rebuild would seed and what would state the
// window twice. That one span is the obligation dev-123 and dev-124 filed: the run
// before this one either left a span open at its teardown or left the cell it
// ended in to a successor that never came, and a resumer of the same ConfigID
// is not a successor (see unsettled). The scripted clock
// stamps each run's rows at its own instant and QueryChannel orders by instant,
// so the rows after the pre-restart count are exactly the second run's.
func TestARestartOverASurvivingLogDoesNotRebuildItsWindowFromTheVolume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	events := newEvents(t)

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, events, sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	written := len(first.timelineEvents(t))

	// The same log, over exactly the volume the positive test rebuilds from.
	second := editedTrunkRun(t, resumedStore(t, dir), events, sinkEpoch.Add(20*time.Second),
		func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d and the first opened %d; this test is "+
			"about what a resumption decided against a surviving log does *not* seed",
			second.ConfigID(), first.ConfigID())
	}
	_, high := producedSpan(t, first, "v720")
	low, _ := producedSpan(t, second, "v720")
	if high >= low {
		t.Fatalf("the first run committed through %d and the second began at %d; this test's "+
			"premise is a volume holding positions below where the restart begins", high, low)
	}

	grid := second.grid(t).Config()
	anchored := false
	closed := map[api.TrackID]int{}
	for _, event := range second.timelineEvents(t)[written:] {
		switch row := event.(type) {
		case api.IntervalOpened:
			anchored = true
			if got := timing.SegmentAt(grid, row.Anchor.At); got != low {
				t.Errorf("the restarted run's own Interval anchors at position %d and it produced "+
					"from %d; the surviving log's first Interval already states this Configuration's "+
					"handover, so an anchor pulled back to the volume's oldest position states it "+
					"twice (nextConfigID, ADR-0004)", got, low)
			}
		case api.SegmentsMissing:
			_, reached := producedSpan(t, first, row.Track)
			begins, _ := producedSpan(t, second, row.Track)
			if row.From != reached+1 || row.To > begins {
				t.Errorf("%s: the restarted run recorded missing span [%d,%d) over a surviving log; "+
					"the only span it may record is the outage the restart is — from the position "+
					"after the %d the first run last completed, up to the %d this one begins at. "+
					"Anything below that is a hole read off the packs, and the window under this "+
					"namespace is already described by the rows the first run wrote (nextConfigID, "+
					"ADR-0004)", row.Track, row.From, row.To, reached, begins)
			}
			closed[row.Track]++
		}
	}
	if !anchored {
		t.Fatalf("the restarted run opened no Interval of its own; there is no anchor to judge")
	}
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if closed[track] < 2 {
			t.Errorf("%s: the restarted run recorded the outage between the runs with %d row(s); a "+
				"span carried by one row is one still open, and every renderer extends an open span "+
				"over the positions this run goes on to produce (dev-123, timing.MissingSegments)",
				track, closed[track])
		}
	}
}
