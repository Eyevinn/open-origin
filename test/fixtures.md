# Test fixtures

Where the committed captures come from, and which test proves what each fixture is for. A fixture
made by a command nobody else has cannot be made again, so every command is here. They were run with
ffmpeg 9.0.1, libx264 and libx265 4.3.

## The captures

### `capture.ts`, the baseline

`internal/channel/testdata/capture.ts`: 720p at 25 fps with a fixed 2 s closed GOP, stereo AAC at
48 kHz, 6 s long.

```bash
ffmpeg -y \
  -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=6" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000:duration=6" \
  -c:v libx264 -preset veryfast -profile:v high -pix_fmt yuv420p \
  -b:v 1000k -maxrate 1000k -bufsize 2000k -g 50 -keyint_min 50 -sc_threshold 0 -bf 0 \
  -c:a aac -b:a 64k -ac 2 -ar 48000 \
  -f mpegts -muxrate 1500k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers \
  -streamid 0:0x100 -streamid 1:0x101 \
  -t 6 internal/channel/testdata/capture.ts
```

- `-g 50 -keyint_min 50 -sc_threshold 0` puts an IDR on every 2 s grid boundary, which is what the
  grid asks of an encoder (TIME-1, PKG-6). With another `-g` the segments could not start on a key
  frame.
- Six seconds is three segments at the default 2 s, so a boundary is crossed in both directions.
- There is no `-re`: the arrival times the fixture replays are derived from the decode timestamps.
- `-bf 0` makes decode order presentation order, so the tests that run first test one thing at a time.

### `capture-bframes.ts`, reordered pictures

The baseline command with `-bf 3 -b_strategy 1` in place of `-bf 0`, and nothing else changed. The
B-frames are adaptive on purpose: the reorder depth varies inside the clip, so a boundary rule that is
right only for one constant composition offset fails here.

### `capture-mono.ts`, one audio channel

The baseline command with `-ac 1` in place of `-ac 2`.

### `capture-damaged.ts`, missing pictures

`capture.ts` with three runs of video access units dropped (GEN-8). Nothing is encoded again, so the
two captures differ only in the frames that are missing, and the audio is untouched.

```bash
ffmpeg -y \
  -i internal/channel/testdata/capture.ts \
  -map 0:v:0 -map 0:a:0 -c copy \
  -bsf:v "noise=drop='between(n\,30\,34)+eq(n\,60)+gte(n\,125)'" \
  -f mpegts -muxrate 1500k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers \
  -streamid 0:0x100 -streamid 1:0x101 \
  internal/channel/testdata/capture-damaged.ts
```

The `drop` expression is a predicate on the packet number, not a probability, so the command always
gives the same stream. Each run damages one grid position:

| Dropped | Frames | Segment | Damage |
|---|---|---|---|
| `between(n,30,34)` | 30–34 | 0 | a PTS gap of 200 ms inside a segment |
| `eq(n,60)` | 60 | 1 | one dropped P frame, which the rest of its GOP references |
| `gte(n,125)` | 125–149 | 2 | a truncated GOP: the last segment holds 25 of its 50 frames |

`internal/channel` derives a unit stream from each of these four:

```bash
make fixtures         # rewrite internal/channel/testdata/units{,-bframes,-mono,-damaged}.{fixture,golden}
make fixtures-check   # fail if the committed streams are not what the captures derive
```

### `capture-hevc.ts`, `capture-ac3.ts` and `capture-eac3.ts`

In `internal/demux/testdata`. Their commands are in `internal/demux/codeccapture_test.go`, the test
that owns them.

### `capture-hevc-hdr10.ts`, 10-bit HDR

`internal/demux/testdata/capture-hevc-hdr10.ts` measures the colour carriage (DEMUX-13, PKG-15)
against a bitstream another encoder wrote.

```bash
ffmpeg -y \
  -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=6" \
  -c:v libx265 -preset veryfast -pix_fmt yuv420p10le \
  -b:v 800k -maxrate 800k -bufsize 1600k \
  -x265-params "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400:keyint=50:min-keyint=50:open-gop=0:repeat-headers=1" \
  -f mpegts -muxrate 1200k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers -streamid 0:0x100 \
  -t 6 internal/demux/testdata/capture-hevc-hdr10.ts
```

- The HDR metadata is in SEI messages on the IDRs, not in the parameter sets.
- `repeat-headers=1` sends the same parameter sets again at every IDR. That is one configuration, not
  three.
- `info=0` is left out, so x265 writes its version and options into the stream. The proving test reads
  them, and another x265 build therefore gives other bytes.

### `capture-hevc-fillable.ts`, no weighted prediction

