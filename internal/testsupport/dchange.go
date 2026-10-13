package testsupport

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
)

// This file is the grid retro's d-change invariants (#720 items 1 and 2, #760),
// checked once and shared: internal/channel's unit matrix renders documents
// through an output.Origin on a scripted clock, internal/live's reload lane
// fetches them from a running node, and both hand them to one Checker so the
// two cannot disagree about what a violation is.
//
//   - I1: every segment and init a document advertises answers 200: the HLS
//     media playlists and timeline.mpd by what they list, timeline.mpd by
//     $Time$ and by $Number$, manifest.mpd by $Number$ for every position its
//     depth reaches in each Period.
//   - I2: a position timeline.mpd lists is inside both MPDs'
//     timeShiftBufferDepth, and a listed position leaves a document only by
//     rolling out of the window.
//   - I3: an HLS media sequence never decreases, except at a d increase (#538),
//     which a playlist states by its target duration growing.
//
// The exemptions are decisions, each named where it is applied: a $Number$
// position the timeline or the log marks as a gap (#788); an HLS playlist whose
// target duration changes (a d change is a stream restart for HLS, #533/#538)
// or that a track-set change took out of the ladder; a timeline.mpd Period
// leaving whole because one Representation's run emptied (#316's gate,
// decided 2026-10-02 on #565); a position under one the node let go of, which a
// playlist with no holes cannot keep; and, where the node reports floors, a
// newer Configuration's own floor not being spent while an older run is listed
// (#720 item 3, decided 2026-10-05) and a position under its own floor leaving
// first when the floors may rise (an undersized spill quota).
//
// Every grid here counts from the Unix epoch (TIME-1), which ParseMPD checks.
// It imports nothing from this module, as the rest of this package does not.

// Node is how a Checker reads one view instant of one channel.
type Node struct {
	// Get is a document's body, or nil where it does not answer 200.
	Get func(path string) []byte
	// Status is what a segment or init request answers.
	Status func(path string) int
	// Missing is the log's missing spans; it is read only when a position a
	// manifest.mpd depth reaches answers non-200.
	Missing func() []MissingSpan
	// BelowOwnFloor reports whether the node's own retention floor for a
	// Configuration's track is above a position. Nil where the node reports
	// no floors.
	BelowOwnFloor func(config uint64, track string, position int64) bool
}

// MissingSpan is one api.SegmentsMissing row, as a Checker reads it.
type MissingSpan struct {
	Config   uint64
	Track    string
	From, To int64
}

// Checker holds a channel's documents to I1–I3 across view instants.
type Checker struct {
	// Base is the channel's path, "/channels/<id>/".
	Base string
	// Window is the channel's window.
	Window time.Duration
	// FloorsMayRise exempts a position under the node's own floor leaving a
	// document: over an undersized quota the floor rises above a refused pack
	// before the bytes under it go (internal/store's Decision 14).
	FloorsMayRise bool
	// Fail reports one violation.
	Fail func(invariant string, at time.Time, message string)
	// Listed counts every listing every Check has read, so a caller can tell a
	// clean run from one that read nothing.
	Listed int
	// Tail counts, by Configuration, the positions a closed manifest.mpd Period
	// implies above the last one timeline.mpd lists for it that answered non-200
	// when read: a retired Configuration's tail, which nobody wrote (#721). A
	// caller that means to reach the tail can tell a run that did from one
	// whose handover left none.
	Tail map[uint64]int

	previous  map[Listing]bool
	sequences map[string][2]int64 // sequence, target duration
	durations map[uint64]time.Duration
}

// Listing is one position one document lists without a gap.
type Listing struct {
	Document string
	Config   uint64
	Track    string
	Position int64
}

