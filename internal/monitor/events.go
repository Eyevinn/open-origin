package monitor

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/ads"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The timeline's read side, and the one sentence per event the console prints:
// its timeline bar and recent-events list over GET /api/channels/{id}/events.

// historyWindow is how far back the per-channel event history reaches.
//
// It is a bound and not a knob. The window is a shift: an operator opening this
// page is asking what happened on the shift they are on, and an event older than
// that is a question for the log rather than for a status page.
//
// The console reads the same one: its recent-events list asks for the newest
// 40 of historyWindow (?limit=, HISTORY_LIMIT, timeline.js), so that a channel
// flapping once a second does not push everything else off the list; its
// events route refuses a span longer than historyWindow.
const historyWindow = 12 * time.Hour

// ChannelEvents is the slice of the timeline this package reads: one channel's
// events over a window, ordered by when they happened.
//
// Declared here rather than imported from internal/timeline for the reason
// ChannelStates is an interface rather than *hub.Hub — it is the whole of what
// this package may do to the log, and what it may do is read it. There is no
// Append on it and there will not be: a monitoring surface that could write the
// timeline could rewrite a channel's history from a browser.
type ChannelEvents interface {
	// QueryChannel returns one channel's events in [from, to), ordered by the
	// event's own instant.
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)
}

// restatesSpan reports whether a row is the second copy of a closed missing
// span: the same span as the row before it, at the same instant.
func restatesSpan(previous, row api.TimelineEvent) bool {
	a, isMissing := previous.(api.SegmentsMissing)
	b, alsoMissing := row.(api.SegmentsMissing)
	return isMissing && alsoMissing && a.ConfigID == b.ConfigID && a.Track == b.Track &&
		a.From == b.From && a.To == b.To && a.Detected.Equal(b.Detected)
}

// fillerJoins marks each FillerOpened written while a span of its
// Configuration was already open: a track joining that span (dev-566) rather
// than the generator taking over, so it reads as a join. A span opened before
// the history window began is not seen, and its join reads as an opening.
func fillerJoins(events []api.TimelineEvent) map[int]bool {
	joins := map[int]bool{}
	open := map[api.ConfigID]bool{}
	for i, event := range events {
		switch e := event.(type) {
		case api.FillerOpened:
			joins[i] = open[e.ConfigID]
			open[e.ConfigID] = true
		case api.FillerClosed:
			if closesSpan(e) {
				open[e.ConfigID] = false
			}
		}
	}
	return joins
}

// closesSpan reports whether a FillerClosed closes its Configuration's filler
// span: one naming tracks is them leaving a span that stays open (dev-664). The
// events route's joins and in-force spans and the catch-up route's filled
// spans all read it; timeline.js keeps the console's copy, which cites it.
func closesSpan(e api.FillerClosed) bool { return len(e.Tracks) == 0 }

