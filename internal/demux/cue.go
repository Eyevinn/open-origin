package demux

import (
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// maxWaitingCues bounds the sections held for the next unit, so a flood of them on
// an input whose media has stopped holds a fixed amount of memory (ING-12). An
// encoder announces one or two splices at a time, and a unit takes them all every
// frame.
const maxWaitingCues = 16

// feedCue reassembles one packet's worth of an SCTE-35 PID (DEMUX-7).
//
// Only a whole section leaves here, and only a splice_info_section: a PID typed
// 0x86 that carries something else is not a cue fault, since the number is a
// private assignment, so any other table is passed over in silence.
func (s *Session) feedCue(st *stream, payload []byte, start, discontinuity bool) error {
	if discontinuity {
		st.cues.Reset()
	}
	sections, err := st.cues.Add(payload, start)
	if err != nil {
		s.announceOnce("cue-framing", "an SCTE-35 PID carries bytes that are no section",
			"pid", st.pid, "error", err)
	}
	for _, section := range sections {
		if section[0] != psi.SpliceTableID {
			continue
		}
		if err := psi.CheckSplice(section); err != nil {
			return err
		}
		if len(s.cues) == maxWaitingCues {
			s.announceOnce("cue-flood", "more SCTE-35 sections arrive than there is media to time them by; "+
				"dropping the oldest", "pid", st.pid, "held", maxWaitingCues)
			s.cues = s.cues[1:]
		}
		s.cues = append(s.cues, section)
	}
	return nil
}

// rideOn puts the waiting cues on the first of the units st just produced, whose
// PTS is the clock their splice times are read against (api.MediaUnit.Cues).
//
// Video carries them wherever the input has a video track, because a splice point
// is a picture's PTS and its grid position must be the one that picture gets: an
// audio track can be on a map of its own (internal/timing's trackAnchors).
func (s *Session) rideOn(st *stream, units []api.MediaUnit) {
	if len(s.cues) == 0 || len(units) == 0 || (st.what.Kind != KindVideo && s.hasVideo()) {
		return
	}
	units[0].Cues, s.cues = s.cues, nil
}

// hasVideo is whether a declared video track is bound to a PID of this input.
func (s *Session) hasVideo() bool {
	for _, st := range s.streams {
		if st.track != "" && st.what.Kind == KindVideo {
			return true
		}
	}
	return false
}
