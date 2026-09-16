//go:build ignore

// gen.go derives the poster's committed CMAF fixture from the transport-stream
// capture internal/channel already commits, and checks the committed derivation
// against a fresh one.
//
//	go run gen.go            # rewrite testdata/stream{0,1}/*.cmf
//	go run gen.go -check     # fail if the committed fixture is not what the capture says
//
// It sits behind //go:build ignore for the reason internal/channel/gen.go does:
// a tool that produces a package's fixtures must not be able to become an
// import of the package it feeds, and it needs ffmpeg, which no test may.
//
// **Why the fixture is derived and not just committed.** This repository has a
// rule about a committed asset nothing re-derives — it is a blob again within a
// release (the silence-check rationale in the Makefile) — and a CMAF fixture is
// exactly the kind of asset that rots quietly: nothing about it says which
// capture, which muxer or which timescales it came from. So the command is here,
// the check is here, and the two track directories are named for the
// $RepresentationID$ the muxer assigns, which is also what the receiver routes
// by.
//
// The command, run against ffmpeg 9.0.1 on 2026-09-15:
//
//	ffmpeg -i ../../internal/channel/testdata/capture.ts -t 4 -c copy \
//	  -tag:v avc1 -tag:a mp4a -f dash -seg_duration 2 -use_template 1 \
//	  -use_timeline 0 \
//	  -init_seg_name 'stream$RepresentationID$/init.cmf' \
//	  -media_seg_name 'stream$RepresentationID$/$Number%04d$.cmf' out.mpd
//
// The two tags are needed and are not cosmetic: the capture's video and audio
// streams carry MPEG-2 transport-stream codec tags, and the mp4 muxer refuses
// them by name ("Tag [27][0][0][0] incompatible with output codec id '27'").
// Four seconds is two segments per track, which is enough for the poster to
// loop and small enough to commit.
//
// What it produces, measured the same day: the video track declares mdhd
// timescale 90000 and the audio track 48000. That disagreement is the
// measurement the receiver's wire-learned-timescale decision rests on
// (internal/ingest/cmafingest.go's header), so this fixture is also the evidence
// for it.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	check := flag.Bool("check", false, "compare the committed fixture with a fresh derivation")
	flag.Parse()

	fresh, err := os.MkdirTemp("", "cmafposter")
	if err != nil {
		fail(err)
	}
	defer func() { _ = os.RemoveAll(fresh) }()

	for _, track := range []string{"stream0", "stream1"} {
		if err := os.MkdirAll(filepath.Join(fresh, track), 0o755); err != nil {
			fail(err)
		}
	}
	capture, err := filepath.Abs(
		filepath.Join("..", "..", "internal", "channel", "testdata", "capture.ts"))
	if err != nil {
		fail(err)
	}
	command := exec.Command("ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-i", capture,
		"-t", "4", "-c", "copy", "-tag:v", "avc1", "-tag:a", "mp4a",
		"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
		"-init_seg_name", "stream$RepresentationID$/init.cmf",
		"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
		"out.mpd")
	// The muxer resolves the segment names against its own working directory,
	// so it runs in the fresh directory and the capture path above is absolute.
	command.Dir = fresh
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		fail(fmt.Errorf("ffmpeg: %w", err))
	}

	produced := 0
	err = filepath.WalkDir(fresh, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".cmf" {
			return err
		}
		relative, err := filepath.Rel(fresh, path)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		produced++
		target := filepath.Join("testdata", relative)
		if *check {
			committed, err := os.ReadFile(target)
			if err != nil {
				return err
			}
			if !bytes.Equal(committed, body) {
				return fmt.Errorf("%s is %d bytes and the capture derives %d",
					target, len(committed), len(body))
			}
			fmt.Printf("%s matches (%d bytes)\n", target, len(body))
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		fmt.Printf("wrote %s (%d bytes)\n", target, len(body))
		return os.WriteFile(target, body, 0o644)
	})
	if err != nil {
		fail(err)
	}
	if produced == 0 {
		fail(fmt.Errorf("ffmpeg produced no .cmf objects"))
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "gen:", err)
	os.Exit(1)
}