// Check reads every document of one view instant and holds it to I1–I3. The
// node rendered them between before and after: a depth is measured from after
// when it says which positions a client may ask for (never below the node's
// edge), and from before when it says which listed positions lie outside it.
// It returns what the documents listed, by document.
func (c *Checker) Check(before, after time.Time, node Node) map[Listing]bool {
	if c.sequences == nil {
		c.sequences, c.durations, c.Tail = map[string][2]int64{}, map[uint64]time.Duration{}, map[uint64]int{}
	}
	fail := func(invariant, format string, args ...any) {
		c.Fail(invariant, before, fmt.Sprintf(format, args...))
	}
	statuses := map[string]int{}
	status := func(path string) int {
		if code, asked := statuses[path]; asked {
			return code
		}
		statuses[path] = node.Status(path)
		return statuses[path]
	}
	current := map[Listing]bool{}
	list := func(document, path string) (Listing, bool) {
		config, track, position, ok := c.numbered(path)
		listing := Listing{document, config, track, position}
		if ok {
			current[listing] = true
		}
		return listing, ok
	}

	// HLS: every media playlist the multivariant playlist names.
	previousTargets := map[string]int64{}
	for name, seen := range c.sequences {
		previousTargets[name] = seen[1]
	}
	ladder := MediaPlaylists(node.Get(c.Base + "hls/index.m3u8"))
	targets := map[string]int64{}
	for _, name := range ladder {
		playlist, served := ParseMediaPlaylist(node.Get(c.Base+"hls/"+name), c.resolve)
		if !served {
			continue
		}
		for _, init := range playlist.Maps {
			if code := status(init); code != 200 {
				fail("I1", "%s maps init %s, which answers %d", name, init, code)
			}
		}
		oldest := uint64(0)
		for _, segment := range playlist.Segments {
			if config, _, _, ok := c.numbered(segment); ok && (oldest == 0 || config < oldest) {
				oldest = config
			}
		}
		for _, segment := range playlist.Segments {
			listing, ok := list(name, segment)
			if ok && listing.Config != oldest && node.BelowOwnFloor != nil &&
				node.BelowOwnFloor(listing.Config, listing.Track, listing.Position) {
				continue // a newer Configuration's floor waits for the older run (#720 item 3)
			}
			if code := status(segment); code != 200 {
				fail("I1", "%s lists %s, which answers %d", name, segment, code)
			}
		}
		targets[name] = playlist.TargetDuration
		if seen, ok := c.sequences[name]; ok && playlist.Sequence < seen[0] && playlist.TargetDuration <= seen[1] {
			fail("I3", "%s's media sequence went from %d to %d with no d increase", name, seen[0], playlist.Sequence)
		}
		c.sequences[name] = [2]int64{playlist.Sequence, playlist.TargetDuration}
	}

	timeline, timelineErr := ParseMPD(node.Get(c.Base+"dash/timeline.mpd"), c.resolve)
	number, numberErr := ParseMPD(node.Get(c.Base+"dash/manifest.mpd"), c.resolve)
	for _, err := range []error{timelineErr, numberErr} {
		if err != nil {
			fail("I1", "%v", err)
		}
	}
	depths := map[string]time.Duration{}
	if timeline != nil {
		depths["timeline.mpd"] = timeline.Depth
	}
	if number != nil {
		depths["manifest.mpd"] = number.Depth
		for _, period := range number.Periods {
			for _, rep := range period.Representations {
				if config, _ := c.owner(rep.Media); rep.Duration > 0 {
					c.durations[config] = time.Duration(rep.Duration) * time.Second / time.Duration(rep.Timescale)
				}
			}
		}
	}

	// timeline.mpd: every S by $Time$ and by $Number$, inside both depths.
	listedBy := map[string][]int64{}
	if timeline != nil {
		for _, period := range timeline.Periods {
			for _, rep := range period.Representations {
				if code := status(rep.Init); code != 200 {
					fail("I1", "timeline.mpd names init %s, which answers %d", rep.Init, code)
				}
				config, track := c.owner(rep.Media)
				for _, entry := range rep.Times {
					position := entry.T / entry.D
					byNumber := c.NumberPath(config, track, position)
					byTime := strings.Replace(rep.Media, "$Time$", strconv.FormatInt(entry.T, 10), 1)
					list("timeline.mpd", byNumber)
					key := fmt.Sprintf("%d/%s", config, track)
					listedBy[key] = append(listedBy[key], position)
					for _, path := range []string{byTime, byNumber} {
						if code := status(path); code != 200 {
							fail("I1", "timeline.mpd lists %s, which answers %d", path, code)
						}
					}
					end := TicksInstant(entry.T+entry.D, rep.Timescale)
					for document, depth := range depths {
						if end.Before(before.Add(-depth)) {
							fail("I2", "timeline.mpd lists %s, ending %s, outside %s's depth of %s",
								byNumber, end.UTC().Format("15:04:05.000"), document, depth)
						}
					}
				}
			}
		}
	}

	// manifest.mpd: every $Number$ position its depth reaches in each Period, up
	// to the next Period's start for a closed one and to what the timeline lists
	// for the live one, except the gaps (#788).
	var missing []MissingSpan
	if number != nil {
		edge := after.Add(-number.Depth)
		for i, period := range number.Periods {
			for _, rep := range period.Representations {
				if code := status(rep.Init); code != 200 {
					fail("I1", "manifest.mpd names init %s, which answers %d", rep.Init, code)
				}
				config, track := c.owner(rep.Media)
				listed := listedBy[fmt.Sprintf("%d/%s", config, track)]
				closed := i+1 < len(number.Periods)
				if rep.Duration <= 0 || len(listed) == 0 && !closed {
					continue
				}
				d := c.durations[config]
				low := max(rep.StartNumber, int64(edge.Sub(epoch)/d))
				first, last := int64(1), int64(0) // nothing listed to skip
				if len(listed) > 0 {
					first, last = slices.Min(listed), slices.Max(listed)
				}
				high := last
				if closed {
					// A closed Period implies every position up to its successor's
					// start, whatever the timeline still lists of it: the tail a
					// retired Configuration never wrote is #721's case on this
					// document.
					high = int64(number.Periods[i+1].Start/d) - 1
				}
				high = min(high, int64(before.Sub(epoch)/d)-1)
				for position := low; position <= high; position++ {
					if first <= position && position <= last {
						continue // listed and read above, or a gap (#788)
					}
					if i > 0 && node.BelowOwnFloor != nil && node.BelowOwnFloor(config, track, position) {
						continue // a newer Configuration's floor waits for the older run (#720 item 3)
					}
					path := strings.Replace(rep.Media, "$Number$", strconv.FormatInt(position, 10), 1)
					if code := status(path); code != 200 {
						if closed && position > last {
							c.Tail[config]++
						}
						if missing == nil && node.Missing != nil {
							missing = node.Missing()
						}
						if !RecordedMissing(missing, config, track, position) {
							fail("I1", "manifest.mpd's depth reaches %s in Period %s, which answers %d",
								path, period.ID, code)
						}
					}
				}
			}
		}
	}

	// I2's other half: what left a document since the last view rolled out.
	bottom := after.Add(-c.Window)
	for gone := range c.previous {
		if current[gone] {
			continue
		}
		d, known := c.durations[gone.Config]
		if !known || !epoch.Add(time.Duration(gone.Position+1)*d).After(bottom) {
			continue
		}
		if strings.HasSuffix(gone.Document, ".m3u8") &&
			(!slices.Contains(ladder, gone.Document) || previousTargets[gone.Document] != targets[gone.Document]) {
			continue // a d change restarts HLS; a track-set change drops a playlist
		}
		if gone.Document == "timeline.mpd" && PeriodGated(c.previous, current, gone, d, bottom) {
			continue
		}
		if c.FloorsMayRise && node.BelowOwnFloor != nil && node.BelowOwnFloor(gone.Config, gone.Track, gone.Position) {
			continue
		}
		path := c.NumberPath(gone.Config, gone.Track, gone.Position)
		if status(path) != 200 || c.letGoAbove(gone, current, status, int64(after.Sub(epoch)/d)) {
			continue
		}
		fail("I2", "%s stopped listing %s inside the window, and it still answers 200", gone.Document, path)
	}
	c.previous = current
	c.Listed += len(current)
	return current
}

