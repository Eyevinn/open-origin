package ingest

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The two switch-back policies, as the channel document spells them. The
// strings are the schema's; this package holds them because it is what acts on
// them, and internal/config is what validates them (it may not be imported
// here — see limits.go's header).
const (
	SwitchBackManual    = "manual"
	SwitchBackPreferred = "preferred"
)

// Redundancy is what a channel's document says about its hot/standby group
// (ING-13), translated for this package the way Limits is.
//
// Zero means no redundancy, which is what every channel that declared no
// standby has: Composite builds no arbiter at all for one, and merge then runs
// exactly the code it ran before this existed.
type Redundancy struct {
	// Loss is the three thresholds the verdict is reached on. They are the
	// channel's filler thresholds, and deliberately not a second set: the
	// question "has this input stopped producing, and may the channel act on
	// that yet" has one answer per channel, and internal/loss is the one place
	// it is computed.
	Loss loss.Policy

	// SwitchBack is SwitchBackManual or SwitchBackPreferred. Empty is manual,
	// so a zero Redundancy beside a standby is the conservative policy rather
	// than an unrecognised one.
	SwitchBack string
}

// arbiter is the redundant group: which declared input is carrying the channel,
// and the verdict that moves it.
//
// # One detector per leg, and why that is the group
//
// The rule it reaches is internal/loss's and nothing else: SourceLost satisfies
// the loss timeout outright, starvation satisfies it after LossTimeout, and the
// hysteresis bounds how often an audience may be moved between two sources.
// That last sentence was written for a filler transition and applies verbatim
// to a flapping contribution feed, which is the whole reason the rule moved to
// a leaf both packages import instead of being written a second time here.
//
// It holds one loss.Detector per leg rather than one over the group, and that
// is a correctness matter rather than a shape preference. The detector's
// transport latch covers every subject unless the caller names the ones an event
// speaks for — "a source speaks for the contribution feed, not for one of the
// subjects behind it" — and here the subjects *are* the sources. One detector over both legs would let the
// standby's socket closing latch the active down, and a real unit on either leg
// clear the other's loss; a switch away from a healthy active because the spare
// feed blinked is a switch nobody could account for afterwards. One detector
// per source restores exactly the scope the machine documents.
//
// # The lock, and what it is guarding against
//
// internal/loss holds no lock, starts no goroutine and reads no clock, because
// in internal/channel exactly one goroutine — the sink's consume loop — touches
// it. The merge has 2N: a unit forwarder and an event relay per leg. So the
// caller that needs the mutual exclusion takes it, which is the right side of
// that trade: the machine stays scriptable and this is one mutex on a path that
// already blocks on a channel send.
//
// # The entry condition
//
// internal/channel gates every clock-driven verdict on presence's per-track
// starvation, so the detector never concludes a track is in trouble that
// something else has not already said so about. There is no presence tracker
// below the merge, and inventing one would be the second notion of "not
// producing" that internal/loss's header refuses. So the entry condition here
// is the detector's own Quiet — the same silence threshold, read off the same
// input-only clock — which keeps the shape of the rule (a conjunction, not a
// bare timeout) without a second measurement to disagree with.
//
// # What that entry condition can and cannot see, measured (dev-213)
//
// dev-197 left open the worry that a big enough *lead* here would be a switch away
// from a leg that is delivering, on the strength of dev-185's measurement that the
// anchoring stage's delay line (timing.StageOptions.PaceToArrival) can hold
// media 0.04–1.48 s behind the instant it was stamped. **It cannot reach this
// far, and the reason is structural rather than a matter of how large the lead
// gets.** saw is called from forwardLeg with unit.ArrivalTS *before* the unit is
// handed downstream, and the delay line is downstream and queues rather than
// blocks — so the quantity Quiet reads, edge minus lastReal, is bounded by this
// leg's own inter-unit arrival gap at the merge, whatever the pacer is holding.
//
// Measured on the redundancy fixture with the delay line forced to hold five
// seconds — fifty times the arbiter's own silence threshold on that grid, which
// is one second — and with dev-197's delivered skip reverted on top of it: 71
// samples, `Quiet` false on every one, edge minus lastReal never above 89 ms,
// and no switch. The same probe left the sink five seconds behind and the channel
// on filler, which is what says the delay line really was holding.
//
// Two things follow, and the second is the one to carry forward.
//
// First, no lane can build the composition dev-213 asked for. There is no
// arrangement of doors and feeds that puts a PaceToArrival lead in front of this
// predicate, so a lane that claimed to be testing it would be testing the steady
// state under a different name.
//
// Second, **dev-197's delivered skip does not protect this caller, and should not
// be read as if it did.** internal/loss says so from its own side ("a caller
// that decides more often than it is delivered to … simply falls back to the
// stamps") and this is the caller it means: reassess re-decides every leg on
// every leg's unit *and* on every heartbeat, and Decide clears the flag each
// time, so it survives only the single evaluation that immediately follows this
// leg's own Saw — in which the stamps already say "not silent" anyway. What is
// keeping this door shut is therefore the topology above, and nothing else. A
// lead here would have to come from the merge itself being held up — a consumer
// slow enough to block `out <- unit` for a silence threshold — and against that
// the skip is inert for the same reason.
type arbiter struct {
	mu sync.Mutex

	// legs is one detector per declared input, keyed and subjected by the
	// input's name.
	legs map[string]*loss.Detector[string]

	// order is every input in declared order, for the gauge and for the log;
	// actives and standbys are the two halves of it, each in declared order so
	// a switch picks the same leg on every node reading the same document.
	order, actives, standbys []string

	// onStandby is the standby currently carrying the channel, empty while the
	// actives are.
	onStandby string

	// delivered is every leg that has handed the merge a unit since this
	// arbiter was built, which is the cold-start rule (dev-554). A standby that
	// has never delivered is never a target: it is not a spare anyone has seen
	// working. An active that has delivered is failed over from on its
	// detector's verdict, as before. An active that has not is failed over
	// from only once a delivering standby has been delivering for a full loss
	// timeout while the active stayed silent: the silence is measured from the
	// later of opened and the standby's first unit (dev-599), whatever the
	// active's transport said in between. So a standby that is merely up
	// first does not win the race against an active still starting, even
	// when both arrive after the channel has been open a loss timeout; a
	// first dial that fails does not move the channel early; and an active
	// that never arrives is still covered.
	//
	// A leg's detector is rebuilt at its first unit, so its gap is measured
	// from then and a verdict reached on the silence before it is not carried
	// into the first second it works. The one exception is an active arriving
	// while a standby already carries the channel: that is a return, and a
	// return is believed on a sustained run (switchBack "preferred"), so its
	// detector keeps the down verdict its silence earned.
	delivered map[string]bool

	// firstUnit is each delivered leg's first unit's arrival, and opened is
	// when the arbiter was built: the later of opened and a standby's first
	// unit is what a never-delivered active's silence is measured from.
	firstUnit map[string]time.Time
	opened    time.Time

	// lost is every leg a switch took the channel away from that has not yet
	// been told it has it back, which saw reports on the leg's first claimed
	// unit. It is the switch and not a discarded unit that owes a leg its
	// parameter sets (dev-651): an active that stalled carried no unit to discard,
	// and under a zero hysteresis it is believed back on its very first one.
	lost map[string]bool

	// video is each leg's declared video tracks, which a preferred switch-back
	// waits on once it is decided (dev-825, dev-718): the actives
	// are believed back, and the standby keeps the channel until an active
	// delivers a unit that opens it (reassess's opener). A unit opens it
	// when it is a random-access unit on one of that active's declared video
	// tracks — the first such unit to arrive, on whichever video track carries
	// it; a group whose actives declare no video track has nothing to wait for
	// and switches back at once. The switch is then made on that unit, inside
	// saw, so the unit is forwarded from the returning leg carrying the sets it
	// owes (dev-605/dev-651) and is the first the channel hears from it.
	//
	// The wait is re-derived on every evaluation rather than latched: an
	// active that dies or stops qualifying before its unit arrives — its
	// verdict goes down, or the run it was believed on breaks — clears it, the
	// standby keeps the channel, and the return has to be believed afresh. A
	// failover clears it too, and stays immediate — the leg it leaves is gone,
	// so there is nothing to wait on.
	// A CMAF-Ingest leg's fragments open on an IDR and every unit of one shares
	// its arrival, so a return believed on a fragment's first unit is made on
	// that unit, and one believed between fragments on the next one's.
	video map[string]map[api.TrackID]bool

	// silent is every declared active the pair last told the channel was
	// lost: no leg the channel is on carries its tracks, the transport of the
	// leg that should having said so (voice).
	silent []string

	// detail is the Detail of the pair's own Lost and Reconnected, per
	// declared active: its address and name, the form a leg's Detail takes.
	detail map[string]string

	// back is whether the last switch was a switch-back made on an opening
	// unit, which a leg it hands the channel to continues from that unit rather
	// than from the trunk's last DTS (continuity, dev-763).
	back bool

	thresholds loss.Policy
	switchBack string
	clock      timing.Scheduler
	report     report
	events     chan<- api.SourceEvent
	log        *slog.Logger

	// frontier is the clock every leg's silence is judged on: the wall clock,
	// nil, on every channel but an hls-program-date-time one (dev-1342).
	frontier *inputclock.FrontierView
}

