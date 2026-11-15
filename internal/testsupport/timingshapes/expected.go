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
// domains by decision (Outside; law 5's restarts, #1446). The exceptions are
// #1451, #1482 and #1898, accepted limits that stay as classes (2026-11-11).
var ExpectedRed = []RedClass{
	{
		// An accepted limit (user, 2026-11-11 on #1451, reversing 2026-11-10):
		// the class stays so the oracle holds its loss at this size. Law 4's
		// record grew with #2027's fix, its loss the same: the Intervals a cut
		// clock opened at every IDR had been allowing it. It shrank when law 4
		// took decision 18's misread allowance (user, 2026-11-15 on #2029), and
		// grew back by the 31 shapes whose allowance forgave a loss no misread
		// caused when it took only a misread IDR's own position (#2049).
		Issue: "#1451", Shape: "a rendition's keyframe stamped earlier than the reference's of the same instant",
		Member: Feed.EarlySibling,
		Red: map[string]map[int]Record{
			"1a": {NamedDraw: {1, 1, 0xdedb7a56fb395148}, 1000: {40, 45, 0x4f4a419b5fdd9ee}, 100000: {3589, 3983, 0x9d7678ddc30f24d3}},
			"4":  {NamedDraw: {}, 1000: {52, 58, 0x78d92d654349ebee}, 100000: {5654, 6721, 0xc804985e3f9a22}},
			"8":  {1000: {}, 100000: {60, 60, 0x92c50740b056d07c}},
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
