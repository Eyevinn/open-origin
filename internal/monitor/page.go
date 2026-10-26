package monitor

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/iframe"
	"github.com/Eyevinn/fluxpackr/internal/monitor/ui"
	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-3's read-only half. Diagnosing "why is this channel on slate" needed
// PromQL against a scrape endpoint or /api/streams read by hand; this is the one
// page that tells "the input died forty seconds ago" from "this node was never
// given that config".
//
// MON-3's second half — editing channel configs and templates — is here too,
// as of #144, and it is in form.go: two POST routes on this page's own prefix,
// each a form decode in front of the one transaction the /api routes call
// (transaction.go, AD-5). What this file owns is still the read.
//
// The page was a pure function of one snapshot until that arrived and it is not
// one now, which is worth stating rather than leaving to be discovered. A detail
// view takes the snapshot and then reads the configuration store again for the
// template its channel names; an edit view reads it a third time for the tag its
// form is pinned against (form.go states that one at the field). Those readings
// can disagree by a generation, and every way they can is answered rather than
// prevented: a template that moved between two of them is a link to a form that
// says what it now holds, and a tag that moved is the 412 If-Match exists for.
// What is still true unconditionally is the narrower rule the goldens rest on —
// every *age* on the page is measured from the one snapshot's own instant
// (NFR-5), never from a clock read per field.

// historyWindow is how far back the per-channel event history reaches, and
// historyLimit is how many of those events it shows.
//
// Both are bounds and not knobs. The window is a shift: an operator opening this
// page is asking what happened on the shift they are on, and an event older than
// that is a question for the log rather than for a status page. The limit is
// what stops a channel flapping once a second from pushing everything else off
// the screen — the newest are kept, because the question this page answers is
// what is happening now.
const (
	historyWindow = 12 * time.Hour
	historyLimit  = 40
)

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

// pageData is what a template sees.
//
// Snapshot is the same value /api/streams marshals, taken from the same
// snapshot() call, which is AD-6 made structural: the page and the body are two
// encodings of one thing, so a field that exists on one and not the other is a
// template that fails to execute rather than a surface that has quietly drifted.
//
// The three fields beside it are the page's own and are deliberately not in the
// body. The preview status is a question about this node's decoder rather than
// about the channel; the event history is a second read of a different store,
// and putting forty events per channel into a body a load balancer polls would
// be paying for an operator's convenience on every steering decision.
type pageData struct {
	Snapshot streamsResponse

	// Channel is the channel being detailed, nil on the list.
	Channel *channelState

	Preview previewState
	Events  []eventEntry

	// EventsNote is what to say when there are no events, which is three
	// different sentences: this node keeps no timeline, the channel has none in
	// the window, or the read failed. An empty table with no explanation reads
	// as "nothing happened", and one of those three is not that.
	EventsNote string

	// Edit is MON-3's second half (form.go), and is nil on every read-only
	// render. It is what the page branches on to drop the meta refresh: a view
	// that reloads itself every five seconds loses everything typed into it
	// every five seconds.
	Edit *editForm

	// Template is the template the detailed channel was built from, or empty.
	// It is here and not on channelState because channelState is /api/streams'
	// own value (AD-6) and this is not a fact about what a channel is doing —
	// it is what the detail view needs to offer the second edit link, and only
	// when there is a second document to edit.
	Template string

	// Warnings and TakesEffectOnRestart are the running generation's
	// (Transactions.Held), which every view shows as a banner until a
	// generation without any is applied: a form save answers 303 to a page that
	// would otherwise never show them (#671), and a reload answers nobody
	// (#775). render sets them, so no view can leave them out.
	Warnings             []config.FieldError
	TakesEffectOnRestart []string
}

// previewState is what the page says where the picture goes.
//
// It carries the status code because that is the vocabulary the operator's other
// tools use: a 503 they can see on the page is a 503 they can curl. And it
// carries a sentence because the code alone is the thing this type exists to
// avoid — /preview.jpg answers 503 before a channel's first IDR and 422 for a
// codec with no in-process decoder, both of them ordinary answers on a healthy
// node, and an <img> that renders a broken-image icon for either one teaches an
// operator to stop looking at this page.
type previewState struct {
	Available bool
	Code      int
	Detail    string
}

// eventEntry is one row of the history: when, what family, and a sentence.
type eventEntry struct {
	At     string
	Kind   string
	Detail string
}

// AnyStaleInput reports whether any of this channel's arrival readings has gone
// unrefreshed. It is a method rather than a field because it is a fact about the
// list beside it rather than a fact of its own, and a body that carried both
// could carry them disagreeing.
func (c channelState) AnyStaleInput() bool {
	for _, input := range c.Inputs {
		if input.Metered() && input.Stale {
			return true
		}
	}
	return false
}

