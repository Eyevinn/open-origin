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
// shapes that shows it, tied to its issue under #1461. Member reads the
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
// domains by decision (Outside; law 5's restarts, #1446). The exceptions are
// #1451, #1482 and #1898, accepted limits that stay as classes (2026-11-11;
// #1451's narrowed 2026-11-16). #2019 is not one: it was closed not planned as
// found by synthetic test sweeps only, not seen on a real feed (user,
// 2026-11-18, on #2019), and its class stays red.
var ExpectedRed = []RedClass{
	{
		// A step on an arrival anchor moves a reordered GOP's tail across a
		// boundary no IDR opens: its P frame presents past the boundary and
		// opens N+1, and the B-frames decoded after it present before the
		// boundary (TIME-1, user 2026-11-16 on #2038). The stage refuses them on
		// StageEdge rather than place them back in N (user, 2026-11-16 on
		// #2019, widening decision 16's refusal), which emptied E1's record and
		// the monotonic laws' at 1000. The stage refuses such a unit only while
		// its decode time advances, which tells a reordered unit from a step
		// back. Monotonic under 5 and 6 keep one shape each at 100,000: a ladder
		// whose double-rate leg steps back by more than its own frame but within
		// the reference's (−2050 ticks on a 1501.5-tick frame; −3295 on a
		// 1876.875-tick one). The leg's B-frame then decodes behind its P as
		// well as presenting across the boundary, so it goes back a position.
		// Refusing every unit behind on a reordered track would hold them, but
		// it also refuses a step back's P frames. Their loss can turn a later P
		// into a decode-time repeat the stage refuses, so the packager never
		// sees the unit GEN-8 cuts a damaged position at (#2019's comment of
		// 2026-11-16, shape 8994).
		// Law 8's red is the same event's other cost: the refused unit's own
		// position lists its frames' EXTINF while its last sample runs on to a
		// later decode time, across the P that opened N+1. The refusal moves
		// the packager's drop to the stage and leaves that position as it was.
		// #2019 is closed, and its class stays red for all three. First in the
		// list: no shape of it was drawn before Fuzz reordered a step, so it
		// takes none from another class.
		Issue: "#2019", Shape: "a reordered feed stepped on an arrival anchor",
		Member: Feed.ReorderedAndStepped,
		Red: map[string]map[int]Record{
			"monotonic under 5": {1000: {}, 100000: {1, 1, 0x8b350d73e785086e}},
			"monotonic under 6": {1000: {}, 100000: {1, 1, 0xeb085ae43be55e91}},
			"8":                 {1000: {1, 1, 0x88c95d594f3f07fd}, 100000: {42, 52, 0x75dcbce79d4509a7}},
		},
	},
	{
		// An accepted limit (user, 2026-11-16, on #1938's PR #2069): a
		// rendition that alone steps back mid-stream, from late on the
		// reference to within half a frame early on it, with no re-anchor,
		// loses one to three positions after its step and then places again.
		// Law 4 held those seven shapes at 100,000 draws. The class
		// this entry first accepted (user, 2026-11-11 on #1451, reversing
		// 2026-11-10), an early sibling losing its first GOP below an anchor,
		// is gone: the stage admits an early sibling IDR into
		// the position an anchor opens, at stream start and at a re-anchor
		// (user, 2026-11-12 on #1938), which emptied law 1a's record and law
		// 4's at named and 1000 draws. Law 4's record had moved with #2027,
		// decision 18's misread allowance (user, 2026-11-15 on #2029) and
		// #2049 before that. Only the first step law 8's verdict prints moved
		// with #1938. When Fuzz reordered a step (#2038), 11 of law 8's 20 red
		// feeds drew B-frames and are judged under #2019, green there: law 8
		// keeps 9 feeds, 27 shapes. Law 4 kept its 7 shapes and 12 violations,
		// two of them reordered. #2112 (#2090) added four of the same
		// mechanism, each reordered, whose sibling's run, refused on A26, was
		// still held when the input ended: the flush concealed it onto the map
		// and now refuses it, as its bound would have. Each loses from its step
		// to the input's end, 2 to 5 positions (d of 0.5 to 2 s); drawn four
		// times as long, each loses one evidence buffer of its own units and
		// then places again: 23.976 fps 5 positions (264 units, 5.5 s), 25 fps
		// 6 (300, 6 s), 30 fps 5 (300, 10 s at d 2 s), 59.94 fps 9 (270,
		// 4.5 s); the 25 and 59.94 ones the same before #2112 (#2122).
		Issue: "#1451", Shape: "a rendition's keyframe stamped earlier than the reference's of the same instant",
		Member: Feed.EarlySibling,
		Red: map[string]map[int]Record{
			"4": {NamedDraw: {}, 1000: {}, 100000: {11, 27, 0x22af1261ca445fae}},
			"8": {1000: {}, 100000: {27, 27, 0x239bbc341d756143}},
		},
	},
	{
		// An accepted limit (user, 2026-11-11 on #1898): the class stays so the
		// oracle holds its loss at this size.
		Issue: "#1898", Shape: "video and audio stepped back together mid-GOP, the audio ahead of its video by more than its debounce",
		Member: Feed.SteppedBackTogetherAudioAhead,
		Red: map[string]map[int]Record{
			"5": {NamedDraw: {1, 1, 0x4ca273b5a6fb37c}, 1000: {}, 100000: {}},
		},
	},
	{
		// Outside the input contract, under a law that holds on every input
		// (user, 2026-10-29 on #1256 and #1482). An accepted limit (user,
		// 2026-11-11 on #1482, reversing 2026-11-10): the class stays so the
		// oracle holds its loss at this size. The band's hold judging its last
		// instant on the reference's new map (#1700) moved three more shapes
		// into it, each a sibling's first unit on a new anchor with no
		// Boundary (user, 2026-11-09 on #1482). #2027's fix turned the six
		// green: all six on a cut clock, each anchor a sibling met unmarked one
		// that clock's cut opened at an IDR after the step.
		Issue: "#1482", Shape: "the reference and the audio step together and leave a sibling outside the band",
		Member: Feed.SiblingsLeftOutOfBand,
		Red: map[string]map[int]Record{
			"2": {1000: {}, 100000: {}},
		},
	},
}

// ReorderedAndStepped is #2019's shape: a feed sent in decode order with
// B-frames, stepped, on an arrival anchor (an inherited timeline places by
// decode time, #1625).
func (f Feed) ReorderedAndStepped() bool {
	return f.Reorder > 0 && f.StepAt >= 0 && f.Inherited == ""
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

// SteppedBackTogetherAudioAhead is #1898's shape: the reference and the audio
// stepped back together from a frame inside a GOP, by at least the audio units
// the policy debounces a jump on, with the audio arriving ahead of its video by
// more than those units, so that its run is corroborated before the
// reference's opens (#1470's fix holds the rest).
func (f Feed) SteppedBackTogetherAudioAhead() bool {
	debounce := float64(f.Policy().Debounce) * f.aacFrame()
	return f.StepAt >= 0 && f.Step < 0 && f.Audio && f.StepAudio && f.Legs[0].Stepped && !f.IDRAt(f.StepAt) &&
		float64(-f.Step) >= debounce && f.AudioLead.Seconds()*float64(f.Source) > debounce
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
