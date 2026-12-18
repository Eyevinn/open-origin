package schedule

import (
	"encoding/xml"
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// tv is the part of an XMLTV document (xmltv.dtd) a schedule reads.
type tv struct {
	Programmes []struct {
		Channel    string   `xml:"channel,attr"`
		Start      string   `xml:"start,attr"`
		Stop       string   `xml:"stop,attr"`
		Titles     []string `xml:"title"`
		SubTitles  []string `xml:"sub-title"`
		Descs      []string `xml:"desc"`
		Categories []string `xml:"category"`
		Icons      []struct {
			Src string `xml:"src,attr"`
		} `xml:"icon"`
	} `xml:"programme"`
}

// xmltvTimes are the forms of an XMLTV time this reads: to the second, with
// the UTC offset the DTD appends, or without one, which the DTD reads as UTC.
// The DTD's truncated forms (no seconds, a date alone) are not read.
var xmltvTimes = []string{"20060102150405 -0700", "20060102150405"}

// parseXMLTV reads the Programmes of XMLTV channel xmltvChannel out of data, as
// channel's, ordered by From. Any start or stop of those Programmes it cannot
// read fails the whole document, so a half-understood file never replaces a
// good one; other channels' programmes are skipped unread.
//
// Three cases the DTD leaves open are decided here (#1292; accepted, user,
// 2026-10-27, #1422, and stated in docs/user-guide.md): a
// programme with no stop ends where the next one starts, and the last one with
// none is dropped, since its end is unknown; of two with the same start, the
// first in the file is kept, since both would carry one ProgrammeID; and of
// several titles (one per lang), the first is the Programme's. Its sub-title,
// desc, category and icon are taken by the same rule, the first of each
// (2026-11-04).
func parseXMLTV(data []byte, xmltvChannel string, channel api.ChannelID) ([]api.ProgrammeEntry, error) {
	var doc tv
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("schedule: reading XMLTV: %w", err)
	}
	var entries []api.ProgrammeEntry
	for _, p := range doc.Programmes {
		if p.Channel != xmltvChannel {
			continue
		}
		from, err := parseXMLTVTime(p.Start)
		if err != nil {
			return nil, err
		}
		var to time.Time
		if p.Stop != "" {
			if to, err = parseXMLTVTime(p.Stop); err != nil {
				return nil, err
			}
			if !to.After(from) {
				return nil, fmt.Errorf("schedule: XMLTV programme at %s stops at %s, not after it", p.Start, p.Stop)
			}
		}
		entry := api.ProgrammeEntry{
			ProgrammeID: ProgrammeID(channel, from), From: from, To: to,
			Title: first(p.Titles), SubTitle: first(p.SubTitles), Description: first(p.Descs),
			Category: first(p.Categories),
		}
		if len(p.Icons) > 0 {
			entry.Icon = p.Icons[0].Src
		}
		entries = append(entries, entry)
	}

	slices.SortStableFunc(entries, func(a, b api.ProgrammeEntry) int { return a.From.Compare(b.From) })
	entries = slices.CompactFunc(entries, func(a, b api.ProgrammeEntry) bool { return a.From.Equal(b.From) })
	for i := range entries {
		if entries[i].To.IsZero() && i+1 < len(entries) {
			entries[i].To = entries[i+1].From
		}
	}
	return slices.DeleteFunc(entries, func(e api.ProgrammeEntry) bool { return e.To.IsZero() }), nil
}

// first is the first of an element's values, one per lang, or "" for none.
func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// parseXMLTVTime reads one XMLTV time as a UTC instant.
func parseXMLTVTime(value string) (time.Time, error) {
	for _, layout := range xmltvTimes {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("schedule: XMLTV time %q is not YYYYMMDDhhmmss with an optional ±hhmm", value)
}