// describe turns one timeline event into the sentence its row carries.
//
// The taxonomy is sealed — only pkg/api can add a variant — so the default arm
// is a bug rather than something a plugin might have introduced, and it says so
// in the row rather than silently rendering a blank one.
//
// Two things an operator asks for by name are not variants of their own and are
// found here anyway. A restart and an admission refusal both arrive as a
// StateChange carrying a Reason, which is the only place either is recorded; a
// format change is a ConfigurationOpened, because a parameter-set change that
// cannot be absorbed inband is exactly what opens a new Configuration.
func describe(event api.TimelineEvent, join bool) string {
	var detail string
	switch e := event.(type) {
	case api.ConfigurationOpened:
		detail = fmt.Sprintf("configuration %d opened on %d track(s) (%s): a new grid and a new storage namespace",
			e.ConfigID, len(e.Tracks), joinTracks(e.Tracks))
	case api.IntervalOpened:
		detail = fmt.Sprintf("interval %d opened under configuration %d: the channel anchored its PTS onto the grid",
			e.IntervalID, e.ConfigID)
	case api.IntervalDriftMeasured:
		detail = fmt.Sprintf("interval %d under configuration %d read its drift again on the same anchor: "+
			"its gaps, and a restart's, are judged from this reading", e.IntervalID, e.ConfigID)
	case api.IntervalClosed:
		detail = fmt.Sprintf("interval %d closed under configuration %d: %s",
			e.IntervalID, e.ConfigID, e.Reason)
	case api.FillerOpened:
		detail = fmt.Sprintf("filler opened on configuration %d: the generator took over from the ingest",
			e.ConfigID)
		if join {
			detail = fmt.Sprintf("%s joined the filler span on configuration %d: the generator took them over too",
				joinTracks(e.Tracks), e.ConfigID)
		}
	case api.FillerClosed:
		detail = fmt.Sprintf("filler closed on configuration %d: the ingest took the last filled track back",
			e.ConfigID)
		if len(e.Tracks) > 0 {
			detail = fmt.Sprintf("%s left the filler span on configuration %d: the ingest took them back "+
				"while the span stays open for the others", joinTracks(e.Tracks), e.ConfigID)
		}
	case api.StateChange:
		detail = "state " + string(e.State)
		if e.Reason != "" {
			detail += ": " + e.Reason
		}
	case api.SegmentsMissing:
		detail = fmt.Sprintf("track %s of configuration %d produced nothing for positions [%d, %d)",
			e.Track, e.ConfigID, e.From, e.To)
		if _, kind := iframe.ParentOf(e.Track); kind == iframe.KindThumbnail && !e.Unkept {
			// The only span an image track records is a resume's floor: a
			// sheet below it the volume lacks and the stage will not write (dev-481).
			detail = fmt.Sprintf("image track %s of configuration %d lists no sheet below position %d: "+
				"when this run resumed, a sheet in [%d, %d) was neither on the volume nor one it would write",
				e.Track, e.ConfigID, e.To, e.From, e.To)
		}
		if e.Unkept {
			detail = describeUnkept([]api.SegmentsMissing{e})
		}
	case api.SegmentConcealed:
		detail = fmt.Sprintf("track %s position %d fell %s short and was concealed (%s)",
			e.Track, e.Position, e.Shortfall, e.Policy)
	case api.ProgrammeEntry:
		detail = fmt.Sprintf("programme %q from %s to %s",
			e.Title, e.From.UTC().Format(time.RFC3339), e.To.UTC().Format(time.RFC3339))
	case api.PDTOffsetChanged:
		detail = fmt.Sprintf("track %s's PDT stepped %s against its media from position %d: the media "+
			"follows it, with no re-anchor", e.Track, e.Step, e.Position)
	case api.PDTMissing:
		detail = fmt.Sprintf("track %s's playlist lists segments with no PDT, each refused pdt-missing", e.Track)
	case api.SpliceCue:
		detail = describeCue(e)
	default:
		detail = fmt.Sprintf("%s: this build has no description for this event type, which is a bug", event.Type())
	}
	return detail
}

// describeCue is an SCTE-35 cue's sentence: each event of its section, and where
// it splices.
func describeCue(e api.SpliceCue) string {
	section, err := ads.Parse(e.Section)
	if err != nil {
		return fmt.Sprintf("an SCTE-35 cue this build cannot read: %v", err)
	}
	said := make([]string, len(section.Cues))
	for i, cue := range section.Cues {
		what := map[ads.Kind]string{ads.Out: "a break starts", ads.In: "a break ends", ads.Other: "a cue"}[cue.Kind]
		if cue.Cancel {
			what = "a cue is cancelled"
		}
		said[i] = fmt.Sprintf("%s (event %d", what, cue.EventID)
		if !cue.Insert && !cue.Cancel {
			said[i] += fmt.Sprintf(", segmentation type 0x%02X", cue.TypeID)
		}
		if cue.Duration > 0 {
			said[i] += fmt.Sprintf(", %s planned", cue.Duration)
		}
		said[i] += ")"
	}
	return fmt.Sprintf("SCTE-35: %s at %s", strings.Join(said, " and "), e.Splice.UTC().Format(time.RFC3339Nano))
}

// describeUnkept is the one sentence for the spans a roll's tracks left that
// the volume did not keep (dev-2523): it names the volume, since the tracks did
// produce them.
func describeUnkept(spans []api.SegmentsMissing) string {
	runs := make([]string, len(spans))
	for i, e := range spans {
		runs[i] = fmt.Sprintf("[%d, %d) of track %s", e.From, e.To, e.Track)
	}
	return fmt.Sprintf("the volume did not keep positions %s of configuration %d (refused by the disk tier); "+
		"they are a gap", strings.Join(runs, ", "), spans[0].ConfigID)
}

