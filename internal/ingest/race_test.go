//go:build race

package ingest

// raceEnabled says the race detector is on. Its own allocations make
// testing.AllocsPerRun jitter by a few (dev-2458), so a test that compares two
// counts does not compare them under it, as the standard library's do not.
const raceEnabled = true
