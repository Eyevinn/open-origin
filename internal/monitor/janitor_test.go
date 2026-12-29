package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// These tests exercise store.Reporter's shape rather than monitor.Reporter's:
// *Health satisfies internal/store's own narrow interface directly (see the doc
// comment on Health), keying the channel out of the api.TrackRef the store already
// had to build. So the calls below go straight to Health's methods, the way
// internal/store itself does, rather than through Channel(id).

// TestResidentIsAbsentBeforeTheFirstSweep: the ring-fill gauge is written once
// the janitor has run for a track at all, zero included — but not before, the
// same "absent beats zero" rule freshness is under, because before any sweep
// there is nothing the janitor can honestly say about this track's ring.
func TestResidentIsAbsentBeforeTheFirstSweep(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_partition_resident_segments") {
		t.Errorf("a channel the janitor has not swept exports a resident series:\n%s", exported)
	}

	health.Resident(api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, 0)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_partition_resident_segments{channel="ch-a",track="v720"} 0`) {
		t.Errorf("a swept track holding zero segments has no series — zero is a fact once the janitor has run:\n%s",
			exported)
	}
}

// TestHeldByCommitIsExportedPerTrackAndGoesWithTheNamespace is dev-2322's gauge:
// absent until the store reports it, the sum of a track's namespaces while it
// does, back to 0 when the commit settles, and gone with the last namespace.
func TestHeldByCommitIsExportedPerTrackAndGoesWithTheNamespace(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a")
	const family = "open_origin_partition_held_by_commit"
	if exported := scrape(t, health); strings.Contains(exported, family) {
		t.Errorf("a channel the store has not reported for exports %s:\n%s", family, exported)
	}

	retired := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	live := api.TrackRef{Channel: "ch-a", ConfigID: 2, Track: "v720"}
	for _, step := range []struct {
		ref        api.TrackRef
		partitions int
		want       string
	}{
		{retired, 1, "1"},
		{live, 2, "3"},
		{retired, 0, "2"},
		{live, 0, "0"},
	} {
		health.HeldByCommit(step.ref, step.partitions)
		line := family + `{channel="ch-a",track="v720"} ` + step.want + "\n"
		if exported := scrape(t, health); !strings.Contains(exported, line) {
			t.Errorf("after config %d reported %d, want %q:\n%s", step.ref.ConfigID, step.partitions, line, exported)
		}
	}

	health.Released(retired)
	health.Released(live)
	if exported := scrape(t, health); strings.Contains(exported, family) {
		t.Errorf("a track whose last namespace was released still exports %s:\n%s", family, exported)
	}
}

// TestEvictionsAreAbsentUntilTheFirstNonEmptyEviction: a zero-segment eviction
// (a partition the track never wrote into) must not grow a series, the same
// reading Dropped(edge, n) already gives for n <= 0 — an alert should not have
// to explain a counter that ticks on partitions with nothing in them.
func TestEvictionsAreAbsentUntilTheFirstNonEmptyEviction(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	health.PartitionEvicted(ref, 3, 0)
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_partition_evictions_total") {
		t.Errorf("a zero-segment eviction grew a series:\n%s", exported)
	}

	health.PartitionEvicted(ref, 4, 15)
	health.PartitionEvicted(ref, 5, 3)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_partition_evictions_total{channel="ch-a",track="v720"} 18`) {
		t.Errorf("the eviction counter did not accumulate across sweeps:\n%s", exported)
	}
}

// TestTimeShiftDepthIsAbsentUntilTheJanitorHasRun is the series a SIGHUP that
// changes window is verified against — absent while eviction is unconfigured
// for the channel, because a depth of 0 would read as "no time-shift at all"
// rather than "nobody has said anything yet".
func TestTimeShiftDepthIsAbsentUntilTheJanitorHasRun(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_time_shift_depth_seconds") {
		t.Errorf("a channel with eviction unconfigured exports a depth series:\n%s", exported)
	}

	health.TimeShiftDepth("ch-a", 62*time.Second)

	exported := scrape(t, health)
	if !strings.Contains(exported, `open_origin_time_shift_depth_seconds{channel="ch-a"} 62`) {
		t.Errorf("the depth series did not report the janitor's figure:\n%s", exported)
	}
}

// TestPartitionSeriesKeyByTheRefsChannelNotAHandle: the store never receives a
// per-channel handle, only *Health itself — so calling these methods for a
// channel that has not called Health.Channel yet must be a safe no-op, the
// same reading every other channelHealth lookup already gives an unknown
// channel.
func TestPartitionSeriesAreANoOpForAnUnknownChannel(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	ref := api.TrackRef{Channel: "ch-ghost", ConfigID: 1, Track: "v720"}
	health.PartitionEvicted(ref, 0, 5)
	health.Resident(ref, 5)
	health.TimeShiftDepth("ch-ghost", time.Minute)

	if exported := scrape(t, health); strings.Contains(exported, "ch-ghost") {
		t.Errorf("a channel that was never registered exports a series:\n%s", exported)
	}
}

