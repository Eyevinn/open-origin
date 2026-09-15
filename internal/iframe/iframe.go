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
// Governed by: PKG-12 (mechanism 2), OUT-10, ARC-3, ARC-1 (a track name is a
// storage-key component), HA-4.
package iframe

import (
	"strings"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Suffix is what a derived track's name is its parent's plus.
//
// It is a suffix rather than a prefix so that a channel's tracks still sort
// beside their parents — "v1080", "v1080-iframe", "v540" — and the character is
// one an operator already uses in track names, so nothing about it is reserved
// syntax. What makes it safe is the refusal, not the spelling: internal/config
// rejects a declared #Track.name ending in it, because two writers on one
// storage key is not a diagnosable failure.
const Suffix = "-iframe"

// TrackFor is the derived track that scrubs the given one.
func TrackFor(parent api.TrackID) api.TrackID { return parent + Suffix }

// IsDerived reports whether a track is one of these rather than one an operator
// declared.
func IsDerived(track api.TrackID) bool { return strings.HasSuffix(string(track), Suffix) }

// ParentOf is the track a derived one carries the first sample of, and whether
// the name was a derived one at all.
//
// The parent is where every fact about the derived track that is not its own
// bytes comes from: its EXTINF, its EXT-X-GAP and EXT-X-DISCONTINUITY, and the
// rendition its EXT-X-I-FRAME-STREAM-INF describes. Reading them off the parent
// rather than recomputing them is what keeps the two playlists from disagreeing
// about a position — a second opinion here would show up as a client scrubbing
// into a gap the video playlist says is fine.
func ParentOf(track api.TrackID) (api.TrackID, bool) {
	name, derived := strings.CutSuffix(string(track), Suffix)
	if !derived || name == "" {
		return "", false
	}
	return api.TrackID(name), true
}
