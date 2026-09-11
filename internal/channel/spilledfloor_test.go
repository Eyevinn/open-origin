package channel

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The ConfigID a restarted node mints, and the two answers it has to give.
//
// nextConfigID projects the numbering out of the timeline, and in the standalone
// profile that log lives in the process: a restarted node reads an empty one,
// concludes the channel has never run, and answers ConfigID 1 — whatever the
// operator edited in between, and however much of the previous run's media is
// still on the volume under `1/`. That is #40, and the fix is a floor read back
// off the spill directory's own names.
//
// Both tests below run over a real segdir because the floor is a fact about a
// directory, and both feed real media through the sink because slate is written
// to the ring and to nothing below it (AD-6) — a channel that only ever filled
// spills nothing, so it could not collide with anything and would prove nothing
// here.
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
// ConfigID — and the channel's resumption record (`.configuration`, #116) is a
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

// TestAStandaloneRestartMintsAboveTheNamespacesOnTheVolume is #40's defect,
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
			"already using, so the floor has to come off the directory names (#40)",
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
// once per restart (#116).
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
			"again (#116)", got, first.ConfigID(), first.ConfigID())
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
