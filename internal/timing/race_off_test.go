//go:build !race

package timing

// raceDetector reports whether this test binary was built with -race.
const raceDetector = false
