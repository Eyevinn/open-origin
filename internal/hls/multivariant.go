package hls

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// HLS needs two documents where DASH needs one, and that is the whole reason this
// package registers two renderer keys instead of one. An MPD describes the ladder
// and addresses its segments in the same file; a multivariant playlist describes
// the ladder and points at one media playlist per rendition, each of which
// addresses that rendition's segments. So "the ladder" and "one rendition's
// window" are two renderings of one api.ManifestInput, told apart by Protocol —
// which is what Protocol being an open string type is for.
//
// Everything here is a pure function of api.ManifestInput. There is no clock, no
// store and no channel state (OUT-6, NFR-5): rendering time arrives as NowMS, so
// the live tail and a catch-up window over the same Interval are byte-identical by
// construction and the whole document is a golden.
//
// The segments both protocols point at are one set of bytes under one set of keys
// (OUT-1). This package never imports internal/dash — the two protocols disagree
// about almost everything except which bytes exist — but they must not disagree
// about a *number*: the bitrate resolution below is deliberately the same rule
// internal/dash applies, and the nominal fallbacks both feed it are one function
// in internal/timing.

// contentType is what OUT-1 requires an HLS playlist to be served as. Both
// documents carry it, because both are playlists. The vnd.apple form is the
// registered one and what Safari and mediastreamvalidator expect;
// application/x-mpegURL is a legacy alias, and serving one document under each
// spelling is how a CDN ends up with two cache entries for one URL.
const contentType = "application/vnd.apple.mpegurl"

// ProtocolMedia is the registry key for a per-track media playlist.
//
// It is defined here rather than in pkg/api because it is not a protocol a client
// negotiates — it is a second document of the same protocol, and the frozen
// surface should not grow a constant to say so. api.Protocol is an open string
// type precisely so an internal package can name its own rendering, the way M0's
// ProtocolNull already did.
const ProtocolMedia api.Protocol = "hls-media"

// audioGroup is the GROUP-ID every audio rendition joins.
//
// One group, always, even for a single audio track: a variant that names an AUDIO
// group is a variant whose video playlist carries no audio, and that is what
// unified output produces — one video track per rendition and one audio track
// beside them, never muxed. A ladder that sometimes muxed and sometimes did not
// would make a client's rendition switch depend on which variant it started on.
const audioGroup = "audio"

// Registration happens at init because api.RenderManifest is a dispatcher in a
// package that may not import this one. A build that does not link internal/hls
// simply does not answer for HLS, which the origin reports as a 404 rather than
// as an empty playlist.
func init() {
	api.RegisterRenderer(api.ProtocolHLS, renderMultivariant)
	api.RegisterRenderer(ProtocolMedia, renderMedia)
}

