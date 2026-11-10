package timingshapes

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"testing"
)

// RedClass is one entry of the oracle's expected-red list (user, 2026-10-28
// on #1256): a defect inside a law's domain the oracle found, the class of
// shapes that shows it, tied to its open issue under #1461. Member reads the
// shape's inputs, never a run's outcome, and Policy, when set, is the one
// packager policy (GEN-8) the class is held under. Not every shape of a class is
// red, because each defect needs more than its shape states and the issue
// owes the mechanism, so a class never excuses its shapes wholesale: Red
// records, per law and per draw (Draw), exactly what the law found broken on
// them (Record). Anything that moves it fails the law: a fix rewrites or
// removes the entry in the same change, and a worse loss inside a member, or
// one member's loss traded for another's, is a regression. A draw the list
// records nothing for asserts only that no shape outside every class is red.
type RedClass struct {
	Issue, Shape string
	Member       func(Feed) bool
	Policy       string
	Red          map[string]map[int]Record
}

// Record is what one law found broken on one class's shapes in one draw: how
// many of them were red, how many violations they carried between them (each
// a missing Boundary, a map gap, a chain break or an EXTINF, on one track), and
// a digest of every red shape with its violations, so that a loss which moves
// between members, or grows in one as another's is fixed, fails too.
type Record struct {
	Red, Violations int
	Digest          uint64
}

func (r Record) String() string { return fmt.Sprintf("{%d, %d, %#x}", r.Red, r.Violations, r.Digest) }

// ExpectedRed is the list, for every law in every package that holds one.
// Accepted limits are not on it: they are outside the loss and sync laws'
// domains by decision (Outside; law 5's restarts, #1446).
var ExpectedRed = []RedClass{
	{
		Issue: "#1451", Shape: "a rendition's keyframe stamped earlier than the reference's of the same instant",
		Member: Feed.EarlySibling,
		Red: map[string]map[int]Record{
			"1a": {NamedDraw: {1, 1, 0xdedb7a56fb395148}, 1000: {36, 38, 0x73a6d9755a850c03}, 100000: {3520, 3941, 0x637c4bab98728412}},
			"4":  {NamedDraw: {}, 1000: {61, 79, 0x917ac310997c0089}, 100000: {5976, 7619, 0x85956118a2fec2ca}},
			"8":  {1000: {}, 100000: {60, 63, 0x1e7769eb5299ccd}},
		},
	},
	{
		Issue: "#1467", Shape: "the frame rate undeclared",
		Member: func(f Feed) bool { return !f.Declared },
		Red: map[string]map[int]Record{
			"1a": {NamedDraw: {4, 5, 0x9d78a1ece2bb7adb}, 1000: {}, 100000: {}},
			"4":  {NamedDraw: {2, 6, 0x7b59f2361c41e1b2}, 1000: {}, 100000: {}},
		},
	},
	{
		Issue: "#1470", Shape: "video and audio stepped back together mid-GOP, by the audio's debounce or more",
		Member: Feed.SteppedBackTogether,
		Red: map[string]map[int]Record{
			"5": {NamedDraw: {1, 1, 0x72b38188ab8a9818}, 1000: {4, 4, 0xcbc76d9fb1cbd1ad}, 100000: {271, 434, 0xa9d2e2775d4c26cb}},
		},
	},
	{
		// Half its shapes went with #1700's misplaced fix (half a frame read
		// as the cut rule does), one named shape and five of the 100,000.
		Issue: "#1472", Shape: "an early step under a frame the millisecond clock takes past half a frame",
		Member: Feed.EarlyStepOnMilliseconds,
		Red: map[string]map[int]Record{
			"4": {NamedDraw: {1, 2, 0xb8a0790b4be8af4b}, 1000: {}, 100000: {5, 10, 0x97bdd8a4887b4c0c}},
		},
	},
	{
		// On a millisecond clock with the reference stepped, a late step under
		// a frame the clock's cut can take to a frame, on a ladder whose
		// stepped renditions are skewed late (user, 2026-11-07 on #1700). The
		// issue's second shape is fixed (misplaced reads half a frame as the
		// cut rule does); this one is the band's, split to wave C (user,
		// 2026-11-09 on #1700 and #1482).
		Issue: "#1700", Shape: "a late step under a frame on a millisecond clock losing a position past law 4's allowance",
		Member: func(f Feed) bool {
			if f.Clock <= 1 || f.StepAt < 0 || !f.Legs[0].Stepped || f.Step <= 0 {
				return false
			}
			size, frame := float64(f.Step), f.FrameTicks()
			for _, leg := range f.Legs {
				if leg.Stepped && !leg.Double && leg.Skew > 0 && size < frame && size+float64(f.quantum()) >= frame {
					return true
				}
			}
			return false
		},
		Red: map[string]map[int]Record{
			"4": {NamedDraw: {}, 1000: {}, 100000: {1, 2, 0x49706c6212cffcaf}},
		},
	},
	{
		// Outside the input contract, under a law that holds on every input
		// (user, 2026-10-29 on #1256 and #1477).
		Issue: "#1477", Shape: "a rendition outside the band, packaged under splice",
		Member: func(f Feed) bool { return f.OutOfBand(f.Units()) }, Policy: "splice",
		Red: map[string]map[int]Record{
			"7": {1000: {}, 100000: {1, 1, 0x2de758e28a58bcf2}},
		},
	},
	{
		// Outside the input contract, under a law that holds on every input
		// (user, 2026-10-29 on #1256 and #1482).
		Issue: "#1482", Shape: "the reference and the audio step together and leave a sibling outside the band",
		Member: Feed.SiblingsLeftOutOfBand,
		Red: map[string]map[int]Record{
			"2": {1000: {}, 100000: {2, 2, 0x647670dfe937e57f}},
		},
	},
	{
		// The state invariant A1 (internal/timing/invariants.go, #1676): the
		// rate detection locks is no broadcast rate.
		Issue: "#1467", Shape: "the frame rate undeclared",
		Member: func(f Feed) bool { return !f.Declared },
		Red: map[string]map[int]Record{
			"A1": {NamedDraw: {3, 3, 0xb90958d4ba2885fc}, 1000: {}, 100000: {}},
		},
	},
	{
		// #1459's spec red (#1679): a ladder leg other than the reference
		// whose arrival is off the instant it maps to by more than anomalous's
		// margin for a track with nothing placed, d + DriftTolerance behind or
		// DriftTolerance ahead, read off the Lag it was sent with against the
		// reference's. Held to suspectBound, then refused, it loses every
		// position until the flush. Law 1a's red; law 4, whose domain holds
		// every shape of law 1a's and allows none without an Interval, records
		// the same loss.
		Issue: "#1459", Shape: "a sibling arriving off its map past the margin for a track with nothing placed",
		Member: func(f Feed) bool {
			if f.Lag == nil || len(f.Legs) < 2 || f.StepAt >= 0 || f.Restart != nil {
				return false
			}
			tolerance := f.Policy().DriftTolerance
			for _, leg := range f.Legs[1:] {
				late := f.Lag(leg.ID, 0) - f.Lag(f.Reference(), 0)
				if late > f.Segment+tolerance || late < -tolerance {
					return true
				}
			}
			return false
		},
		Red: map[string]map[int]Record{
			"1a": {NamedDraw: {2, 26, 0xbb8d10a6748dd0c9}, 1000: {}, 100000: {}},
			"4":  {NamedDraw: {2, 26, 0x6d22f4d37265d5bb}, 1000: {}, 100000: {}},
		},
	},
}