// unkeptGroups gathers each run of spans the volume did not keep into one event
// per roll (dev-2523): a span joins the one kept before it when no other event is
// between (joinsRoll). rows are the kept indexes; the answer maps a group's
// first index to its spans, and marks the others joined.
func unkeptGroups(events []api.TimelineEvent, rows []int) (groups map[int][]api.SegmentsMissing, joined map[int]bool) {
	groups, joined = map[int][]api.SegmentsMissing{}, map[int]bool{}
	head := -1
	for _, i := range rows {
		e, unkept := events[i].(api.SegmentsMissing)
		if !unkept || !e.Unkept {
			head = -1
			continue
		}
		if head >= 0 && joinsRoll(groups[head], e) {
			groups[head] = append(groups[head], e)
			joined[i] = true
			continue
		}
		head = i
		groups[head] = []api.SegmentsMissing{e}
	}
	return groups, joined
}

// joinsRoll says whether e is of the roll group holds: the same Configuration,
// a track not in it yet, since a track rolls once per partition, and positions
// near the group's first media span's, or its first span's when it has none.
// One roll's media tracks let go the same partition, and the next roll's begin
// where these end, so two media spans must overlap (dev-2577). A thumbnail
// track rolls once a sheet, and the sheets it lets go lie in the partition the
// same roll's media tracks let go or the one below it, since a sheet spans at
// most three partitions, so a sheet and a media span join when the sheet lies in
// that span or one span's width below it (dev-2577).
func joinsRoll(group []api.SegmentsMissing, e api.SegmentsMissing) bool {
	if group[0].ConfigID != e.ConfigID ||
		slices.ContainsFunc(group, func(g api.SegmentsMissing) bool { return g.Track == e.Track }) {
		return false
	}
	media := func(s api.SegmentsMissing) bool {
		_, kind := iframe.ParentOf(s.Track)
		return kind != iframe.KindThumbnail
	}
	trails := func(sheet, m api.SegmentsMissing) bool { return m.From-(m.To-m.From) <= sheet.From && sheet.To <= m.To }
	anchor := group[0]
	if first := slices.IndexFunc(group, media); first >= 0 {
		anchor = group[first]
	}
	switch {
	case media(anchor) == media(e):
		return e.From < anchor.To && anchor.From < e.To
	case media(e):
		return trails(anchor, e)
	default:
		return trails(e, anchor)
	}
}

// joinTracks names a Configuration's tracks in the order it declared them.
func joinTracks(tracks []api.TrackID) string {
	names := make([]string, len(tracks))
	for i, track := range tracks {
		names[i] = string(track)
	}
	return strings.Join(names, ", ")
}

// eventsResponse is GET /api/channels/{id}/events: the span answered, which a
// request that named none learns here, what was in force when it began, and
// the channel's events in it, oldest first.
type eventsResponse struct {
	Channel string        `json:"channel"`
	From    string        `json:"from"`
	To      string        `json:"to"`
	InForce inForce       `json:"in_force"`
	Events  []eventRecord `json:"events"`
	// Truncated says ?limit= left older events of the span out (dev-1636). It is
	// left out when nothing was, so an answer to no limit reads as it did.
	Truncated bool `json:"truncated,omitempty"`
}

// inForce is what was in force at the span's start, which the span's own rows
// cannot say, since the timeline selects each event by its own instant: the
// programme on air, the content state, and each filler span open. A field left
// out is not known, which the console draws as unknown, not as nothing.
type inForce struct {
	Programme *eventRecord  `json:"programme,omitempty"`
	State     *eventRecord  `json:"state,omitempty"`
	Filler    []eventRecord `json:"filler,omitempty"`
}

// eventRecord is one event as pkg/api's codec writes it, its type and payload,
// plus its instant, its kind and the sentence the console prints for it
// (dev-1509: one encoding of an event in the repository, not two).
type eventRecord struct {
	At    string          `json:"at"`
	Kind  string          `json:"kind"`
	Type  api.EventType   `json:"type"`
	Event json.RawMessage `json:"event"`
	Text  string          `json:"text"`
}

// recordOf encodes one event for the route.
func recordOf(event api.TimelineEvent, join bool) (eventRecord, error) {
	eventType, payload, err := api.MarshalEvent(event)
	if err != nil {
		return eventRecord{}, err
	}
	return eventRecord{
		At:    event.At().UTC().Format(time.RFC3339Nano),
		Kind:  string(api.KindOf(eventType)),
		Type:  eventType,
		Event: payload,
		Text:  describe(event, join),
	}, nil
}

