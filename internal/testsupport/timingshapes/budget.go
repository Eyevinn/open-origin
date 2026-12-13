package timingshapes

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Policy is ADR-0008's threshold set for the feed's d, as internal/channel's
// classificationPolicy derives it (internal/channel/stages.go): half a segment
// of drift tolerated, eight frames to a verdict, one frame to judge a jump.
// Half a segment is read from here wherever a law needs it, never restated.
func (f Feed) Policy() api.ClassificationPolicy {
	return api.ClassificationPolicy{DriftTolerance: f.Segment / 2, Debounce: 8, JudgeFrames: api.DerivedJudgeFrames}
}

// SegmentTicks is d in timescale ticks, and whether it is whole there.
func (f Feed) SegmentTicks(timescale int64) (int64, bool) {
	ticks := int64(f.Segment) * timescale
	return ticks / int64(time.Second), ticks%int64(time.Second) == 0
}

// Exhaustive is the shape count from which the make switch also enumerates the
// bound (decision 23): `make test ORACLE_SHAPES=100000`.
const Exhaustive = 100000

// Seed is the fixed seed every run draws from unless ORACLE_SEED names another
// (the decision of 2026-10-21): a fixed seed logged by the test.
const Seed = 1256

// Budget is the shapes per law and the seed, from the environment the Makefile
// passes ORACLE_SHAPES and ORACLE_SEED through: 1,000 shapes per law and Seed
// when unset (the decision of 2026-10-21). The caller logs both, so a red run
// is replayed with them.
func Budget() (shapes int, seed int64, err error) {
	shapes, seed = 1000, Seed
	if v := os.Getenv("ORACLE_SHAPES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("ORACLE_SHAPES=%q is not a positive count", v)
		}
		shapes = n
	}
	if v := os.Getenv("ORACLE_SEED"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("ORACLE_SEED=%q is not an integer", v)
		}
		seed = n
	}
	return shapes, seed, nil
}
