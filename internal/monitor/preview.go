package monitor

import (
	"errors"
	"net/http"

	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// previewChannelParameter is the query parameter a channel is named by on the
// control listener.
//
// The channel is a parameter rather than a path element because the route is
// registered once, inside the guarded group, and a path pattern would put an
// operator's free-text channel id into the router's tree — where chi would have to
// escape it and where a mistyped id would 404 from the mux with no sentence
// (MON-12 keeps operator free text out of anything structural).
const previewChannelParameter = "channel"

// previewJPEG is MON-4's `/preview.jpg`: the latest picture of one channel.
//
// It is a thin surface over internal/preview on purpose. Everything that makes
// this endpoint safe to expose — the channel's one decode permit, the deadline, the pixel
// budget, the panic boundary, the skip-on-error rule — is in that package and
// applies to every caller of it, so nothing here can weaken any of it by being
// written differently. What lives here is only the mapping from a refusal onto a
// status code, and the three refusals are genuinely different questions:
//
//   - 404 is a channel this node does not run (an operator's typo, and a different
//     fact from a channel that is running and has not produced a picture yet), or
//     a node that runs no preview decoder at all, where there is no such resource.
//     The body says which.
//   - 503 is a channel that is running and has no picture, or one whose decode was
//     refused or failed. Try again; the next cadence tick may answer.
//   - 422 is a picture this build will not decode however long an operator waits.
//     Two different reasons reach it, and the body says which: AV1, which gets no
//     in-process decoder at all (ADR-0014, hiav1 is generator-only), and an HEVC
//     stream above 8-bit 4:2:0, which hi265's intra decoder reconstructs no other
//     way. HEVC itself stopped being refused here in M3. A retry changes nothing in
//     either case, which is what separates this from the 503 above.
//
// There is no placeholder image on any of those paths. A grey rectangle captioned
// "no signal" is exactly the picture an operator would mistake for the channel
// being on air with a grey rectangle, which is the confusion MON-4 exists to end.
func (h *controlHandler) previewJPEG(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(r.URL.Query().Get(previewChannelParameter))
	if channel == "" {
		writeText(w, http.StatusBadRequest,
			"preview: name the channel, as ?"+previewChannelParameter+"=<id>\n")
		return
	}
	if h.preview == nil {
		writeText(w, http.StatusNotFound, "preview: this node runs no preview decoder\n")
		return
	}
	if !h.runs(channel) {
		writeText(w, http.StatusNotFound, "preview: this node does not run a channel called "+string(channel)+"\n")
		return
	}

	picture, err := h.preview.JPEG(r.Context(), channel)
	// One line per recovered panic: only the request that ran the decode logs
	// it, and every later one in the cadence window, or while those bytes stay
	// the newest, reads the cached answer (#1139).
	var failure *preview.Failure
	if picture.Decoded && errors.As(err, &failure) && failure.Reason == preview.ReasonPanic {
		h.logger.Error("the preview decoder panicked", "channel", string(channel),
			"codec", string(failure.Codec), "error", failure.Detail)
	}
	switch {
	case err == nil:
	case preview.UnsupportedCodec(err):
		writeText(w, http.StatusUnprocessableEntity, err.Error()+"\n")
		return
	default:
		writeText(w, http.StatusServiceUnavailable, err.Error()+"\n")
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	// A preview is a picture of now. Caching it anywhere between this node and
	// the operator would show them a channel's past and let them act on it, which
	// is the one thing this endpoint must never do; the refresh throttle lives in
	// the decoder, where it bounds the *decode* rather than the answer.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Last-Modified", picture.At.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	// The response is committed; a write failure is the client hanging up.
	_, _ = w.Write(picture.Bytes)
}

// runs reports whether this node has admitted a channel by that name.
//
// Rejected channels count. A channel this node refused for capacity or for shard
// ownership is one an operator asked for and one /api/streams reports, so
// answering 404 for it would say "no such channel" about a channel in their own
// document; it gets the 503 with a reason instead, which is the truthful answer.
// The one exception: while a reapply's leftover pipeline still runs under its
// id, a rejected channel has no Snapshot row, so it gets the 404 until that
// pipeline ends (hub.Hub.Snapshot, #2663).
func (h *controlHandler) runs(channel api.ChannelID) bool {
	for _, state := range h.channels.Snapshot() {
		if state.ID == channel {
			return true
		}
	}
	return false
}
