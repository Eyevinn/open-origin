// -source hls: the poster's third mode, a bridge from an HLS CMAF origin to the
// CMAF-Ingest door.
//
//	cmafposter -source hls -master https://origin/master.m3u8 \
//	    -track v720=1280x720p50-4000 -track a0=audio-sv \
//	    -max-bandwidth 4500000 -url http://127.0.0.1:18082/live/ch1
//
// It reads the master, selects every video rendition at or under
// -max-bandwidth (every one when the flag is unset) and every audio rendition
// in their AUDIO groups, and POSTs each selected rendition that a -track names
// under that name: its CMAF header, then every new segment, one object per POST
// (-shape per-fragment, DASH-IF Ingest §6.2 item 3; -shape is not read here).
//
// The one change it makes to the bytes is the timeline. Each segment's tfdt,
// and its sidx's earliest_presentation_time, move by the segment's own offset
// PDT − tfdt/timescale, so a cmaf-ingest-tfdt channel numbers it by the
// origin's EXT-X-PROGRAM-DATE-TIME and not by an encoder clock that may count
// from anywhere (the door refuses that one as tfdt-not-wallclock). An offset
// that is not a whole number of ticks is skipped and logged, where "whole" is
// within the PDT text's own resolution of a whole tick (#1244's decision): a
// decimal PDT cannot carry a 48 kHz audio boundary exactly. Off-grid placement
// is the door's own off-grid refusal, not the bridge's.
//
// Each media playlist is joined at its newest listed segment, the one that has
// just ended. Not three target durations from the end (§6.3.3): that cushion is
// a player's buffer, and a packager has its own deadline, 2 d past a position's
// end. Joined there, the first audio arrived 4.5 to 6.8 s behind the wall clock
// against a 4 s bound, on every start (user decision, 2026-10-21, #1244; the
// poster's -wallclock joins the same way since #328). After a load that found
// new segments it is reloaded when the next segment should have ended: the
// newest listed segment's PDT plus twice its EXTINF, the next one's not being
// listed yet. That is now at the earliest and a target duration at the latest,
// for a PDT ahead of the bridge's clock. After a load that found none it is
// reloaded half a target duration later. RFC 8216 §6.3.4 says a whole target
// duration after a changed playlist, which over SVT's 3.2 s segments under a
// 4 s target slipped 0.8 s a segment past the packager's deadline (user
// decision, 2026-10-21, #1265; a deviation for the join's reason). A request
// is bounded by the playlist's target duration once one is known. It does not
// retry a segment beyond following the playlist: a segment that fails to
// arrive or to shift is logged and its position is the node's to fill.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
)

var (
	source       = flag.String("source", "", "hls pulls an HLS CMAF origin and posts it, instead of the fixture")
	masterURL    = flag.String("master", "", "with -source hls, the master playlist's URL")
	maxBandwidth = flag.Uint64("max-bandwidth", 0,
		"with -source hls, the highest video BANDWIDTH pulled; 0 is every rendition")
	bindings = func() *trackBindings {
		b := &trackBindings{}
		flag.Var(b, "track", "with -source hls, name=substring: post the rendition whose URI holds "+
			"substring under the door's track name; repeatable")
		return b
	}()
)

// binding is one -track: a declared track name and the rendition URI substring
// that picks its rendition.
type binding struct{ name, match string }

type trackBindings []binding

func (b *trackBindings) String() string {
	var out []string
	for _, one := range *b {
		out = append(out, one.name+"="+one.match)
	}
	return strings.Join(out, ",")
}

func (b *trackBindings) Set(value string) error {
	name, match, ok := strings.Cut(value, "=")
	if !ok || name == "" || match == "" {
		return fmt.Errorf("%q is not name=substring", value)
	}
	*b = append(*b, binding{name, match})
	return nil
}

// ladderEntry is one rendition the master lists.
type ladderEntry struct {
	uri       string // as the master lists it
	audio     bool
	bandwidth uint32 // video only
	group     string // a video's AUDIO group, or an audio rendition's own GROUP-ID
}

// selection is one declared track bound to its rendition's media playlist.
type selection struct {
	name     string
	playlist string // absolute
}

