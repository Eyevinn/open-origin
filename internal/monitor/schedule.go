package monitor

import (
	"cmp"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// scheduleResponse is GET /api/channels/{id}/schedule: the span asked for and
// the planned entries that overlap it, in the order they start.
type scheduleResponse struct {
	From    string          `json:"from"`
	To      string          `json:"to"`
	Entries []scheduleEntry `json:"entries"`
}

// scheduleEntry is one planned programme, whole, though it may start before the
// span or end after it.
type scheduleEntry struct {
	Title string `json:"title"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// scheduleRoute is GET /api/channels/{id}/schedule?from=&to=, the entries of a
// channel's planned schedule (the programme-schedule epic, #1291) that overlap
// [from, to): the console timeline's future half (#1550's visual spec §6),
// where the events route answers the past. Its entries are answered as the
// feed plans them, of two with the same start the first in the file (#1422):
// one that overlaps another is answered beside it (decision, user, 2026-11-02,
// #1559), where now/next still shows one at a time.
//
// Both bounds are RFC 3339. from defaults to now and to to historyWindow after
// from, the most the route answers: a span longer than historyWindow is a 400
// naming the bound, as the events route's is (#1534). A channel whose schedule
// has not been read good, or holds nothing in the span, answers no entries.
func (h *controlHandler) scheduleRoute(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(chi.URLParam(r, "id"))
	if !h.runs(channel) {
		writeText(w, http.StatusNotFound, "schedule: this node does not run a channel called "+string(channel)+"\n")
		return
	}
	from, fromRefusal := instantParam(r, "from", h.clock.Now())
	to, toRefusal := instantParam(r, "to", from.Add(historyWindow))
	if refusal := cmp.Or(fromRefusal, toRefusal, spanRefusal(from, to, historyWindow)); refusal != "" {
		writeText(w, http.StatusBadRequest, "schedule: "+refusal+"\n")
		return
	}

	body := scheduleResponse{From: from.UTC().Format(time.RFC3339Nano), To: to.UTC().Format(time.RFC3339Nano),
		Entries: []scheduleEntry{}}
	cfg, _ := h.store.Current()
	if plan, _, _, read := observedSchedule(h.schedules, cfg, channel, from); read {
		// Every entry the feed plans in the span, one that overlaps another
		// beside it, not NowNext's one-at-a-time view of them (#1559). The
		// schedule is asked again from the last start added, since the hourly
		// default holds only the hour at the instant asked and the next; a
		// file's entries are the same at every instant, so it is read twice.
		var last time.Time
		for at, added := from, true; added; at = last {
			added = false
			for _, entry := range plan.Entries(at) {
				if entry.From.After(last) && entry.From.Before(to) && entry.To.After(from) {
					body.Entries = append(body.Entries, scheduleEntry{Title: sanitise(entry.Title),
						From: entry.From.UTC().Format(time.RFC3339Nano), To: entry.To.UTC().Format(time.RFC3339Nano)})
					last, added = entry.From, true
				}
			}
		}
	}
	// A picture of now, as the events route is.
	w.Header().Set("Cache-Control", "no-store")
	h.writeJSON(w, http.StatusOK, body)
}
