package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// OUT-12: the origin serves a channel's programmes over its own window, in
// process (ARC-4). GET /channels/{channel}/programmes lists the programme.entry
// rows whose span ends after the window's floor, then the schedule's next; and
// /channels/{channel}/programmes/{from}/… is the channel's route tree again, its
// documents rendered over one programme's [From, To), rebased to zero. The floor
// is now − window, the depth the node advertises (PKG-5), and not the store's
// retained floor, so two nodes agree on the answer (HA-4). The timing lock is
// taken at the view instant, as for live: a renderer lists a retired
// Configuration for one window, which covers every playable programme.

// errNoSuchProgramme reports a {from} that names no programme with a document:
// unknown, not yet started, or started before the window's floor.
var errNoSuchProgramme = errors.New("output: no such programme in this channel's window")

// programmeView is one row of the programme list. from and to are spelled as
// the {from} of a programme's documents (internal/schedule's ProgrammeID). The
// sub-title, description, category and icon are the row's, left out where it
// has none.
type programmeView struct {
	ID          api.ProgrammeID `json:"id"`
	Title       string          `json:"title"`
	SubTitle    string          `json:"subTitle,omitempty"`
	Description string          `json:"description,omitempty"`
	Category    string          `json:"category,omitempty"`
	Icon        string          `json:"icon,omitempty"`
	From        string          `json:"from"`
	To          string          `json:"to"`
	State       string          `json:"state"`
	Playable    bool            `json:"playable"`
}

// programmes is channel's programme.entry rows started by now, ordered by From,
// and the window's floor, which the list and the documents judge them against.
// A programme with several rows is its last appended row alone (decision,
// user, 2026-11-02, #1563), judged against now as any other; rows after now
// are a pinned ?nowMS's future and are left out, so the answer is a function
// of the timeline and the view instant.
func (o *Origin) programmes(channel api.ChannelID, now time.Time) ([]api.ProgrammeEntry, time.Time, error) {
	window := o.windowFor(channel)
	if window <= 0 {
		return nil, time.Time{}, fmt.Errorf("output: %s: %w", channel, errNotDeclared)
	}
	floor := now.Add(-window)
	events, err := o.timeline.QueryChannel(channel, time.Time{}, time.Time{})
	if err != nil {
		return nil, floor, fmt.Errorf("output: reading %s's timeline: %w", channel, err)
	}
	return startedBy(events, now), floor, nil
}

// startedBy is programmes' rows out of a log already read.
func startedBy(events []api.TimelineEvent, now time.Time) []api.ProgrammeEntry {
	last := map[api.ProgrammeID]int{}
	for i, event := range events {
		if entry, ok := event.(api.ProgrammeEntry); ok {
			last[entry.ProgrammeID] = i
		}
	}
	var held []api.ProgrammeEntry
	for i, event := range events {
		if entry, ok := event.(api.ProgrammeEntry); ok && last[entry.ProgrammeID] == i && !entry.From.After(now) {
			held = append(held, entry)
		}
	}
	return held
}

// programmeWindow is the window a document under /programmes/{from} renders
// over, or the zero Window for a live document (from empty). Only a playable
// programme has one: its From at or past the window's floor (OUT-12).
func (o *Origin) programmeWindow(channel api.ChannelID, from string, nowMS int64) (api.Window, error) {
	if from == "" {
		return api.Window{}, nil
	}
	start, err := programmeStart(from)
	if err != nil {
		return api.Window{}, err
	}
	held, floor, err := o.programmes(channel, time.UnixMilli(nowMS).UTC())
	if err != nil {
		return api.Window{}, err
	}
	return programmeSpan(held, start, floor, true)
}

// programmeStart is the instant a /programmes/{from} path names.
func programmeStart(from string) (time.Time, error) {
	start, err := time.Parse(time.RFC3339, from)
	if err != nil || start.UTC().Format(time.RFC3339) != from {
		// One spelling per programme, so a CDN caches one document for it.
		return time.Time{}, errNoSuchProgramme
	}
	return start, nil
}

