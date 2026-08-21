package hls

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// (OUT-1). This package shares no code with internal/dash and never should — the
// two protocols disagree about almost everything except which bytes exist — but
// they must not disagree about a *number*, which is why the bitrate resolution
// below is deliberately the same rule internal/dash applies.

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

	video, audio := renditions(in)
	alternatives, audioCodecs, audioPeak, err := audioGroupOf(audio)
	if err != nil {
		return nil, "", err
	}

	playlist := m3u8.NewMasterPlaylist()

	// An audio-only Configuration has no video to hang the variants on, so its
	// audio tracks *are* the variants. HLS requires at least one
	// EXT-X-STREAM-INF, and the alternative — a playlist with a rendition group
	// and nothing to select it from — is a document no client can play.
	if len(video) == 0 {
		if err := appendAudioVariants(playlist, audio); err != nil {
			return nil, "", err
		}
	}
	for _, ref := range video {
		if err := appendVideoVariant(playlist, in, ref, alternatives, audioCodecs, audioPeak); err != nil {
			return nil, "", err
		}
	}
	if len(playlist.Variants) == 0 {
		return nil, "", fmt.Errorf("hls: configuration %d describes no track a variant could be built from",
			lock.ConfigID)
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
	slices.SortStableFunc(playlist.Variants, func(a, b *m3u8.Variant) int {
		if a.Bandwidth != b.Bandwidth {
			return cmp.Compare(a.Bandwidth, b.Bandwidth)
		}
		return strings.Compare(a.URI, b.URI)
	})

	// The version is computed from what the document actually carries rather than
	// asserted, so a tag added later cannot leave a playlist claiming a version
	// that does not cover it — floored at what the renditions it points at need.
	playlist.SetVersion(max(minVersion(playlist), mediaPlaylistVersion))
	return []byte(playlist.String()), contentType, nil
}

// appendVideoVariant adds one rendition's EXT-X-STREAM-INF.
func appendVideoVariant(
	playlist *m3u8.MasterPlaylist, in api.ManifestInput, ref api.InitRef,
	alternatives []*m3u8.Alternative, audioCodecs []string, audioPeak int,
) error {
	codec, err := packager.AVCCodecString(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	width, height, err := packager.VideoDimensions(ref.ParamSets)
	if err != nil {
		return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}

	params := m3u8.VariantParams{
		Bandwidth:  uint32(bandwidthOf(ref, nominalVideoBandwidth(width, height, in.Grid.FrameRate)) + audioPeak),
		Codecs:     strings.Join(append([]string{codec}, audioCodecs...), ","),
		Resolution: fmt.Sprintf("%dx%d", width, height),
		FrameRate:  rate(in.Grid.FrameRate),
	}
	if len(alternatives) > 0 {
		params.Audio = audioGroup
		params.Alternatives = alternatives
	}
	playlist.Append(mediaPlaylistURI(ref.Track), nil, params)
	return nil
}

// appendAudioVariants makes each audio track a variant of its own, which is what
// an audio-only Configuration is.
func appendAudioVariants(playlist *m3u8.MasterPlaylist, audio []api.InitRef) error {
	for _, ref := range audio {
		codec, _, channels, err := packager.AACCodecString(ref.ParamSets)
		if err != nil {
			return fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
		}
		playlist.Append(mediaPlaylistURI(ref.Track), nil, m3u8.VariantParams{
			Bandwidth: uint32(bandwidthOf(ref, nominalAudioBandwidth(channels))),
			Codecs:    codec,
		})
	}
	return nil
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
func audioGroupOf(audio []api.InitRef) (alternatives []*m3u8.Alternative, codecs []string, peak int, err error) {
	for i, ref := range audio {
		codec, _, channels, codecErr := packager.AACCodecString(ref.ParamSets)
		if codecErr != nil {
			return nil, nil, 0, fmt.Errorf("hls: describing track %s: %w", ref.Track, codecErr)
		}

		alternatives = append(alternatives, &m3u8.Alternative{
			Type:     "AUDIO",
			GroupId:  audioGroup,
			Name:     string(ref.Track),
			URI:      mediaPlaylistURI(ref.Track),
			Language: "und",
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

		if !slices.Contains(codecs, codec) {
			codecs = append(codecs, codec)
		}
		if declared := bandwidthOf(ref, nominalAudioBandwidth(channels)); declared > peak {
			peak = declared
		}
	}
	return alternatives, codecs, peak, nil
}

// renditions splits the input's inits into the video ladder and the audio tracks,
// each sorted by TrackID.
//
// api.ManifestInput.Inits is a map, so a renderer that emitted it in range order
// would produce different bytes on different runs of one input — exactly what HA-4
// forbids. The kind split is fixed rather than derived, for the same reason
// internal/dash fixes its AdaptationSet order: adding a codec must not reorder an
// existing playlist.
func renditions(in api.ManifestInput) (video, audio []api.InitRef) {
	for _, ref := range in.Inits {
		if packager.KindOf(ref.ParamSets) == packager.KindAudio {
			audio = append(audio, ref)
			continue
		}
		video = append(video, ref)
	}
	byTrack := func(a, b api.InitRef) int { return strings.Compare(string(a.Track), string(b.Track)) }
	slices.SortFunc(video, byTrack)
	slices.SortFunc(audio, byTrack)
	return video, audio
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
			viewInstant(in).Format(instantLayout), err)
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

// bandwidthOf is the bitrate a rendition states: the operator's declaration when
// there is one, the nominal figure when there is not.
//
// It is deliberately the same rule internal/dash applies to @bandwidth, including
// the same nominal fallbacks. The two protocols may describe a track differently
// in every other respect, but mediastreamvalidator checks HLS BANDWIDTH against
// real segment sizes, so a track whose two manifests disagreed about its bitrate
// would fail conformance in one protocol while passing in the other — and the
// number itself is the ABR switching input, so the disagreement would show up as
// a client choosing differently depending on which protocol it speaks.
//
// Zero means undeclared: a timeline row written before InitRef carried the field,
// or a generated track with no operator declaration behind it. Neither may render
// BANDWIDTH=0, which is a variant no client will choose.
func bandwidthOf(ref api.InitRef, nominal int) int {
	if ref.Bandwidth > 0 {
		return ref.Bandwidth
	}
	return nominal
}

// nominalVideoBandwidth and nominalAudioBandwidth are internal/dash's fallbacks
// restated, and they are restated rather than shared because the sharing would be
// the wrong direction: a renderer package importing another renderer package to
// borrow a heuristic is how the two protocols stop being independent. What must
// not drift is the *number*, which a test in internal/hls holds against
// internal/dash's output for the same input.
func nominalVideoBandwidth(width, height int, r api.Rational) int {
	pixels := int64(width) * int64(height)
	if pixels <= 0 || r.Num <= 0 || r.Den <= 0 {
		return 1_000_000
	}
	bits := pixels * r.Num / (r.Den * 20)
	rounded := (bits + 50_000) / 100_000 * 100_000
	if rounded < 200_000 {
		return 200_000
	}
	return int(rounded)
}

func nominalAudioBandwidth(channels int) int {
	if channels <= 0 {
		channels = 2
	}
	return channels * 64_000
}

// rate is a frame rate as FRAME-RATE spells one: a decimal, so 30000/1001 becomes
// 29.970 rather than a ratio HLS has no syntax for.
func rate(r api.Rational) float64 {
	if r.Num <= 0 || r.Den <= 0 {
		return 0
	}
	return float64(r.Num) / float64(r.Den)
}
