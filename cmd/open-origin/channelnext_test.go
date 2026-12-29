package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: serve wires the origin's programme list to the schedules
// table through one function, channelNext, which resolves a channel's next
// programme from the schedule its live snapshot declares (dev-1565).

// epg is an XMLTV file of two programmes on the XMLTV channel "epg": A from
// 14:00 to 14:30 and B from 15:00 to 16:00, with a gap between them.
const epg = `<tv>
<programme channel="epg" start="20261102140000 +0000" stop="20261102143000 +0000"><title>A</title></programme>
<programme channel="epg" start="20261102150000 +0000" stop="20261102160000 +0000"><title>B</title></programme>
</tv>`

func instantOf(t *testing.T, s string) time.Time {
	t.Helper()
	instant, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return instant
}

// TestAChannelsNextProgrammeIsTheOneItsDeclaredScheduleStartsNext is dev-1565:
// channelNext is the origin's Next, the programme listed on
// /channels/{ch}/programmes after the airing one (OUT-12). It reads the
// schedule the channel's live snapshot declares, so with `return nil` in its
// place a node lists no upcoming programme and every other test stays green.
//
// The channel declares an XMLTV file whose programmes the hourly default does
// not generate (A, B), which is what makes the declared source an assertion: a
// lookup that dropped it would answer from the default.
func TestAChannelsNextProgrammeIsTheOneItsDeclaredScheduleStartsNext(t *testing.T) {
	file := filepath.Join(t.TempDir(), "epg.xml")
	if err := os.WriteFile(file, []byte(epg), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, `channels: {
	declared: schedule: xmltv: {file: %q, channel: "epg", refresh: "15m"}
	plain: {}
}
`, file)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	configs := config.NewStore(cfg)

	// The node's channel stage installs and polls the schedule; a Run whose
	// context has already ended polls the file once and returns.
	schedules := schedule.NewSchedules(nil)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	schedules.For("declared", cfg.Channels["declared"].Schedule).
		Run(ended, timing.NewScriptedClock(instantOf(t, "2026-11-02T14:00:00Z")))

	next := channelNext(configs, schedules)

	for _, c := range []struct {
		name string
		id   api.ChannelID
		when string
		want *api.ProgrammeEntry
	}{
		{"during A, B is next", "declared", "2026-11-02T14:10:00Z", &api.ProgrammeEntry{
			ProgrammeID: "declared/2026-11-02T15:00:00Z", From: instantOf(t, "2026-11-02T15:00:00Z"), To: instantOf(t, "2026-11-02T16:00:00Z"), Title: "B"}},
		{"in the gap after A, B is next", "declared", "2026-11-02T14:45:00Z", &api.ProgrammeEntry{
			ProgrammeID: "declared/2026-11-02T15:00:00Z", From: instantOf(t, "2026-11-02T15:00:00Z"), To: instantOf(t, "2026-11-02T16:00:00Z"), Title: "B"}},
		{"during B, nothing is next", "declared", "2026-11-02T15:30:00Z", nil},
		{"a channel with no declaration has no next", "undeclared", "2026-11-02T14:10:00Z", nil},
		{"a channel with no schedule has the hourly default's", "plain", "2026-11-02T14:10:00Z", &api.ProgrammeEntry{
			ProgrammeID: "plain/2026-11-02T15:00:00Z", From: instantOf(t, "2026-11-02T15:00:00Z"), To: instantOf(t, "2026-11-02T16:00:00Z"), Title: "plain 15:00"}},
	} {
		got := next(c.id, instantOf(t, c.when))
		switch {
		case c.want == nil && got != nil:
			t.Errorf("%s: next = %+v, want none", c.name, *got)
		case c.want != nil && got == nil:
			t.Errorf("%s: next = none, want %+v", c.name, *c.want)
		case c.want != nil && *got != *c.want:
			t.Errorf("%s: next = %+v, want %+v", c.name, *got, *c.want)
		}
	}
}
