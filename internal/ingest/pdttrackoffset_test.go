package ingest

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// onTheGridShape sets s up as #2354's shape needs (d = 4 s, reference v) on the
// channel's moves, and returns the PDT a whole second before grid line n.
func onTheGridShape(p *pdtSession, s *hlsSession, moves *trackMoves) func(n int64) time.Time {
	s.branch.options.SegmentDuration, s.grid = 4*time.Second, 4*deliveredTimescale
	s.branch.options.Pull.ReferenceVideo, s.branch.options.Pull.moves = "v", moves
	base := p.base.Truncate(4 * time.Second).Add(-time.Second)
	return func(n int64) time.Time { return base.Add(time.Duration(n) * 4 * time.Second) }
}

// offsets is what p's reporter last read per track, and forgets it.
func (p *pdtSession) offsets() map[api.TrackID]time.Duration {
	p.reporter.mu.Lock()
	defer p.reporter.mu.Unlock()
	offsets := p.reporter.offsets
	p.reporter.offsets = nil
	return offsets
}

// TestTheTrackOffsetReadsEachTracksMoveOffItsPDTAgainstTheReference is #2356's
// criterion 1 on #2354's shape (skynewsarabia, trial #2353): at d = 4 s the
// video PDT is printed in whole seconds, one second before each grid line, and
// the audio's to the millisecond. place moves the video 1 s onto the grid line,
// R being a whole second, and the audio by its video's move (#2354), so the
// reference video reads 0 and the audio 0 too: the move off each track's PDT
// less the reference's, not the difference of their PDT − tfdt offsets.
func TestTheTrackOffsetReadsEachTracksMoveOffItsPDTAgainstTheReference(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	video := p.f
	p.audio(48000)
	audio := p.f
	for n := range int64(3) {
		p.f = video
		if got := p.fragment(n, uint64(n)*4*90000, pdt(n), 0); len(got) != 25 {
			t.Fatalf("video segment %d, its PDT a whole second before the grid line, offered %d units", n, len(got))
		}
		p.f = audio
		p.audioFragment(n, uint64(n)*4*48000, pdt(n), 48000)
	}
	offsets := p.offsets()
	if got, ok := offsets["v"]; !ok || got != 0 {
		t.Errorf("the reference video reads %v (reported %t), want 0", got, ok)
	}
	if got, ok := offsets["a"]; !ok || got != 0 {
		t.Errorf("the audio reads %v (reported %t), want 0: moved 1 s on with its video", got, ok)
	}
}

// secondSession is another hls-pull input of p's channel, reporting to p's
// reporter and telling its PDT through pdt, with the audio track a on it.
func (p *pdtSession) secondSession(pdt *PDTFacts) *follower {
	p.t.Helper()
	s := testPullSession(p.t, "http://origin.example", &bytes.Buffer{}, p.reporter)
	s.branch.options.Timescale, s.branch.options.Refusals, s.branch.options.Pull.PDT = timing.VideoTimescale, p.refusals, pdt
	held := p.f
	p.f = &follower{s: s, track: "v"}
	p.audio(48000)
	audio := p.f
	p.f = held
	return audio
}

// TestATrackOnAnInputWithoutTheReferenceReadsAgainstIt is B3 of #2418's review:
// on an hls-program-date-time channel whose video and audio come through two
// active hls-pull inputs, the audio's input never places the reference, and
// still reads the audio's move against the video's, the channel's.
func TestATrackOnAnInputWithoutTheReferenceReadsAgainstIt(t *testing.T) {
	p := newPDTSession(t)
	moves := &trackMoves{}
	pdt := onTheGridShape(p, p.f.s, moves)
	video := p.f
	audio := p.secondSession(p.facts)
	onTheGridShape(p, audio.s, moves)
	for n := range int64(3) {
		p.f = video
		p.fragment(n, uint64(n)*4*90000, pdt(n), 0)
		p.f = audio
		p.audioFragment(n, uint64(n)*4*48000, pdt(n), 48000)
	}
	if got, ok := p.offsets()["a"]; !ok || got != -time.Second {
		t.Errorf("the audio, on an input without the reference, reads %v (reported %t), want -1s", got, ok)
	}
}

// TestEveryBranchOfOneStartSharesTheChannelsTrackMoves is B4 of #2418's review:
// the tests above hand each session the moves themselves, so this one holds
// what Composite hands them. Every input of one start gets the same moves, or a
// track on an input without the reference never reads (none), or never reads
// against it (one each); the next start gets its own.
func TestEveryBranchOfOneStartSharesTheChannelsTrackMoves(t *testing.T) {
	o := CompositeOptions{Inputs: []InputSpec{{Name: "vid"}, {Name: "aud"}}}
	var arbitrating atomic.Pointer[arbiter]
	start, next := o.branches(&arbitrating), o.branches(&arbitrating)
	if start[0].Pull.moves == nil || start[0].Pull.moves != start[1].Pull.moves {
		t.Errorf("one start's branches hold the moves %p and %p, want one shared", start[0].Pull.moves, start[1].Pull.moves)
	}
	if next[0].Pull.moves == start[0].Pull.moves {
		t.Errorf("the next start holds the last start's moves %p, want its own", next[0].Pull.moves)
	}
}

// TestAStandbysMovesReadNothingAndAnInputThatStopsCarryingDropsItsOwn is B2 and
// N1 of #2418's review: an input that does not carry the channel reports no
// offset for media the channel never carried, and once it stops carrying, the
// moves it recorded are no longer what the carrying input's tracks read against.
func TestAStandbysMovesReadNothingAndAnInputThatStopsCarryingDropsItsOwn(t *testing.T) {
	p := newPDTSession(t)
	moves := &trackMoves{}
	carrying := false
	p.f.s.branch.options.Pull.PDT = &PDTFacts{to: p.facts, carrying: func() bool { return carrying }}
	pdt := onTheGridShape(p, p.f.s, moves)
	video := p.f
	p.audio(48000)
	audio := p.f
	segment := func(n int64) {
		p.f = video
		p.fragment(n, uint64(n)*4*90000, pdt(n), 0)
		p.f = audio
		p.audioFragment(n, uint64(n)*4*48000, pdt(n), 48000)
	}

	segment(0)
	if offsets := p.offsets(); len(offsets) != 0 {
		t.Errorf("a standby read %v, want nothing: the channel never carried its media", offsets)
	}
	carrying = true
	segment(1)
	if got, ok := p.offsets()["a"]; !ok || got != 0 {
		t.Fatalf("carrying, the audio reads %v (reported %t), want 0", got, ok)
	}
	carrying = false
	segment(2)
	p.offsets()

	other := p.secondSession(p.facts)
	onTheGridShape(p, other.s, moves)
	p.f = other
	p.audioFragment(3, 3*4*48000, pdt(3), 48000)
	if offsets := p.offsets(); len(offsets) != 0 {
		t.Errorf("the input now carrying read %v before its reference placed, want nothing: "+
			"the stopped input's moves are dropped", offsets)
	}
}
