package channel

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// periodPolicyDocument is a channel that writes periodPolicy, and ch-b beside it
// one that does not, so a lookup that answered for the wrong channel answers
// "configuration".
const periodPolicyDocument = `
channels: "ch-a": {
	periodPolicy: %q
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 4_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}
}
channels: "ch-b": {}
`

// TestAPeriodPolicyEditAppliesFromTheNextInterval is dev-1063's live field read
// end to end (dev-1113): a loaded "interval" re-anchors into a Period of its own,
// cfg-1-i2, and after a reload to "configuration" the next re-anchor opens
// Interval 3 with no Period. The channel runs the stages the composition root
// builds, with the policy read off a config.Store as serve.go reads it, so the
// per-channel lookup Stages hands each sink is in the path.
//
// The encoder restarts its timeline twice, the fixture arriving 10 s and then
// 20 s on with its timestamps where they were (restartedAfter). The reload
// waits for Interval 2 in the log, which is where the writer read its policy,
// and lands before any unit of the second restart is sent.
func TestAPeriodPolicyEditAppliesFromTheNextInterval(t *testing.T) {
	t.Parallel()
	load := func(policy string) *config.Config {
		cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(periodPolicyDocument, policy))))
		if err != nil {
			t.Fatalf("loading the document: %v", err)
		}
		return cfg
	}
	configs := config.NewStore(load(api.PeriodPerInterval))
	lookup := func(id api.ChannelID) string {
		cfg, _ := configs.Current()
		return cfg.Channels[id].PeriodPolicy
	}

	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	clock := timing.NewScriptedClock(sinkEpoch)
	current, _ := configs.Current()
	_, sink := Stages(Options{Store: segments, Timeline: events, PeriodPolicy: lookup})(hub.StageOptions{
		ID:     "ch-a",
		Config: current.Channels["ch-a"],
		Clock:  clock,
	})

	units := readFixture(t)
	in := make(chan api.MediaUnit)
	drained := make(chan error, 1)
	go func() { drained <- sink(t.Context(), in, nil) }()
	send := func(feed []fixtureUnit) {
		for _, unit := range feed {
			in <- unit.mediaUnit(sinkEpoch)
		}
	}
	opened := func() []api.IntervalOpened {
		var out []api.IntervalOpened
		for _, event := range channelEvents(t, events) {
			if interval, ok := event.(api.IntervalOpened); ok {
				out = append(out, interval)
			}
		}
		return out
	}

	send(units)
	send(restartedAfter(units, 10*time.Second))
	for deadline := time.Now().Add(testsupport.WaitCap(t)); len(opened()) < 2; time.Sleep(time.Millisecond) {
		if !time.Now().Before(deadline) {
			t.Fatalf("the first restart opened %d Intervals before the test's deadline, want 2", len(opened()))
		}
	}
	configs.Swap(load(api.PeriodPerConfiguration))
	send(restartedAfter(units, 20*time.Second))
	close(in)
	if err := <-drained; err != nil {
		t.Fatalf("Drain: %v", err)
	}

	type recorded struct {
		Config   api.ConfigID
		Interval api.IntervalID
		Policy   string
	}
	var got []recorded
	for _, interval := range opened() {
		got = append(got, recorded{interval.ConfigID, interval.IntervalID, interval.PeriodPolicy})
	}
	// The default is recorded as empty (output.Writer.periodPolicy).
	want := []recorded{
		{1, 1, api.PeriodPerInterval},
		{1, 2, api.PeriodPerInterval},
		{1, 3, ""},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("IntervalOpened (config, interval, policy) = %v, want %v", got, want)
	}

	run := &starvedRun{events: events, segments: segments, clock: clock}
	at := sinkEpoch.Add(20*time.Second + lastArrival + 2*sinkSegment)
	mpd := string(fetch(t, originOver(t, run), "/channels/ch-a/dash/manifest.mpd?nowMS="+decimal(at.UnixMilli())))
	listed := periodElements(mpd)
	if ids := slices.Sorted(maps.Keys(listed)); !slices.Equal(ids, []string{"cfg-1", "cfg-1-i2"}) {
		t.Errorf("Periods = %v, want [cfg-1 cfg-1-i2]: Interval 2 opened under \"interval\" and "+
			"Interval 3 under \"configuration\"\n%s", ids, mpd)
	}
}
