package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the resumption record: the one file a restarted node can read to
// tell "the declaration that wrote this volume, continuing" from "a declaration
// whose history died with the process".
//
// internal/channel's spilledfloor_test.go is the other half — which of the
// sink's two answers the record is allowed to change. These tests are about the
// file: that what goes in comes back out, that a volume with nothing to say says
// nothing rather than failing, and that the startup sweep treats it as the
// tier's own rather than as a stranger.

// aRecordedConfiguration is a ConfigurationOpened with every field populated,
// because the record's whole purpose is that `matches` can be run against it —
// a round trip that dropped the grid, the track order or one track's parameter
// sets would still decode and would resume a namespace it must not.
func aRecordedConfiguration(configID api.ConfigID) api.ConfigurationOpened {
	return api.ConfigurationOpened{
		ConfigID: configID,
		Grid: api.GridConfig{
			SegmentDuration:   480000,
			Timescale:         240000,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: time.Unix(0, 0).UTC(),
		},
		Tracks: []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{
				Track:     "a-main",
				Version:   1,
				ParamSets: api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x12, 0x10}}},
			},
			{
				Track:     "v720",
				Version:   1,
				ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xee}}},
				Bandwidth: 3_000_000,
			},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Opened:         time.Date(2026, time.September, 11, 9, 0, 0, 0, time.UTC),
	}
}

// TestTheResumptionRecordRoundTripsThroughTheVolume is the record's one
// obligation: the event a run wrote is the event the next run reads.
//
// Equality of the whole struct and not of the ConfigID, deliberately. The
// ConfigID alone would make the record a high-water mark — which the directory
// names already are — and the reason it is an event is that `matches` compares
// the grid, the track set and the parameter sets. A round trip that lost any of
// those would resume a namespace over a declaration nobody checked.
func TestTheResumptionRecordRoundTripsThroughTheVolume(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillIn(t, dir)
	want := aRecordedConfiguration(4)

	if err := spill.RecordConfiguration("ladder", want); err != nil {
		t.Fatalf("RecordConfiguration(ladder): %v", err)
	}

	path := filepath.Join(dir, "ladder", configurationRecordName)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the record is not at %s, which is the path §9.2 documents and the sweep "+
			"matches: %v", path, err)
	}

	got, found, err := spill.ConfigurationRecord("ladder")
	if err != nil {
		t.Fatalf("ConfigurationRecord(ladder): %v", err)
	}
	if !found {
		t.Fatalf("the record this tier just wrote reads back as absent; a restart over it would " +
			"mint a new namespace and strand the window it describes (dev-116)")
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the record read back as\n\t%+v\nand was written as\n\t%+v\n; `matches` compares "+
			"the grid, the track set and every track's parameter sets, so a field lost in the "+
			"round trip is a resumption decided on evidence that was not there", got, want)
	}
}

// TestALaterConfigurationReplacesTheResumptionRecord states that the record
// describes the *highest* namespace and not the first one.
//
// A reconfiguration mid-run mints above what is on the volume, so a record left
// describing the namespace before it would name a ConfigID lower than the
// directory names show — which the reader must treat as "mint above", losing a
// resumption it could have had. Overwriting is what keeps the record and the
// high-water mark the same answer.
func TestALaterConfigurationReplacesTheResumptionRecord(t *testing.T) {
	spill := newSpillIn(t, t.TempDir())

	if err := spill.RecordConfiguration("ladder", aRecordedConfiguration(1)); err != nil {
		t.Fatalf("RecordConfiguration(ladder, 1): %v", err)
	}
	if err := spill.RecordConfiguration("ladder", aRecordedConfiguration(2)); err != nil {
		t.Fatalf("RecordConfiguration(ladder, 2): %v", err)
	}

	got, found, err := spill.ConfigurationRecord("ladder")
	if err != nil || !found {
		t.Fatalf("ConfigurationRecord(ladder) found=%t err=%v", found, err)
	}
	if got.ConfigID != 2 {
		t.Errorf("the record names Configuration %d after a second one opened, want 2; a record "+
			"describing a namespace lower than the volume's highest is one the reader has to "+
			"refuse", got.ConfigID)
	}
}

