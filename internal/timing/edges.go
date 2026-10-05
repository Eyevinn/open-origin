package timing

// StageEdge is the fluxpackr_dropped_units_total edge this stage counts the
// media it discards outside a re-anchor on (#658): what it still holds when
// its pipeline ends, by its input closing or by its context being cancelled
// at a stop, a reload or a shutdown (abandon); the leading partial GOP ahead
// of the first anchor; and a unit mapping below the first anchor before any
// re-anchor, mostly audio at a channel's start. A re-anchor's discards are ReanchorEdge's, and the two are apart
// because that one moves with fluxpackr_reanchors_total and this one does not.
//
// internal/monitor names it in its edge vocabulary from here, so the string is
// spelled once.
const StageEdge = "timing"