// selectTracks applies the cap to the ladder and binds every -track to a
// selected rendition. A pair whose rendition is over the cap, outside the
// selected AUDIO groups or not in the ladder is skipped and logged; a substring
// that matches two renditions is refused.
func selectTracks(master *m3u8.MasterPlaylist, base *url.URL, limit uint64, declared []binding) ([]selection, error) {
	if len(declared) == 0 {
		return nil, errors.New("-source hls needs at least one -track name=substring: " +
			"the door's track names are declared, never derived from the stream")
	}
	var ladder []ladderEntry
	seen := map[string]bool{}
	groups := map[string]bool{}
	for _, variant := range master.Variants {
		if variant == nil || variant.Iframe {
			continue
		}
		if !seen[variant.URI] {
			seen[variant.URI] = true
			ladder = append(ladder, ladderEntry{uri: variant.URI, bandwidth: variant.Bandwidth, group: variant.Audio})
		}
		if limit == 0 || uint64(variant.Bandwidth) <= limit {
			groups[variant.Audio] = true
		}
		for _, alternative := range variant.Alternatives {
			if alternative == nil || alternative.Type != "AUDIO" || alternative.URI == "" || seen[alternative.URI] {
				continue
			}
			seen[alternative.URI] = true
			ladder = append(ladder, ladderEntry{uri: alternative.URI, audio: true, group: alternative.GroupId})
		}
	}

	var out []selection
	for _, pair := range declared {
		var matches []ladderEntry
		for _, entry := range ladder {
			if strings.Contains(entry.uri, pair.match) {
				matches = append(matches, entry)
			}
		}
		switch {
		case len(matches) > 1:
			return nil, fmt.Errorf("-track %s=%s is ambiguous: it matches %s and %s",
				pair.name, pair.match, matches[0].uri, matches[1].uri)
		case len(matches) == 0:
			log.Printf("cmafposter: -track %s=%s matches no rendition in the ladder; skipped", pair.name, pair.match)
			continue
		}
		entry := matches[0]
		if !entry.audio && limit > 0 && uint64(entry.bandwidth) > limit {
			log.Printf("cmafposter: -track %s=%s is %s at %d b/s, over -max-bandwidth %d; skipped",
				pair.name, pair.match, entry.uri, entry.bandwidth, limit)
			continue
		}
		if entry.audio && !groups[entry.group] {
			log.Printf("cmafposter: -track %s=%s is %s in AUDIO group %q, which no selected rendition names; skipped",
				pair.name, pair.match, entry.uri, entry.group)
			continue
		}
		at, err := base.Parse(entry.uri)
		if err != nil {
			return nil, fmt.Errorf("-track %s: %w", pair.name, err)
		}
		out = append(out, selection{name: pair.name, playlist: at.String()})
	}
	if len(out) == 0 {
		return nil, errors.New("no -track names a selected rendition")
	}
	return out, nil
}

// runBridge is -source hls's entry point. It runs until killed.
func runBridge(urls []string, auth string) error {
	if *source != "hls" {
		return fmt.Errorf("-source %q: the one source is hls", *source)
	}
	base, err := url.Parse(*masterURL)
	if err != nil || base.Scheme == "" {
		return fmt.Errorf("-master %q is not a URL", *masterURL)
	}
	body, err := fetch(http.DefaultClient, base.String(), 0)
	if err != nil {
		return fmt.Errorf("the master: %w", err)
	}
	playlist, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), false)
	if err != nil {
		return fmt.Errorf("the master %s: %w", base, err)
	}
	if kind != m3u8.MASTER {
		return fmt.Errorf("%s is not a master playlist", base)
	}
	tracks, err := selectTracks(playlist.(*m3u8.MasterPlaylist), base, *maxBandwidth, *bindings)
	if err != nil {
		return err
	}
	var names []string
	for _, track := range tracks {
		names = append(names, track.name)
	}
	log.Printf("cmafposter: %d tracks from %s (%s), posting per-fragment to %s",
		len(tracks), base, strings.Join(names, ","), strings.Join(urls, " and "))

	var pulling sync.WaitGroup
	for _, track := range tracks {
		pulling.Add(1)
		go func(p *pull) {
			defer pulling.Done()
			for {
				began := time.Now()
				time.Sleep(time.Until(began.Add(p.step())))
			}
		}(newPull(track, urls, auth))
	}
	pulling.Wait()
	return nil
}

// pull is one declared track: its media playlist, followed, and its
// destinations, posted to.
type pull struct {
	name     string
	playlist string
	dests    []string
	auth     string
	client   *http.Client
	now      func() time.Time

	target    time.Duration // the playlist's target duration; zero before the first load
	mapURI    string        // the EXT-X-MAP URI the header was read from
	header    []byte
	timescale uint32
	fresh     map[string]bool // destinations owed the header before the next segment
	joined    bool
	next      uint64 // the next media sequence to post
}

