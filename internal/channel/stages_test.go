package channel

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A node built without a health store hands Stages a nil Reporter, and the
// packager's contract for that is "nil reports nothing" (fragment.go). Wrapping
// the nil would turn every method the wrapper does not define into a call on a
// nil embedded interface — a panic where the contract promises silence.
func TestAnnouncingRefusalsWithoutAHealthStoreDoesNotPanic(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	report := announceRefusals(nil, log, api.ChannelID("c1"))
	if report == nil {
		return // no reporter is the documented way of reporting nothing
	}
	report.SegmentProduced(api.TrackID("v"), 1, time.Time{})
	report.SegmentRefused(api.TrackID("v"), 1, nil)
}
