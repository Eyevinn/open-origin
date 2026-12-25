package ingest

import (
	"bytes"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// continuity is how a switch between two legs on one clock continues the
// trunk by DTS (#763, #742 item 1's option c).
//
// # Why a switch needs it
//
// A pair fed by one encoder over two network paths carries the same timestamps
// on both legs, so a switch continues the anchor in force (TIME-8 has nothing to
// re-anchor) and whatever the trunk loses or repeats at the switch goes straight
// to the packager. The standby's path is never in lockstep with the active's: a
// standby one frame ahead has already had the unit that follows the active's
// last discarded, and one frame behind delivers again a unit the trunk carried.
// The packager reads that hole or step back as damage and cuts the rest of the
// position on every track (GEN-8): measured at unit level, about a second of
// media per failover, at most one segment.
//
// # What it does
//
// A standby's units are discarded while it does not carry the channel, and
// this holds what it discarded from its copy of the trunk's last unit on (#969),
// and never longer than the arbiter's window (arbiter.window): the longest the
// arbiter can take to act on a silent leg, which is not the loss timeout alone
// — on a segment-granular door its silence threshold is longer (#920) — and
// one silence threshold more for the unit the switch is made on.
// When the leg takes the channel over, each track it carries on the trunk's
// clock continues from the trunk's last unit: the units the leg
// held after its own copy of that unit are forwarded first, and its live units
// that repeat a DTS the trunk carried are skipped until the first one that does
// not. Both are judged by DTS equality alone and never by order, so a timeline
// that restarts or wraps across the switch is forwarded whole.
//
// A switch-back is made on the returning leg's video random-access unit
// (reassess's opener, #825), so nothing the leg held on a video track goes on
// air before it. Its other tracks are not what the switch waits for, and their
// held units after the trunk's last are forwarded as on a failover. Its repeats
// are skipped as on a failover, the opening unit included when the trunk already
// carries its instant: with the leg's sets the trunk's, the unit is a repeat,
// with no Configuration for it to open.
//
// A takeover by a leg whose sets differ from the trunk's on any track opens a
// Configuration, on any switch. It replays nothing: a held unit would open the
// Configuration on media from before the switch, in a position the one being
// left may already have concealed and published (#855's gate, on #762's locked
// pair). Its repeats are skipped, but a video track's random-access unit is
// never one: the Configuration has to start on it whatever its DTS (#719), so a
// video track's skipping stops there (#855's third review).
//
// # What a takeover still discards is counted
//
// What the leg held and is not forwarded, where the trunk carried nothing for
// it, is media no stage publishes, so the takeover returns it to be counted on
// the leg's door edge, against its track (#920, as #887 counts the forwarder's
// other drop). On the trunk's clock that is what the leg held after its copy of
// the trunk's last unit and does not replay: a takeover that changes the
// Configuration, and a switch-back's video tracks. On a track where the leg
// holds no copy of it — another clock, or a trunk that never carried the track
// — it is a held unit whose DTS the trunk did not carry that arrived after the
// trunk's last unit on the track, the instants the trunk went without. What
// the leg held while the trunk carried the same media is a duplicate, and is
// counted on no series (merge's doc comment).
//
// # Same clock, and the risk the user accepted
//
// Nothing is judged ahead of the takeover: the two rules above are DTS
// equality alone, between a unit the leg holds or sends and one the trunk
// carried, both within one window of the unit the leg takes over on.
// Fanned-out bytes return identical timestamps, so no tolerance and no timescale
// is involved, and a leg whose DTS never equal the trunk's has neither a copy of
// its last unit nor a repeat: it is forwarded as it comes, and re-anchored
// downstream as it always was. Legs whose DTS match exactly are continued
// whether or not they share an encoder: two encoders
// genlocked to one timeline are continued rather than re-anchored (risk 1 of
// #742's decision, accepted by the user on 2026-10-06), and so are two
// encoders that stamp DTS by frame count from one start and were started less
// than a window apart.
//
// # When the key is not a key, it is counted
//
// DTS equality is a key only while each DTS occurs once per track inside the
// window. Two readings say it did not, and each is counted on the leg's input
// and track (open_origin_ingest_dts_recurrences_total, #1096) and changes nothing
// the merge does: a unit the trunk forwards at a DTS it already carried inside
// the window (forwarded), and a leg taking over that holds two copies of the
// trunk's last unit (takeOver). Neither is a loss. A takeover that changes the
// Configuration opens it on a video track's random-access unit whatever its DTS,
// and what continues it from there may repeat what the Configuration being left
// carried, so the first reading does not look past the track's latest opening
// for a DTS at or after the opening's own. A DTS below it, an encoder restarted
// to its base, is judged against the whole window (#1096's review).
type continuity struct {
	// mu is held by legForwarder.claim over the arbiter's verdict on a unit and
	// everything below, so the methods here take no lock of their own. It is
	// never held over a send to the sink: a standby claims, and is refused, under
	// it, and one that waited for a busy sink would read as a silent input.
	mu sync.Mutex

	// window is arbiter.window: the longest a discarded unit is held, and how
	// far back the trunk's DTS are remembered to judge a match against.
	window time.Duration

	// recent is every DTS the trunk forwarded per track within the window of
	// its latest arrival, in order, and sets the parameter sets it last carried
	// per track.
	recent map[api.TrackID][]stamped
	sets   map[api.TrackID]*api.ParamSets

	// kept is each leg's discarded units within the window, in arrival order,
	// from its latest unit per track whose DTS the trunk carried (prune).
	kept map[string][]api.MediaUnit
}

// stamped is one DTS the trunk forwarded, when the unit carrying it arrived,
// and whether it opened a Configuration on its track (forwarded).
type stamped struct {
	dts   int64
	at    time.Time
	opens bool
}

func newContinuity(window time.Duration) *continuity {
	return &continuity{
		window: window,
		recent: map[api.TrackID][]stamped{},
		sets:   map[api.TrackID]*api.ParamSets{},
		kept:   map[string][]api.MediaUnit{},
	}
}

// forwarded records a unit the trunk carried, and reports whether the trunk
// already carried its DTS on the track inside the window, looking past the
// track's latest opening only for a DTS below the opening's: opens is a unit a
// takeover that changes the Configuration opens it on.
func (c *continuity) forwarded(u api.MediaUnit, opens bool) (recurred bool) {
	if u.ParamSets != nil {
		c.sets[u.TrackID] = u.ParamSets
	}
	recent := within(c.recent[u.TrackID], u.ArrivalTS, c.window, func(s stamped) time.Time { return s.at })
	for i := len(recent) - 1; i >= 0 && !opens && !recurred; i-- {
		recurred = recent[i].dts == u.DTS
		if recent[i].opens && u.DTS >= recent[i].dts {
			break
		}
	}
	c.recent[u.TrackID] = append(recent, stamped{u.DTS, u.ArrivalTS, opens})
	for leg, kept := range c.kept {
		c.kept[leg] = prune(kept, u.TrackID, c.recent[u.TrackID])
	}
	return recurred
}

// prune drops what a leg held on a track before its latest copy there of the
// trunk's last unit, a standby ahead, or, holding no copy, before its newest
// unit there when the trunk carried its DTS, a standby in step or behind. A
// takeover neither replays nor counts what is dropped: it replays only what
// the leg held after its copy of the trunk's last unit (#969). A track with
// neither keeps what it holds, capped by the
// window: a standby that came up ahead holds nothing the trunk has carried
// yet, and its copy of the trunk's last is found on a later call. Judging that
// track by arrival instead loses the standby's lead at the failover, uncounted
// (TestAFailoverOnSilenceContinuesEveryInstantOnce). The dropped units are
// cleared, so the fragment buffers their payloads view are released.
func prune(kept []api.MediaUnit, track api.TrackID, recent []stamped) []api.MediaUnit {
	// The copy first, as takeOver anchors on it: a DTS that recurs within the
	// window, an encoder restarted twice to one base, can make the leg's
	// newest unit one the trunk carried while it still holds the copy (#979).
	from, newest := -1, -1
	for i := len(kept) - 1; i >= 0 && from < 0; i-- {
		if kept[i].TrackID != track {
			continue
		}
		if kept[i].DTS == recent[len(recent)-1].dts {
			from = i
		}
		if newest < 0 {
			newest = i
		}
	}
	if from < 0 && newest >= 0 &&
		slices.ContainsFunc(recent, func(s stamped) bool { return s.dts == kept[newest].DTS }) {
		from = newest
	}
	if from <= 0 {
		return kept
	}
	n := 0
	for i, u := range kept {
		if i >= from || u.TrackID != track {
			kept[n] = u
			n++
		}
	}
	clear(kept[n:])
	return kept[:n]
}

// held keeps a unit a leg discarded.
func (c *continuity) held(leg string, u api.MediaUnit) {
	kept := append(c.kept[leg], u)
	c.kept[leg] = within(kept, u.ArrivalTS, c.window, func(u api.MediaUnit) time.Time { return u.ArrivalTS })
	// The units the window let go are cleared, or the backing array keeps
	// their payloads' fragment buffers alive (#969).
	clear(kept[:len(kept)-len(c.kept[leg])])
}

// takeOver is a leg taking the channel over on opening: the held units to
// forward ahead of it, in arrival order, the held units it discards that the
// trunk carried nothing for, to be counted, and per track the leg carries on
// the trunk's clock the DTS its units are skipped at as repeats, until the
// first that is not one. reconfigures is whether the takeover changes the
// Configuration, so that a video track's random-access unit ends its skipping
// too. switchBack is a switch made on opening, the returning leg's video
// random-access unit; video is the leg's video tracks, and announced the
// parameter sets it last announced per track. twice is the tracks the leg holds
// more than one copy of the trunk's last unit on, which it continues from the
// newest.
func (c *continuity) takeOver(leg string, opening api.MediaUnit, switchBack bool,
	video map[api.TrackID]bool, announced map[api.TrackID]*api.ParamSets,
) (replay, dropped []api.MediaUnit, repeats map[api.TrackID]map[int64]bool, reconfigures bool, twice []api.TrackID) {
	arrival := func(u api.MediaUnit) time.Time { return u.ArrivalTS }
	kept := within(c.kept[leg], opening.ArrivalTS, c.window, arrival)
	delete(c.kept, leg)

	repeats = map[api.TrackID]map[int64]bool{}
	carried := func(track api.TrackID) map[int64]bool {
		if set, judged := repeats[track]; judged {
			return set
		}
		set := map[int64]bool{}
		for _, s := range within(c.recent[track], opening.ArrivalTS, c.window, func(s stamped) time.Time { return s.at }) {
			set[s.dts] = true
		}
		repeats[track] = set
		return set
	}
	// after is, per track the leg holds the trunk's last unit on, the index in
	// kept of its own copy of it: what it held after that is what the trunk
	// has not carried.
	after := map[api.TrackID]int{}
	for i, u := range kept {
		if recent := c.recent[u.TrackID]; carried(u.TrackID)[u.DTS] && u.DTS == recent[len(recent)-1].dts {
			if _, seen := after[u.TrackID]; seen && !slices.Contains(twice, u.TrackID) {
				twice = append(twice, u.TrackID)
			}
			after[u.TrackID] = i
		}
	}
	carried(opening.TrackID)
	// A takeover that changes the Configuration replays nothing: a held unit
	// would open the leg's Configuration on media from before the switch, in a
	// position the Configuration being left may already have published (#855's
	// gate, #762's locked pair).
	for track, sets := range announced {
		if !sameSets(sets, c.sets[track]) {
			reconfigures = true
		}
	}
	for i, u := range kept {
		from, holds := after[u.TrackID]
		switch {
		case holds && i > from && !reconfigures && (!switchBack || !video[u.TrackID]):
			replay = append(replay, u)
		case holds && i > from, !holds && c.went(u, carried(u.TrackID)):
			dropped = append(dropped, u)
		}
	}
	return replay, dropped, repeats, reconfigures, twice
}

// went is whether the trunk went without a held unit on a track the leg holds
// no copy of the trunk's last unit on: its DTS is not one the trunk carried,
// and it arrived after the trunk's last unit on the track, or the trunk
// carried none.
func (c *continuity) went(u api.MediaUnit, carried map[int64]bool) bool {
	recent := c.recent[u.TrackID]
	return !carried[u.DTS] && (len(recent) == 0 || u.ArrivalTS.After(recent[len(recent)-1].at))
}

// within drops the head of a slice ordered by arrival while it is more than a
// window older than now.
func within[T any](s []T, now time.Time, window time.Duration, at func(T) time.Time) []T {
	for len(s) > 0 && now.Sub(at(s[0])) > window {
		s = s[1:]
	}
	return s
}

// sameSets reports whether two epochs are the same epoch: the same codec and
// the same records in the same order (api.ParamSets). A track with no sets
// announced on either side is the same as itself.
func sameSets(a, b *api.ParamSets) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records, bytes.Equal)
}