// renderMultivariant renders the ladder: one EXT-X-STREAM-INF per video rendition
// and one EXT-X-MEDIA per audio rendition, all pointing at media playlists beside
// this document.
func renderMultivariant(in api.ManifestInput) ([]byte, string, error) {
	lock, err := project(in)
	if err != nil {
		return nil, "", err
	}

	video, audio, iframes, thumbnail := renditions(in)
	if !in.Window.To.IsZero() {
		// A programme's ladder names no I-frame or image stream: the image
		// playlist never closes (image.go), and both are skipped for a
		// programme view (epic #1500, lead decision 2026-11-02 on #1501).
		iframes, thumbnail = nil, nil
	}

	// The ladder is served once every rendition a player starts on lists a
	// segment, and is api.ErrNothingListed until then (#338): a multivariant
	// playlist that sends a client to a media playlist with nothing in it is a
	// ladder it cannot start on, and the "not yet" — which the origin answers by
	// holding the request — belongs on the document the client asks for first. The I-frame variants do not hold it,
	// for the same reason internal/dash names no I-frame Representation: no
	// player starts on one.
	for _, ref := range slices.Concat(video, audio) {
		if !lists(in, lock, ref.Track) {
			return nil, "", fmt.Errorf("hls: %s has no segment to list yet: %w", ref.Track, api.ErrNothingListed)
		}
	}

	group, err := audioGroupOf(in, audio)
	if err != nil {
		return nil, "", err
	}

	if !in.Window.To.IsZero() {
		// A programme's renditions are described by the newest Configuration
		// overlapping it, whose inits internal/output hands this renderer, so
		// FRAME-RATE and the nominal BANDWIDTH come from its grid too (lead
		// decision 2026-11-02 on #1503). Set after the hold above, which
		// projects the chain from the grid in force.
		spans := overlapping(in, configurations(in, lock, viewInstant(in)))
		in.Grid = spans[len(spans)-1].Grid
	}

	playlist := m3u8.NewMasterPlaylist()

	// An audio-only Configuration has no video to hang the variants on, so its
	// audio tracks *are* the variants. HLS requires at least one
	// EXT-X-STREAM-INF, and the alternative — a playlist with a rendition group
	// and nothing to select it from — is a document no client can play.
	if len(video) == 0 {
		if err := appendAudioVariants(playlist, in, audio); err != nil {
			return nil, "", err
		}
	}
	for _, ref := range video {
		if err := appendVideoVariant(playlist, in, ref, group); err != nil {
			return nil, "", err
		}
	}
	for _, ref := range iframes {
		if err := appendIFrameVariant(playlist, in, ref); err != nil {
			return nil, "", err
		}
	}
	if len(playlist.Variants) == 0 {
		return nil, "", fmt.Errorf("hls: configuration %d describes no track a variant could be built from",
			lock.ConfigID)
	}
	if err := setImageStreams(playlist, in, thumbnail); err != nil {
		return nil, "", err
	}

	// Ascending BANDWIDTH, which is what the HLS Authoring Specification asks a
	// multivariant playlist for and what mediastreamvalidator reports on — the
	// Phase 6 conformance gate. It is also the friendlier startup: a player with
	// no bandwidth estimate yet has to guess, and several guess the first variant
	// listed, so the cheapest rendition is the one that should be there.
	//
	// Sorting the built variants rather than the refs keeps the key honest: it is
	// the number this document actually states, audio group included, rather than
	// a second derivation of it that could disagree. The URI breaks a tie, so two
	// renditions declared at one bitrate still render in a fixed order and HA-4
	// holds.
	//
	// The class comes first, and it has to: an I-frame variant carries one frame
	// where its parent carries a position, so its bandwidth is well under the
	// cheapest playable rendition's and an ordering by bandwidth alone would put
	// every EXT-X-I-FRAME-STREAM-INF at the top of the document — ahead of the
	// variant a player with no estimate picks, and that variant is not one a
	// player can play at all. Within each class the rule is unchanged, so the
	// ladder reads exactly as it did and the I-frame variants read the same way
	// after it.
	slices.SortStableFunc(playlist.Variants, func(a, b *m3u8.Variant) int {
		if a.Iframe != b.Iframe {
			if a.Iframe {
				return 1
			}
			return -1
		}
		if a.Bandwidth != b.Bandwidth {
			return cmp.Compare(a.Bandwidth, b.Bandwidth)
		}
		return strings.Compare(a.URI, b.URI)
	})

	// EXT-X-INDEPENDENT-SEGMENTS states a property the grid already guarantees:
	// PKG-6 opens every segment on an IDR, so every sample in a segment decodes
	// without the segments before it. It is written on the multivariant document
	// rather than on each media playlist because this form applies to every
	// playlist the document names — which is exactly the scope of the guarantee,
	// one line for the whole ladder instead of one per rendition that could
	// disagree with its neighbours.
	//
	// It is not a capability this renderer opted into. It is a fact about what the
	// packager already produces that was going unstated, and a player reading no
	// tag has to assume the weaker thing: hlsreport's item 6 grades that silence
	// as a Must Fix (OUT-10). The only way the tag could lie is a segmenter that
	// stopped cutting on IDRs, which is a PKG-6 failure long before it is a
	// playlist one.
	playlist.SetIndependentSegments(true)

	// The version is computed from what the document actually carries rather than
	// asserted, so a tag added later cannot leave a playlist claiming a version
	// that does not cover it — floored at what the renditions it points at need.
	playlist.SetVersion(max(minVersion(playlist), mediaPlaylistVersion))
	return []byte(playlist.String()), contentType, nil
}