`internal/demux/testdata/capture-hevc-fillable.ts` clears `weighted_pred_flag` in its PPS, and
`capture-hevc.ts` sets it. A filler span has to be coded differently against each.

```bash
ffmpeg -y \
  -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=4" \
  -c:v libx265 -preset veryfast -pix_fmt yuv420p \
  -b:v 600k -maxrate 600k -bufsize 1200k \
  -x265-params "keyint=50:min-keyint=50:open-gop=0:repeat-headers=1:weightp=0:info=0" \
  -f mpegts -muxrate 900k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers -streamid 0:0x100 \
  -t 4 internal/demux/testdata/capture-hevc-fillable.ts
```

### The two colour captures

In every other capture the primaries equal the matrix, and every other HEVC one is limited range. So
a reader that swaps the two fields, or drops the full-range flag, would pass on all of them. These two
break both accidents: `capture-avc-bt601-matrix.ts` is 1/1/6 (primaries, transfer, matrix), and
`capture-hevc-full-range.ts` is 1/13/6 with the full-range flag set.

```bash
ffmpeg -y \
  -f lavfi -i "testsrc2=size=640x360:rate=25:duration=4" \
  -c:v libx264 -preset veryfast -profile:v high -pix_fmt yuv420p \
  -b:v 300k -maxrate 300k -bufsize 600k -g 50 -keyint_min 50 -sc_threshold 0 -bf 0 \
  -x264-params "colorprim=bt709:transfer=bt709:colormatrix=smpte170m" \
  -f mpegts -muxrate 500k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers -streamid 0:0x100 \
  -t 4 internal/demux/testdata/capture-avc-bt601-matrix.ts

ffmpeg -y \
  -f lavfi -i "testsrc2=size=640x360:rate=25:duration=4" \
  -vf "scale=out_range=full" -color_range pc \
  -c:v libx265 -preset ultrafast -pix_fmt yuv420p \
  -b:v 300k -maxrate 300k -bufsize 600k \
  -x265-params "colorprim=bt709:transfer=iec61966-2-1:colormatrix=smpte170m:range=full:keyint=50:min-keyint=50:open-gop=0:repeat-headers=1:info=0" \
  -f mpegts -muxrate 500k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers -streamid 0:0x100 \
  -t 4 internal/demux/testdata/capture-hevc-full-range.ts
```

### What ffmpeg cannot make

ffmpeg passes an SCTE-35 PID through but cannot write `splice_insert` or `time_signal`, and it writes
neither teletext nor an EIT. Those fixtures are built in Go, in `internal/demux/craft_test.go` and
`internal/demux/serviceinfo_test.go`.

## Fixture claims

A test that proves what a fixture is for carries `// Fixture claim: <id>.` in its doc comment, and has
a row here. `internal/live/fixtureclaims_test.go` fails when a marker has no row, a row has no marker
or names a test that does not exist, or a committed `testdata/*.ts` capture is in no row. The baseline
`capture.ts` is exempt, because it is the ordinary stream the others depart from.

A defect found by a live feed, a browser or a validator is fixed together with a capture or a mutator
that has the property that caused it, and that fixture gets a row.

