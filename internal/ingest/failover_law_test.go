package ingest

import (
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzAFailoverOnOneClockCarriesEveryInstantOnce searches the law
// TestAFailoverOnOneClockCarriesEveryInstantOnceInOrder holds over a hand matrix
// of leads -1 to +2 (dev-1090, law 5): whichever side of the switch each leg's unit
// was decided on, the trunk carries every instant of the encoder's output once,
// in order, and each unit's PTS is its own.
//
// lead is the standby's lead in units, -3 to +3; codeOrder is the loss reported
// between the two legs' units of the switch's step (dev-466's race) rather than
// after both; bFrames presents out of decode order. The encoder's timeline runs
// from start, and restarts to base at each content index restarts names that
// lies more than a window and a lead from the switch, on either side: a restart
// inside the window is dev-979's accepted risk and not this law. The active has
// carried more than the lead's next unit before the switch's step, so the
// standby holds its copy of the trunk's last unit even when the loss lands in
// code order and the active's unit of that step is never carried: a standby
// that never held one discards what it held and counts it (dev-920), which is also
// not this law. The corpus under testdata/fuzz is the search's first three
// failing inputs, a lead of three in code order one unit short of that copy.
func FuzzAFailoverOnOneClockCarriesEveryInstantOnce(f *testing.F) {
	const maxLead = 3
	for _, seed := range []struct {
		lead              int8
		codeOrder, bFrame bool
		before, after     uint8
		start, base       uint32
		restarts          []byte
	}{
		{0, false, false, 1, 1, 0, 0, nil},                     // the hand matrix's lockstep
		{3, true, true, 1, 1, 0, 0, nil},                       // ahead by three, in code order
		{-3, false, true, 1, 1, 0, 0, nil},                     // behind by three
		{2, true, false, 60, 5, 100000, 0, []byte{10, 20, 30}}, // restarted thrice to one base, long before
		{-2, false, false, 1, 60, 1 << 31, 7, []byte{50}},      // restarted long after
	} {
		f.Add(seed.lead, seed.codeOrder, seed.bFrame, seed.before, seed.after, seed.start, seed.base, seed.restarts)
	}

	f.Fuzz(func(t *testing.T, lead int8, codeOrder, bFrames bool, before, after uint8,
		start, base uint32, restarts []byte,
	) {
		by := int64(lead) % (maxLead + 1)
		pts := presentedInOrder
		if bFrames {
			pts = withBFrames
		}
		g := newGroup(t, SwitchBackManual)
		sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
		rig := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})

		// Content index c is the encoder's c-th unit, the same on both legs;
		// switched is the active's unit on the step the switch is made.
		switched := int64(before%64) + maxLead + 2
		reach := int64(g.arbiter.window()/switchInterval) + maxLead + 1
		var lives []int64
		for _, r := range restarts {
			if c := int64(r); c > 1 && (c < switched-reach || c > switched+reach) {
				lives = append(lives, c)
			}
		}
		slices.Sort(lives)
		dts := func(c int64) int64 {
			from, life := int64(start), int64(0)
			for _, r := range lives {
				if c >= r {
					from, life = int64(base), r-1
				}
			}
			return from + c - life
		}
		take := func(leg string, c int64) {
			if c >= 1 {
				rig.take(leg, dts(c), pts, false)
			}
		}

		for c := int64(1); c < switched; c++ {
			g.clock.Advance(switchInterval)
			take("main", c)
			take("backup", c+by)
		}
		g.clock.Advance(switchInterval)
		lost := api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()}
		if codeOrder {
			take("backup", switched+by)
			g.arbiter.observed("main", lost)
			take("main", switched)
		} else {
			take("main", switched)
			take("backup", switched+by)
			g.arbiter.observed("main", lost)
		}
		last := switched + int64(after%64) + maxLead + 1
		for c := switched + 1; c <= last; c++ {
			g.clock.Advance(switchInterval)
			take("backup", c+by)
		}
		if got := g.live(); got != "backup" {
			t.Fatalf("live leg is %s after the active was lost, want backup", got)
		}

		var want []int64
		for c := int64(1); c <= last+by; c++ {
			want = append(want, dts(c))
		}
		carried := rig.carried()
		if got := dtsOf(carried); !slices.Equal(got, want) {
			t.Fatalf("lead %d, switch on unit %d, restarts at %v: the trunk carried DTS\n%v\nwant\n%v",
				by, switched, lives, got, want)
		}
		for _, unit := range carried {
			if unit.PTS != pts(unit.DTS) {
				t.Errorf("DTS %d carries PTS %d, want %d", unit.DTS, unit.PTS, pts(unit.DTS))
			}
		}
	})
}
