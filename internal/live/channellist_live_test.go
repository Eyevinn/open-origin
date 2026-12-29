//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

// TestThePublicListenerListsTheChannels is OUT-13 on a running node (dev-2393):
// GET /channels on the public listener, with no credential, lists the channel
// with its id, its content state and the hourly default's now/next, and no
// other field. The node is the ladder rig's; its channel declares no schedule.
func TestThePublicListenerListsTheChannels(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "a-main")

	var rows []map[string]json.RawMessage
	h.WaitFor(5*time.Second, "ladder LIVE on the public /channels", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels")
		if err != nil {
			return false, string(body), err
		}
		if status != 200 {
			return false, string(body), fmt.Errorf("/channels status %d", status)
		}
		if err := json.Unmarshal(body, &rows); err != nil {
			return false, string(body), err
		}
		return len(rows) == 1 && string(rows[0]["state"]) == `"LIVE"`, string(body), nil
	})

	row := rows[0]
	if keys := slices.Sorted(maps.Keys(row)); !slices.Equal(keys, []string{"id", "programme", "state"}) {
		t.Errorf("a row carries %v, want id, programme and state only", keys)
	}
	if string(row["id"]) != `"ladder"` {
		t.Errorf("id = %s, want \"ladder\"", row["id"])
	}

	var programme map[string]*programmeReadout
	if err := json.Unmarshal(row["programme"], &programme); err != nil {
		t.Fatalf("programme %s: %v", row["programme"], err)
	}
	if len(programme) != 2 || programme["now"] == nil || programme["next"] == nil {
		t.Fatalf("programme = %s, want now and next only", row["programme"])
	}
	// The hourly default's hour, read off the entry itself so an hour boundary
	// between the two reads cannot fail it.
	start, err := time.Parse(time.RFC3339, programme["now"].Start)
	if err != nil {
		t.Fatalf("now.start %q: %v", programme["now"].Start, err)
	}
	if want := fmt.Sprintf("ladder %02d:00", start.UTC().Hour()); programme["now"].Title != want ||
		!start.Equal(start.Truncate(time.Hour)) {
		t.Errorf("now is %q from %s, want the hourly default's %q on the hour", programme["now"].Title,
			programme["now"].Start, want)
	}
}