// letGoAbove reports whether a position that left a document did so because
// the node let a position above it go, which a document with no holes cannot
// list past: some position between it and the next one the document still
// lists for the same track answers non-200. It asks only up to top, the
// position at the view instant, so it reads no more than one window.
func (c *Checker) letGoAbove(gone Listing, current map[Listing]bool, status func(string) int, top int64) bool {
	ceiling := int64(-1)
	for l := range current {
		if l.Document == gone.Document && l.Config == gone.Config && l.Track == gone.Track &&
			l.Position > gone.Position && (ceiling < 0 || l.Position < ceiling) {
			ceiling = l.Position
		}
	}
	if ceiling < 0 {
		for l := range c.previous {
			if l.Document == gone.Document && l.Config == gone.Config && l.Track == gone.Track &&
				l.Position+1 > ceiling {
				ceiling = l.Position + 1
			}
		}
	}
	for position := gone.Position + 1; position < ceiling && position <= top; position++ {
		if status(c.NumberPath(gone.Config, gone.Track, position)) != 200 {
			return true
		}
	}
	return false
}

// PeriodGated reports whether a timeline.mpd position left because its whole
// Period did, by #316's gate: a Period is listed only while every one of its
// Representations lists a segment (decided 2026-10-02, #565), so a track whose
// last listed position rolled out takes its siblings' positions with it.
func PeriodGated(previous, current map[Listing]bool, gone Listing, d time.Duration, bottom time.Time) bool {
	for l := range current {
		if l.Document == gone.Document && l.Config == gone.Config {
			return false
		}
	}
	newest := map[string]int64{}
	for l := range previous {
		if l.Document == gone.Document && l.Config == gone.Config {
			newest[l.Track] = max(newest[l.Track], l.Position)
		}
	}
	for _, position := range newest {
		if !epoch.Add(time.Duration(position+1) * d).After(bottom) {
			return true
		}
	}
	return false
}