// programmeSpan is the window of held's row starting at start, judged against
// the window's floor only when playable is set. A segment or sheet request
// naming a programme passes false: its path alone decides where its media is
// cut, so one URL answers the same bytes whatever the clock, once the row
// exists and has started (#1626).
func programmeSpan(held []api.ProgrammeEntry, start, floor time.Time, playable bool) (api.Window, error) {
	for _, entry := range held {
		if entry.From.Equal(start) && (!playable || entry.To.After(floor) && !entry.From.Before(floor)) {
			return api.Window{From: entry.From, To: entry.To, RebaseToZero: true}, nil
		}
	}
	return api.Window{}, errNoSuchProgramme
}

// programmeInits is the ladder a programme's documents name (decision, user,
// 2026-11-02, #1503): the tracks every Configuration overlapping in.Window's
// [From, To) carries, narrowed to track when one is asked for. Each is
// described by the newest of those Configurations, whose init the programme's
// last positions were packaged under: while the programme airs it is the one
// in force, so an airing programme describes its renditions as live does. The
// overlap is timing.Listed over the programme's window, less every
// Configuration taking over at or after To, the cut internal/hls makes.
//
// The measured peak and average are the describing Configuration's only while
// it is the one in force: the node keeps no measurement of a retired one, so a
// programme described by one states no measurement (decision, lead,
// 2026-11-02, #1503).
func programmeInits(in *api.ManifestInput, lock api.TimingLock, track api.TrackID) error {
	var spans []timing.ListedSpan
	for _, span := range timing.Listed(*in, lock, time.UnixMilli(in.NowMS).UTC()) {
		if span.Takeover && span.Start >= timing.PositionPast(span.Grid, in.Window.To) {
			break
		}
		spans = append(spans, span)
	}
	inits := map[api.TrackID]api.InitRef{}
	if len(spans) == 0 {
		return fmt.Errorf("no Configuration overlaps the programme: %w", errNoSuchTrack)
	}
	newest := spans[len(spans)-1]
	for id, ref := range newest.Inits {
		carried := track == "" || id == track
		for _, span := range spans {
			_, held := span.Inits[id]
			carried = carried && held
		}
		if carried {
			inits[id] = ref
		}
	}
	if len(inits) == 0 {
		return fmt.Errorf("no track %q is carried throughout the programme: %w", track, errNoSuchTrack)
	}
	in.Inits = inits
	if newest.ConfigID != lock.ConfigID {
		in.MeasuredPeak, in.MeasuredAverage = nil, nil
	}
	return nil
}