// page is GET / on the control listener: the channel list, or one channel's
// detail when ?channel= names one.
//
// The channel is a query parameter and not a path element, and the argument is
// the one previewJPEG makes: channel ids are operator free text, and a path
// pattern would put that text into the router's tree, where a mistyped id 404s
// from the mux with no sentence an operator can act on (MON-12). Here it 404s
// with the id in it, beside a link back to the list that does run.
func (h *controlHandler) page(w http.ResponseWriter, r *http.Request) {
	snapshot := h.snapshot()
	data := pageData{Snapshot: snapshot}

	if wanted := api.ChannelID(r.URL.Query().Get(previewChannelParameter)); wanted != "" {
		found := false
		for i := range snapshot.Channels {
			if snapshot.Channels[i].ID == string(wanted) {
				data.Channel, found = &snapshot.Channels[i], true
				break
			}
		}
		if !found {
			writeText(w, http.StatusNotFound,
				"this node does not run a channel called "+string(wanted)+"; the channels it does run are listed at /\n")
			return
		}
		// A second reading of the store, after the snapshot's own: the template a
		// channel names is not on channelState, because channelState is
		// /api/streams' value and this is the page's (AD-6). It can disagree with
		// the snapshot by a generation, and the worst that disagreement does is
		// offer a link to a template form that renders what the document now
		// holds.
		cfg, _ := h.store.Current()
		data.Template = cfg.Channels[wanted].Template

		// The edit view replaces the detail view rather than being added to it,
		// so the two reads the detail view pays for — the decoder's verdict and
		// twelve hours of timeline — are not paid for a page that renders
		// neither (form.go).
		if which := r.URL.Query().Get(editParameter); which != "" {
			data.Edit = h.form(which, data.Channel)
			if data.Edit == nil {
				writeText(w, http.StatusNotFound,
					"there is no "+which+" to edit on "+string(wanted)+
						"; a channel built from no template has none of its own\n")
				return
			}
		} else {
			data.Preview = h.previewStatus(wanted)
			data.Events, data.EventsNote = h.history(wanted, snapshot.snapshotInstant())
		}
	}

	h.render(w, r, data, http.StatusOK)
}

// render writes one operator page.
//
// It takes the status because the form views answer with the transaction's own —
// a refused save is a 422 or a 412 carrying the form that was refused, and
// answering 200 would tell every tool between here and the browser that the edit
// was applied (form.go).
func (h *controlHandler) render(w http.ResponseWriter, _ *http.Request, data pageData, status int) {
	// Rendered into a buffer before anything is written, so a template failure
	// is a 500 with a log line rather than a half-drawn page under a 200. The
	// same reason writeJSON encodes before it sets a header.
	data.Warnings, data.TakesEffectOnRestart = h.transactions.Held()
	var body bytes.Buffer
	if err := ui.Render(&body, data); err != nil {
		h.logger.Error("rendering the operator page", "error", err)
		writeText(w, http.StatusInternalServerError, "internal error\n")
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A status page is a picture of now, for the reason /preview.jpg is: an
	// operator acting on a cached copy of it would be acting on a node's past.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// stylesheet serves the one embedded stylesheet. It is cacheable — unlike the
// page — because it is part of the binary and changes only when the binary does.
func (h *controlHandler) stylesheet(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ui.Stylesheet)
}

// previewStatus asks what /preview.jpg would answer for this channel, without
// decoding anything, and turns the three refusals into the three sentences an
// operator needs to tell them apart.
//
// It maps onto the same status codes previewJPEG returns, from the same errors,
// because a page that named a different code than the endpoint would send an
// operator to curl an endpoint that disagreed with it.
func (h *controlHandler) previewStatus(channel api.ChannelID) previewState {
	if h.preview == nil {
		return previewState{Code: http.StatusNotFound,
			Detail: "This node runs no preview decoder, so no channel on it has a picture."}
	}
	switch err := h.preview.Status(channel); {
	case err == nil:
		return previewState{Available: true, Code: http.StatusOK}
	case errors.Is(err, preview.ErrNoIDR):
		return previewState{Code: http.StatusServiceUnavailable,
			Detail: "This channel has not delivered a random-access picture yet. " +
				"A channel that started seconds ago has not; one that has been running " +
				"for minutes has an input that is not carrying video."}
	case preview.UnsupportedCodec(err):
		return previewState{Code: http.StatusUnprocessableEntity,
			Detail: err.Error() + ". This will not change on a retry — the channel is " +
				"unaffected and is packaging normally; only the picture is unavailable."}
	default:
		return previewState{Code: http.StatusServiceUnavailable,
			Detail: err.Error() + ". The next decode is attempted on the following cadence tick."}
	}
}

// history is one channel's recent timeline, newest first, and the sentence to
// print when it is empty.
//
// The window ends at the snapshot's instant rather than being left open, so a
// future-dated row — an EPG entry announced hours before the programme starts —
// is not shown as something that has happened. It is the same instant every age
// on the page is measured from, passed in rather than read again here.
func (h *controlHandler) history(channel api.ChannelID, at time.Time) ([]eventEntry, string) {
	if h.events == nil {
		return nil, "This node keeps no timeline, so it has no event history to show."
	}
	if at.IsZero() {
		return nil, "The snapshot carries no instant, so no history window can be computed."
	}

	events, err := h.events.QueryChannel(channel, at.Add(-historyWindow), at)
	if err != nil {
		h.logger.Error("reading a channel's timeline for the operator page",
			"channel", channel, "error", err)
		return nil, "The timeline could not be read: " + err.Error()
	}
	if len(events) == 0 {
		return nil, "Nothing has happened on this channel in the last " +
			historyWindow.String() + "."
	}

	return historyEntries(events), ""
}

// historyEntries describes a window of the log newest first, then bounded — the
// other order would keep the oldest forty of a flapping channel, which is the
// opposite of what a status page is for.
//
// A closed missing span is two identical rows on the log (internal/output's
// adoptedHoles writes it so, and internal/channel's retiredTail with it), and it
// is one fact, so it is one row here: the second copy would read as a second
// outage, and right after a successor's open it would read as the new
// Configuration's.
func historyEntries(events []api.TimelineEvent) []eventEntry {
	joins := fillerJoins(events)
	entries := make([]eventEntry, 0, min(len(events), historyLimit))
	for i := len(events) - 1; i >= 0 && len(entries) < historyLimit; i-- {
		if i > 0 && restatesSpan(events[i-1], events[i]) {
			continue
		}
		entries = append(entries, describe(events[i], joins[i]))
	}
	return entries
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
// Configuration was already open: a track joining that span (#566) rather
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
			// A row naming tracks is them leaving a span that stays open (#664).
			if len(e.Tracks) == 0 {
				open[e.ConfigID] = false
			}
		}
	}
	return joins
}

