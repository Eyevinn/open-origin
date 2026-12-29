package timing

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// remapLine is the fixed text of reanchorTrack's line, which is what a reader
// greps for and what the live dev-233 lane asserts is present.
const remapLine = "a track's own timeline moved and the channel's did not"

// runningAhead is a two-track feed whose video is real time and whose audio
// timeline runs `speed` times faster than it arrives: what ffmpeg sends for an
// audio-only lavfi source with `-re` placed in front of an input it does not map
// (dev-351, measured on the player pass at 193×).
func runningAhead(span time.Duration, speed int64) []api.MediaUnit {
	// The audio joins once the video has anchored the channel, as the audio
	// encoder of a two-input channel does on the player pass.
	const joins = 2 * time.Second
	var video, audio []api.MediaUnit
	for frame := 0; time.Duration(frame)*40*time.Millisecond < span; frame++ {
		video = append(video, videoUnit(frame, frame%50 == 0))
	}
	for frame := 0; ; frame++ {
		unit := audioUnit(frame)
		unit.ArrivalTS = stageEpoch.Add(joins + unit.ArrivalTS.Sub(stageEpoch)/time.Duration(speed))
		if unit.ArrivalTS.Sub(stageEpoch) >= span {
			break
		}
		audio = append(audio, unit)
	}
	merged := make([]api.MediaUnit, 0, len(video)+len(audio))
	for len(video) > 0 || len(audio) > 0 {
		if len(audio) == 0 || len(video) > 0 && !audio[0].ArrivalTS.Before(video[0].ArrivalTS) {
			merged, video = append(merged, video[0]), video[1:]
			continue
		}
		merged, audio = append(merged, audio[0]), audio[1:]
	}
	return merged
}

// TestATimelineThatKeepsMovingIsNotLoggedOncePerMove is dev-351's flood. An audio
// track whose timeline runs ahead of its arrival is re-mapped every few units,
// for as long as it keeps running ahead, and every re-map used to say so: 12,147
// lines in three minutes on the player pass, about 6 MB of log. One moved
// timeline is one line; a timeline that keeps moving is a line per
// remapNoteEvery that counts the moves it did not state.
func TestATimelineThatKeepsMovingIsNotLoggedOncePerMove(t *testing.T) {
	t.Parallel()
	const span = 25 * time.Second
	var logged bytes.Buffer
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))

	runStage(t, runningAhead(span, 193), options)

	var lines []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, remapLine) {
			lines = append(lines, line)
		}
	}
	if limit := int(span/remapNoteEvery) + 1; len(lines) > limit {
		t.Fatalf("a timeline running 193 times ahead of its arrival for %s was logged %d times, "+
			"want at most %d — one line per %s:\n%s",
			span, len(lines), limit, remapNoteEvery, strings.Join(lines[:min(len(lines), 5)], "\n"))
	}
	if len(lines) < 2 {
		t.Fatalf("a timeline that kept moving for %s was logged %d times; the moves after the "+
			"first have to be counted somewhere:\n%s", span, len(lines), logged.String())
	}
	for _, line := range lines[1:] {
		if !strings.Contains(line, "remapsSincePrevious=") {
			t.Errorf("a line after the first does not count the re-maps it stands for: %s", line)
		}
	}
}

// TestOneMovedTimelineIsOneLine is the control: an audio track that restarts
// its timeline once is re-mapped once and says so once, at once.
func TestOneMovedTimelineIsOneLine(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))

	runStage(t, restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second}.units(),
		options)

	if got := strings.Count(logged.String(), remapLine); got != 1 {
		t.Fatalf("one audio restart was logged %d times, want 1:\n%s", got, logged.String())
	}
	if strings.Contains(logged.String(), "remapsSincePrevious=") {
		t.Errorf("a lone re-map claims re-maps before it:\n%s", logged.String())
	}
}