| Claim | Capture or mutator | Proving test | Tier |
|---|---|---|---|
| `ac3-audio` — samples keep their syncframe header | `capture-ac3.ts` | `TestTheAC3CaptureCarriesDolbyAudioEndToEnd` | hermetic |
| `adaptive-composition-offsets` | `capture-bframes.ts` | `TestTheReorderedFixtureActuallyReorders` | hermetic |
| `audio-leads-video-at-reanchor` | `restartAfterOutage` | `TestALeadingAudioFrameWritesNoSegmentBelowTheReanchor` | hermetic |
| `audio-timestamp-jitter` — one anomalous step in an otherwise nominal cadence | `audioAnomalyUnits` | `TestALoneAnomalousTimestampStepDoesNotSilenceTheTrack` | hermetic |
| `avc-bt601-matrix` — primaries not equal to matrix, 1/1/6 | `capture-avc-bt601-matrix.ts` | `TestTheBT601MatrixCaptureStatesItsPrimariesAndItsMatrixApart` | hermetic |
| `cadence-changes-mid-run` — one rendition's encoder restarts mid-run at another -g | `withCadenceChange` | `TestAMidRunCadenceThatNoLongerDividesDFailsTheChannel` | hermetic |
| `cadence-longer-than-d` — a 3 s GOP into a 2 s grid, so every second position has no keyframe to open on | `gopFeed` | `TestAThreeSecondGOPIntoATwoSecondGridIsRefusedOnItsThirdKeyframe` | hermetic |
| `chunked-segment-on-an-inherited-grid` — a video segment of ten CMAF fragments, only the first on the grid and on a sync sample | `testFragment` every 0.2 s | `TestASegmentOfSeveralFragmentsIsTakenWhole` | hermetic |
| `dashif-common-attribute-placement` — DASH common attributes appear at one level | captured DASH-IF Schematron FAIL JSON | `test_rejects_the_captured_schematron_failure` | hermetic |
| `dolby-fill` — a filled AC-3 or E-AC-3 segment carries the live one's tfdt and sample count | `internal/slate/silence/` frames read off `capture-ac3.ts` and `capture-eac3.ts` | `TestAFilledDolbySegmentIsIndistinguishableFromALiveOne` | hermetic |
| `eac3-multichannel-audio` — a channel count no AAC fixture produces | `capture-eac3.ts` | `TestTheEAC3CaptureCarriesMultichannelAudioEndToEnd` | hermetic |
| `hevc-fillable-video` — HEVC streams a filler span can actually be generated over, weighted prediction off and on | `capture-hevc-fillable.ts` | `TestTheFillableHEVCCaptureCanActuallyBeFilled` | hermetic |
| `hevc-full-range-video` — full range, three distinct code points 1/13/6 | `capture-hevc-full-range.ts` | `TestTheFullRangeHEVCCaptureCarriesItsRangeAndThreeDistinctCodePoints` | hermetic |
| `hevc-hdr10-video` — 10-bit Main 10, VUI colour, SEI 137/144 | `capture-hevc-hdr10.ts` | `TestTheHDR10CaptureCarriesTenBitColourAndTheHDRSEIOnEveryIRAP` | hermetic |
| `hevc-video` — three record kinds, hvc1, IRAP, VUI colour absent | `capture-hevc.ts` | `TestTheHEVCCaptureKeepsIRAPAlignmentThroughDemuxAndPackaging` | hermetic |
| `in-segment-damage` — PTS gap, dropped reference frame, truncated GOP | `capture-damaged.ts` | `TestTheDamagedCaptureCarriesAllThreeDamageClasses` | hermetic |
| `independent-mux-offsets` | mixed-rate ladder helper | `TestAMixedRateLadderTakesTheAnchoringLegsRate` | hermetic |
| `input-dies-mid-position-resumes-on-sync` — the cross-boundary twin of in-segment damage | `dieMidPosition` | `TestACoveringPolicyCoversAPositionItsInputDiedInside` | hermetic |
| `media-returns-behind-the-clock` — the feed resumes into a position the fill already wrote | `afterOutage` behind the clock | `TestMediaReturningIntoAFilledPositionIsTheFillersToKeep` | hermetic |
| `mono-aac` | `capture-mono.ts` | `TestTheMonoCaptureKeepsOneChannelThroughThePipeline` | hermetic |
| `multiple-configurations` | reconfiguration fixture | `TestTheHLSWindowAcrossAReconfigurationFetchesEveryPositionItLists` | hermetic |
| `noninstant-completion-phase` | live watermark scenario | `TestWatermarkTracksCompletedPositions` | live-only |
| `off-grid-fragment` — a CMAF fragment boundary one frame past a grid position, on an inherited timeline | `testFragment` at 2d + 3600 | `TestAnOffGridFragmentBoundaryIsRefusedAndTheNextFragmentStillArrives` | hermetic |
| `renditions-disagree-on-cadence` | `withCadence` | `TestOneRenditionWithItsOwnCadenceFailsTheChannel` | hermetic |
| `republish-mid-gop` — the incumbent cut 25 frames into a 50-frame GOP and mid-position | `restartAfterOutage` with no outage | `TestARepublishMidGOPReAnchorsAsOneOnAGOPBoundaryDoes` | hermetic |
| `scene-cut-irregular` — one extra keyframe per GOP at a moving offset, after the cadence locked, no two consecutive intervals equal | `gopFeed` | `TestAnIrregularSceneCutBetweenCadenceKeyframesChangesNothing` | hermetic |
| `scene-cut-regular-pair` — two scene cuts that make two equal keyframe intervals shorter than the GOP | `gopFeed` | `TestARegularPairOfSceneCutsIsTheShorterCadenceAndIsRefused` | hermetic |
| `srt-packet-dropped-mid-position` — TSBPD gives up on packets between two delivered datagrams | `droppingConn` | `TestATooLatePacketIsACountedGapAndNeverAStall` | hermetic |
| `undecodable-idr` — an IDR whose picture no decoder reads, every header and NAL boundary intact, so only a decode of it fails | `test/tsfeed/tsfeed.py --damage-idr` over `damagedIDREncode` | `TestACorruptedIDRCostsOneBlankTileAndNoMedia` | live-only |

A `live-only` claim is proved by `make live`: a short offline capture cannot express it.
