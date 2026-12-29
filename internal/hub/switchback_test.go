package hub_test

import (
	"context"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

var inputActive = regexp.MustCompile(
	`(?m)^open_origin_input_active\{channel="` + ledgerChannel + `",input="([^"]*)"\} (\d+)$`)

// live is the leg open_origin_input_active names as carrying the channel, read
// off /metrics as an operator reads it; "" if no leg or more than one does.
func (l *ledger) live() string {
	var legs []string
	for _, m := range inputActive.FindAllStringSubmatch(l.scrape(), -1) {
		if m[2] == "1" {
			legs = append(legs, m[1])
		}
	}
	if len(legs) != 1 {
		return ""
	}
	return legs[0]
}

// TestAManualChannelRestartedByANonLiveEditComesUpOnTheActive is the way back
// from a manual hold the user guide names (switchBack, "manual"), through the
// hub: a channel that failed over and stayed on its standby once the active
// came back is restarted by an edit outside config.LiveFields, and the channel
// the restart builds is on the active with both legs delivering. The arbiter
// half, that a new arbiter starts on the active, is
// internal/ingest's TestARestartedChannelIsBackOnTheActive; this is the path
// that has to build that new arbiter, with the stages serve builds (dev-1171).
func TestAManualChannelRestartedByANonLiveEditComesUpOnTheActive(t *testing.T) {
	const path, backup = "/live/" + ledgerChannel, "/live/" + ledgerChannel + "-backup"
	document := func(heartbeat string) string {
		return ledgerDocument(`switchBack: "manual"
	heartbeatInterval: "`+heartbeat+`"`,
			ledgerInput("main", path, "active", bothTracks...),
			ledgerInput("backup", backup, "standby", bothTracks...))
	}
	l := newLedger(t, document("1s"))
	active := &feeder{l: l, path: path, tracks: bothTracks, burst: 1, wall: true, chunks: videoRate}
	standby := &feeder{l: l, path: backup, tracks: bothTracks, chunks: videoRate}
	active.bind()
	standby.bind()
	// One media second on the legs named, in lockstep, as the ledger's
	// failover shape posts it: the active drives both clocks whether or not
	// its network delivers.
	second := func(legs ...*feeder) {
		for c := range videoRate {
			if !slices.Contains(legs, active) {
				active.advance(time.Second / videoRate)
			}
			for _, leg := range legs {
				if !leg.postChunk(c) {
					t.Fatalf("the door refused media second %d on %s", leg.second, leg.path)
				}
			}
		}
		active.second++
		standby.second++
		l.caughtUp()
	}

	for s := range 24 {
		if s >= 4 && s < 12 {
			second(standby)
		} else {
			second(active, standby)
		}
	}
	if got := l.live(); got != "backup" {
		t.Fatalf("input_active names %q twelve seconds after the active came back, "+
			"want backup: under manual the channel holds the standby", got)
	}

	// heartbeatInterval is in the hash and not in config.LiveFields, so the
	// edit is a restart and not an update.
	ctx, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := l.channels.Reconcile(ctx, loadLedgerDocument(t, document("2s")))
	if len(plan) != 1 || plan[0].Action != hub.ReconcileRestart {
		t.Fatalf("plan = %+v, want one restart", plan)
	}

	active.bind()
	standby.bind()
	for range 8 {
		second(active, standby)
	}
	if got := l.live(); got != "main" {
		t.Fatalf("input_active names %q after the restart with both legs delivering, want main", got)
	}
}
