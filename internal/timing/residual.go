package timing

import (
	"math"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The input's shape, reported and never acted on (epic #1254 decision 15, task
// #1259): each placed video frame's residual against the grid's frame lattice,
// the frame-to-frame noise those residuals carry, and the judged jumps that noise
// would have absorbed. Nothing here moves a position, a judgement or an Interval;
// it says, before any position is lost, how close a track's input runs to the
// half frame the cut rule can tell jitter from a jump by.
//
// Video tracks only (decision 1 on #1259): the lattice is the video frame grid,
// and no source gives an audio track one. An audio series pinned at 0 would read
// as clean whatever the audio did; A/V is fluxpackr_av_drift_seconds.

// noiseWeight is the EWMA weight of the noise estimator, 1/256: about ten seconds
// of frames at 25 fps. It is the estimator decision 15's measured numbers (0 on a
// clean feed, 0.38 ms on OBS 59.94, 0.036 ms on the camera) came from, ported as
// it was run (the timing study's judge-n-noise.diff; decision 2 on #1259).
const noiseWeight = 256

// noise is one video track's estimator state: its last residual and the running
// mean of half the squared moving range (SPC's individuals chart: a step moves
// the range once, jitter on every frame), whose root is σ.
type noise struct {
	last     time.Duration
	measured bool
	variance float64 // seconds²
	alarmed  bool
}

// residual is how far ticks, counted in timescale, sits from the nearest slot of
// the grid's frame lattice: signed, early negative, and a tie at exactly half a
// frame read as late. ticks is measured from a position's boundary, which is a
// lattice slot because a segment holds whole frames (NewGrid refuses any other
// d), so the product below stays small. False when the rate has no whole frame
// duration.
func (g Grid) residual(ticks, timescale int64) (time.Duration, bool) {
	frame, err := g.frameDuration()
	if err != nil || frame <= 0 || timescale <= 0 {
		return 0, false
	}
	period := frame * timescale
	r := (ticks*g.cfg.Timescale%period + period) % period
	if 2*r > period {
		r -= period
	}
	return time.Duration(r * int64(time.Second) / (g.cfg.Timescale * timescale)), true
}

// halfFrame is half of one video frame at the grid's rate, the cut rule's one
// threshold (WithinHalfFrame), as a duration for the noise alarm to compare σ
// with.
func (g Grid) halfFrame() (time.Duration, bool) {
	frame, err := g.frameDuration()
	if err != nil || frame <= 0 {
		return 0, false
	}
	return time.Duration(frame * int64(time.Second) / (2 * g.cfg.Timescale)), true
}

// observeResidual reports a placed video frame's residual and its track's noise,
// and states the noise alarm when 3σ first reaches half a frame and when it falls
// back (decision 3 on #1259: a WARN, as the cadence change is, and no series of
// its own). gridTime is the frame's presentation on the grid, in trackGrid's
// timescale.
func (s *stage) observeResidual(track api.TrackID, trackGrid TrackGrid, gridTime int64) {
	if !s.options.Tracks[track].Video {
		return
	}
	r, ok := s.grid.residual(gridTime-trackGrid.PresentationStart(trackGrid.Segment(gridTime)), trackGrid.Timescale)
	if !ok {
		return
	}
	if s.noise == nil {
		s.noise = map[api.TrackID]*noise{}
	}
	n := s.noise[track]
	if n == nil {
		n = &noise{}
		s.noise[track] = n
	}
	if n.measured {
		mr := (r - n.last).Seconds()
		n.variance += (mr*mr/2 - n.variance) / noiseWeight
	}
	n.last, n.measured = r, true
	sigma := n.sigma()

	if s.options.Report != nil {
		s.options.Report.PTSResidual(track, r)
		s.options.Report.FrameNoise(track, sigma)
	}
	half, ok := s.grid.halfFrame()
	if !ok {
		return
	}
	switch alarm := 3*sigma >= half; {
	case alarm && !n.alarmed:
		s.log("timing: the input's frame-to-frame noise reached half a frame; "+
			"the cut rule can no longer tell jitter from a jump on this track",
			"track", track, "sigma", sigma, "half_frame", half)
	case !alarm && n.alarmed:
		s.log("timing: the input's frame-to-frame noise fell back below half a frame",
			"track", track, "sigma", sigma, "half_frame", half)
	}
	n.alarmed = 3*sigma >= half
}

// sigma is the estimator's σ.
func (n *noise) sigma() time.Duration {
	if n == nil {
		return 0
	}
	return time.Duration(math.Sqrt(n.variance) * float64(time.Second))
}

// withinNoise reports whether a jump judge decided on held would have been
// absorbed by its track's noise band (decision 15's shadow counter): the mean
// distance of the frames judged from the baseline's lattice is within 3σ/√N, N
// the frames judged. It decides nothing; judge counts it and goes on.
func (s *stage) withinNoise(held *judgement, unit api.MediaUnit, trackGrid TrackGrid) bool {
	sigma := s.noise[unit.TrackID].sigma()
	anchor := held.anchor
	edge := trackGrid.PresentationStart(s.cellOf(held.idr, trackGrid, anchor))
	base := s.baseline[unit.TrackID].off
	judged := append(append([]api.MediaUnit{}, held.after...), unit)
	var sum time.Duration
	for _, frame := range judged {
		t := anchor.GridTime(s.grid, s.placedBy(frame), trackGrid.Timescale)
		r, ok := s.grid.residual(t-edge-base, trackGrid.Timescale)
		if !ok {
			return false
		}
		sum += r
	}
	mean := sum / time.Duration(len(judged))
	band := 3 * float64(sigma) / math.Sqrt(float64(len(judged)))
	return math.Abs(float64(mean)) <= band
}
