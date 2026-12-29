package timing

import (
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// LostAfter is a paced stage's lostAfter (pacing.go) for a segment duration and
// the frame rate the stage reads it at: a twentieth of the segment, or two frame
// intervals where those are longer, and a twentieth of the segment alone with no rate known.
// It is here for a caller outside the package that waits on a paced stage's
// release and has to move with it (dev-1081: the encoder-restart lane's
// outage-evidence bound). pacing.go's lostAfter calls it with the rate it reads
// (the built grid's, or the declared one); TestLostAfterIsTheStagesOwn holds
// the two equal on both, built and not.
func LostAfter(segment time.Duration, rate api.Rational) time.Duration {
	lost := segment / 20
	if rate.Num > 0 && rate.Den > 0 {
		lost = max(lost, 2*time.Duration(int64(time.Second)*rate.Den/rate.Num))
	}
	return lost
}
