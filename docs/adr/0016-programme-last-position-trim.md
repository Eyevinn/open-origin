# A programme's last position is trimmed at delivery

**Status:** accepted (user, 2026-11-02 and 2026-11-03, #1532, #1577, #1576) — amends ARC-4 (views
are pure manifest operations: one exception); ARC-5's common-copy storage is unchanged. #1541 built
the audio half; #1577 builds the rest (a video position, a To off the grid, the derived tracks)

ARC-4 says trim-to-programme and reset-to-zero are "pure manifest operations, no media rewrite", and
common-copy retrieval (ARC-5) rests on it: one stored byte set serves every window. A programme's
last position is now the one place that does not hold. It is served cut at the programme's end, a
body derived from the stored bytes and not those bytes. This ADR records what is cut, why, and what
it costs the commitment.

## Context

A programme's documents are the channel's route tree over `[From, To)` (OUT-12), and the static
MPD's `@mediaPresentationDuration` counts to its end. Two things make a track's media run past To:

- Audio has no natural segment boundary (TIME-4): a segment holds the frames from the first one at
  or past the video's boundary, so the audio position that ends at To runs over it by up to a
  frame's phase.
- A To off the segment grid falls inside a position. The node ended such a programme at the start of
  that position, up to d short of To (#1577); listing the position instead makes every track's copy
  of it run past To.

Until #1541 the node served the audio position that ends at To whole, so its media ran past the
programme's stated end.

dash.js 5.2.1 treats a track as complete once its last appended index reaches the manifest's last
index less one (`BufferController._checkIfBufferingCompleted`; #1532's 1532-debug.md). A manifest
update that lands while the last segment is in flight therefore ends the stream a segment early, and
media that runs past the stated duration then has the player seek back half a second and pause. On
`manifest.mpd` 4 of 15 behind-the-edge start-overs stalled at the end before the cause was known
(#1532).

## Considered options

- **Leave the media as it was.** Rejected: the player stops paused short of the end.
- **Carry a dash.js patch, or a known-finding arm in the lane.** Not taken (user, 2026-11-02).
- **Fix it in the node: no track's media runs past the programme's stated end** — chosen (user,
  2026-11-02, #1532). The dash.js defect is drafted for upstream and posted only on the user's go.

## Decision

- **What is cut.** On a programme path (`/channels/{ch}/programmes/{from}/…`), a GET of a track's
  last position, audio or video, is answered cut at To (`endAt`, `internal/output/programmes.go`).
  The cut keeps the segment's decode-order prefix up to the first sample whose presentation ends
  past To: the fragment holding that sample is trimmed (or goes, if left with no sample), and every
  later fragment goes. A sample's bytes are never changed, and the fragments before the cut are
  copied as stored or regenerated. On audio the samples that go are the frames whose presentation ends past To, so a frame that
  straddles To goes with them and audio ends within one frame of To. On
  video with B-frames they also take the B-frames decoded after that sample, an anchor, that present
  before To: at most the B-frames between two anchors, so video can end that many frames short of
  To (3 at `-bf 3`). What is left decodes, since no kept frame references a later-decoded one, and
  nothing past To is served, even where a fragment boundary falls inside a reorder group. That
  rests on one fact of the stored segment: its fragments are in decode order, each carrying on from
  the last (the packager's). The listed duration (last EXTINF, last `S@d`) is To less the
  position's start either way. The segment is whole before a byte goes out, so this one position
  waits for its body instead of streaming.
- **Derived tracks follow the rule** (user, 2026-11-03, #1577): #1532's rule holds for them too, not
  only for the tracks a programme ladder names. An I-frame track's position holding an off-grid To is
  cut at To, but its one sample stands for the whole position, so the cut keeps it with its duration
  cut at To instead of dropping it: it presents `[start, To)` and its body matches the EXTINF its
  playlist lists. On the grid it is served whole, as video is. A thumbnail track's `.jpg` sheets
  that start at or after To answer 404 on GET and HEAD ("no such sheet in this programme"), on-grid
  programmes included, and the sheet holding To stays 200, whole. The sheet refusal is a refusal, not
  a rewrite. No programme ladder names either track, and the live route is unchanged.
- **Which position is last** (user, 2026-11-02, #1577). A To off the grid makes the position holding
  To the last, on every track, cut at To on video as well as audio, and listed with its cut
  duration. A To on the grid leaves video as stored, and on audio only the phase overrun is cut. Where
  a handover leaves To off the grid of the configuration then in force, the last position can be that
  configuration's first, cut the same way.
  `@mediaPresentationDuration` is To less the start of the position holding From (the next
  bullet), or a retired Configuration's bound where that comes first.
- **The start is not cut** (user, 2026-11-02, #1577). A From off the grid keeps today's start: the
  documents begin at the position holding From and carry up to d before it, because video cannot be
  cut at From without a re-encode (PKG-6 puts one IDR at the start of each position and promises no
  second sync sample inside one). The duration counts from that position's start, so
  `mediaPresentationDuration = To − From` holds only for an on-grid From.
- **What is not cut.** A position before the last, a HEAD, the live route, and a programme the origin
  cannot resolve (its documents are refused already) are served as stored. A position at or past the
  end is refused on every track, GET and HEAD (404 "no such segment in this programme"): a refusal,
  not a rewrite. Nothing is cut in the store: the bytes it holds, their keys and their tiers are as
  before.
- **The cost to TIME-3.** A video position is cut short of its grid end where To is off the grid
  (user, 2026-11-02, #1577). TIME-3's grid-aligned positions bend on programme paths only; on-grid
  programmes and every live document are unchanged.
- **The cost to common-copy.** The cut last position of a programme is a derived body: its bytes and its
  length are not the stored object's, and which body a request gets depends on the path: cut under
  the programme that ends in it, whole under the live route and under a programme that runs on past
  it. The programme prefix is a second URL for the same media (OUT-12), so a cache already keeps the
  two apart. A reader that wants the position whole reads the store (a harvest, ARC-2), not the
  programme route.
- **It is the one exception.** ARC-4's other uses (catch-up and start-over windows, a
  trim-to-programme manifest, reset-to-zero by `presentationTimeOffset` or an edit list) stay pure
  manifest operations, and the start of a window is one of them. A further media rewrite on a view
  is a change to this ADR, not a precedent for it.

## Consequences

- **ARC-4**, the frozen `api.Window` comment (`pkg/api/manifest.go`, comment only) and the output
  charter (`internal/output/doc.go`) name the cut as the one exception and point here. The charter
  keeps a past filler span as the one position the package materialises rather than fetches; the cut
  derives from a stored or regenerated position and does not replace it.
- **The cut itself changed no behaviour when this record was written.** #1541 shipped the audio cut,
  and #1577 extends it as above. The bullet below is a later change to the documents, made because
  the cut was not enough on its own.
- **The cut does not close the window by itself** (user, 2026-11-03, #1587). A track's last
  position is listed once it is reached, before it is complete. So the update that first states the
  end could still land while dash.js was fetching it, and `manifest.mpd` still failed to end: 3 of 21
  behind-the-edge start-overs. `manifest.mpd` now states no `@mediaPresentationDuration` until it
  turns static at To + 2·d. `timeline.mpd`, where dash.js does not act on a dynamic end, keeps
  signalling it. The cost is that a player learns the end up to 2·d later on `manifest.mpd`.
  Three alternatives were rejected:
  - Stating the end only once every last position is complete (A) only narrows the window to the
    transfer and append time. #1532's rig tripped on a 10 ms window.
  - Patching dash.js's check to `>= maximumIndex` (C) turns the lane green on a dash.js no viewer
    runs, and the viewer would need the patch too.
  - Recording it as a dash.js defect (D) leaves about 1 in 7 such start-overs without `ended`.
