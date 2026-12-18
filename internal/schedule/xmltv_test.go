package schedule

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/pkg/api"
)

func utc(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t
}

// Offsets either side of a DST change are each read as the instant they name,
// so the entries come out in UTC and in the order they air, not in the order
// their local text sorts (#1292 criterion 2).
func TestXMLTVTimesEitherSideOfADSTChangeAreReadAsUTCInstants(t *testing.T) {
	data, err := os.ReadFile("testdata/dst.xml")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseXMLTV(data, "svt1.svt.se", "svt1")
	if err != nil {
		t.Fatalf("parseXMLTV: %v", err)
	}
	want := []api.ProgrammeEntry{
		{ProgrammeID: "svt1/2026-10-24T23:30:00Z", From: utc("2026-10-24T23:30:00Z"), To: utc("2026-10-25T00:30:00Z"), Title: "Nattsändning"},
		{ProgrammeID: "svt1/2026-10-25T00:30:00Z", From: utc("2026-10-25T00:30:00Z"), To: utc("2026-10-25T01:00:00Z"), Title: "Före"},
		{ProgrammeID: "svt1/2026-10-25T01:00:00Z", From: utc("2026-10-25T01:00:00Z"), To: utc("2026-10-25T02:00:00Z"), Title: "Efter"},
	}
	if !slices.EqualFunc(got, want, sameEntry) {
		t.Errorf("entries:\n got %v\nwant %v", got, want)
	}
	for _, entry := range got {
		if entry.From.Location() != time.UTC || entry.To.Location() != time.UTC {
			t.Errorf("%s is not in UTC: %v–%v", entry.ProgrammeID, entry.From, entry.To)
		}
	}
}

// The three cases the DTD leaves open: no stop ends at the next start and the
// last such entry is dropped; a repeated start keeps the first; a time with no
// offset is UTC.
func TestAnXMLTVProgrammeWithNoStopEndsWhereTheNextStarts(t *testing.T) {
	got, err := parseXMLTV([]byte(`<tv>
<programme channel="c" start="20261026140000"><title>A</title></programme>
<programme channel="c" start="20261026140000"><title>A again</title></programme>
<programme channel="c" start="20261026143000 +0000"><title>B</title></programme>
</tv>`), "c", "ch")
	if err != nil {
		t.Fatalf("parseXMLTV: %v", err)
	}
	want := []api.ProgrammeEntry{
		{ProgrammeID: "ch/2026-10-26T14:00:00Z", From: utc("2026-10-26T14:00:00Z"), To: utc("2026-10-26T14:30:00Z"), Title: "A"},
	}
	if !slices.EqualFunc(got, want, sameEntry) {
		t.Errorf("entries:\n got %v\nwant %v", got, want)
	}
}

// A document that does not parse, or whose times this does not read, is an
// error and never a partial schedule.
func TestAnXMLTVDocumentThatDoesNotParseIsAnError(t *testing.T) {
	for name, document := range map[string]string{
		"truncated":         `<tv><programme channel="c" start="20261026140000 +0000" stop="20261026150000 +0000"><title>A</ti`,
		"empty":             ``,
		"a date alone":      `<tv><programme channel="c" start="20261026" stop="20261027"/></tv>`,
		"stop before start": `<tv><programme channel="c" start="20261026150000 +0000" stop="20261026140000 +0000"/></tv>`,
	} {
		if entries, err := parseXMLTV([]byte(document), "c", "ch"); err == nil {
			t.Errorf("%s: parsed as %v, want an error", name, entries)
		}
	}
}

// The rig's converter (hack/fieldtrial/svt-eit.py, #1296) writes a file this
// reads to the titles and spans of the schedule.json it writes beside it, the
// reference trial.py grades check 5 against. Both files are one captured run
// of `svt-eit.py --json svt-eit.json --xmltv svt-eit.xml` (2026-10-26).
func TestXMLTVFromRigReadsAsItsScheduleJSON(t *testing.T) {
	data, err := os.ReadFile("testdata/svt-eit.xml")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/svt-eit.json")
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		Programmes []struct {
			Title      string
			Start, End float64
		}
	}
	if err := json.Unmarshal(raw, &reference); err != nil {
		t.Fatal(err)
	}
	var want []api.ProgrammeEntry
	for _, p := range reference.Programmes {
		from := time.Unix(int64(p.Start), 0).UTC()
		want = append(want, api.ProgrammeEntry{
			ProgrammeID: ProgrammeID("svt1", from), From: from, To: time.Unix(int64(p.End), 0).UTC(), Title: p.Title,
		})
	}
	got, err := parseXMLTV(data, "ch-svt1", "svt1")
	if err != nil {
		t.Fatalf("parseXMLTV: %v", err)
	}
	if len(want) == 0 || !slices.EqualFunc(got, want, sameEntry) {
		t.Errorf("entries:\n got %v\nwant %v", got, want)
	}
}