// eventsRoute is GET /api/channels/{id}/events?from=&to=&exclude=&limit=, one
// channel's timeline events in [from, to), as JSON.
//
// Both bounds are RFC 3339 and both may be left out: to defaults to now, and
// from to the channel's window before to, capped at historyWindow (dev-1509), so
// the console's bar asks for the window by naming nothing. A span longer than
// historyWindow is a 400 naming the bound rather than a clamp (dev-1509): a clamped
// answer is a 200 for a span the caller did not get, which reads as a quiet
// channel. The bound bounds the span, not the answer: segment.concealed is one
// row per position per track, so a channel concealing every 2 s position of one
// track writes 21,600 rows in 12 h (dev-1636). exclude, kind names joined by
// commas, leaves those kinds' events out (the console's timeline excludes
// concealed), and limit keeps the newest that many of the rest and says so with
// truncated (the console's list asks for 40). With neither, the whole span is
// answered (dev-1636). in_force is not filtered: it is what was in force, whatever
// the caller lists.
//
// A FillerOpened reads as a join or an opening by what precedes it in the span,
// and a closed missing span's second copy is dropped (restatesSpan), both over
// the whole span before exclude and limit cut it. The spans one roll's tracks
// left that the volume did not keep read as one event, the first's, naming them
// all (unkeptGroups), over what exclude leaves, so a row the caller left out
// does not split a roll.
func (h *controlHandler) eventsRoute(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(chi.URLParam(r, "id"))
	if h.events == nil {
		writeText(w, http.StatusNotFound, "events: this node keeps no timeline\n")
		return
	}
	if !h.runs(channel) {
		writeText(w, http.StatusNotFound, "events: this node does not run a channel called "+string(channel)+"\n")
		return
	}

	from, to, refusal := h.eventsSpan(channel, r)
	excluded, limit, filterRefusal := eventsFilter(r)
	if refusal = cmp.Or(refusal, filterRefusal); refusal != "" {
		writeText(w, http.StatusBadRequest, "events: "+refusal+"\n")
		return
	}
	// One read covers the span and the historyWindow before it, the look-back
	// inForce reads the state and the open filler spans from.
	read, err := h.events.QueryChannel(channel, from.Add(-historyWindow), to)
	if err != nil {
		h.logger.Error("reading a channel's timeline for the events route", "channel", channel, "error", err)
		writeText(w, http.StatusInternalServerError, "events: the timeline could not be read: "+err.Error()+"\n")
		return
	}
	split := slices.IndexFunc(read, func(e api.TimelineEvent) bool { return !e.At().Before(from) })
	if split < 0 {
		split = len(read)
	}
	before, events := read[:split], read[split:]

	body := eventsResponse{Channel: string(channel),
		From: from.UTC().Format(time.RFC3339Nano), To: to.UTC().Format(time.RFC3339Nano)}
	body.InForce, err = h.inForce(channel, from, to, before)
	var listed []int
	for i := range events {
		if (i == 0 || !restatesSpan(events[i-1], events[i])) && !excluded[api.KindOf(events[i].Type())] {
			listed = append(listed, i)
		}
	}
	unkept, joined := unkeptGroups(events, listed)
	kept := slices.DeleteFunc(listed, func(i int) bool { return joined[i] })
	body.Truncated = len(kept) > limit
	kept = kept[max(0, len(kept)-limit):]
	joins := fillerJoins(events)
	body.Events = make([]eventRecord, 0, len(kept))
	for _, i := range kept {
		if err != nil {
			break
		}
		var record eventRecord
		record, err = recordOf(events[i], joins[i])
		if spans := unkept[i]; len(spans) > 1 {
			record.Text = describeUnkept(spans)
		}
		body.Events = append(body.Events, record)
	}
	if err != nil {
		h.logger.Error("encoding a timeline event for the events route", "channel", channel, "error", err)
		writeText(w, http.StatusInternalServerError, "internal error\n")
		return
	}
	// A picture of now, as /api/streams is.
	w.Header().Set("Cache-Control", "no-store")
	h.writeJSON(w, http.StatusOK, body)
}

