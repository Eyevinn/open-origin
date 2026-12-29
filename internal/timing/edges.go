package timing

// StageEdge is the open_origin_dropped_units_total edge this stage counts the
// media it discards outside a re-anchor on (dev-658): what it still holds when
// its pipeline ends, by its input closing or by its context being cancelled
// at a stop, a reload or a shutdown (abandon); the leading partial GOP ahead
// of the first anchor; and a unit mapping below the first anchor before any
// re-anchor, mostly audio at a channel's start; and a non-sync unit that
// decodes after the one its track last emitted on the same anchor but presents
// a position behind it (dev-2019): B-frames a step sent behind their own P frame,
// which the packager would otherwise drop. A step back, whose decode time goes
// back too, stays the packager's (ADR-0008, dev-1156). A re-anchor's discards are
// ReanchorEdge's, and the two are apart because that one moves with
// open_origin_reanchors_total and this one does not.
//
// internal/monitor names it in its edge vocabulary from here, so the string is
// spelled once.
const StageEdge = "timing"
