package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestTheFrontiersTableAnswersEachChannelsTarget: the origin reads a PDT
// channel's presentation delay off the Frontier the channel was built with
// (dev-1357). A channel with none, a channel rebuilt with none, a forgotten one
// and a nil table all answer zero, which leaves the document's 2·d.
func TestTheFrontiersTableAnswersEachChannelsTarget(t *testing.T) {
	t.Parallel()
	var none *Frontiers
	if got := none.PresentationDelay("ch"); got != 0 {
		t.Errorf("a nil table answers %v, want 0", got)
	}
	table := NewFrontiers()
	frontier := inputclock.NewFrontier(time.Minute, 2*time.Second)
	now := time.Unix(1_800_000_000, 0)
	frontier.Listed("v", now, 4*time.Second, now)
	table.set("pdt", frontier)
	if got, want := table.PresentationDelay("pdt"), 4*time.Second; got != want {
		t.Errorf("a PDT channel at T = 4s answers %v, want T = %v", got, want)
	}
	if got := table.PresentationDelay("other"); got != 0 {
		t.Errorf("a channel with no Frontier answers %v, want 0", got)
	}
	table.set("pdt", nil)
	if got := table.PresentationDelay("pdt"); got != 0 {
		t.Errorf("a channel rebuilt with no Frontier answers %v, want 0", got)
	}
	table.set("pdt", frontier)
	table.Forget("pdt")
	if got := table.PresentationDelay("pdt"); got != 0 {
		t.Errorf("a forgotten channel answers %v, want 0", got)
	}
}

// TestStagesRecordAPDTChannelsFrontierInTheTable: the stage a node builds for
// an hls-program-date-time channel records the Frontier it judges positions on,
// and a rebuild on another anchor drops it, so the origin reads the cap of the
// clock the channel runs and never a stale one (dev-1357).
func TestStagesRecordAPDTChannelsFrontierInTheTable(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
channels: news: {
	anchorSource:    "arrival-time"
	frameRate:       "25"
	segmentDuration: "2s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "https://origin.example/master.m3u8"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2, rendition: "audio"},
		]
	}
}
`)))
	if err != nil {
		t.Fatal(err)
	}
	table := NewFrontiers()
	stages := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: newEvents(t), Frontiers: table})
	build := func(anchor string) {
		ch := cfg.Channels["news"]
		ch.AnchorSource = anchor
		stages(hub.StageOptions{ID: "news", Config: ch, Clock: timing.NewScriptedClock(sinkEpoch)})
	}

	build(config.AnchorHLSProgramDateTime)
	if table.held["news"] == nil {
		t.Fatal("a PDT channel's stage recorded no Frontier, so the origin reads no cap for it")
	}
	build(config.AnchorArrivalTime)
	if frontier, held := table.held["news"]; held {
		t.Errorf("a stage rebuilt on arrival-time kept the PDT Frontier %p", frontier)
	}
}
