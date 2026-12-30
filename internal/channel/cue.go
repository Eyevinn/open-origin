package channel

import (
	"time"

	"github.com/Eyevinn/open-origin/internal/ads"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// maxRecentCues is how many logged cues the sink keeps to tell news from a repeat
// (ads.Adds). A break is two, and its repeats follow within seconds, so it is
// many breaks back; a repeat older than that costs the log one row and a manifest
// nothing.
const maxRecentCues = 64

// noteCues places the SCTE-35 cues a unit carries on the grid and logs the ones
// that say something new (AD-1, AD-2, ARC-3).
//
// The splice time is mapped by the unit's own anchor, relative to the unit's own
// PTS, so a cue that names a picture's PTS gets the instant that picture gets. It
// is never moved to a segment boundary: the cue is stated where it is, and no
// segment changes for it.
//
// A cue that arrives before a Configuration is open waits for one, since the
// appender is the generation's.
func (s *Sink) noteCues(placed timing.GridUnit) error {
	for _, section := range placed.Unit.Cues {
		parsed, err := ads.Parse(section)
		if err != nil {
			s.cueRefused(err)
			continue
		}
		if len(parsed.Cues) == 0 {
			continue
		}
		pts := placed.Unit.PTS
		if parsed.Timed {
			pts += timing.WrapNear(parsed.PTS - pts)
		}
		timescale := placed.Grid.Config().Timescale
		cue := api.SpliceCue{
			Splice:    placed.Grid.InstantOf(placed.Anchor.GridTime(placed.Grid, pts, timescale), timescale),
			Section:   section,
			Announced: s.stampAt(placed.Unit.TrackID, s.arrival(placed.Unit)),
		}
		s.waitingCues = append(s.waitingCues, cue)
		s.waitingCues = s.waitingCues[max(0, len(s.waitingCues)-maxRecentCues):]
	}
	return s.logCues()
}

// logCues appends the waiting cues under the open generation.
func (s *Sink) logCues() error {
	if len(s.waitingCues) == 0 || s.current == nil {
		return nil
	}
	if s.recentCues == nil {
		recorded, err := s.recordedCues()
		if err != nil {
			return err
		}
		s.recentCues = recorded
	}
	for _, cue := range s.waitingCues {
		if !ads.Adds(s.recentCues, cue) {
			continue
		}
		if err := s.current.writer.RecordCue(cue); err != nil {
			return err
		}
		s.recentCues = append(s.recentCues, cue)
		s.recentCues = s.recentCues[max(0, len(s.recentCues)-maxRecentCues):]
		if log := s.channelLog(); log != nil {
			log.Info("an SCTE-35 cue", "splice", cue.Splice.UTC().Format(time.RFC3339Nano),
				"ahead", cue.Splice.Sub(cue.Announced).Round(time.Millisecond).String())
		}
	}
	s.waitingCues = nil
	return nil
}

// recordedCues reads back the newest cues the channel's log holds, so a sender
// that repeats one across a channel restart, or to the node that takes over, adds
// no second row for it.
func (s *Sink) recordedCues() ([]api.SpliceCue, error) {
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		return nil, err
	}
	recorded := make([]api.SpliceCue, 0, maxRecentCues)
	for _, event := range events {
		if cue, ok := event.(api.SpliceCue); ok {
			recorded = append(recorded, cue)
		}
	}
	return recorded[max(0, len(recorded)-maxRecentCues):], nil
}

// cueRefused says once that the input sends a cue this build cannot read. Once,
// because a sender repeats its cues and the reason with them.
func (s *Sink) cueRefused(err error) {
	if s.cueComplained {
		return
	}
	s.cueComplained = true
	if log := s.channelLog(); log != nil {
		log.Warn("an SCTE-35 cue of this input cannot be read and is not stated in the manifests", "error", err)
	}
}