// serveProgrammes answers the programme list: recorded and airing rows, then
// the schedule's next, which is never playable.
func (o *Origin) serveProgrammes(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(chi.URLParam(r, "channel"))
	nowMS, err := monitor.ViewTime(r, o.clk)
	if err != nil {
		writeText(w, http.StatusBadRequest, err.Error()+"\n")
		return
	}
	now := time.UnixMilli(nowMS).UTC()
	held, floor, err := o.programmes(channel, now)
	if err != nil {
		o.programmeRefused(w, channel, err)
		return
	}

	list := make([]programmeView, 0, len(held)+1)
	for _, entry := range held {
		if !entry.To.After(floor) {
			continue
		}
		state := "recorded"
		if entry.To.After(now) {
			state = "airing"
		}
		list = append(list, viewOf(entry, state, !entry.From.Before(floor)))
	}
	if o.next != nil {
		if next := o.next(channel, now); next != nil {
			list = append(list, viewOf(*next, "next", false))
		}
	}

	body, err := json.Marshal(list)
	if err != nil {
		o.programmeRefused(w, channel, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func viewOf(entry api.ProgrammeEntry, state string, playable bool) programmeView {
	return programmeView{
		ID:          entry.ProgrammeID,
		Title:       entry.Title,
		SubTitle:    entry.SubTitle,
		Description: entry.Description,
		Category:    entry.Category,
		Icon:        entry.Icon,
		From:        entry.From.UTC().Format(time.RFC3339),
		To:          entry.To.UTC().Format(time.RFC3339),
		State:       state,
		Playable:    playable,
	}
}

// programmeEnd is where a programme's media stops on one track (decision, user,
// 2026-11-02, #1532): no track's media runs past the programme's stated end,
// the instant static's @mediaPresentationDuration counts to. end is the first
// position of the path's own grid starting at or past To (timing.PositionPast), so
// the position holding an off-grid To is the programme's last (#1577). ticks
// is To in the track's timescale, where the last position is trimmed: audio,
// whose last frame runs over by its phase (TIME-4), and video when To is off
// the grid. It is 0 for video on the grid, whose last position presents up to
// To (TIME-3), and for a thumbnail track, whose sheets are cut by position
// (serveSheet); an I-frame track is cut as video, its one sample shortened
// (endAt). It holds whatever the window's floor (programmeSpan). ok is false
// on a live path, and on a programme path naming no row or one not started, or
// whose log does not project at the view instant, whose segments keep the live
// answer: its documents are refused already. holdUntil is endRefusedFrom's.
//
// The row and the path's grid come from one read of the log (#1627): events
// when the caller has read it already (gridOf's), or this function's own read
// when it is nil, so a programme path's request reads the log once.
//
// It holds media alone. dash.js 5.2.1 can end a stream one segment early
// (#1532's 1532-debug.md): the last append reopens the MediaSource, and media
// past the stated duration then has it seek back half a second and pause.
func (o *Origin) programmeEnd(
	r *http.Request, ref api.TrackRef, events []api.TimelineEvent,
) (end int64, ticks uint64, holdUntil time.Time, ok bool) {
	from := chi.URLParam(r, "from")
	if from == "" {
		return 0, 0, time.Time{}, false
	}
	nowMS, err := monitor.ViewTime(r, o.clk)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	start, err := programmeStart(from)
	if err != nil || o.windowFor(ref.Channel) <= 0 {
		return 0, 0, time.Time{}, false
	}
	if events == nil {
		if events, err = o.timeline.QueryChannel(ref.Channel, time.Time{}, time.Time{}); err != nil {
			return 0, 0, time.Time{}, false
		}
	}
	now := time.UnixMilli(nowMS).UTC()
	window, err := programmeSpan(startedBy(events, now), start, time.Time{}, false)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	// The projection every document is rendered from (projectedInput's): a log
	// that does not project at this instant keeps the live answer.
	lock, err := api.TimingLockAt(events, now)
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	grid, init, opened := configurationOf(events, ref)
	if !opened {
		return 0, 0, time.Time{}, false
	}
	end = timing.PositionPast(grid, window.To)
	holdUntil = endRefusedFrom(r, lock.Grid, window.To, now)
	timescale := grid.Timescale
	switch _, derived := iframe.ParentOf(ref.Track); {
	case derived == iframe.KindThumbnail:
		return end, 0, holdUntil, true
	case paramsets.KindOf(init.ParamSets) == paramsets.KindAudio:
		timescale = timing.AudioTimescale
	case timing.InstantOfSegment(grid, end).Equal(window.To):
		return end, 0, holdUntil, true
	}
	return end, uint64(timing.TicksIn(window.To.Sub(grid.AvailabilityStart), timescale)), holdUntil, true
}

// endAt is an fMP4 segment cut at end, in its track's ticks: everything from
// the first sample, in decode order, presented past end goes. The fragment
// holding it is trimmed, or goes if it is left with no sample, and every
// fragment after it goes; a segment with no sample past end comes back as it
// was. On audio the samples that go are exactly the ones presented past end.
// On video with B-frames they also take the B-frames decoded after that
// sample, an anchor, that present before end: at most the B-frames between two
// anchors, so video can end that many frames short of end (#1577). What is
// left decodes, since no kept frame references a later-decoded one, and
// nothing past end is served, whether or not a fragment boundary falls inside
// a reorder group. That rests on one fact of the stored segment: its fragments
// are in decode order, each carrying on from the last (the packager's).
//
// With shorten, a sample that starts presenting before end and runs past it is
// kept with its duration cut at end instead of going: an I-frame track's one
// sample stands for its whole position, and dropping it would leave the
// position empty where its playlist lists To less its start (decision, user,
// 2026-11-03, #1577).
func endAt(segment []byte, end uint64, shorten bool) ([]byte, error) {
	file, err := mp4.DecodeFile(bytes.NewReader(segment))
	if err != nil {
		return nil, fmt.Errorf("output: decoding the segment: %w", err)
	}
	var fragments []*mp4.Fragment
	for _, media := range file.Segments {
		fragments = append(fragments, media.Fragments...)
	}
	for i := range fragments {
		moof, mdat := fragments[i].Moof, fragments[i].Mdat
		at := int(moof.StartPos)
		if mdat == nil || len(moof.Trafs) != 1 || len(moof.Traf.Truns) != 1 {
			return nil, fmt.Errorf("output: the fragment at byte %d is not one run and its mdat", at)
		}
		trun, payload := moof.Traf.Trun, mdat.Data
		if trun.AddSampleDefaultValues(moof.Traf.Tfhd, nil); trun.SizeOfData() != uint64(len(payload)) ||
			uint64(trun.DataOffset) != mdat.PayloadAbsoluteOffset()-moof.StartPos {
			return nil, fmt.Errorf("output: the run at byte %d is not its mdat's whole payload", at)
		}
		decoded, kept, size, shortened := moof.Traf.Tfdt.BaseMediaDecodeTime(), 0, 0, false
		for j, sample := range trun.Samples {
			at := int64(decoded) + int64(sample.CompositionTimeOffset)
			if at+int64(sample.Dur) > int64(end) {
				if shorten && at < int64(end) {
					trun.Samples[j].Dur = uint32(int64(end) - at)
					trun.Flags |= mp4.TrunSampleDurationPresentFlag
					kept, size, shortened = kept+1, size+int(sample.Size), true
				}
				break
			}
			decoded += uint64(sample.Dur)
			kept++
			size += int(sample.Size)
		}
		switch {
		case kept == len(trun.Samples) && !shortened:
			continue
		case kept == 0:
			return segment[:at], nil
		}
		trun.Samples = trun.Samples[:kept]
		fragment := mp4.NewFragment()
		fragment.AddChild(moof)
		mdat.SetData(payload[:size])
		fragment.AddChild(mdat)
		var out bytes.Buffer
		out.Write(segment[:at])
		if err := fragment.Encode(&out); err != nil {
			return nil, fmt.Errorf("output: encoding the trimmed fragment: %w", err)
		}
		return out.Bytes(), nil
	}
	return segment, nil
}

// programmeRefused answers a programme request that has nothing to serve: 404
// for a channel the configuration does not declare or a programme with no
// document, 500 for a timeline that could not be read.
func (o *Origin) programmeRefused(w http.ResponseWriter, channel api.ChannelID, err error) {
	switch {
	case errors.Is(err, errNotDeclared):
		writeText(w, http.StatusNotFound, "no configuration is open for this channel at that instant\n")
	case errors.Is(err, errNoSuchProgramme):
		writeText(w, http.StatusNotFound, "no such programme in this channel's window\n")
	default:
		o.manifestFailed(channel, "", "", err, "a channel's programmes could not be read")
		writeText(w, http.StatusInternalServerError, "the channel's programmes could not be read\n")
	}
}