// TestAMissingOrCorruptResumptionRecordIsAbsentRatherThanAFailure is the
// posture the read side takes toward a volume that cannot answer, and it is the
// opposite of the floor's.
//
// The floor is an invariant: a segdir it could not read would let this run mint
// into a namespace whose contents it cannot see, so HighestConfigID reports the
// failure rather than defaulting (TestASegDirThatWillNotBeReadIsNotAFloor). The
// record is an *optimisation*: absent, it costs one resumption and the run mints
// above the volume, which is exactly what every run did before the record
// existed. So a fresh volume, a truncated file, a file holding another format's
// bytes and a file holding some other event all answer the same way — nothing to
// resume.
//
// **They do not all answer the same way to an operator**, and the second half of
// this test is that difference. A missing record is a first start and says
// nothing. A record that is on the volume and does not decode is a file that
// will go on not decoding at every start, producing the symptom somebody is
// already looking at — a new namespace every restart — and it reports
// ErrRecordCorrupt so internal/channel can say so. A bool alone would leave that
// operator with the symptom and no sentence anywhere naming the file.
func TestAMissingOrCorruptResumptionRecordIsAbsentRatherThanAFailure(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillIn(t, dir)

	if _, found, err := spill.ConfigurationRecord("never-ran"); err != nil || found {
		t.Errorf("a channel with no directory at all reads found=%t err=%v, want absent and no "+
			"error; a fresh volume is every node that has never spilled for this channel",
			found, err)
	}

	corrupt := map[string]string{
		"empty":             "",
		"truncated JSON":    `{"type":"configuration.opened","event":{"configID":`,
		"not JSON at all":   "\x00\x01\x02 not a record",
		"an unknown type":   `{"type":"configuration.sideways","event":{}}`,
		"another event":     `{"type":"interval.opened","event":{"configID":1,"intervalID":1}}`,
		"an empty envelope": `{}`,
	}
	for name, body := range corrupt {
		t.Run(name, func(t *testing.T) {
			channel := api.ChannelID("ladder-" + name)
			path := filepath.Join(dir, pathComponent(string(channel)))
			if err := os.MkdirAll(path, spillDirMode); err != nil {
				t.Fatalf("MkdirAll(%s): %v", path, err)
			}
			file := filepath.Join(path, configurationRecordName)
			if err := os.WriteFile(file, []byte(body), spillFileMode); err != nil {
				t.Fatalf("WriteFile(%s): %v", file, err)
			}

			got, found, err := spill.ConfigurationRecord(channel)
			if found {
				t.Errorf("a %s record reads back as Configuration %d; a record that cannot be "+
					"decoded says nothing about the volume, and resuming on it would put two "+
					"formats in one namespace", name, got.ConfigID)
			}
			if !errors.Is(err, ErrRecordCorrupt) {
				t.Errorf("a %s record reports err=%v, want ErrRecordCorrupt; the run mints either "+
					"way, and without the reason an operator watching a new namespace appear at "+
					"every restart has nothing anywhere naming the file that causes it", name, err)
			}
			if err != nil && !strings.Contains(err.Error(), configurationRecordName) {
				t.Errorf("the error for a %s record is %q and does not name the file; the one "+
					"action it asks for is deleting that path", name, err)
			}
		})
	}
}

// TestTheSweepKeepsALiveChannelsResumptionRecordAndDropsADeconfiguredOnes is
// the record meeting the startup sweep, which runs before any channel opens and
// would otherwise decide its fate by the "leave what I did not write" rule.
//
// Both halves are load-bearing and they pull in opposite directions. Under a
// configured channel the record must survive — the sweep is what runs first, so
// a record it deleted would be a resumption that could never happen. Under a
// channel the operator removed it must go, because `removeDir` is os.Remove and
// a directory holding one file is not empty: a record left behind would pin its
// channel's directory on the volume for the life of the node, and the sweep's
// own count would call it Foreign on every start for ever after.
//
// The third entry is the one a *crash* leaves: the temp file
// RecordConfiguration writes before its rename. It goes under either channel,
// because nothing can ever claim it — no reader looks at the name, and the
// process that would have renamed it is gone. Left unrecognised it is the same
// failure as a record under a removed channel, arriving by a different road: a
// Foreign count at every start for ever, and a directory os.Remove will not take.
func TestTheSweepKeepsALiveChannelsResumptionRecordAndDropsADeconfiguredOnes(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, "ladder", "1", "v720", 0, 2)
	seedPreviousRun(t, dir, "gone", "1", "v720", 0)
	spillRecord(t, dir, "ladder", aRecordedConfiguration(1))
	spillRecord(t, dir, "gone", aRecordedConfiguration(1))
	abandoned := map[string]string{
		"ladder": spillAbandonedRecord(t, dir, "ladder"),
		"gone":   spillAbandonedRecord(t, dir, "gone"),
	}

	spill := newSpillIn(t, dir)
	result, err := spill.ReclaimPreviousRuns([]api.ChannelID{"ladder"})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if result.Foreign != 0 {
		t.Errorf("the sweep counted %d foreign entries over two resumption records and two "+
			"abandoned temps; both are this tier's own files, and an operator reading a non-zero "+
			"Foreign is being told to go and look at something they did not put there",
			result.Foreign)
	}
	for channel, path := range abandoned {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("the temp file a crashed write left under %s is still on the volume; nothing "+
				"will ever rename it, so it is counted at every start for ever and holds its "+
				"channel's directory against os.Remove", channel)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "ladder", configurationRecordName)); statErr != nil {
		t.Errorf("the sweep removed the record of a channel this node still has configured: %v; "+
			"the sweep runs before any channel opens, so this is the only copy a restart has",
			statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "gone")); !errors.Is(statErr, os.ErrNotExist) {
		entries, _ := os.ReadDir(filepath.Join(dir, "gone"))
		t.Errorf("the directory of a channel that left the configuration is still on the volume "+
			"holding %d entries; removeDir is os.Remove, so a record left behind pins the "+
			"directory for ever", len(entries))
	}
}