// newArbiter builds the group, or returns nil for a channel that declared no
// standby.
//
// Nil rather than an arbiter that never switches, so that a single-input
// channel and a ladder of actives reach merge with no arbiter constructed at
// all: the forward is then the unconditional forward it has always been, and
// open_origin_input_active is absent rather than pinned at 1.
func newArbiter(o CompositeOptions, events chan<- api.SourceEvent, log *slog.Logger) *arbiter {
	var actives, standbys, order []string
	detail := map[string]string{}
	video := map[string]map[api.TrackID]bool{}
	for _, input := range o.Inputs {
		order = append(order, input.Name)
		for _, track := range input.Tracks {
			if track.Kind == demux.KindVideo {
				if video[input.Name] == nil {
					video[input.Name] = map[api.TrackID]bool{}
				}
				video[input.Name][track.ID] = true
			}
		}
		if input.Standby {
			standbys = append(standbys, input.Name)
			continue
		}
		detail[input.Name] = input.Address.String() + " input " + input.Name
		actives = append(actives, input.Name)
	}
	if len(standbys) == 0 || len(actives) == 0 {
		return nil
	}

	frontier := o.Frontier.View()
	opened := frontier.At(o.Clock.Now())
	legs := make(map[string]*loss.Detector[string], len(order))
	for _, name := range order {
		legs[name] = loss.New(o.Redundancy.Loss, []string{name}, opened)
	}
	a := &arbiter{
		legs:       legs,
		delivered:  make(map[string]bool, len(order)),
		firstUnit:  make(map[string]time.Time, len(order)),
		lost:       make(map[string]bool, len(order)),
		video:      video,
		detail:     detail,
		opened:     opened,
		thresholds: o.Redundancy.Loss,
		order:      order,
		actives:    actives,
		standbys:   standbys,
		switchBack: o.Redundancy.SwitchBack,
		clock:      o.Clock,
		frontier:   frontier,
		report:     report{to: o.Report},
		events:     events,
		log:        log,
	}
	// Every leg's gauge before a unit has arrived, so "which input is live" is
	// answerable from the first scrape rather than from the first switch.
	for _, name := range order {
		a.report.InputActive(name, a.claims(name))
	}
	return a
}