func newPull(track selection, urls []string, auth string) *pull {
	p := &pull{name: track.name, playlist: track.playlist, auth: auth, client: http.DefaultClient,
		now: time.Now, fresh: map[string]bool{}}
	for _, u := range urls {
		p.dests = append(p.dests, strings.TrimSuffix(u, "/")+"/"+track.name)
	}
	return p
}

// step loads the media playlist once, posts every segment it lists past the
// last one posted, and says how long after it began the next load is due.
func (p *pull) step() time.Duration {
	began := p.now()
	unchanged := p.target / 2
	if p.target == 0 {
		unchanged = retryDelay // no target duration yet: the playlist has not loaded once
	}
	body, err := fetch(p.client, p.playlist, p.target)
	if err != nil {
		log.Printf("cmafposter: track %s: the media playlist: %v", p.name, err)
		return unchanged
	}
	decoded, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), false)
	if err != nil || kind != m3u8.MEDIA {
		log.Printf("cmafposter: track %s: %s is not a media playlist: %v", p.name, p.playlist, err)
		return unchanged
	}
	playlist := decoded.(*m3u8.MediaPlaylist)
	p.target = time.Duration(playlist.TargetDuration) * time.Second
	var segments []*m3u8.MediaSegment
	for _, segment := range playlist.Segments {
		if segment != nil {
			segments = append(segments, segment)
		}
	}
	pdts := pdtTexts(body)

	if !p.joined {
		p.next = playlist.SeqNo + uint64(max(len(segments)-1, 0))
		p.joined = true
		log.Printf("cmafposter: track %s: joining %s at media sequence %d, its newest listed segment",
			p.name, p.playlist, p.next)
	}
	if p.next < playlist.SeqNo {
		log.Printf("cmafposter: track %s: media sequences %d to %d left the playlist before they were fetched",
			p.name, p.next, playlist.SeqNo-1)
		p.next = playlist.SeqNo
	}
	posted := false
	for i, segment := range segments {
		sequence := playlist.SeqNo + uint64(i)
		if sequence < p.next {
			continue
		}
		p.next, posted = sequence+1, true
		mapURI := ""
		if segment.Map != nil {
			mapURI = segment.Map.URI
		} else if playlist.Map != nil {
			mapURI = playlist.Map.URI
		}
		if err := p.forward(sequence, segment.URI, mapURI, pdts[segment.URI]); err != nil {
			log.Printf("cmafposter: track %s: media sequence %d skipped: %v", p.name, sequence, err)
		}
	}
	if !posted {
		return p.target / 2
	}
	newest := segments[len(segments)-1]
	if newest.ProgramDateTime.IsZero() {
		return p.target
	}
	// The next segment is not listed, so the newest's EXTINF stands in for its.
	extinf := time.Duration(newest.Duration * float64(time.Second))
	due := newest.ProgramDateTime.Add(2 * extinf).Sub(began)
	return min(max(due, 0), p.target)
}