// describe turns one timeline event into a row.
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
func describe(event api.TimelineEvent, join bool) eventEntry {
	entry := eventEntry{
		At:   event.At().UTC().Format(time.RFC3339),
		Kind: string(api.KindOf(event.Type())),
	}
	switch e := event.(type) {
	case api.ConfigurationOpened:
		entry.Detail = fmt.Sprintf("configuration %d opened on %d track(s) (%s): a new grid and a new storage namespace",
			e.ConfigID, len(e.Tracks), joinTracks(e.Tracks))
	case api.IntervalOpened:
		entry.Detail = fmt.Sprintf("interval %d opened under configuration %d: the channel anchored its PTS onto the grid",
			e.IntervalID, e.ConfigID)
	case api.IntervalClosed:
		entry.Detail = fmt.Sprintf("interval %d closed under configuration %d: %s",
			e.IntervalID, e.ConfigID, e.Reason)
	case api.FillerOpened:
		entry.Detail = fmt.Sprintf("filler opened on configuration %d: the generator took over from the ingest",
			e.ConfigID)
		if join {
			entry.Detail = fmt.Sprintf("%s joined the filler span on configuration %d: the generator took them over too",
				joinTracks(e.Tracks), e.ConfigID)
		}
	case api.FillerClosed:
		entry.Detail = fmt.Sprintf("filler closed on configuration %d: the ingest took the last filled track back",
			e.ConfigID)
		if len(e.Tracks) > 0 {
			entry.Detail = fmt.Sprintf("%s left the filler span on configuration %d: the ingest took them back "+
				"while the span stays open for the others", joinTracks(e.Tracks), e.ConfigID)
		}
	case api.StateChange:
		entry.Detail = "state " + string(e.State)
		if e.Reason != "" {
			entry.Detail += ": " + e.Reason
		}
	case api.SegmentsMissing:
		entry.Detail = fmt.Sprintf("track %s of configuration %d produced nothing for positions [%d, %d)",
			e.Track, e.ConfigID, e.From, e.To)
		if _, kind := iframe.ParentOf(e.Track); kind == iframe.KindThumbnail {
			// The only span an image track records is a resume's floor: a
			// sheet below it the volume lacks and the stage will not write (#481).
			entry.Detail = fmt.Sprintf("image track %s of configuration %d lists no sheet below position %d: "+
				"when this run resumed, a sheet in [%d, %d) was neither on the volume nor one it would write",
				e.Track, e.ConfigID, e.To, e.From, e.To)
		}
	case api.SegmentConcealed:
		entry.Detail = fmt.Sprintf("track %s position %d fell %s short and was concealed (%s)",
			e.Track, e.Position, e.Shortfall, e.Policy)
	case api.ProgrammeEntry:
		entry.Detail = fmt.Sprintf("programme %q from %s to %s",
			e.Title, e.From.UTC().Format(time.RFC3339), e.To.UTC().Format(time.RFC3339))
	case api.PDTOffsetChanged:
		entry.Detail = fmt.Sprintf("track %s's PDT stepped %s against its media from position %d: the media "+
			"follows it, with no re-anchor", e.Track, e.Step, e.Position)
	case api.PDTMissing:
		entry.Detail = fmt.Sprintf("track %s's playlist lists segments with no PDT, each refused pdt-missing", e.Track)
	default:
		entry.Detail = fmt.Sprintf("%s: this build has no description for this event type, which is a bug", event.Type())
	}
	return entry
}

// joinTracks names a Configuration's tracks in the order it declared them.
func joinTracks(tracks []api.TrackID) string {
	names := make([]string, len(tracks))
	for i, track := range tracks {
		names[i] = string(track)
	}
	return strings.Join(names, ", ")
}