// TestSpillResidentIsAZeroOnceTheTierHasLookedAtTheTrack: the disk gauge takes
// the same shape the ring's does. "This track has no packs" is a fact about a
// configured spill tier and an absence is not — a configured tier that has not
// rolled yet and no tier at all are different operational states, and the graph
// has to be able to tell them apart.
func TestSpillResidentIsAZeroOnceTheTierHasLookedAtTheTrack(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_spill_resident_bytes") {
		t.Errorf("a channel with no spill tier exports a resident-bytes series:\n%s", exported)
	}

	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	health.SpillResident(ref, 0)
	if exported := scrape(t, health); !strings.Contains(exported,
		`open_origin_spill_resident_bytes{channel="ch-a",track="v720"} 0`) {
		t.Errorf("a tier holding nothing for a track it has looked at has no series:\n%s", exported)
	}

	// A gauge, so the second report replaces the first rather than adding to
	// it: the store already keeps the total, and accumulating here would
	// double-count every roll.
	health.SpillResident(ref, 4096)
	health.SpillResident(ref, 2048)
	if exported := scrape(t, health); !strings.Contains(exported,
		`open_origin_spill_resident_bytes{channel="ch-a",track="v720"} 2048`) {
		t.Errorf("the resident gauge accumulated instead of replacing:\n%s", exported)
	}
}

