package api

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// FuzzALockIsTheSameWhateverOrderItsLogWasAppendedIn searches the law the
// fixture's future-dated EPG row states once (dev-1090, law 2): TimingLockAt orders
// the log by event time, so a log appended in another order projects the same
// lock at every instant.
//
// The law is narrowed to what is true. The sort is stable, and two rows at one
// instant keep the order they were appended in, which is meaningful: a
// Configuration and the Interval that opens under it at the same instant are
// read in that order, and reversed the Interval opens under a Configuration not
// yet in force. So the permutations searched keep the relative order of rows
// that share a stamp, and move everything else. The fold's associativity, a
// prefix folded and then the rest, is not searched: TimingLockAt takes the whole
// log and has no step to resume from.
//
// script is a causally ordered life — each byte a step of zero to three seconds,
// zero being a tie, and an operation: a Configuration opening (closing the open
// Interval first, as a reconfiguration does), an Interval opening or closing,
// or a filler row the fold reads past. shuffle permutes it.
func FuzzALockIsTheSameWhateverOrderItsLogWasAppendedIn(f *testing.F) {
	const (
		configure = iota
		open
		closeInterval
		filler
	)
	op := func(kind, step byte) byte { return kind<<2 | step }
	for _, seed := range []struct{ script, shuffle []byte }{
		// A Configuration, then its Interval a second later, appended reversed.
		{[]byte{op(configure, 0), op(open, 1)}, []byte{0}},
		// A reconfiguration with every row at one instant: no permutation moves them.
		{[]byte{op(configure, 0), op(open, 0), op(configure, 0), op(open, 0)}, []byte{3, 2, 1}},
		// A life: anchor break across a filler span, a second Interval, a reconfiguration.
		{[]byte{op(configure, 0), op(open, 0), op(closeInterval, 2), op(filler, 0), op(open, 3),
			op(configure, 1), op(open, 0), op(filler, 2)}, []byte{7, 1, 5, 0, 2, 6, 4}},
	} {
		f.Add(seed.script, seed.shuffle)
	}

	grid := GridConfig{
		SegmentDuration:   480000,
		Timescale:         240000,
		FrameRate:         Rational{Num: 25, Den: 1},
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
	f.Fuzz(func(t *testing.T, script, shuffle []byte) {
		var (
			log      []TimelineEvent
			at       = lockEpoch
			config   ConfigID
			interval IntervalID
			opened   bool
		)
		closeOpen := func(reason IntervalReason) {
			if opened {
				log = append(log, IntervalClosed{ConfigID: config, IntervalID: interval, Reason: reason, Closed: at})
				opened = false
			}
		}
		for _, b := range script {
			at = at.Add(time.Duration(b&3) * time.Second)
			switch (b >> 2) % 4 {
			case configure:
				closeOpen(IntervalReconfigured)
				config++
				interval = 0
				log = append(log, ConfigurationOpened{
					ConfigID: config, Grid: grid, Tracks: []TrackID{"v0"}, Opened: at,
				})
			case open:
				if config == 0 || opened {
					continue
				}
				interval++
				opened = true
				log = append(log, IntervalOpened{
					ConfigID: config, IntervalID: interval,
					Anchor: TimingAnchor{PTS: int64(b), At: at}, Opened: at,
				})
			case closeInterval:
				closeOpen(IntervalAnchorBroken)
			case filler:
				log = append(log, FillerOpened{ConfigID: config, From: at})
			}
		}

		// Any permutation, then each instant's rows put back in their own order
		// into the places the permutation gave that instant.
		permuted := append([]TimelineEvent(nil), log...)
		for i := len(permuted) - 1; i > 0 && len(shuffle) > 0; i-- {
			j := int(shuffle[i%len(shuffle)]) % (i + 1)
			permuted[i], permuted[j] = permuted[j], permuted[i]
		}
		next := map[time.Time][]TimelineEvent{}
		for _, event := range log {
			next[event.At()] = append(next[event.At()], event)
		}
		for i, event := range permuted {
			permuted[i] = next[event.At()][0]
			next[event.At()] = next[event.At()][1:]
		}

		instants := []time.Time{lockEpoch.Add(-time.Nanosecond), at.Add(time.Second)}
		for _, event := range log {
			instants = append(instants, event.At().Add(-time.Nanosecond), event.At())
		}
		for _, instant := range instants {
			want, wantErr := TimingLockAt(log, instant)
			if wantErr != nil && !errors.Is(wantErr, ErrNoTimingLock) {
				t.Fatalf("the log as appended does not project at %s: %v\n%#v", instant, wantErr, log)
			}
			got, gotErr := TimingLockAt(permuted, instant)
			if (gotErr == nil) != (wantErr == nil) ||
				errors.Is(gotErr, ErrNoTimingLock) != errors.Is(wantErr, ErrNoTimingLock) ||
				!reflect.DeepEqual(got, want) {
				t.Fatalf("at %s the log as appended projects %+v (%v), and appended as\n%#v\nprojects %+v (%v)",
					instant, want, wantErr, permuted, got, gotErr)
			}
		}
	})
}