// TestTheResumptionRecordIsNotANamespace states the other side of the same
// file: the floor reads directory names, and the record is not one.
//
// HighestConfigID already skips non-directories by construction, so this is a
// claim about the future rather than a discovery — a floor that ever started
// parsing regular files would read ".configuration" as no number at all and the
// answer would silently become zero for a channel that has spilled.
func TestTheResumptionRecordIsNotANamespace(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, "ladder", "3", "v720", 0, 2)
	spillRecord(t, dir, "ladder", aRecordedConfiguration(3))

	highest, err := newSpillIn(t, dir).HighestConfigID("ladder")
	if err != nil {
		t.Fatalf("HighestConfigID(ladder): %v", err)
	}
	if highest != 3 {
		t.Errorf("the floor over a volume holding namespace 3 and a resumption record is %d, "+
			"want 3; the record sits beside the namespaces and is not one", highest)
	}
}

// TestARAMTierWithNoVolumeUnderItHasNoRecord is the delegation, stated where
// HighestConfigID's own "answers zero" is stated: a node with no segdir has
// nowhere to write a record and nothing to resume, and that is the literal
// truth rather than a stub.
func TestARAMTierWithNoVolumeUnderItHasNoRecord(t *testing.T) {
	memory := NewMemory(Options{Retention: fixedRetention(Retention{Window: time.Minute, SegmentDuration: testD})})

	if err := memory.RecordConfiguration("ladder", aRecordedConfiguration(1)); err != nil {
		t.Errorf("RecordConfiguration on a RAM-only tier: %v; there is nowhere to write it and "+
			"nothing that needed it written", err)
	}
	if _, found, err := memory.ConfigurationRecord("ladder"); err != nil || found {
		t.Errorf("a RAM-only tier reports found=%t err=%v, want absent and no error; the bytes "+
			"went with the process, so there is no previous numbering to resume", found, err)
	}
}

// spillRecord writes a resumption record the way a previous run left it.
//
// The path is spelt out rather than asked of the product, for the reason
// seedPreviousRun gives about packPath: the layout is what the sweep matches and
// what a restart reads, so a helper that asked the implementation where the file
// goes would agree with any location, including a wrong one.
func spillRecord(t *testing.T, dir, channel string, opened api.ConfigurationOpened) {
	t.Helper()

	eventType, payload, err := api.MarshalEvent(opened)
	if err != nil {
		t.Fatalf("MarshalEvent: %v", err)
	}
	body := []byte(`{"type":` + quoteJSON(string(eventType)) + `,"event":` + string(payload) + `}`)
	if err := os.MkdirAll(filepath.Join(dir, channel), spillDirMode); err != nil {
		t.Fatalf("MkdirAll(%s): %v", channel, err)
	}
	path := filepath.Join(dir, channel, configurationRecordName)
	if err := os.WriteFile(path, body, spillFileMode); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// spillAbandonedRecord writes what a process killed between RecordConfiguration's
// write and its rename leaves behind: os.CreateTemp's own name for the pattern
// the tier passes it. The suffix is spelt out rather than produced by CreateTemp
// so the test states the shape the sweep has to match rather than agreeing with
// whatever the tier happened to produce.
func spillAbandonedRecord(t *testing.T, dir, channel string) string {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(dir, channel), spillDirMode); err != nil {
		t.Fatalf("MkdirAll(%s): %v", channel, err)
	}
	path := filepath.Join(dir, channel, configurationRecordName+".2894173245")
	if err := os.WriteFile(path, []byte(`{"type":"configuration.opened","event":{"conf`), spillFileMode); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	return path
}

func quoteJSON(s string) string { return `"` + s + `"` }
