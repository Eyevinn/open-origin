// Package iframe names the derived track PKG-12's second mechanism is built on,
// and is the one place in this tree that knows how that name is spelt.
//
// The I-frame playlist is a derived *track*, not a byte range into its parent's
// segments (AD-3). The packager writes, per video track, a sibling whose segment
// at position n carries that segment's first sample — an IDR by PKG-6 — with its
// own TrackID, its own init in api.ConfigurationOpened.Inits, its own storage
// keys and its own packaged-through watermark. The playlist is then an ordinary
// media playlist of whole segments plus EXT-X-I-FRAMES-ONLY: no EXT-X-BYTERANGE,
// no Range support on the origin, and no per-segment byte fact in pkg/api, so
// internal/hls stays a pure function of api.ManifestInput (ARC-3) and a view-role
// node with no channels renders the same bytes (HA-4).
//
// Five packages have to agree about which tracks those are — internal/config
// refuses a declared name that would collide with one, internal/channel builds
// them, internal/hls gives them their own class of variant, internal/dash leaves
// them out of the video AdaptationSet, and internal/output's filler regeneration
// gives a filled position one sample instead of a position's worth — so the
// agreement is a function they all call rather than a suffix each of them spells
// for itself.
//
// The name is the marker. api.InitRef could have carried a flag instead, and the
// reason it does not is that pkg/api is frozen and this is a fact about a name,
// not about the contract: the suffix is already load-bearing, because a track
// name is a storage-key component and internal/config refuses a declared name
// that ends in it. A second, differently-derived answer to "is this a derived
// track" beside the name that already answers it is the kind of pair that drifts.
//
// It knows a second derived kind for the same reason: the thumbnail track, a
// sibling holding sprite sheets of the parent's pictures (ADR-0010), is named
// by the parent's name plus its own suffix, and ParentOf answers which of the
// two a name is. Each caller then answers per kind rather than reading
// "derived" as "I-frame": a thumbnail track is never regenerated, because
// sheets are stored and not made on read (ADR-0010), and it raises no
// per-track series, as the I-frame track raises none.
//
// Governed by: PKG-12 (mechanism 2), OUT-10, ARC-3, ARC-1 (a track name is a
// storage-key component), HA-4, ADR-0010.
package iframe

import (
	"strings"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Kind is which derived track a name is spelt as.
//
// A caller switches on it and names every kind, rather than asking "is it
// derived" and treating the answer as the I-frame track: the two kinds share a
// parent and a naming rule and little else, and a branch written for one that
// the other fell into would be a wrong answer nothing reports.
type Kind int

const (
	// KindNone is a name no derivation produced: one an operator declared.
	KindNone Kind = iota
	// KindIFrame is PKG-12's I-frame track, named with Suffix.
	KindIFrame
	// KindThumbnail is ADR-0010's sprite-sheet track, named with
	// ThumbnailSuffix.
	KindThumbnail
)

// Suffix is what an I-frame track's name is its parent's plus.
//
// It is a suffix rather than a prefix so that a channel's tracks still sort
// beside their parents — "v1080", "v1080-iframe", "v540" — and the character is
// one an operator already uses in track names, so nothing about it is reserved
// syntax. What makes it safe is the refusal, not the spelling: internal/config
// rejects a declared #Track.name ending in it, because two writers on one
// storage key is not a diagnosable failure.
const Suffix = "-iframe"

// ThumbnailSuffix is Suffix's counterpart for the thumbnail track, and a
// declared name ending in it is refused for the same reason (#477, O1).
const ThumbnailSuffix = "-thumbs"

// Suffix is the one a name of this kind ends in, and empty for KindNone.
func (k Kind) Suffix() string {
	switch k {
	case KindIFrame:
		return Suffix
	case KindThumbnail:
		return ThumbnailSuffix
	case KindNone:
	}
	return ""
}

// TrackFor is the derived track that scrubs the given one.
func TrackFor(parent api.TrackID) api.TrackID { return parent + Suffix }

// KindOf is the derived kind a name is spelt as, read off its suffix alone, so
// a name that is nothing but a suffix is one too: it answers "may an operator
// declare this", which is what internal/config refuses a name by.
func KindOf(track api.TrackID) Kind {
	for _, kind := range []Kind{KindIFrame, KindThumbnail} {
		if strings.HasSuffix(string(track), kind.Suffix()) {
			return kind
		}
	}
	return KindNone
}

// ParentOf is the track a derived one is derived from and which kind it is, or
// KindNone for a name that is not a derived one at all.
//
// The parent is where every fact about the derived track that is not its own
// bytes comes from: its EXTINF, its EXT-X-GAP and EXT-X-DISCONTINUITY, and the
// rendition its EXT-X-I-FRAME-STREAM-INF describes. Reading them off the parent
// rather than recomputing them is what keeps the two playlists from disagreeing
// about a position — a second opinion here would show up as a client scrubbing
// into a gap the video playlist says is fine.
func ParentOf(track api.TrackID) (api.TrackID, Kind) {
	kind := KindOf(track)
	name := strings.TrimSuffix(string(track), kind.Suffix())
	if kind == KindNone || name == "" {
		return "", KindNone
	}
	return api.TrackID(name), kind
}
