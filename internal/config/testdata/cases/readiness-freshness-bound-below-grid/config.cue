// A track's freshness sweeps from zero to one segment duration between every
// pair of segments, so a bound at or below the grid is out of bound on any scrape
// that arrives late in a segment. The node would never be ready, and a rolling
// deploy that never completes is the loudest failure there is wearing the
// quietest symptom.
readiness: freshnessBound: "4s"
channels: news: segmentDuration: "6s"