// SiblingsLeftOutOfBand is #1482's shape: on a ladder with audio, the
// reference and the audio step together, a sibling does not, and the feed's
// input has keyframes out of the band (OutOfBand over the whole feed, input only).
func (f Feed) SiblingsLeftOutOfBand() bool {
	if f.StepAt < 0 || !f.Audio || !f.StepAudio || !f.Legs[0].Stepped {
		return false
	}
	for _, leg := range f.Legs[1:] {
		if !leg.Stepped {
			return f.OutOfBand(f.Units())
		}
	}
	return false
}

// EarlySibling is #1451's shape: on a ladder, a rendition's keyframe stamped
// earlier than the reference's keyframe of the same instant, at start or
// after either steps (inside the band, up to half a frame early).
func (f Feed) EarlySibling() bool {
	for _, offsets := range f.KeyframeOffsets(f.Units()) {
		if slices.Min(offsets) < 0 {
			return true
		}
	}
	return false
}

// EarlyStepOnMilliseconds is #1472's shape: on a millisecond clock, an early
// step under a frame whose stamps the clock's cut can take past half a frame.
func (f Feed) EarlyStepOnMilliseconds() bool {
	if f.Clock <= 1 || f.StepAt < 0 || f.Step >= 0 || !f.Legs[0].Stepped {
		return false
	}
	size := float64(-f.Step)
	return 2*(size+float64(f.quantum())) > f.FrameTicks() && size < f.FrameTicks()
}

// quantum is the most the clock's cut moves a stamp, in source ticks.
func (f Feed) quantum() int64 {
	switch {
	case f.Clock <= 1:
		return 1
	case f.Round:
		return f.Clock / 2
	}
	return f.Clock - 1
}

// SteppedBackTogether is #1470's shape: the reference and the audio stepped
// back together from a frame inside a GOP, by at least the audio units the
// policy debounces a jump on.
func (f Feed) SteppedBackTogether() bool {
	debounce := float64(f.Policy().Debounce) * f.aacFrame()
	return f.StepAt >= 0 && f.Step < 0 && f.Audio && f.StepAudio && f.Legs[0].Stepped && !f.IDRAt(f.StepAt) &&
		float64(-f.Step) >= debounce
}

