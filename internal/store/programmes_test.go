package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// aJournalRow is one Programme row at minutes from and to past 18:00 UTC,
// carrying the metadata a recording keeps.
func aJournalRow(from, to int, title string) api.ProgrammeEntry {
	at := func(m int) time.Time { return time.Date(2026, time.November, 4, 18, m, 0, 0, time.UTC) }
	return api.ProgrammeEntry{
		ProgrammeID: api.ProgrammeID("ch/" + at(from).Format(time.RFC3339)),
		From:        at(from), To: at(to), Title: title,
		Description: title + ", described", Category: "News", Icon: "https://example.com/" + title + ".jpg",
	}
}

func sameRows(a, b []api.ProgrammeEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ProgrammeID != y.ProgrammeID || !x.From.Equal(y.From) || !x.To.Equal(y.To) || x.Title != y.Title ||
			x.SubTitle != y.SubTitle || x.Description != y.Description || x.Category != y.Category || x.Icon != y.Icon {
			return false
		}
	}
	return true
}

// The journal reads back the rows it was given, metadata and all, in the order
// they were recorded, less those whose span has left the window. A line a
// crash cut short costs that line alone and is reported, and the read leaves
// the file holding only the rows it returned (user, 2026-11-04: recordings
// survive a restart, kept as JSON lines).
func TestAProgrammeJournalReadsBackTheRowsStillInTheWindow(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillIn(t, dir)
	gone, kept, airing := aJournalRow(0, 5, "Gone"), aJournalRow(5, 10, "Kept"), aJournalRow(10, 15, "Airing")
	for _, entry := range []api.ProgrammeEntry{gone, kept, airing} {
		if err := spill.RecordProgramme("ch", entry); err != nil {
			t.Fatalf("RecordProgramme %s: %v", entry.Title, err)
		}
	}
	journal := filepath.Join(dir, "ch", programmeJournalName)
	cut, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, spillFileMode)
	if err != nil {
		t.Fatalf("opening the journal: %v", err)
	}
	if _, err = cut.WriteString(`{"type":"programme.entry","event":{"programmeID":"ch/2026-11`); err != nil {
		t.Fatalf("cutting a line short: %v", err)
	}
	_ = cut.Close()

	floor := gone.To // Gone ends on the floor, which is not after it
	got, err := spill.Programmes("ch", floor)
	if !errors.Is(err, ErrJournalCorrupt) {
		t.Errorf("a line cut short read as %v, want ErrJournalCorrupt beside the rows that decode", err)
	}
	if want := []api.ProgrammeEntry{kept, airing}; !sameRows(got, want) {
		t.Errorf("Programmes =\n%+v\nwant\n%+v", got, want)
	}

	again, err := spill.Programmes("ch", floor)
	if err != nil || !sameRows(again, []api.ProgrammeEntry{kept, airing}) {
		t.Errorf("the second read = %+v, %v; the first should have left the two rows alone in the file", again, err)
	}
	body, err := os.ReadFile(journal)
	if err != nil {
		t.Fatalf("reading the journal: %v", err)
	}
	if lines := strings.Count(string(body), "\n"); lines != 2 {
		t.Errorf("the journal holds %d lines after the read, want 2:\n%s", lines, body)
	}

	if none, err := spill.Programmes("never", floor); none != nil || err != nil {
		t.Errorf("a channel with no journal = %v, %v; want no rows and no error", none, err)
	}
}

// The startup sweep treats the journal as it treats the resumption record: kept
// under a channel still configured, deleted with a channel that is not, and a
// rewrite's abandoned temp deleted under any channel, none of it Foreign.
func TestTheSweepKeepsALiveChannelsProgrammeJournalAndDropsADeconfiguredOnes(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, "ladder", "1", "v720", 0, 2)
	seedPreviousRun(t, dir, "gone", "1", "v720", 0)
	abandoned := map[string]string{}
	for _, channel := range []string{"ladder", "gone"} {
		body := `{"type":"programme.entry","event":{}}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, channel, programmeJournalName), []byte(body), spillFileMode); err != nil {
			t.Fatalf("seeding %s's journal: %v", channel, err)
		}
		abandoned[channel] = filepath.Join(dir, channel, programmeJournalName+".2894173245")
		if err := os.WriteFile(abandoned[channel], []byte(body), spillFileMode); err != nil {
			t.Fatalf("seeding %s's abandoned rewrite: %v", channel, err)
		}
	}

	result, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{"ladder"})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if result.Foreign != 0 {
		t.Errorf("the sweep counted %d foreign entries over two journals and two abandoned rewrites", result.Foreign)
	}
	for channel, path := range abandoned {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s's abandoned journal rewrite is still on the volume", channel)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "ladder", programmeJournalName)); statErr != nil {
		t.Errorf("the sweep removed the journal of a channel still configured: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "gone")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the directory of a channel that left the configuration is still on the volume; its journal pins it")
	}
}

// An hls-pull channel does not know its d until its first playlist read, which
// comes after this sweep (user, 2026-11-04: svt1's start-over must reach back
// past a restart). The loader gives every channel a window, so the sweep keeps
// its packs, resumption record and journal on the window alone: "configured
// and evictable" would delete all three, since evictable also asks for a d.
// The caller names such a channel pending, which changes nothing here, so this
// test does not.
func TestAChannelAwaitingItsFirstReadKeepsItsPacksRecordAndJournal(t *testing.T) {
	dir := t.TempDir()
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	spillRecord(t, dir, string(channelA), aRecordedConfiguration(1))
	journal := filepath.Join(dir, string(channelA), programmeJournalName)
	if err := os.WriteFile(journal, []byte(`{"type":"programme.entry","event":{}}`+"\n"), spillFileMode); err != nil {
		t.Fatalf("seeding the journal: %v", err)
	}

	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: awaitingFirstRead})
	if err != nil {
		t.Fatal(err)
	}
	done, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if done.Kept != 1 || done.Packs != 0 {
		t.Errorf("kept %d packs and reclaimed %d of a channel awaiting its first read, want 1 and 0", done.Kept, done.Packs)
	}
	if got := spill.quotaTotal(); got != size {
		t.Errorf("the tier counts %d bytes, want the kept pack's %d against the quota", got, size)
	}
	for _, name := range []string{configurationRecordName, programmeJournalName} {
		if _, statErr := os.Lstat(filepath.Join(dir, string(channelA), name)); statErr != nil {
			t.Errorf("%s of a channel awaiting its first read is gone: %v", name, statErr)
		}
	}
}
