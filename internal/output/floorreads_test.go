package output

import (
	"errors"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Which retention floors the origin reads (dev-723): one per Configuration a
// document lists, by the same rule internal/dash uses (timing.Listed), and none
// for a segment request or an undeclared channel. A floor read takes the
// store's lock, so reading the whole log's floors is a cost, not just waste.
// The store and the log here are scripted stand-ins that count reads.

// countingStore is a store whose retention floors are scripted and whose floor
// reads are counted, by Configuration.
type countingStore struct {
	api.SegmentStore
	floors map[api.ConfigID]map[api.TrackID]int64
	reads  map[api.ConfigID]int
}

func (s *countingStore) RetainedFrom(_ api.ChannelID, configID api.ConfigID) map[api.TrackID]int64 {
	s.reads[configID]++
	return s.floors[configID]
}

func newCountingStore(floors map[api.ConfigID]map[api.TrackID]int64) *countingStore {
	return &countingStore{SegmentStore: store.NewMemory(store.Options{}), floors: floors,
		reads: map[api.ConfigID]int{}}
}

// scriptedLog is a channel timeline that is a fixed slice of rows.
type scriptedLog []api.TimelineEvent

func (l scriptedLog) QueryChannel(api.ChannelID, time.Time, time.Time) ([]api.TimelineEvent, error) {
	return l, nil
}

func (scriptedLog) PackagedThrough(api.ChannelID, api.ConfigID) map[api.TrackID]int64 { return nil }
func (scriptedLog) ResolvedThrough(api.ChannelID, api.ConfigID) map[api.TrackID]int64 { return nil }

func (scriptedLog) MeasuredBitrate(api.ChannelID, api.ConfigID) (map[api.TrackID]int, map[api.TrackID]int) {
	return nil, nil
}

// configurationLog is one Configuration every 30 s from originEpoch on one
// grid, with the given ConfigIDs; a ConfigID in bare has no inits, a row no
// Period can describe.
func configurationLog(ids []api.ConfigID, bare map[api.ConfigID]bool) scriptedLog {
	grid := secondGrid(2 * timing.VideoTimescale)
	inits := []api.InitRef{{Track: "v720", Version: 1, ParamSets: videoParamSets}}
	var log scriptedLog
	for i, id := range ids {
		at := originEpoch.Add(time.Duration(i) * 30 * time.Second)
		opened := api.ConfigurationOpened{ConfigID: id, Grid: grid, Tracks: []api.TrackID{"v720"}, Inits: inits, Opened: at}
		if bare[id] {
			opened.Inits = nil
		}
		log = append(log, opened,
			api.IntervalOpened{ConfigID: id, IntervalID: 1, Anchor: api.TimingAnchor{At: at}, Opened: at})
	}
	return log
}

func originOver(t *testing.T, segments api.SegmentStore, log scriptedLog, view time.Time, window time.Duration) *Origin {
	t.Helper()
	origin, err := NewOrigin(OriginOptions{
		Store: segments, Timeline: log, Clock: timing.NewScriptedClock(view),
		Window: func(api.ChannelID) time.Duration { return window },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// TestTheOriginReadsAFloorForEveryConfigurationTheDocumentLists: the origin and
// internal/dash read one rule for which Configurations a document lists
// (timing.Listed). A retired row with no inits is no Period, so the one before
// it is bounded by the next one that is, later than the chain alone says: with
// the window's bottom between cfg-2's handover and cfg-3's, the document still
// lists cfg-1, and its floor has to be read or its positions under it 404
// again. The Configuration in force, whose store claims nothing, is read once.
func TestTheOriginReadsAFloorForEveryConfigurationTheDocumentLists(t *testing.T) {
	segments := newCountingStore(map[api.ConfigID]map[api.TrackID]int64{1: {"v720": firstSegment + 5}})
	view := originEpoch.Add(100 * time.Second)
	log := configurationLog([]api.ConfigID{1, 2, 3}, map[api.ConfigID]bool{2: true})
	in, err := originOver(t, segments, log, view, time.Minute).manifestInput("ch-a", api.ProtocolDASH, "", view.UnixMilli(), api.Window{})
	if err != nil {
		t.Fatalf("manifestInput: %v", err)
	}
	if _, read := in.RetainedFromByConfig[1]; !read {
		t.Fatalf("cfg-1 is listed until cfg-3's handover, and its floor was not read: %v", segments.reads)
	}
	if segments.reads[3] != 1 {
		t.Errorf("the Configuration in force had its floor read %d times, want once", segments.reads[3])
	}
}

// TestASegmentRequestReadsNoFloor: a $Time$ segment request needs the events,
// not the retention floors, and every floor read takes the store's lock.
func TestASegmentRequestReadsNoFloor(t *testing.T) {
	segments := newCountingStore(nil)
	view := originEpoch.Add(100 * time.Second)
	origin := originOver(t, segments, configurationLog([]api.ConfigID{1, 2, 3}, nil), view, time.Minute)
	get(t, origin, "/channels/ch-a/3/v720/time/"+decimal((firstSegment+40)*2*timing.VideoTimescale)+".m4s")
	if len(segments.reads) != 0 {
		t.Fatalf("a segment request read retention floors: %v", segments.reads)
	}
}

// TestAnUndeclaredChannelReadsNoFloor: a channel with no window declared is
// answered as undeclared before anything is projected, so however many
// Configurations its log holds, no floor is read. It is the only way a zero
// window reaches the origin: every input it builds has Window.From = now −
// window, so timing.Listed's no-window branch, which keeps every span, is never
// taken here.
func TestAnUndeclaredChannelReadsNoFloor(t *testing.T) {
	segments := newCountingStore(nil)
	var ids []api.ConfigID
	for id := api.ConfigID(1); id <= 40; id++ {
		ids = append(ids, id)
	}
	view := originEpoch.Add(40 * 30 * time.Second)
	origin := originOver(t, segments, configurationLog(ids, nil), view, 0)
	if _, err := origin.manifestInput("ch-a", api.ProtocolDASH, "", view.UnixMilli(), api.Window{}); !errors.Is(err, errNotDeclared) {
		t.Fatalf("an undeclared channel's manifest input = %v, want %v", err, errNotDeclared)
	}
	if len(segments.reads) != 0 {
		t.Fatalf("an undeclared channel's manifest read retention floors: %v", segments.reads)
	}
}

// TestAManifestReadsFloorsForWhatItListsOnly: forty Configurations on the log,
// a one-minute window over the last few: the floors read are those of the
// Configurations the document lists, not of the log.
func TestAManifestReadsFloorsForWhatItListsOnly(t *testing.T) {
	segments := newCountingStore(nil)
	var ids []api.ConfigID
	for id := api.ConfigID(1); id <= 40; id++ {
		ids = append(ids, id)
	}
	view := originEpoch.Add(40 * 30 * time.Second)
	origin := originOver(t, segments, configurationLog(ids, nil), view, time.Minute)
	if _, err := origin.manifestInput("ch-a", api.ProtocolDASH, "", view.UnixMilli(), api.Window{}); err != nil {
		t.Fatalf("manifestInput: %v", err)
	}
	if total := len(segments.reads); total > 3 {
		t.Fatalf("a one-minute window over Configurations 30 s apart read %d floors: %v", total, segments.reads)
	}
}
