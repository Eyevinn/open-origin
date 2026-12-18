package timing

import "strings"

// invariantCheck is violated's production call site (task #1678): with
// StageOptions.TimingInvariants on, the stage judges its own state after each
// unit forward takes and once it stops (abandon, which flush ends in), as the
// unit runner does, and reports what broke. Nothing else changes: a violation
// is counted and logged, and the stage carries on as it would have without the
// check, as the packager's identity counter does
// (open_origin_output_identity_violations_total).
//
// A red invariant is re-evaluated on every unit, so a WARN per unit floods
// (#1467's 92 lines in 4 s). The invariants are stated per anchor, so the
// anchor is the reset: one WARN per invariant per anchor, and the counter per
// judgement (lead, 2026-11-09). The reset is the anchor or its break
// generation (#1836), the stage's view of an
// Interval: an Interval's identity is the sink's, stamped after this stage
// (GridUnit.IntervalID), so one a Configuration change or a key rotation opens
// without moving the anchor resets nothing here, and the span before the
// first anchor counts as one (review r1 of PR #1730).
type invariantCheck struct {
	// watch is what left the stage since the last check (deliver appends to
	// emitted), and the state at it.
	watch watch

	// warned is every invariant logged while the anchor on was in force.
	on     Anchor
	breaks int // s.breaks when warned was last reset: a value-equal re-anchor moves it, not on (#1836)
	warned map[string]bool

	// judge is violated; a test forces a violation through it.
	judge func(watch) []string
}

// newInvariantCheck is s's check when its options turn it on, with every
// invariant's series reported at zero (MON-11's first-increment trap), and nil
// when they do not: then nothing is judged and no series exists.
func newInvariantCheck(s *stage) *invariantCheck {
	if !s.options.TimingInvariants {
		return nil
	}
	if s.options.Report != nil {
		for _, id := range invariantIDs {
			s.options.Report.TimingInvariantViolated(id, 0)
		}
	}
	return &invariantCheck{watch: newWatch(), warned: map[string]bool{}, judge: s.violated}
}

// checkInvariants judges the stage against what it emitted since the last
// check: each invariant broken counts once, and is logged once per anchor generation.
// A clause violated keys apart (invariantClauses) counts as its invariant.
func (s *stage) checkInvariants() {
	c := s.invariants
	if c == nil {
		return
	}
	if s.anchor != c.on || s.breaks != c.breaks {
		c.on, c.breaks, c.warned = s.anchor, s.breaks, map[string]bool{}
	}
	counted := map[string]bool{}
	for _, v := range c.judge(c.watch) {
		key, _, _ := strings.Cut(v, ":")
		id, _, _ := strings.Cut(key, " ")
		if counted[id] {
			continue
		}
		counted[id] = true
		if s.options.Report != nil {
			s.options.Report.TimingInvariantViolated(id, 1)
		}
		if !c.warned[id] {
			c.warned[id] = true
			s.log("timing: the stage's state breaks a timing invariant; nothing is refused, "+
				"and the invariant is not logged again while this anchor is in force",
				"invariant", id,
				"violation", v)
		}
	}
	c.watch = s.watched(c.watch)
}
