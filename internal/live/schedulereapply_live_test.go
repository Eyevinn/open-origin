//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/schedule"
)

// A concern file: a channel's `schedule` edited on a running node, through the
// control plane, is applied in place (#1423). Adding a channel's schedule,
// moving it to another file and removing it are each planned as an update, the
// channel's restart count and lifecycle instant do not move, and within one poll
// of each edit /api/streams says the new schedule's Programme is on air and the
// sink records it on the timeline. The teardown sweep holds the run to no
// discard and no WARN line, which a restart with the feed running would leave
// (#658, #885).
//
// The two files' Programmes start at different instants, and neither on the
// hour, so each has an id of its own and the hourly default's: a row the sink
// records for one is a row no other source could have put there.

// TestAScheduleEditAppliesWithoutARestart is #1423's criteria 1 and 2 on a
// running node.
func TestAScheduleEditAppliesWithoutARestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	waitForLive(t, h, tracks...)

	document, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	started := channelSupervision(t, h)

	written := time.Now().UTC().Truncate(time.Second)
	guide := func(name, title string, from time.Time) (string, string) {
		const layout = "20060102150405 -0700"
		file := filepath.Join(t.TempDir(), name)
		xmltv := fmt.Sprintf("<tv>\n  <programme channel=%q start=%q stop=%q><title>%s</title></programme>\n</tv>\n",
			matrixXMLTVChannel, from.Format(layout), from.Add(3*time.Hour).Format(layout), title)
		if err := os.WriteFile(file, []byte(xmltv), 0o644); err != nil {
			t.Fatal(err)
		}
		return file, "ladder/" + from.Format(time.RFC3339)
	}
	firstFile, firstID := guide("first.xml", "First", written.Add(-10*time.Minute-time.Second))
	secondFile, secondID := guide("second.xml", "Second", written.Add(-20*time.Minute-time.Second))

	// One poll: the channel asks the live configuration once per PollInterval,
	// and reads a new source at once. A segment on top is the request's and the
	// read's margin, and for a row the segment completion that records it.
	poll := schedule.PollInterval + matrixSegment
	edits := []struct {
		name, title, row string
		document         []byte
	}{
		{"add", "First", firstID, fmt.Appendf(append([]byte{}, document...), "\nchannels: ladder: %s\n", scheduleField(firstFile))},
		{"move", "Second", secondID, fmt.Appendf(append([]byte{}, document...), "\nchannels: ladder: %s\n", scheduleField(secondFile))},
		{"remove", "", "", document}, // the hourly default's title, at the request
	}
	for _, edit := range edits {
		_, tag, _ := controlConfig(t, h)
		edited := time.Now()
		status, body := controlPut(t, h, "/api/config", tag, edit.document)
		if status != http.StatusOK || planAction(t, body) != "update" {
			t.Fatalf("%s: PUT /api/config = %d, want 200 and an update: %s", edit.name, status, body)
		}
		h.WaitFor(poll, edit.name+": programme.now to follow the edit", func() (bool, string, error) {
			readout, body, err := streamsChannel(h, "ladder")
			if err != nil || readout.Programme == nil || readout.Programme.Now == nil {
				return false, body, err
			}
			want := edit.title
			if want == "" {
				want = fmt.Sprintf("ladder %02d:00", time.Now().UTC().Hour())
			}
			return readout.Programme.Now.Title == want, body, nil
		})
		t.Logf("%s: programme.now followed %s after the edit", edit.name, time.Since(edited).Round(time.Millisecond))
		if edit.row != "" {
			h.WaitFor(time.Until(edited.Add(poll+matrixSegment)), edit.name+": the new Programme's row",
				func() (bool, string, error) {
					for _, row := range recordsOfType(timelineRecords(t, h), "programme.entry") {
						if id, _ := row.Payload["programmeID"].(string); id == edit.row {
							return true, "", nil
						}
					}
					return false, "no programme.entry row for " + edit.row, nil
				})
		}
		if now := channelSupervision(t, h); now.Restarts != started.Restarts || now.Since != started.Since ||
			now.Lifecycle != started.Lifecycle {
			t.Fatalf("%s: the channel went from %+v to %+v: a schedule edit restarted it", edit.name, started, now)
		}
	}
	waitForLive(t, h, tracks...)
}

// supervision is the part of a channel's /api/streams entry a restart moves.
type supervision struct {
	Lifecycle string `json:"lifecycle"`
	Restarts  int    `json:"restarts"`
	Since     string `json:"since"`
}

func channelSupervision(t *testing.T, h *Harness) supervision {
	t.Helper()
	body, status, err := h.get(h.control, h.controlBase+"/api/streams")
	if err != nil || status != http.StatusOK {
		t.Fatalf("/api/streams = %d (%v)", status, err)
	}
	var response struct {
		Channels []struct {
			ID string `json:"id"`
			supervision
		} `json:"channels"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("decoding /api/streams: %v\n%s", err, body)
	}
	for _, channel := range response.Channels {
		if channel.ID == "ladder" {
			return channel.supervision
		}
	}
	t.Fatalf("no ladder in /api/streams:\n%s", body)
	return supervision{}
}