// inForce reads what was in force at from:
//
//   - the programme from the channel's planned schedule asked at from (the
//     source /api/streams asks at now);
//   - the state from the last state change in the look-back, or, with none
//     there, the content state when it has held since before from;
//   - each filler span the look-back opened and did not close.
//
// A filler span opened more than historyWindow before from is not seen; the
// state lane shows it as FILLER or DEGRADED.
func (h *controlHandler) inForce(channel api.ChannelID, from, to time.Time, before []api.TimelineEvent) (inForce, error) {
	var programme, state api.TimelineEvent
	cfg, _ := h.store.Current()
	if plan, _, _, read := observedSchedule(h.schedules, cfg, channel, from); read {
		// One starting at from is the span's own first row, not something
		// begun before it.
		if now, _ := plan.NowNext(from); now != nil && now.From.Before(from) {
			programme = *now
		}
	}
	if reading := contentOf(h.health.ContentAsOf(to), channel); !reading.StateSince.IsZero() && !reading.StateSince.After(from) {
		state = api.StateChange{ChannelID: channel, State: reading.State, Changed: reading.StateSince}
	}
	var filler []api.FillerOpened
	for _, event := range before {
		switch e := event.(type) {
		case api.StateChange:
			state = e
		case api.FillerOpened:
			if !slices.ContainsFunc(filler, func(f api.FillerOpened) bool { return f.ConfigID == e.ConfigID }) {
				filler = append(filler, e)
			}
		case api.FillerClosed:
			if closesSpan(e) {
				filler = slices.DeleteFunc(filler, func(f api.FillerOpened) bool { return f.ConfigID == e.ConfigID })
			}
		}
	}

	var held inForce
	var err error
	record := func(event api.TimelineEvent) *eventRecord {
		if event == nil || err != nil {
			return nil
		}
		var encoded eventRecord
		encoded, err = recordOf(event, false)
		return &encoded
	}
	held.Programme, held.State = record(programme), record(state)
	for _, span := range filler {
		if encoded := record(span); encoded != nil {
			held.Filler = append(held.Filler, *encoded)
		}
	}
	return held, err
}

// eventsSpan reads the request's span, or the sentence refusing it.
func (h *controlHandler) eventsSpan(channel api.ChannelID, r *http.Request) (from, to time.Time, refusal string) {
	to, refusal = instantParam(r, "to", h.clock.Now())
	if refusal != "" {
		return from, to, refusal
	}
	// A running channel always has a window (the loader writes the schema's
	// default); one whose document left the store mid-drain reads the cap.
	cfg, _ := h.store.Current()
	window := cfg.Channels[channel].Window.Duration()
	if window <= 0 || window > historyWindow {
		window = historyWindow
	}
	from, refusal = instantParam(r, "from", to.Add(-window))
	return from, to, cmp.Or(refusal, spanRefusal(from, to, historyWindow))
}

// eventsFilter reads the request's exclude and limit, or the sentence refusing
// them. With no limit, the whole span is answered; an unknown kind is refused,
// as a long span is, rather than answering what was not asked (dev-1636). A
// repeated parameter drops no value: a second limit is refused, and every
// exclude is read.
func eventsFilter(r *http.Request) (excluded map[api.EventKind]bool, limit int, refusal string) {
	limit = math.MaxInt
	query := r.URL.Query()
	if len(query["limit"]) > 1 {
		return nil, limit, "limit is given more than once: " + strings.Join(query["limit"], ", ")
	}
	if text := query.Get("limit"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 1 {
			return nil, limit, "limit is not a positive count: " + text
		}
		limit = n
	}
	text := strings.Join(query["exclude"], ",")
	if text == "" {
		return nil, limit, ""
	}
	var kinds []string
	for _, t := range api.EventTypes() {
		if kind := string(api.KindOf(t)); !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	excluded = map[api.EventKind]bool{}
	for name := range strings.SplitSeq(text, ",") {
		if !slices.Contains(kinds, name) {
			return nil, limit, fmt.Sprintf("exclude names no event kind: %q; the kinds are %s",
				name, strings.Join(kinds, ", "))
		}
		excluded[api.EventKind(name)] = true
	}
	return excluded, limit, ""
}

// spanRefusal is the sentence refusing [from, to) as a span, or "" when it runs
// forward and is no longer than bound. The events, schedule and series routes
// all check theirs with it, after reading each bound.
func spanRefusal(from, to time.Time, bound time.Duration) string {
	switch {
	case !from.Before(to):
		return "from must be before to"
	case to.Sub(from) > bound:
		return fmt.Sprintf("the span from %s to %s is longer than the %s bound; ask for at most %s",
			from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), bound, bound)
	}
	return ""
}

// instantParam reads the request's RFC 3339 parameter name, otherwise when the
// request names none, or the sentence refusing it. The events, schedule and
// series routes all read their span with it.
func instantParam(r *http.Request, name string, otherwise time.Time) (time.Time, string) {
	text := r.URL.Query().Get(name)
	if text == "" {
		return otherwise, ""
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, name + " is not an RFC 3339 instant: " + text
	}
	return at, ""
}