// Expected is the class law holds f's shape in, if any, for a law that
// packages nothing.
func Expected(f Feed, law string) *RedClass { return ExpectedUnder(f, law, "") }

// ExpectedUnder is the class law holds f's shape in, if any, packaged under
// policy.
func ExpectedUnder(f Feed, law, policy string) *RedClass {
	for i, c := range ExpectedRed {
		if _, listed := c.Red[law]; listed && (c.Policy == "" || c.Policy == policy) && c.Member(f) {
			return &ExpectedRed[i]
		}
	}
	return nil
}

// NamedDraw is the draw key of the named shapes alone, judged apart from any
// fuzzed draw.
const NamedDraw = 0

// Draw is the key a run's class records are kept under: its shapes per law
// at the default seed, or -1 for another seed, which the list cannot record.
func Draw(shapes int, seed int64) int {
	if seed != Seed {
		return -1
	}
	return shapes
}

// Tally counts one law's shapes: those outside every class it broke, keeping
// the first few, and each class's Record.
type Tally struct {
	mu                sync.Mutex
	checked, violated int
	members           map[string]int
	got               map[string]Record
	first             []string
	firstRed          map[string][]string
}

// Judge counts one shape the law ranged over, with every violation it found:
// none, or only "", when the law held.
func (tl *Tally) Judge(shape any, class *RedClass, broke ...string) {
	var violations []string
	for _, v := range broke {
		if v != "" {
			violations = append(violations, v)
		}
	}
	slices.Sort(violations)
	verdict := strings.Join(violations, "\n\t\t")
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.checked++
	if class != nil {
		if tl.members == nil {
			tl.members, tl.got, tl.firstRed = map[string]int{}, map[string]Record{}, map[string][]string{}
		}
		tl.members[class.Issue]++
		if len(violations) == 0 {
			return
		}
		// A sum, so the digest does not depend on the order shapes are judged in.
		h := fnv.New64a()
		_, _ = fmt.Fprintf(h, "%v\n%s", shape, verdict) // a hash.Hash's Write never fails
		r := tl.got[class.Issue]
		r.Red, r.Violations, r.Digest = r.Red+1, r.Violations+len(violations), r.Digest+h.Sum64()
		tl.got[class.Issue] = r
		if len(tl.firstRed[class.Issue]) < 3 {
			tl.firstRed[class.Issue] = append(tl.firstRed[class.Issue], fmt.Sprintf("%v\n\t\t%s", shape, verdict))
		}
		return
	}
	if len(violations) == 0 {
		return
	}
	tl.violated++
	if len(tl.first) < 5 {
		tl.first = append(tl.first, fmt.Sprintf("%v\n\t\t%s", shape, verdict))
	}
}

// Checked is how many shapes the law ranged over.
func (tl *Tally) Checked() int {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return tl.checked
}

// Violated is how many shapes outside every class the law broke.
func (tl *Tally) Violated() int {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return tl.violated
}

// Report fails the law on a shape outside every class it broke, and on a
// class whose Record for draw differs from the list's.
func (tl *Tally) Report(t testing.TB, name, claim string, draw int) {
	t.Helper()
	expected := 0
	for _, r := range tl.got {
		expected += r.Red
	}
	t.Logf("law %-3s %6d shapes: %6d green, %4d expected red, %d red outside the list", name, tl.checked,
		tl.checked-tl.violated-expected, expected, tl.violated)
	if tl.checked == 0 {
		t.Errorf("law %s: no shape reached it", name)
	}
	if tl.violated > 0 {
		t.Errorf("law %s (%s) broken on %d of %d shapes outside the expected-red list; the first:\n\t%s",
			name, claim, tl.violated, tl.checked, strings.Join(tl.first, "\n\t"))
	}
	for _, c := range ExpectedRed {
		records, listed := c.Red[name]
		if !listed {
			continue
		}
		got := tl.got[c.Issue]
		t.Logf("          %s (%s): %d of its %d shapes red, record %v at draw %d", c.Issue, c.Shape, got.Red,
			tl.members[c.Issue], got, draw)
		want, recorded := records[draw]
		if !recorded || got == want {
			continue
		}
		var moved string
		switch {
		case got.Violations > want.Violations:
			moved = "more violations: a regression inside the class"
		case got.Violations < want.Violations:
			moved = "fewer violations: a fix, which rewrites or removes the entry in the same change"
		default:
			moved = "as many violations, broken differently: a loss moved between its shapes, or grew in one as another's was fixed"
		}
		t.Errorf("law %s: %s's class (%s) records %v (red shapes, violations, digest), the expected-red list %v: %s; "+
			"its first red shapes:\n\t%s", name, c.Issue, c.Shape, got, want, moved,
			strings.Join(tl.firstRed[c.Issue], "\n\t"))
	}
}