// window is the longest continuity holds what a leg discarded, which it prunes
// to what a takeover can replay (dev-969), and how far back it remembers the
// trunk's DTS (dev-920): the longer of the loss timeout and the silence
// threshold, and one silence threshold more. 5 s on a 2 s grid at the
// defaults, and 10 s with a segment-granular door, whose threshold is the
// longer (5 s against 4 s). An hls-pull source of k segments per delivery
// has a threshold of d/2 + 2·k·d (dev-1285), so a 6 s source on a 2 s grid
// holds 26 s here (13 s and 13 s).
//
// The longer of the two is the span a leg can go without delivering before
// this arbiter reads it as down: starvation needs the silence threshold as
// well as the loss timeout, and an active that never delivered is failed over
// a loss timeout after the standby's first unit. The silence threshold more is
// for a standby ahead of the active: its copy of the channel's last unit
// arrived before the active's did, so it is that much older at the switch, and
// without the term a failover on silence with the standby a step ahead lets it
// go and loses every instant up to the switch
// (TestAFailoverOnSilenceContinuesEveryInstantOnce).
//
// The hysteresis Decide holds a verdict for after a leg's last transition is
// not a term (D4.8 on dev-955): a switch it delays past the window forwards the
// standby as it comes, re-anchored downstream as before dev-920.
func (a *arbiter) window() time.Duration {
	p := a.thresholds
	return max(p.LossTimeout, p.Silence) + max(p.Silence, 0)
}