// forward fetches one segment, shifts it onto its PDT and posts it to every
// destination, the header first to any destination owed one.
//
// It logs one line per segment whose tfdt it read: the track, the media
// sequence, the PDT as the playlist wrote it, the source's tfdt and the offset
// in ticks, and whether the offset was skipped as not a whole number of ticks.
// Only the bridge sees an origin's raw tfdt beside its PDT, so this line is the
// record of the origin's offset over time (#1245's offset series).
func (p *pull) forward(sequence uint64, uri, mapURI, pdt string) error {
	if mapURI == "" {
		return errors.New("the playlist names no EXT-X-MAP")
	}
	if mapURI != p.mapURI {
		header, err := fetch(p.client, p.resolve(mapURI), p.target)
		if err != nil {
			return fmt.Errorf("the header %s: %w", mapURI, err)
		}
		timescale, err := initTimescale(header)
		if err != nil {
			return fmt.Errorf("the header %s: %w", mapURI, err)
		}
		p.mapURI, p.header, p.timescale = mapURI, header, timescale
		for _, dest := range p.dests {
			p.fresh[dest] = true
		}
	}
	body, err := fetch(p.client, p.resolve(uri), p.target)
	if err != nil {
		return err
	}
	shifted, tfdt, offset, err := shiftToPDT(body, pdt, p.timescale)
	var notWhole errNotWholeTick
	if err != nil && !errors.As(err, &notWhole) {
		return err
	}
	line := fmt.Sprintf("cmafposter: forward track=%s sequence=%d pdt=%s tfdt=%d offset=%d skipped=%t",
		p.name, sequence, pdt, tfdt, offset, err != nil)
	if err != nil {
		log.Printf("%s reason=%q", line, err.Error())
		return nil
	}
	log.Print(line)
	body = shifted
	var failed []string
	for _, dest := range p.dests {
		if p.fresh[dest] {
			if err := post(p.client, dest, p.auth, p.header); err != nil {
				failed = append(failed, fmt.Sprintf("the header to %s: %v", dest, err))
				continue
			}
			p.fresh[dest] = false
		}
		if err := post(p.client, dest, p.auth, body); err != nil {
			// The door closes a session on a refusal; the next segment
			// re-opens it with the header, which is §6.2 item 6.
			p.fresh[dest] = true
			failed = append(failed, fmt.Sprintf("%s: %v", dest, err))
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

func (p *pull) resolve(uri string) string {
	base, err := url.Parse(p.playlist)
	if err != nil {
		return uri
	}
	at, err := base.Parse(uri)
	if err != nil {
		return uri
	}
	return at.String()
}

// pdtTexts is each segment URI's EXT-X-PROGRAM-DATE-TIME as the playlist
// writes it. The text and not the parsed time, because its resolution is what
// decides whether an offset is whole.
func pdtTexts(playlist []byte) map[string]string {
	out := map[string]string{}
	pending := ""
	for _, line := range strings.Split(string(playlist), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			pending = strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:")
		case line == "" || strings.HasPrefix(line, "#"):
		default:
			out[line], pending = pending, ""
		}
	}
	return out
}

// shiftToPDT moves a segment's tfdt and sidx earliest_presentation_time by
// PDT − tfdt/timescale, in the track's ticks.
//
// The offset must be a whole number of ticks, and whole means within the PDT
// text's own resolution of one: an offset nearer a whole tick than the text can
// say is that tick, and one farther is refused, so the segment is skipped and
// no tick is invented (#1244's decision). It returns the source's tfdt and the
// offset rounded to the nearest tick, the refused one included.
func shiftToPDT(body []byte, pdt string, timescale uint32) (out []byte, tfdt uint64, offset int64, err error) {
	if pdt == "" {
		return nil, 0, 0, errors.New("it carries no EXT-X-PROGRAM-DATE-TIME")
	}
	at, err := m3u8.FullTimeParse(pdt)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("its PDT %q: %w", pdt, err)
	}
	if at.Unix() < 0 {
		return nil, 0, 0, fmt.Errorf("its PDT %s is before the epoch", pdt)
	}
	if tfdt, err = decodeTime(body); err != nil {
		return nil, 0, 0, err
	}

	// The PDT's fraction of a second in ticks, in units of 10⁻⁹ of a tick, and
	// the text's resolution in the same units.
	const nano = uint64(time.Second)
	scale := uint64(timescale)
	product := uint64(at.Nanosecond()) * scale
	whole, residue := product/nano, product%nano
	distance := min(residue, nano-residue)
	if 2*residue >= nano {
		whole++
	}
	shifted := uint64(at.Unix())*scale + whole
	offset = int64(shifted - tfdt) // modular: a negative offset wraps back
	if tolerance := scale * uint64(math.Pow10(9-pdtDigits(pdt))); distance > tolerance {
		return nil, tfdt, offset, errNotWholeTick{fmt.Sprintf(
			"its PDT %s is %.3g of a tick from a whole tick of %d, beyond the text's resolution",
			pdt, float64(distance)/float64(nano), timescale)}
	}
	out, err = shiftSegment(body, uint64(offset))
	return out, tfdt, offset, err
}

// errNotWholeTick is an offset farther than the PDT text's resolution from a
// whole tick: the one skip the forward line records rather than the step.
type errNotWholeTick struct{ reason string }

func (e errNotWholeTick) Error() string { return e.reason }

// pdtDigits is how many fractional-second digits a PDT text carries, at most
// nine.
func pdtDigits(pdt string) int {
	dot := strings.IndexByte(pdt, '.')
	if dot < 0 {
		return 0
	}
	digits := 0
	for _, r := range pdt[dot+1:] {
		if r < '0' || r > '9' {
			break
		}
		digits++
	}
	return min(digits, 9)
}

// fetch GETs one object, bounded by within when it is not zero.
func fetch(client *http.Client, target string, within time.Duration) ([]byte, error) {
	ctx := context.Background()
	if within > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, within)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %s", target, response.Status)
	}
	return body, nil
}

// post is one object in one POST, §6.2 item 3's shape.
func post(client *http.Client, target, auth string, body []byte) error {
	request, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if auth != "" {
		request.Header.Set("Authorization", auth)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode >= 400 {
		return fmt.Errorf("the receiver answered %s for %d bytes", response.Status, len(body))
	}
	return nil
}
