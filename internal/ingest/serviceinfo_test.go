package ingest

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/demux"
)

// The branch's half of DEMUX-6: what it forwards off a demux session, and how
// often. The session is stubbed rather than fed a transport stream — what the
// SDT and EIT bytes decode to is internal/demux/psi's question, asked there, and
// what this asks is the one thing only this layer can get wrong.

func TestServiceInformationIsForwardedOncePerSectionAndNotOncePerDatagram(t *testing.T) {
	recorder := &recordingReporter{}
	b := &branch{report: report{to: recorder}}

	first := time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)
	source := &stubbedSession{
		service: demux.ServiceInfo{ID: 1, Name: "Kanal Ett", Provider: "Eyevinn", At: first},
		programmes: []demux.ProgrammeInfo{
			{Title: "Nyheterna", Start: first.Add(-30 * time.Minute), Duration: time.Hour, At: first},
			{Following: true, Title: "Vädret", At: first},
		},
	}

	// A datagram carries seven transport packets and a branch reads thousands a
	// second, while an SDT repeats about every two. Forwarding what the session
	// holds on every pass would be that ratio in calls, all of them saying the
	// same thing — and the one that mattered would be the section instant, which
	// only moves when a section actually arrives.
	for range 100 {
		b.reportServiceInformation(source)
	}

	if recorder.services != 1 {
		t.Errorf("100 passes over one SDT forwarded %d service reports, want 1", recorder.services)
	}
	if recorder.programmes != 2 {
		t.Errorf("100 passes over one present/following pair forwarded %d reports, want 2",
			recorder.programmes)
	}
	if recorder.service.Name != "Kanal Ett" || recorder.service.Provider != "Eyevinn" ||
		recorder.service.ID != 1 || !recorder.service.At.Equal(first) {
		t.Errorf("the service forwarded as %+v", recorder.service)
	}

	// A section repeated with a later instant is a new observation even though
	// nothing in it changed. That is the whole of the freshness evidence a
	// staleness rule reads: an SDT that says the same thing every two seconds is
	// a stream that is still talking.
	second := first.Add(2 * time.Second)
	source.service.At = second
	b.reportServiceInformation(source)

	if recorder.services != 2 {
		t.Errorf("a repeated SDT with a later instant forwarded %d reports in total, want 2",
			recorder.services)
	}
	if !recorder.service.At.Equal(second) {
		t.Errorf("the repeated SDT was stamped %s, want %s", recorder.service.At, second)
	}
}

// TestASessionThatHasHeardNothingForwardsNothing is the absent-versus-empty rule
// at the seam: a stream with no SDT must produce no report at all, because a
// report of an empty name is what turns "never observed" into "observed as
// nothing" one layer up.
func TestASessionThatHasHeardNothingForwardsNothing(t *testing.T) {
	recorder := &recordingReporter{}
	b := &branch{report: report{to: recorder}}

	b.reportServiceInformation(&stubbedSession{})

	if recorder.services != 0 || recorder.programmes != 0 {
		t.Errorf("a session that has heard nothing forwarded %d service and %d programme reports",
			recorder.services, recorder.programmes)
	}
}

type stubbedSession struct {
	service    demux.ServiceInfo
	known      bool
	programmes []demux.ProgrammeInfo
}

func (s *stubbedSession) ServiceInfo() (demux.ServiceInfo, bool) {
	return s.service, s.known || !s.service.At.IsZero()
}

func (s *stubbedSession) Programmes() []demux.ProgrammeInfo { return s.programmes }