// carrying is claims for a caller that does not hold the lock: whether this
// leg's units are the ones being forwarded now.
func (a *arbiter) carrying(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.claims(name)
}

// claims reports whether this leg's units are the ones being forwarded.
func (a *arbiter) claims(name string) bool {
	if a.onStandby != "" {
		return name == a.onStandby
	}
	for _, active := range a.actives {
		if active == name {
			return true
		}
	}
	return false
}

// saw folds one unit in and reports whether it may be forwarded, whether it is
// the leg's first claimed unit since a switch took the channel away from it,
// and, on that unit, whether the switch that gave the channel back was a
// switch-back made on an opening unit.
//
// The claim is read *after* the verdict, which is the one ordering that makes a
// switch lossless: the unit that arrives on the standby at the instant the
// arbiter moves is forwarded rather than discarded, so the trunk sees the two
// legs' media meet with nothing in between. It is also what lets a switch-back
// be made on the returning leg's opening unit itself.
func (a *arbiter) saw(name string, unit api.MediaUnit) (claimed, regained, back bool) {
	at := unit.ArrivalTS
	a.mu.Lock()
	if !at.IsZero() {
		at = a.frontier.At(at)
	}
	if d := a.legs[name]; d != nil {
		if !a.delivered[name] {
			a.delivered[name] = true
			a.firstUnit[name] = at
			if a.onStandby == "" || !slices.Contains(a.actives, name) {
				d = loss.New(a.thresholds, []string{name}, at)
				a.legs[name] = d
			}
		}
		d.Saw(name, at)
	}
	opener := ""
	if unit.RandomAccess && a.video[name][unit.TrackID] {
		opener = name
	}
	moved := a.reassess(opener)
	said := a.voice()
	claimed = a.claims(name)
	regained = claimed && a.lost[name]
	if regained {
		delete(a.lost, name)
	}
	back = regained && a.back
	if claimed {
		// After the verdict this unit rode, so a forward move of the clock
		// reaches the arbiter in its own unit order (FrontierView).
		a.frontier.Handed(unit.TrackID, UnitEnd(unit), unit.ArrivalTS)
	}
	a.mu.Unlock()

	a.announce(moved)
	a.say(said)
	return claimed, regained, back
}

// observed folds one leg's transport event in.
//
// It runs on the event relay's goroutine and not the forwarder's, which is what
// the mutex is for. A branch emits a heartbeat on a ticker whether or not its
// socket has anything to say (MEDIA-2), so this is also what keeps a wedged
// encoder's gap measurable: the leg carrying nothing still moves its own edge.
func (a *arbiter) observed(name string, event api.SourceEvent) {
	a.mu.Lock()
	if d := a.legs[name]; d != nil {
		if a.frontier != nil && !event.At.IsZero() {
			event.At = a.frontier.At(event.At)
		}
		d.Observe(event)
	}
	moved := a.reassess("")
	said := a.voice()
	a.mu.Unlock()

	a.announce(moved)
	a.say(said)
}