// The field trial's documents load with a schedule that names the file the
// rig's converter writes, under the channel id it writes and at the rate
// relay.sh rewrites it (#1296 criterion 2; the node has no check-only mode).
func TestTheFieldTrialDocumentsLoadWithTheRigsXMLTV(t *testing.T) {
	want := config.XMLTVSchedule{File: "/home/flux/fluxrun/trial/schedule.xml", Channel: "ch-svt1", Refresh: config.Duration(900 * time.Second)}
	for _, name := range []string{"svt1.cue", "svt1-pull.cue"} {
		cfg, err := config.Load(config.FromFile(filepath.Join("..", "..", "hack", "fieldtrial", name)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := cfg.Channels["svt1"].Schedule
		if got == nil {
			t.Errorf("%s: no xmltv schedule, want %+v", name, want)
		} else if got.XMLTV != want {
			t.Errorf("%s: xmltv %+v, want %+v", name, got.XMLTV, want)
		}
	}
}

// The field trial's other two documents load too, with their channel counts:
// a schema change that rejects one is found here rather than on the trial box
// at start (#1619).
func TestTheOtherFieldTrialDocumentsLoad(t *testing.T) {
	for name, channels := range map[string]int{"svt1-trial.cue": 2, "svt1-bridge.cue": 1} {
		cfg, err := config.Load(config.FromFile(filepath.Join("..", "..", "hack", "fieldtrial", name)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(cfg.Channels) != channels {
			t.Errorf("%s: %d channels, want %d", name, len(cfg.Channels), channels)
		}
	}
}

// A programme's sub-title, desc, category and icon are read with its title, the
// first of each where the file gives several (one per lang), so the row the
// node records carries them; a programme with none has none.
func TestAnXMLTVProgrammesMetadataIsReadWithItsTitle(t *testing.T) {
	got, err := parseXMLTV([]byte(`<tv>
<programme channel="c" start="20261104183000 +0000" stop="20261104185500 +0000">
  <title lang="sv">Rapport</title><title lang="en">Report</title>
  <sub-title lang="sv">Kvällens nyheter</sub-title>
  <desc lang="sv">Nyheter från Sverige och världen.</desc><desc lang="en">News.</desc>
  <category lang="sv">Nyheter</category><category lang="en">News</category>
  <icon src="https://example.com/rapport.jpg" width="600"/><icon src="https://example.com/other.jpg"/>
</programme>
<programme channel="c" start="20261104185500 +0000" stop="20261104190000 +0000"><title>Bare</title></programme>
</tv>`), "c", "ch")
	if err != nil {
		t.Fatalf("parseXMLTV: %v", err)
	}
	want := []api.ProgrammeEntry{
		{
			ProgrammeID: "ch/2026-11-04T18:30:00Z", From: utc("2026-11-04T18:30:00Z"), To: utc("2026-11-04T18:55:00Z"),
			Title: "Rapport", SubTitle: "Kvällens nyheter", Description: "Nyheter från Sverige och världen.",
			Category: "Nyheter", Icon: "https://example.com/rapport.jpg",
		},
		{ProgrammeID: "ch/2026-11-04T18:55:00Z", From: utc("2026-11-04T18:55:00Z"), To: utc("2026-11-04T19:00:00Z"), Title: "Bare"},
	}
	if !slices.EqualFunc(got, want, sameEntry) {
		t.Errorf("entries:\n got %+v\nwant %+v", got, want)
	}
}

func sameEntry(a, b api.ProgrammeEntry) bool {
	return a.ProgrammeID == b.ProgrammeID && a.From.Equal(b.From) && a.To.Equal(b.To) && a.Title == b.Title &&
		a.SubTitle == b.SubTitle && a.Description == b.Description && a.Category == b.Category && a.Icon == b.Icon
}