// RecordedMissing reports whether a log records a position missing: inside a
// span, or at or above the From of a span with one row, which is still open.
func RecordedMissing(spans []MissingSpan, config uint64, track string, position int64) bool {
	rows := map[int64]int{}
	for _, span := range spans {
		if span.Config != config || span.Track != track {
			continue
		}
		rows[span.From]++
		if span.From <= position && position < span.To {
			return true
		}
	}
	for from, n := range rows {
		if n == 1 && from <= position {
			return true
		}
	}
	return false
}

// NumberPath is a position's $Number$ path.
func (c *Checker) NumberPath(config uint64, track string, position int64) string {
	return fmt.Sprintf("%s%d/%s/%d.m4s", c.Base, config, track, position)
}

func (c *Checker) resolve(uri string) string { return c.Base + strings.TrimPrefix(uri, "../") }

var numberedSegment = regexp.MustCompile(`^([0-9]+)/([^/]+)/([0-9]+)\.m4s$`)

// numbered reads the Configuration, track and position off a $Number$ path.
func (c *Checker) numbered(path string) (uint64, string, int64, bool) {
	match := numberedSegment.FindStringSubmatch(strings.TrimPrefix(path, c.Base))
	if match == nil || !strings.HasPrefix(path, c.Base) {
		return 0, "", 0, false
	}
	config, _ := strconv.ParseUint(match[1], 10, 64)
	position, _ := strconv.ParseInt(match[3], 10, 64)
	return config, match[2], position, true
}

// owner reads the Configuration and track off a template's media path.
func (c *Checker) owner(media string) (uint64, string) {
	parts := strings.Split(strings.TrimPrefix(media, c.Base), "/")
	config, _ := strconv.ParseUint(parts[0], 10, 64)
	return config, parts[1]
}

var epoch = time.Unix(0, 0).UTC()

// TicksInstant is a template time as an instant, every grid here counting from
// the epoch: seconds first, because ticks since 1970 in nanoseconds overflow.
func TicksInstant(ticks, timescale int64) time.Time {
	return time.Unix(ticks/timescale, (ticks%timescale)*int64(time.Second)/timescale).UTC()
}

// --- documents ----------------------------------------------------------------

// MediaPlaylists is every media playlist a multivariant playlist names.
func MediaPlaylists(index []byte) []string {
	var names []string
	for _, line := range strings.Split(string(index), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, ".m3u8") && !strings.HasPrefix(line, "#") {
			names = append(names, line)
		}
		for _, match := range playlistURI.FindAllStringSubmatch(line, -1) {
			names = append(names, match[1])
		}
	}
	sort.Strings(names)
	return slices.Compact(names)
}