// voice is the pair's own SourceLost for each declared active whose tracks no
// leg the channel is on carries any more, and its SourceReconnected for each
// one whose tracks a leg carries again. They are the one Lost and Reconnected
// the channel hears from a pair (relayEvents, dev-1723), each naming its active,
// which the channel maps to the tracks that active declares (lostTracks).
//
// The standby carries every active's tracks while it carries the channel, and
// each active its own while the actives do. A leg carries while its transport
// has not said it is lost since it last said it was connected: the latch its
// detector keeps, and not the debounced verdict, so the loss and its return
// reach the channel when a leg's would have, and a silence stays the channel's
// own clause to read. On a pair with one active that is one Lost when no leg
// the channel is on carries. On a split ladder, an active lost while a sibling
// carries and no healthy standby takes over fills its own tracks at once and
// none of its sibling's (dev-1992).
func (a *arbiter) voice() []api.SourceEvent {
	var said []api.SourceEvent
	for _, active := range a.actives {
		carrier := active
		if a.onStandby != "" {
			carrier = a.onStandby
		}
		silent := a.legs[carrier].Down(carrier, false)
		if silent == slices.Contains(a.silent, active) {
			continue
		}
		kind := api.SourceReconnected
		if silent {
			kind = api.SourceLost
			a.silent = append(a.silent, active)
		} else {
			a.silent = slices.DeleteFunc(a.silent, func(name string) bool { return name == active })
		}
		said = append(said, api.SourceEvent{Kind: kind, At: a.clock.Now(), Detail: a.detail[active], Input: active})
	}
	return said
}

// say offers voice's events, without waiting for one to be taken, for
// announce's reason.
func (a *arbiter) say(events []api.SourceEvent) {
	for _, event := range events {
		select {
		case a.events <- event:
		default:
			a.log.Warn("the source's event channel is full; dropping a transport event",
				"kind", string(event.Kind))
		}
	}
}

// switchover is one decision, carried out of the lock so the emit, the gauge and
// the log happen where nothing is held.
type switchover struct {
	from, to string
	at       time.Time
	active   map[string]bool
}

// reassess advances every leg's edge, re-decides every leg, and returns the one
// switch it concluded, or nil. opener is the leg whose unit this evaluation
// rides when that unit may open a switch-back, and empty otherwise.
//
// Every leg's edge and not only the arriving one: where nothing is arriving on
// a leg there is no neighbour to measure it against, so the injected clock is
// the only edge left — internal/loss's absolute clause, which is what makes the
// starvation verdict reachable on a leg that has gone silent without its socket
// closing.
func (a *arbiter) reassess(opener string) *switchover {
	// Silence is judged on the channel's clock, which on the
	// hls-program-date-time anchor is the origin's edge (dev-1342): a backward
	// step's repeats are dropped before they reach the merge, and on the wall
	// clock their (k+1)·d of silence failed a stepped leg over. A switch is
	// still dated on the wall clock, which every row is.
	wall := a.clock.Now()
	now := a.frontier.At(wall)
	for name, d := range a.legs {
		d.Advance(now)
		d.Decide(name, d.Down(name, d.Quiet(name)))
	}

	if a.onStandby == "" {
		// A group is one piece of content and a standby declares the whole of
		// it (checkTrackNames), so one active leg losing its input is the group
		// losing the content — there is no partial failover to make. An active
		// that has never delivered has failed once the spare has been
		// delivering for a loss timeout without it (delivered).
		for _, failed := range a.actives {
			if a.delivered[failed] && !a.down(failed) {
				continue
			}
			spare := a.firstHealthy(a.standbys)
			if spare == "" {
				return nil
			}
			if !a.delivered[failed] {
				from := a.opened
				if first := a.firstUnit[spare]; first.After(from) {
					from = first
				}
				if now.Before(from.Add(a.thresholds.LossTimeout)) {
					continue
				}
			}
			return a.moveTo(failed, spare, wall)
		}
		return nil
	}

	if a.down(a.onStandby) {
		// The standby itself has gone. Returning to a healthy active is a
		// failover and not a switch-back, so the policy does not gate it: the
		// choice is between a leg that is producing and one that is not.
		if a.firstDown(a.actives) == "" {
			return a.moveTo(a.onStandby, a.actives[0], wall)
		}
		if spare := a.firstHealthy(a.standbys); spare != "" && spare != a.onStandby {
			return a.moveTo(a.onStandby, spare, wall)
		}
		return nil
	}

	if a.switchBack == SwitchBackPreferred && a.firstDown(a.actives) == "" {
		// The active is believed back, which is the detector's verdict and not
		// a second threshold: coming back needs a run of real media sustained
		// for the hysteresis window *and* the window's spacing from the last
		// transition, so an outside observer times the return at max(the run,
		// the spacing) exactly as a fill's recovery is timed. The switch itself
		// waits for an active's opening unit, and only while the
		// run the return was believed on is unbroken: an active that lost its
		// socket or went quiet since has stopped qualifying, and a verdict held
		// up by the hysteresis spacing does not make it qualify again.
		waits := slices.ContainsFunc(a.actives, func(name string) bool { return len(a.video[name]) > 0 })
		if !waits {
			return a.moveTo(a.onStandby, a.actives[0], wall)
		}
		broken := slices.ContainsFunc(a.actives, func(name string) bool {
			d := a.legs[name]
			return !d.Sustained(name, d.Edge())
		})
		if broken {
			return nil
		}
		if slices.Contains(a.actives, opener) {
			moved := a.moveTo(a.onStandby, a.actives[0], wall)
			a.back = true
			return moved
		}
	}
	return nil
}

