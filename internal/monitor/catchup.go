package monitor

import (
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// catchUpResponse is GET /api/channels/{id}/catchup: each programme the
// public programmes route lists as recorded or airing, with what the timeline
// holds over its span. They are what an operator can catch up on, which keeps
// nothing, and not Recordings, which are durable (CONTEXT.md; user decision
// D2, #1602).
type catchUpResponse struct {
	Channel    string             `json:"channel"`
	At         string             `json:"at"`
	Programmes []catchUpProgramme `json:"programmes"`
}

// catchUpProgramme is one programme's health. From and To are spelled as the
// programmes route spells them, the {from} of its documents, so the console
// joins the two answers on From.
type catchUpProgramme struct {
	Title             string  `json:"title"`
	From              string  `json:"from"`
	To                string  `json:"to"`
	FillerSeconds     float64 `json:"filler_seconds"`
	SegmentsMissing   int     `json:"segments_missing"`
	SegmentsConcealed int     `json:"segments_concealed"`
	Reanchors         int     `json:"reanchors"`
}

// catchUpRoute is GET /api/channels/{id}/catchup, the console's health
// column (#1551): for every programme the programmes route (OUT-12,
// internal/output/programmes.go) lists as recorded or airing, the timeline's
// counts over [from, to), the airing one's up to now:
//
//   - filler_seconds: how long a filler span was open, whichever of the
//     channel's Configurations it ran under, as the timeline's filler strip
//     draws it (a row naming tracks leaves the span open);
//   - segments_missing: the positions of missing spans that fall inside the
//     programme on their Configuration's grid, summed over tracks (decision,
//     lead, 2026-11-03, #1596 review). A span's extent is missingReader's; the
//     programme holds the positions [SegmentAt(from), SegmentAt(min(to, now))),
//     so a span straddling two programmes is split between them by position
//     and the airing programme's count grows with an outage still open;
//   - segments_concealed: segment.concealed rows, one per position;
//   - reanchors: interval.closed rows whose reason is anchor-broken, the
//     re-anchor IntervalReason names.
//
// It is on the control listener alone, so operator data stays off the public
// one (decision, user, 2026-11-02, #1551). The list is the programmes route's
// own rule, restated here because internal/output imports this package: a
// programme's last appended programme.entry row, started by now, whose span
// ends after the window's floor. ?nowMS pins now, as it does there.
func (h *controlHandler) catchUpRoute(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(chi.URLParam(r, "id"))
	if h.events == nil {
		writeText(w, http.StatusNotFound, "catch-up: this node keeps no timeline\n")
		return
	}
	if !h.runs(channel) {
		writeText(w, http.StatusNotFound, "catch-up: this node does not run a channel called "+string(channel)+"\n")
		return
	}
	nowMS, err := ViewTime(r, h.clock)
	if err != nil {
		writeText(w, http.StatusBadRequest, "catch-up: "+err.Error()+"\n")
		return
	}
	now := time.UnixMilli(nowMS).UTC()
	events, err := h.events.QueryChannel(channel, time.Time{}, time.Time{})
	if err != nil {
		h.logger.Error("reading a channel's timeline for the catch-up route", "channel", channel, "error", err)
		writeText(w, http.StatusInternalServerError, "catch-up: the timeline could not be read: "+err.Error()+"\n")
		return
	}
	cfg, _ := h.store.Current()
	floor := now.Add(-cfg.Channels[channel].Window.Duration())

	last := map[api.ProgrammeID]int{}
	for i, event := range events {
		if entry, ok := event.(api.ProgrammeEntry); ok {
			last[entry.ProgrammeID] = i
		}
	}
	fillers := fillerSpans(events, now)
	missing := newMissingReader(events, now)
	body := catchUpResponse{Channel: string(channel), At: now.Format(time.RFC3339Nano), Programmes: []catchUpProgramme{}}
	for i, event := range events {
		entry, ok := event.(api.ProgrammeEntry)
		if !ok || last[entry.ProgrammeID] != i || !entry.To.After(floor) || entry.From.After(now) {
			continue
		}
		from, to := entry.From, entry.To
		if to.After(now) {
			to = now
		}
		view := catchUpProgramme{Title: sanitise(entry.Title),
			From: entry.From.UTC().Format(time.RFC3339), To: entry.To.UTC().Format(time.RFC3339)}
		for _, span := range fillers {
			if start, end := maxTime(span[0], from), minTime(span[1], to); end.After(start) {
				view.FillerSeconds += end.Sub(start).Seconds()
			}
		}
		view.SegmentsMissing = missing.within(from, to)
		for _, row := range events {
			if row.At().Before(from) || !row.At().Before(to) {
				continue
			}
			switch e := row.(type) {
			case api.SegmentConcealed:
				view.SegmentsConcealed++
			case api.IntervalClosed:
				if e.Reason == api.IntervalAnchorBroken {
					view.Reanchors++
				}
			}
		}
		body.Programmes = append(body.Programmes, view)
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeJSON(w, http.StatusOK, body)
}

// missingReader is the missing spans the rows written by now name, read as the
// documents read them: through timing.MissingSegments, which bounds a span
// still open at the end of its Configuration's own run. A Configuration that a
// later one took over from ends at its handover (timing.FillHandovers), so a
// span still at one row when its Configuration ended (closeMissingSpan leaves
// one when nothing was open but positions were unreached, an encoder restarted
// at another size, #1725) counts to the handover and not on through positions
// the successor produced. A Configuration whose positions the
// successor took over wholly owns none and counts none, as a document lists
// none of it. Only rows written by now are read, so a successor opened after
// now bounds nothing yet.
//
// A channel whose packager publishes its own ruling (hls-program-date-time) is
// extended on the estimate: the ruling is in the origin's ManifestInput, not on
// the timeline.
type missingReader struct {
	in    api.ManifestInput
	pairs []missingPair
}

// missingPair is a Configuration, with its grid and handover bound, and a
// track a missing row names under it.
type missingPair struct {
	span  timing.ConfigSpan
	track api.TrackID
}

func newMissingReader(events []api.TimelineEvent, now time.Time) missingReader {
	in := api.ManifestInput{NowMS: now.UnixMilli()}
	tracks := map[api.ConfigID]map[api.TrackID]bool{}
	var current api.ConfigurationOpened
	for _, event := range events {
		if event.At().After(now) {
			continue
		}
		// Only the rows timing's readers read: every call of MissingSegments
		// scans them all, once per pair per programme.
		switch e := event.(type) {
		case api.IntervalOpened:
			in.Events = append(in.Events, event)
		case api.ConfigurationOpened:
			in.Events = append(in.Events, event)
			current = e
		case api.SegmentsMissing:
			in.Events = append(in.Events, event)
			if tracks[e.ConfigID] == nil {
				tracks[e.ConfigID] = map[api.TrackID]bool{}
			}
			tracks[e.ConfigID][e.Track] = true
		}
	}
	in.Grid = current.Grid
	reader := missingReader{in: in}
	chain := timing.ConfigChain(in, api.TimingLock{ConfigID: current.ConfigID}, now)
	for _, span := range timing.FillHandovers(chain) {
		for track := range tracks[span.ConfigID] {
			reader.pairs = append(reader.pairs, missingPair{span, track})
		}
	}
	return reader
}

// within is the missing positions inside [from, to), each on its Configuration's
// grid, summed over tracks.
func (r missingReader) within(from, to time.Time) int {
	count := 0
	for _, p := range r.pairs {
		run := timing.SegmentRun{
			First: timing.SegmentAt(p.span.Grid, from),
			Last:  min(timing.SegmentAt(p.span.Grid, to), p.span.Bound) - 1,
		}
		if run.Last < run.First {
			continue
		}
		count += len(timing.MissingSegments(r.in, p.span.ConfigID, p.span.Grid, p.track, run))
	}
	return count
}

// fillerSpans is the instants some filler span was open, merged across
// Configurations: each span runs from its opening to the row that closes it
// for every track, or to now while it is open.
func fillerSpans(events []api.TimelineEvent, now time.Time) [][2]time.Time {
	var spans [][2]time.Time
	open := map[api.ConfigID]time.Time{}
	for _, event := range events {
		switch e := event.(type) {
		case api.FillerOpened:
			if _, held := open[e.ConfigID]; !held {
				open[e.ConfigID] = e.From
			}
		case api.FillerClosed:
			if from, held := open[e.ConfigID]; held && closesSpan(e) {
				spans = append(spans, [2]time.Time{from, e.To})
				delete(open, e.ConfigID)
			}
		}
	}
	for _, from := range open {
		spans = append(spans, [2]time.Time{from, now})
	}
	slices.SortFunc(spans, func(a, b [2]time.Time) int { return a[0].Compare(b[0]) })
	merged := spans[:0]
	for _, span := range spans {
		if n := len(merged); n > 0 && !span[0].After(merged[n-1][1]) {
			merged[n-1][1] = maxTime(merged[n-1][1], span[1])
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
