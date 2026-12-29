package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAnSRTInputsStatisticsAreReadAtEachScrapeAndItsCountersOnlyRise is
// MON-17's SRT export (dev-1663): the read a connection hands over is called at
// the scrape, so a scrape sees what the connection says then; RTT is exported
// only while a connection is live; and the counters carry every closed
// connection's counts, so a reconnect, whose library counts start again at
// zero, never lowers them.
func TestAnSRTInputsStatisticsAreReadAtEachScrapeAndItsCountersOnlyRise(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	const (
		rtt     = `open_origin_ingest_srt_rtt_seconds{channel="ch-a",input="hi"}`
		dropped = `open_origin_ingest_srt_recv_dropped_total{channel="ch-a",input="hi"}`
		lost    = `open_origin_ingest_srt_recv_lost_total{channel="ch-a",input="hi"}`
	)
	expect := func(step string, want ...string) {
		t.Helper()
		exported := scrape(t, health)
		for _, line := range want {
			if !strings.Contains(exported, line+"\n") {
				t.Errorf("%s: missing %s:\n%s", step, line, exported)
			}
		}
	}

	first := ingest.SRTStats{RTT: 20 * time.Millisecond, Dropped: 2, Lost: 5}
	closeFirst := reporter.SRTConnection("hi", func() ingest.SRTStats { return first })
	expect("the first connection", rtt+" 0.02", dropped+" 2", lost+" 5")

	first = ingest.SRTStats{RTT: 25 * time.Millisecond, Dropped: 4, Lost: 9}
	expect("the same connection, read again", rtt+" 0.025", dropped+" 4", lost+" 9")

	closeFirst()
	expect("between connections", dropped+" 4", lost+" 9")
	if exported := scrape(t, health); strings.Contains(exported, rtt) {
		t.Errorf("an input with no connection exports an RTT:\n%s", exported)
	}

	reporter.SRTConnection("hi", func() ingest.SRTStats {
		return ingest.SRTStats{RTT: 30 * time.Millisecond, Dropped: 1, Lost: 1}
	})
	expect("the second connection", rtt+" 0.03", dropped+" 5", lost+" 10")
}

// TestAClosedSRTConnectionTakesBackOnlyItsOwnRead is the hand-over's ownership
// (dev-1663): a connection that closes after a newer one on the same input
// registered, a reapply's leftover pipeline (dev-771) sharing the channel's
// health, leaves the newer read live, and its own counts, kept when it was
// replaced, are not kept twice.
func TestAClosedSRTConnectionTakesBackOnlyItsOwnRead(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")

	closeOld := reporter.SRTConnection("hi", func() ingest.SRTStats {
		return ingest.SRTStats{RTT: 20 * time.Millisecond, Dropped: 2, Lost: 5}
	})
	reporter.SRTConnection("hi", func() ingest.SRTStats {
		return ingest.SRTStats{RTT: 30 * time.Millisecond, Dropped: 1, Lost: 1}
	})
	closeOld()

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_srt_rtt_seconds{channel="ch-a",input="hi"} 0.03`,
		`open_origin_ingest_srt_recv_dropped_total{channel="ch-a",input="hi"} 3`,
		`open_origin_ingest_srt_recv_lost_total{channel="ch-a",input="hi"} 6`,
	} {
		if !strings.Contains(exported, want+"\n") {
			t.Errorf("after the older connection's late close, missing %s:\n%s", want, exported)
		}
	}
}

// TestAOneWayLatencyIsExportedPerInputAndSource is MON-17's one-way export
// (dev-1663): the last reading per input and source, and an input the
// configuration drops takes its series with it (MON-12), as its SRT reading
// does.
func TestAOneWayLatencyIsExportedPerInputAndSource(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	first := health.Open("ch-a", []api.TrackID{"v720"}, []string{"hi", "mid"}, false)
	first.OneWayLatency("hi", ingest.OneWayRTCPSR, 40*time.Millisecond)
	first.OneWayLatency("hi", ingest.OneWayRTCPSR, 30*time.Millisecond)
	first.OneWayLatency("mid", ingest.OneWayPRFT, 250*time.Millisecond)
	first.SRTConnection("hi", func() ingest.SRTStats { return ingest.SRTStats{} })

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_oneway_latency_seconds{channel="ch-a",input="hi",source="rtcp-sr"} 0.03`,
		`open_origin_ingest_oneway_latency_seconds{channel="ch-a",input="mid",source="prft"} 0.25`,
	} {
		if !strings.Contains(exported, want+"\n") {
			t.Errorf("missing %s:\n%s", want, exported)
		}
	}

	health.Open("ch-a", []api.TrackID{"v720"}, []string{"mid"}, false)
	exported = scrape(t, health)
	if strings.Contains(exported, `input="hi"`) {
		t.Errorf("the dropped input's timing series are still exported:\n%s", exported)
	}
	if !strings.Contains(exported, `open_origin_ingest_oneway_latency_seconds{channel="ch-a",input="mid",source="prft"} 0.25`) {
		t.Errorf("the kept input's one-way latency was not kept across the reopen:\n%s", exported)
	}
}