// TestPackSeriesFollowTheRefusedRule: the two pack counters are absent until
// the first occurrence, so a fleet of healthy tracks does not bury the one
// whose volume is full. The refusal counter is the one an operator alerts on —
// the resident gauge beside it merely stops growing, which is also what a quiet
// channel looks like.
func TestPackSeriesFollowTheRefusedRule(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	exported := scrape(t, health)
	if strings.Contains(exported, "open_origin_spill_packs_total") ||
		strings.Contains(exported, "open_origin_spill_packs_refused_total") {
		t.Errorf("a channel with no spill tier exports a pack counter:\n%s", exported)
	}

	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	health.PackWritten(ref, 11, 4096)
	health.PackWritten(ref, 12, 4096)

	exported = scrape(t, health)
	if !strings.Contains(exported, `open_origin_spill_packs_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("the committed-pack counter did not accumulate across rolls:\n%s", exported)
	}
	if strings.Contains(exported, "open_origin_spill_packs_refused_total") {
		t.Errorf("a tier that has refused nothing exports a refusal counter:\n%s", exported)
	}

	health.PackRefused(ref, 13)
	if exported = scrape(t, health); !strings.Contains(exported,
		`open_origin_spill_packs_refused_total{channel="ch-a",track="v720"} 1`) {
		t.Errorf("the refusal counter did not appear:\n%s", exported)
	}
}

// TestSpillSeriesAreANoOpForAnUnknownChannel is the partition series' own rule
// applied to the three new methods, for the identical reason: the store holds
// *Health and not a per-channel handle, so it can report for a channel that has
// not registered yet.
func TestSpillSeriesAreANoOpForAnUnknownChannel(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	ref := api.TrackRef{Channel: "ch-ghost", ConfigID: 1, Track: "v720"}
	health.SpillResident(ref, 4096)
	health.PackWritten(ref, 1, 4096)
	health.PackRefused(ref, 2)

	if exported := scrape(t, health); strings.Contains(exported, "ch-ghost") {
		t.Errorf("a channel that was never registered exports a series:\n%s", exported)
	}
}

// TestTheStoresPerTrackSeriesWithholdADerivedTrack: the five methods above are
// the store's per-track families, and the store is name-blind — an I-frame track
// writes partitions and packs under its own keys like any other, so a
// derived track reaches every one of them. MON-12 is why that is not allowed to
// show: PKG-12's second mechanism mints one derived track per video rendition,
// so a family that took them would double the video side of its cardinality on
// every ladder. The packager already withholds the derived track from the health
// rows it owns (fragmenter.reporter); these are withheld for the same reason.
// The thumbnail track is the second derived kind and is withheld for the same
// cardinality (dev-1005): its stage writes sheets through the same store.
func TestTheStoresPerTrackSeriesWithholdADerivedTrack(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)
	health.Channel("ch-a")

	for _, kind := range []iframe.Kind{iframe.KindIFrame, iframe.KindThumbnail} {
		derived := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: api.TrackID("v720" + kind.Suffix())}
		health.Resident(derived, 2)
		health.PartitionEvicted(derived, 4, 15)
		health.SpillResident(derived, 4096)
		health.PackWritten(derived, 1, 4096)
		health.PackRefused(derived, 2)

		exported := scrape(t, health)
		for _, line := range strings.Split(exported, "\n") {
			if strings.Contains(line, kind.Suffix()+`"`) {
				t.Errorf("a series carries the derived track %s as a label value: %s", derived.Track, line)
			}
		}
	}

	// The parent still gets all five, so what is withheld is the derived name and
	// not the family: a filter that silenced the whole of the janitor's reporting
	// would pass the loop above and lose every series MON-12 does permit.
	parent := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	health.Resident(parent, 2)
	health.PartitionEvicted(parent, 4, 15)
	health.SpillResident(parent, 4096)
	health.PackWritten(parent, 1, 4096)
	health.PackRefused(parent, 2)

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_partition_resident_segments{channel="ch-a",track="v720"} 2`,
		`open_origin_partition_evictions_total{channel="ch-a",track="v720"} 15`,
		`open_origin_spill_resident_bytes{channel="ch-a",track="v720"} 4096`,
		`open_origin_spill_packs_total{channel="ch-a",track="v720"} 1`,
		`open_origin_spill_packs_refused_total{channel="ch-a",track="v720"} 1`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("the declared track lost its series %q:\n%s", want, exported)
		}
	}
}

// TestAReleasedNamespaceTakesItsStoreSeriesWithItUnlessTheTrackIsStillDeclared
// is dev-579: a rendition a new Configuration dropped is cut by Open, and the old
// namespace's sweeps then recreate its store series until the store releases
// it. The release deletes them. A track the open Configuration still declares
// keeps its counters, because its live namespace reports under the same channel
// and track, and its resident gauges lose only the released namespace's share
// (dev-786).
func TestAReleasedNamespaceTakesItsStoreSeriesWithItUnlessTheTrackIsStillDeclared(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Open("ch-a", []api.TrackID{"v720", "v1080"}, nil, false)
	health.Open("ch-a", []api.TrackID{"v720"}, nil, false)
	live := api.TrackRef{Channel: "ch-a", ConfigID: 2, Track: "v720"}
	health.Resident(live, 4)
	health.SpillResident(live, 200)

	for _, track := range []api.TrackID{"v720", "v1080"} {
		// The old Configuration's namespace, still being swept.
		ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: track}
		health.Resident(ref, 3)
		health.PartitionEvicted(ref, 4, 5)
		health.SpillResident(ref, 100)
		health.PackWritten(ref, 4, 100)
		health.PackRefused(ref, 5)
		health.SpillReadFailed(ref)
		health.Released(ref)
	}

	exported := scrape(t, health)
	for _, line := range strings.Split(exported, "\n") {
		if strings.Contains(line, `track="v1080"`) {
			t.Errorf("the dropped rendition's series outlived its namespace's release: %s", line)
		}
	}
	for _, family := range []string{
		`open_origin_partition_resident_segments{channel="ch-a",track="v720"} 4` + "\n",
		`open_origin_partition_evictions_total{channel="ch-a",track="v720"}`,
		`open_origin_spill_resident_bytes{channel="ch-a",track="v720"} 200` + "\n",
		`open_origin_spill_packs_total{channel="ch-a",track="v720"}`,
		`open_origin_spill_packs_refused_total{channel="ch-a",track="v720"}`,
		`open_origin_spill_read_failures_total{channel="ch-a",track="v720"}`,
	} {
		if !strings.Contains(exported, family) {
			t.Errorf("the release of a retired namespace took %s for a track the live Configuration still declares:\n%s",
				family, exported)
		}
	}
}

// TestOpenCutsEveryNamespaceOfADroppedTracksResidentGauges is dev-786's half of
// dev-572: a Configuration that drops a rendition takes its resident gauges, every
// ConfigID's share of them, at Open.
func TestOpenCutsEveryNamespaceOfADroppedTracksResidentGauges(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Open("ch-a", []api.TrackID{"v720", "v1080"}, nil, false)
	for _, configID := range []api.ConfigID{1, 2} {
		ref := api.TrackRef{Channel: "ch-a", ConfigID: configID, Track: "v1080"}
		health.Resident(ref, 3)
		health.SpillResident(ref, 100)
		health.HeldByCommit(ref, 1)
	}
	health.Open("ch-a", []api.TrackID{"v720"}, nil, false)

	if exported := scrape(t, health); strings.Contains(exported, `track="v1080"`) {
		t.Errorf("a rendition the opened Configuration dropped keeps a resident gauge:\n%s", exported)
	}
}

// TestSpillReadFailuresAreAbsentUntilTheFirst is dev-570's series: a counter per
// track, absent until a read fails, the rule packs_refused is under.
func TestSpillReadFailuresAreAbsentUntilTheFirst(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a")
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_spill_read_failures_total") {
		t.Errorf("a track with no failed read exports the series:\n%s", exported)
	}
	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
	health.SpillReadFailed(ref)
	health.SpillReadFailed(ref)
	if exported := scrape(t, health); !strings.Contains(exported,
		`open_origin_spill_read_failures_total{channel="ch-a",track="v720"} 2`) {
		t.Errorf("two failed reads are not counted:\n%s", exported)
	}
}