var (
	playlistURI = regexp.MustCompile(`URI="([^"]+\.m3u8)"`)
	mapURI      = regexp.MustCompile(`URI="([^"]+)"`)
)

// MediaPlaylist is what a media playlist states that the invariants read.
type MediaPlaylist struct {
	Sequence, TargetDuration int64
	Maps                     []string
	// Segments are the positions listed without a gap, as resolved paths.
	Segments []string
}

// ParseMediaPlaylist reads a media playlist, resolving its URIs; served is
// false for a nil body.
func ParseMediaPlaylist(body []byte, resolve func(string) string) (MediaPlaylist, bool) {
	var playlist MediaPlaylist
	if body == nil {
		return playlist, false
	}
	gap := false
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			playlist.Sequence, _ = strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			playlist.TargetDuration, _ = strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 10, 64)
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			if match := mapURI.FindStringSubmatch(line); match != nil {
				playlist.Maps = append(playlist.Maps, resolve(match[1]))
			}
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasSuffix(line, ".m4s"):
			if !gap {
				playlist.Segments = append(playlist.Segments, resolve(line))
			}
			gap = false
		}
	}
	return playlist, true
}

// MPD is what either MPD states that the invariants read.
type MPD struct {
	Depth   time.Duration
	Periods []Period
}

// Period is one Period: its id, its start after availabilityStartTime, and its
// Representations.
type Period struct {
	ID              string
	Start           time.Duration
	Representations []Representation
}

// Representation is one Representation's template, its paths resolved.
type Representation struct {
	Media, Init                      string
	Timescale, Duration, StartNumber int64
	Times                            []TimelineEntry
}

// TimelineEntry is one position an S run lists: its time and duration in the
// template's timescale.
type TimelineEntry struct{ T, D int64 }

// ParseMPD reads an MPD through dash-mpd, resolving its templates' paths. It
// is nil, with no error, for a nil body; an MPD whose availabilityStartTime is
// not the epoch is an error, since every position here counts from it.
func ParseMPD(body []byte, resolve func(string) string) (*MPD, error) {
	if body == nil {
		return nil, nil
	}
	parsed, err := mpd.ReadFromString(string(body))
	if err != nil {
		return nil, fmt.Errorf("parsing an MPD: %w", err)
	}
	if parsed.AvailabilityStartTime != "1970-01-01T00:00:00Z" {
		return nil, fmt.Errorf("the MPD's availabilityStartTime is %q; the invariants count from the epoch",
			parsed.AvailabilityStartTime)
	}
	document := &MPD{}
	if parsed.TimeShiftBufferDepth != nil {
		document.Depth = time.Duration(*parsed.TimeShiftBufferDepth)
	}
	for _, p := range parsed.Periods {
		period := Period{ID: p.Id}
		if p.Start != nil {
			period.Start = time.Duration(*p.Start)
		}
		for _, set := range p.AdaptationSets {
			for _, r := range set.Representations {
				template := r.SegmentTemplate
				if template == nil {
					continue
				}
				rep := Representation{Media: resolve(template.Media), Init: resolve(template.Initialization), Timescale: 1}
				if template.Timescale != nil {
					rep.Timescale = int64(*template.Timescale)
				}
				if template.Duration != nil {
					rep.Duration = int64(*template.Duration)
				}
				if template.StartNumber != nil {
					rep.StartNumber = int64(*template.StartNumber)
				}
				if template.SegmentTimeline != nil {
					next := int64(0)
					for _, s := range template.SegmentTimeline.S {
						if s.R < 0 {
							return nil, fmt.Errorf("Period %s lists an open-ended S run, which this packager never writes", p.Id)
						}
						at := next
						if s.T != nil {
							at = int64(*s.T)
						}
						for i := 0; i <= s.R; i++ {
							rep.Times = append(rep.Times, TimelineEntry{T: at + int64(i)*int64(s.D), D: int64(s.D)})
						}
						next = at + int64(s.R+1)*int64(s.D)
					}
				}
				period.Representations = append(period.Representations, rep)
			}
		}
		document.Periods = append(document.Periods, period)
	}
	return document, nil
}