func (a *arbiter) down(name string) bool {
	d := a.legs[name]
	return d != nil && d.Verdict(name)
}

func (a *arbiter) firstDown(names []string) string {
	for _, name := range names {
		if a.down(name) {
			return name
		}
	}
	return ""
}

// firstHealthy is the first leg that may take the channel over: one that has
// delivered and is not down (delivered).
func (a *arbiter) firstHealthy(names []string) string {
	for _, name := range names {
		if a.delivered[name] && !a.down(name) {
			return name
		}
	}
	return ""
}

// moveTo records the switch and snapshots what every leg's gauge now reads.
func (a *arbiter) moveTo(from, to string, at time.Time) *switchover {
	a.back = false
	var claimed []string
	for _, name := range a.order {
		if a.claims(name) {
			claimed = append(claimed, name)
		}
	}
	a.onStandby = ""
	for _, standby := range a.standbys {
		if standby == to {
			a.onStandby = to
		}
	}
	active := make(map[string]bool, len(a.order))
	for _, name := range a.order {
		active[name] = a.claims(name)
	}
	for _, name := range claimed {
		if !active[name] {
			a.lost[name] = true
		}
	}
	return &switchover{from: from, to: to, at: at, active: active}
}

// announce publishes one switch: the gauge, one api.SourceSwitched naming both
// inputs in Input and Previous (Detail says the same for a human), and one log
// line.
//
// Exactly one event per switch, because a switch is a state change and this is
// the only place that changes it — there is no per-unit condition here for
// branch.once to collapse, and the log line is once for the same reason. The
// offer is non-blocking for emit's reason: a transport event is a signal, and
// dropping one is preferable to stalling the goroutine that would report the
// recovery.
//
// The event goes straight onto the composite's channel and never back through a
// leg's relay, so there is nothing here for the arbiter to read as input: no
// branch ever produces an api.SourceSwitched, and observed is only ever handed
// what a branch emitted.
func (a *arbiter) announce(moved *switchover) {
	if moved == nil {
		return
	}
	for name, live := range moved.active {
		a.report.InputActive(name, live)
	}

	detail := "from=" + moved.from + " to=" + moved.to
	select {
	case a.events <- api.SourceEvent{
		Kind: api.SourceSwitched, At: moved.at, Detail: detail, Input: moved.to, Previous: moved.from,
	}:
	default:
		a.log.Warn("the source's event channel is full; dropping the switch event",
			"from", moved.from, "to", moved.to)
	}
	a.log.Warn("the channel switched input", "from", moved.from, "to", moved.to,
		"switchBack", a.policy())
}

func (a *arbiter) policy() string {
	if a.switchBack == SwitchBackPreferred {
		return SwitchBackPreferred
	}
	return SwitchBackManual
}