// appendVideoVariant adds one rendition's EXT-X-STREAM-INF.
//
// A variant's numbers are its video track's plus its audio group's, because
// BANDWIDTH is a statement about everything a client fetches to play the variant
// and unified output never muxes the two.
func appendVideoVariant(
	playlist *m3u8.MasterPlaylist, in api.ManifestInput, ref api.InitRef, group audioRenditions,
) error {
	codec, err := paramsets.VideoCodecString(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	width, height, err := paramsets.VideoDimensions(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	colour, err := paramsets.VideoColour(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}

	params := m3u8.VariantParams{
		Bandwidth: uint32(bandwidthOf(in, ref, timing.NominalVideoBandwidth(width, height, in.Grid.FrameRate)) +
			group.peak),
		Codecs:     strings.Join(append([]string{codec}, group.codecs...), ","),
		Resolution: fmt.Sprintf("%dx%d", width, height),
		FrameRate:  rate(in.Grid.FrameRate),
		VideoRange: videoRange(colour),
	}
	if average, known := averageOf(in, ref); known && group.averageKnown {
		params.AverageBandwidth = uint32(average + group.average)
	}
	if len(group.alternatives) > 0 {
		params.Audio = audioGroup
		params.Alternatives = group.alternatives
	}
	playlist.Append(mediaPlaylistURI(ref.Track), nil, params)
	return nil
}

// appendIFrameVariant adds one derived track's EXT-X-I-FRAME-STREAM-INF: the tag
// that tells a player where to scrub (PKG-12, OUT-10).
//
// It describes the same pictures its parent's variant does — the parent's codec,
// the parent's resolution, the parent's colour — because a derived track is the
// parent's own first samples under another key (AD-3). What it does not carry is
// FRAME-RATE and AUDIO: RFC 8216 §4.3.4.3 lists neither among this tag's
// attributes, and both would be false anyway. An I-frame track runs at one frame
// per position rather than at the grid's rate, and it is never played with audio
// — a player fetching it is scrubbing, not listening.
//
// The bitrate is the one number that is genuinely its own, and nobody declared
// it: the operator declared the rendition. So a nominal figure stands in until
// the track has weighed a segment, exactly as it does for any track whose
// Bandwidth is zero, and MeasuredPeak takes over from the first completed
// segment (bandwidthOf).
//
// That nominal figure is the rendition's own — timing.NominalVideoBandwidth at
// this variant's width and height — undivided by the one frame a derived
// segment actually carries. An earlier version divided by the frames in a
// position, on the theory that one frame is one frame's share of the segment;
// it was wrong, because the one frame here is an IDR, and an IDR is several
// times an average frame's size, not an average frame's size (measured on this
// project's own fixtures at roughly a fourteenth of the parent segment, not a
// fiftieth). RFC 8216 §4.3.4.2 makes BANDWIDTH an upper bound, and a formula
// that starts every derived track below its true peak stays a Must Fix finding
// for however long MeasuredPeak takes to catch up — which, against a
// multivariant playlist a player fetches once at startup, can be the life of
// the session. The undivided nominal has no such gap: an IDR is one frame
// *within* the segment, so its bytes cannot exceed the whole segment's, and the
// whole segment's bytes are exactly what NominalVideoBandwidth already
// estimates for this rendition — the same estimate, and the same self-correcting
// relationship to MeasuredPeak once real bytes arrive, that every ordinary
// rendition's fallback already carries (bandwidthOf's own comment records a
// live feed running 10.58% above its declaration, corrected the same way).
//
// It states no AVERAGE-BANDWIDTH at all, and that is the same cold-start
// argument reaching the opposite conclusion. BANDWIDTH can be over-declared
// safely because RFC 8216 §4.3.4.2 makes it an upper bound; AVERAGE-BANDWIDTH
// is not one — it is the average segment bit rate of the Variant Stream — so
// there is no figure a renderer may state early and still be right about later.
// What the measurement offers at render time is the mean of the two or three
// segments this Configuration has weighed, and the playlist a client fetches
// once at startup keeps that mean for the session. Measured on the macOS lane
// at b55d90d: the 640x360 derived track declared 55.62 kb/s off its first
// segments and delivered 61.67 kb/s over the five minutes that followed —
// 10.88% out, against mediastreamvalidator's 10% tolerance
// (ValidatorErrorDomain -50044), and the last Must Fix OUT-10 stood red on.
//
// Silence is lawful here and is the honest answer rather than a quieter wrong
// one. The attribute is OPTIONAL (§4.3.4.3 takes EXT-X-STREAM-INF's attribute
// set), and hlsreport's "You MUST include the AVERAGE-BANDWIDTH attribute" is
// scoped to EXT-X-STREAM-INF: removing the declared average from the derived
// variants of that same run's validator JSON and re-rendering the report leaves
// only the two named ladder artifacts, while removing it from the ordinary
// variants raises that MUST for "All Variants". It is also the answer averageOf
// already gives for a track nobody has measured.
//
// An ordinary rendition is exposed to exactly the same freeze and is
// deliberately not changed here: the same run measured its 640x360 variant
// 8.43% above its declaration, inside the tolerance rather than outside it. A
// derived segment is one IDR where its parent's is a position's worth of
// frames, so its early mean is the noisier estimator of the two and it is the
// one that crossed first — not a different defect, a smaller sample of the same
// one, and whether the ladder should stop declaring an average it cannot keep
// is a wider question than this tag.
func appendIFrameVariant(playlist *m3u8.MasterPlaylist, in api.ManifestInput, ref api.InitRef) error {
	codec, err := paramsets.VideoCodecString(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	width, height, err := paramsets.VideoDimensions(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	colour, err := paramsets.VideoColour(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}

	params := m3u8.VariantParams{
		Iframe:     true,
		Bandwidth:  uint32(bandwidthOf(in, ref, timing.NominalVideoBandwidth(width, height, in.Grid.FrameRate))),
		Codecs:     codec,
		Resolution: fmt.Sprintf("%dx%d", width, height),
		VideoRange: videoRange(colour),
	}
	playlist.Append(mediaPlaylistURI(ref.Track), nil, params)
	return nil
}

// The three transfer characteristics an EXT-X-STREAM-INF can name a range for,
// as ISO/IEC 23091-2 Table 3 numbers them. 16 is SMPTE ST 2084, the perceptual
// quantiser; 18 is ARIB STD-B67, hybrid log-gamma. Every other code point —
// BT.709's 1, BT.601's 6, the unspecified 2 this repository infers for a stream
// that described nothing — is standard dynamic range as far as a client is
// concerned, and there is no fourth spelling to fall through to.
//
// They are named rather than written as literals at the comparison because a
// bare 16 in a switch is a number a later reader has to look up, and the two
// that matter here are one digit apart.
const (
	transferPQ  = 16
	transferHLG = 18
)

// videoRange is the VIDEO-RANGE attribute a rendition's EXT-X-STREAM-INF
// carries, derived from the transfer characteristics its sequence parameter set
// declared (PKG-13).
//
// It is written on every variant, not only on an HDR one. The HLS Authoring
// Specification requires the attribute whenever the rendition is not SDR and
// permits it otherwise, so an SDR ladder could lawfully stay silent — but a
// player reading a variant with no VIDEO-RANGE has to assume SDR, and a ladder
// that says so out loud costs eleven bytes and removes the assumption. It also
// removes a whole class of bug from this renderer: an attribute written only on
// the HDR path is an attribute whose absence is ambiguous between "this stream
// is SDR" and "this renderer did not look".
//
// The mapping is keyed on the transfer function alone, which is what Apple's
// three values enumerate — the primaries and the matrix say which colour volume
// and which Y'CbCr conversion, not which range. A BT.2020 stream on a BT.709
// transfer is a wide-gamut SDR stream, and it is SDR here.
//
// Nothing consults Colour.Present, and that is deliberate rather than an
// oversight of the trap #104 recorded: paramsets.VideoColour already substitutes
// the standard's inferred 2 for the 0 mp4ff leaves behind a clear
// colour_description_present_flag, and 2 is neither 16 nor 18, so a stream that
// described no colour lands on SDR through the same branch as one that described
// BT.709. Present matters to a caller that must tell a stated value from an
// inferred one; this one must not, because there is no third answer to give.
//
// It is not a claim about the ladder as a whole. A Configuration mixing a PQ
// rendition with an SDR one would render two different values here and this
// renderer would not object; one range per channel is the assumption, stated in
// the user guide rather than enforced in code, because the enforcement would
// have to live in the configuration loader and refuse a ladder nobody has asked
// for.
func videoRange(colour paramsets.Colour) string {
	switch colour.Transfer {
	case transferPQ:
		return "PQ"
	case transferHLG:
		return "HLG"
	default:
		return "SDR"
	}
}

// appendAudioVariants makes each audio track a variant of its own, which is what
// an audio-only Configuration is.
func appendAudioVariants(playlist *m3u8.MasterPlaylist, in api.ManifestInput, audio []api.InitRef) error {
	for _, ref := range audio {
		codec, _, channels, err := paramsets.AudioCodecString(ref.ParamSets)
		if err != nil {
			return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
		}
		params := m3u8.VariantParams{
			Bandwidth: uint32(bandwidthOf(in, ref, timing.NominalAudioBandwidth(channels))),
			Codecs:    codec,
		}
		if average, known := averageOf(in, ref); known {
			params.AverageBandwidth = uint32(average)
		}
		playlist.Append(mediaPlaylistURI(ref.Track), nil, params)
	}
	return nil
}

// audioRenditions is the audio group as a video variant has to describe it: the
// EXT-X-MEDIA tags themselves, and the three numbers a variant states about the
// group it names.
type audioRenditions struct {
	alternatives []*m3u8.Alternative
	codecs       []string

	// peak and average are the group's contribution to the variant's BANDWIDTH
	// and AVERAGE-BANDWIDTH. averageKnown is false as soon as one rendition in
	// the group has not been measured, because a variant's average has to cover
	// whichever rendition the client picked, and an average missing one of them
	// is an average of a group that is not this one.
	peak         int
	average      int
	averageKnown bool
}

// audioGroupOf turns the audio tracks into the rendition group every video variant
// names, and reports the two things a variant has to state about that group: the
// codecs a client may end up playing from it, and the peak bitrate it may pull.
//
// The peak is the largest declaration in the group rather than the sum or the
// first. BANDWIDTH is the peak bit rate of everything a client plays for that
// variant, and a client may select any rendition in the group — so the honest
// figure is the worst case it could have chosen. Taking the first would make the
// number depend on track ordering, and summing would charge a variant for audio
// nobody plays at once.
func audioGroupOf(in api.ManifestInput, audio []api.InitRef) (audioRenditions, error) {
	group := audioRenditions{averageKnown: true}

	for i, ref := range audio {
		codec, _, channels, codecErr := paramsets.AudioCodecString(ref.ParamSets)
		if codecErr != nil {
			return audioRenditions{}, fmt.Errorf("hls: describing track %s: %w", ref.Track, codecErr)
		}

		group.alternatives = append(group.alternatives, &m3u8.Alternative{
			Type:    "AUDIO",
			GroupId: audioGroup,
			Name:    string(ref.Track),
			URI:     mediaPlaylistURI(ref.Track),
			// LANGUAGE is OPTIONAL on EXT-X-MEDIA, and an empty one is written by
			// not writing it — the library omits the attribute rather than
			// emitting an empty quoted-string.
			//
			// This used to be a hardcoded "und" for every audio rendition, which
			// is what a placeholder for a fact nobody had costs: mediastreamvalidator
			// 1.24.5 refuses it as an unrecognized primary language subtag, so a
			// ladder failed conformance for saying something instead of nothing.
			// "und" is a real ISO 639-2 code and a legal RFC 5646 primary subtag,
			// so the tool is arguably stricter than the spec — which changes
			// nothing, because the operator's answer to "what language is this"
			// was never "undetermined", it was silence, and silence is what
			// api.InitRef.Language spells as empty.
			Language: ref.Language,
			// The first declared track is the one a client plays when it is told
			// nothing else. It is the first in TrackID order rather than a flag
			// on the declaration, because a Configuration that opened without its
			// intended default would otherwise have no default at all.
			Default:    i == 0,
			Autoselect: i == 0,
			// CHANNELS and nothing more. The sampling rate is in the playlist
			// syntax too, but it arrived late enough in the drafts that a
			// validator predating it is a real possibility, and an attribute a
			// conformance run might refuse is not worth a fact a client can read
			// out of the init segment it is about to fetch anyway.
			Channels: &m3u8.Channels{Amount: channels},
		})

		if !slices.Contains(group.codecs, codec) {
			group.codecs = append(group.codecs, codec)
		}
		if stated := bandwidthOf(in, ref, timing.NominalAudioBandwidth(channels)); stated > group.peak {
			group.peak = stated
		}
		average, known := averageOf(in, ref)
		if !known {
			group.averageKnown = false
		}
		if average > group.average {
			group.average = average
		}
	}
	return group, nil
}

// renditions splits the input's inits into the video ladder, the audio tracks
// and the I-frame tracks, each sorted by TrackID, and the thumbnail track, or nil.
// A Configuration declares at most one (channel's thumbnailInit); the least
// TrackID stands for an input naming more, so the bytes stay one function of it.
//
// api.ManifestInput.Inits is a map, so a renderer that emitted it in range order
// would produce different bytes on different runs of one input — exactly what HA-4
// forbids. The kind split is fixed rather than derived, for the same reason
// internal/dash fixes its AdaptationSet order: adding a codec must not reorder an
// existing playlist.
func renditions(in api.ManifestInput) (video, audio, iframes []api.InitRef, thumbnail *api.InitRef) {
	for _, ref := range in.Inits {
		if paramsets.KindOf(ref.ParamSets) == paramsets.KindAudio {
			audio = append(audio, ref)
			continue
		}
		// A derived track is a video track by its parameter sets — it carries
		// its parent's — so the kind split alone would make it a full
		// EXT-X-STREAM-INF with a bandwidth well under its parent's: a rung
		// every ABR player would happily select, and one that decodes as a
		// slideshow. It is a third class here rather than a filter, because the
		// document does name it, under the tag that says what it is (AD-3).
		//
		// A thumbnail track carries its parent's parameter sets too, and is a
		// fourth class for the same reason: as a rung it would be pictures no
		// decoder can play, and as an I-frame variant a sheet. It is named by
		// EXT-X-IMAGE-STREAM-INF (image.go).
		switch _, kind := iframe.ParentOf(ref.Track); kind {
		case iframe.KindIFrame:
			iframes = append(iframes, ref)
			continue
		case iframe.KindThumbnail:
			if thumbnail == nil || ref.Track < thumbnail.Track {
				thumbnail = &ref
			}
			continue
		case iframe.KindNone:
		}
		video = append(video, ref)
	}
	byTrack := func(a, b api.InitRef) int { return strings.Compare(string(a.Track), string(b.Track)) }
	slices.SortFunc(video, byTrack)
	slices.SortFunc(audio, byTrack)
	slices.SortFunc(iframes, byTrack)
	return video, audio, iframes, thumbnail
}

// mediaPlaylistURI is where a rendition's media playlist lives, relative to the
// multivariant playlist that names it: both sit under the channel's hls/ prefix,
// so a rendition is one path element and a CDN sees one directory per channel.
func mediaPlaylistURI(track api.TrackID) string { return string(track) + ".m3u8" }

// project is the timeline projection both documents start from: the Configuration
// in force at the view instant, plus the assertion that it has a grid to render
// against.
func project(in api.ManifestInput) (api.TimingLock, error) {
	lock, err := api.TimingLockAt(in.Events, viewInstant(in))
	if err != nil {
		return api.TimingLock{}, fmt.Errorf("hls: projecting the timeline at %s: %w",
			viewInstant(in).Format(time.RFC3339), err)
	}
	if in.Grid.Timescale <= 0 || in.Grid.SegmentDuration <= 0 {
		return api.TimingLock{}, fmt.Errorf("hls: configuration %d has no grid to render against", lock.ConfigID)
	}
	return lock, nil
}

// minVersion is the protocol version a playlist's own contents require. The
// library computes it and does not apply it, which is the right split — a caller
// may want a higher one — but a playlist that under-declares is one a client is
// entitled to refuse.
func minVersion(playlist m3u8.Playlist) uint8 {
	version, _ := playlist.CalcMinVersion()
	return version
}

// bandwidthOf is the bitrate a rendition states: the largest of everything
// anybody knows about the track.
//
// The operator's declaration is the floor, because it is the only figure that
// exists before a segment does and the only one a stateless view over an archive
// ever has. Zero means undeclared — a timeline row written before InitRef
// carried the field, or a generated track with no declaration behind it — and
// the nominal figure stands in, because BANDWIDTH=0 is a variant no client will
// choose.
//
// The measured peak raises it, and that is what BANDWIDTH means: RFC 8216 asks
// for the peak segment bit rate the variant actually delivers, and
// mediastreamvalidator measures exactly that against exactly this number. A
// declaration is what the encoder was asked for, and the first live run of the
// gate found the feed 10.58% above it. Under-declaring is the direction that
// stalls a player, so where the two disagree the bytes win.
//
// The measured average is folded in too, and it never binds in practice — a
// mean is at most a peak. It is here so that a caller supplying one map and not
// the other cannot produce a variant whose AVERAGE-BANDWIDTH exceeds its
// BANDWIDTH, which is a playlist a validator refuses. Repairing that by dropping
// the average would hide the disagreement instead.
//
// It is deliberately the same rule internal/dash applies to @bandwidth,
// including the same nominal fallbacks and the same maximum. The two protocols
// may describe a track differently in every other respect, but a track whose two
// manifests disagreed about its bitrate would fail one conformance gate while
// passing the other — and the number is the ABR switching input, so the
// disagreement would show up as a client choosing differently depending on which
// protocol it speaks.
func bandwidthOf(in api.ManifestInput, ref api.InitRef, nominal int) int {
	declared := ref.Bandwidth
	if declared <= 0 {
		declared = nominal
	}
	average, _ := averageOf(in, ref)
	return max(declared, in.MeasuredPeak[ref.Track], average)
}

// averageOf is a track's measured mean segment bit rate, and whether anybody has
// measured one.
//
// A missing or non-positive entry is unmeasured rather than zero, and there is
// no fallback: a declared bitrate is an encoder target and not an average, so
// stating it as one would be inventing a fact to fill an optional attribute. An
// unmeasured track simply carries no AVERAGE-BANDWIDTH, which is what every
// golden in this tree and every view service over an archive renders.
func averageOf(in api.ManifestInput, ref api.InitRef) (int, bool) {
	average, known := in.MeasuredAverage[ref.Track]
	if !known || average <= 0 {
		return 0, false
	}
	return average, true
}

// rate is a frame rate as FRAME-RATE spells one: a decimal, so 30000/1001 becomes
// 29.970 rather than a ratio HLS has no syntax for.
func rate(r api.Rational) float64 {
	if r.Num <= 0 || r.Den <= 0 {
		return 0
	}
	return float64(r.Num) / float64(r.Den)
}
