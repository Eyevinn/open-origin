# Where does this value come from, and what holds it?

Every value the node runs on that no configuration document sets: the named constants, the inline
durations, the Go fallbacks and the schema defaults. Each row names the value, the code that holds it,
where the number comes from (a formula, a decision with its date, or the authority it restates) and
the test that fails when it moves. Values a spec fixes are one line per block, with the spec named.
Living document: a change to a value, or to the code that holds it, edits its row.

**What it answers.** Where a value comes from and what holds it. What an operator should do when a
threshold fires, and why that number, is the runbook's ([`docs/runbook.md`](../runbook.md)); a row's
refusal or metric is named so the runbook can be found from it. Why a design beat its alternatives is
the ADRs' ([`docs/adr/`](../adr/)).

**Source.** The word that opens the cell says what kind of source the value has.

- SPEC: a spec fixes the value, a published standard or a `REQUIREMENTS.md` clause (KT.S1, KN.S4,
  KN.S5 and KN.S9 cite only a clause).
- DERIVED: computed from another quantity, with the formula given.
- DECIDED: a choice, with its date, its reason or the ADR that records it.
- DUP: a restatement of an authority elsewhere, which the row names.
- RATIFIED: the value was reviewed and kept as it is, with the reasoning given. "As a model" marks the
  hub's cost weights, estimates that a measurement can still move.
- Tooling choice: a value with no effect outside the build and its checks.
- UNSOURCED: nothing decides the value.

**IDs.** KI to KX are the sections, one per area of the code. A row is `K<area>.<n>`, a spec's block
`K<area>.S<n>`: never renumbered, additions appended, and a value the code later stops holding keeps
its line with a "removed" note.

**Where.** The file that holds the value, and in parentheses the function that uses an inline one, or
the schema definition a default belongs to.

**Held by.** The file of the test that fails when the value moves; a golden or a gate where no Go test
holds it; `none` where nothing does. A test that builds its expectation from the symbol itself holds
nothing and is not named.

**Open.** One value has no source: the 4096 samples that an hls-pull fragment, or a fragment at a
CMAF-Ingest door with `sourceIdleTimeout: "0s"`, may carry (KI.2).

## KI. Ingest and demux

`internal/ingest` and its subpackages, `internal/demux` and `internal/paramsets`: the doors, the
transport-stream demux and the parameter-set reader.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KI.1 | `stampSpace` | `internal/ingest/arrivalstamp_other.go` | `0` | **DERIVED.** No kernel stamp is asked for on these platforms, so no control-message room; the unix build computes unix.CmsgSpace(sizeof Timeval) (arrivalstamp_unix.go). | none |
| KI.2 | `fragmentSamples` | `internal/ingest/cmafread.go`; `uncappedSamplesPerFragment`, same file | sourceIdleTimeout × 48000/256, capped at 4096: 1500 at the default 8 s; 4096 (`uncappedSamplesPerFragment`) on hls-pull and on a door at "0s" | **DERIVED**, but for the 4096, which is **UNSOURCED**. Each reader's own fragment ceiling at the fastest unit rate (E-AC-3, 256 samples at 48 kHz). The CMAF-Ingest door's ceiling is its sourceIdleTimeout. Nothing caps an hls-pull segment, so it keeps 4096, and nothing decides that value. | `internal/ingest/boundpins_test.go`, `internal/ingest/hlspullbounds_test.go` |
| KI.3 | `deliveredTimescale` | `internal/ingest/cmafread.go` | `timing.MPEG2TSTimescale` | **DUP.** Authority internal/timing/stage.go (MPEG2TSTimescale = 90000, ISO/IEC 13818-1 §2.4.2.2); an alias by name. | `internal/ingest/cmafdecode_test.go` |
| KI.4 | `wallclockPositions` | `internal/ingest/cmafread.go` | the channel's deadline backstop, ⌈window / d⌉: 30 positions at the defaults, measured on the clock the channel judges positions on | **DERIVED.** The wall-clock bound is the packager's backstop (KP.13), so a resumed PDT hls-pull catch-up a window behind the listed edge is not refused. Accepted side effect: input more than about 2·window off the wall is refused `tfdt-not-wallclock`, not counted late. A zero backstop is refused at construction. | `internal/ingest/boundpins_test.go`, `internal/ingest/hlspullbounds_test.go` |
| KI.5 | inline | `internal/ingest/cmafread.go` (`wallclock`) | `time.Second` | **DERIVED.** Ns per second, converting the arrival's fraction into 90 kHz ticks. A wrong divisor has no visible effect: it moves `expected` by under one second against a bound of ⌈window / d⌉ positions (KI.4). | none |
| KI.6 | `maxIngestTicks` | `internal/ingest/cmafread.go` | `int64(1) << 52` | **RATIFIED.** A point inside a range, above 2^47 (today's live edge in 90 kHz) and low enough that tfdt + samples·(2^32−1)·3600 stays in an int64. The user guide states the accepted tfdt range. | none |
| KI.7 | inline | `internal/ingest/cmafread.go` (`undisplacedOffset`) | `time.Second` | **DERIVED.** Ticks to duration: offset·1e9/90000. | `internal/ingest/cmafgrid_test.go` |
| KI.8 | inline | `internal/ingest/cmafread.go` (`behind`) | `time.Second` | **DERIVED.** Ns per second for the arrival's fraction. | `internal/ingest/cmafgrid_test.go` |
| KI.9 | inline | `internal/ingest/cmafread.go` (`behind`) | `time.Second` | **DERIVED.** Ticks to duration for the lag. | `internal/ingest/cmafgrid_test.go` |
| KI.10 | inline | `internal/ingest/cmafread.go` (`behind`) | `time.Second` | **DERIVED.** Ticks to duration for the bound, DeadlineGraceSegments·d. | `internal/ingest/cmafgrid_test.go` |
| KI.11 | `rebindGrace` | `internal/ingest/cmafingest.go` | `5 * redialDelay` | **RATIFIED.** One redialDelay covers the rebind (measured at 1.001–1.003 s over three runs); the factor 5 is a stated courtesy. | `internal/ingest/boundpins_test.go` |
| KI.12 | `rebindHold` | `internal/ingest/cmafingest.go` | `2 * redialDelay` | **DERIVED.** 2 × redialDelay: the rebind takes one, the other is margin (measured with ffmpeg's dash muxer, 2026-09-21). The hold runs on the wall clock (`time.NewTimer`), not the injected clock. | none |
| KI.13 | `maxIdleCheck` | `internal/ingest/cmafingest.go` | `500 * time.Millisecond` | **RATIFIED.** The idle watchdog ticks at min(idle/4, 500 ms), so the operator's idle report lands inside half a second. | none |
| KI.14 | `ingestUnitBuffer` | `internal/ingest/cmafread.go`; `sourceIdleDefault`, same file | 2 × fragmentSamples(8 s) = 3000 | **DERIVED.** Two of the largest fragments a door at the default sourceIdleTimeout takes before back-pressure reaches the socket; `sourceIdleDefault` restates the schema default (`listeners.cue`, KN.38). | `internal/ingest/boundpins_test.go` |
| KI.15 | `maxIngestPath` | `internal/ingest/cmafingest.go` | `1024` | **RATIFIED.** More than Interface 1 needs, less than Go's 8 KB request line. | `internal/ingest/boundpins_test.go` |
| KI.16 | `maxIngestPathSegments` | `internal/ingest/cmafingest.go` | `2` | **DERIVED.** DASH-IF Live Media Ingest §6.2 item 9's two shapes: `<track>` and `<track>/<object>`. | `internal/ingest/cmafdoor_test.go` |
| KI.17 | `defaultFragmentBudget` | `internal/ingest/cmafread.go` | `16 << 20` | **RATIFIED.** About 21 Mbps × Interface 1 §6.3's 6 s fragment; the same value bounds every hls-pull fetch. | `internal/ingest/boundpins_test.go` |
| KI.18 | `maxIngestMetadataBox` | `internal/ingest/cmafread.go` | `256 << 10` | **RATIFIED.** Between the largest legitimate moof (4096 entries × 16 bytes = 64 KiB) and the recursion depth mp4ff would reach. | none |
| KI.19 | `maxIngestBoxDepth` | `internal/ingest/cmafread.go` | `8` | **DERIVED.** Deepest chain in a CMAF header: moov/trak/mdia/minf/stbl/stsd/avc1/avcC (ISO/IEC 14496-12 box hierarchy). | `internal/ingest/cmafbudget_test.go` |
| KI.20 | `eventBuffer` | `internal/ingest/composite.go` | `64` | **RATIFIED.** "A branch reports a handful per redial"; past it the oldest event is dropped. | none |
| KI.21 | `redialDelay` | `internal/ingest/composite.go` | `time.Second` | **DERIVED.** No shorter than Limits.Burst, one second: a 250 ms delay let a source cut on its rate deliver 4.08× that rate on eRTMP and 2.45× on SRT. rebindGrace and rebindHold are multiples of it. | `internal/ingest/limits_test.go` |
| KI.22 | `maxERTMPParamSet` | `internal/ingest/ertmp.go`; `paramsets.MaxRecord`, `internal/paramsets/paramsets.go` | `paramsets.MaxRecord` = 65,535 bytes | **SPEC.** The longest parameter-set record an avcC or hvcC can carry, a 16-bit length (ISO/IEC 14496-15 5.3.3.1, 8.3.3.1). One bound for every path that opens an epoch: the TS parsers hold an access unit's VPS, SPS and PPS to it too (`boundRecords`, `internal/demux/es/avc.go`), while TS keeps its 8 MiB NAL bound for slices. | `internal/ingest/ertmp_test.go`, `internal/demux/es/es_test.go` |
| KI.23 | inline | `internal/ingest/timescale.go` (`UnitEnd`) | `time.Second` | **DERIVED.** Ticks to time: (end mod 90000)·1e9/90000. | none |
| KI.24 | `Version` | `internal/ingest/handoff/handoff.go` | `1` | **DECIDED** 2026-11-24: the hand-off header carries a version, and a differing one is refused before the seal. The tests pass at any non-zero value, and nothing makes a protocol change bump it. | `internal/ingest/handoff/handoff_test.go`, `cmd/open-origin/handoff_version_test.go` |
| KI.25 | inline | `internal/ingest/hlspull.go` (`hedgeSaid`) | `time.Millisecond` | **RATIFIED.** The log resolution of the hedge INFO line's `after`. | none |
| KI.26 | inline | `internal/ingest/hlspull.go` (`extinfOf`) | `time.Second` | **DERIVED.** Float seconds to Duration. A near-dead fallback. | none |
| KI.27 | inline | `internal/ingest/hlspull.go` (`deadline`) | `time.Second` | **DERIVED.** Ns per second for the PDT's fraction in 90 kHz ticks. | `internal/ingest/hlspulljoin_test.go`, `internal/ingest/hlspull_test.go` |
| KI.28 | inline | `internal/ingest/hlspull.go` (`deadline`) | `time.Second` | **DERIVED.** Ticks to the deadline's nanoseconds. | none |
| KI.29 | inline | `internal/ingest/hlspull.go` (`repeats`) | `time.Second` | **DERIVED.** Ns per second for a segment end compared with `f.through`. | none |
| KI.30 | hls-pull idle bound before T | `internal/ingest/hlspull.go` (`idle`) | 3 × `pullRequestBound` = 24 s | **DECIDED** 2026-10-21 (ADR-0015): 3 × T, the playlist's target duration; before T is read, 3 × the request bound (KI.37). Reached at every follower's first idle check and for a playlist with no EXT-X-TARGETDURATION. It does not follow a CMAF-Ingest door's sourceIdleTimeout. | `internal/ingest/hlspullbounds_test.go` |
| KI.31 | inline | `internal/ingest/hlspull.go` (`place`) | `time.Second` | **DERIVED.** 10^9, the PDT fraction's unit in 10⁻⁹ of a tick. | `internal/ingest/hlspullfuzz_test.go` |
| KI.32 | inline | `internal/ingest/hlspull.go` (`ticksDuration`) | `time.Second` | **DERIVED.** Ticks of 1/scale s to Duration. | `internal/ingest/hlspull_test.go` |
| KI.33 | inline | `internal/ingest/hlspull.go` (`positionOf`) | `time.Second` | **DERIVED.** Float fallback of tick/d. If SegmentDuration were 0 here the divisor would be 0, and int64(±Inf) is platform-defined; whether that can be reached is not determined. | none |
| KI.34 | inline | `internal/ingest/hlspull.go` (`checkExtinf`) | `time.Second` | **DERIVED.** Ticks to duration for the samples' span. | `internal/ingest/hlspull_test.go` |
| KI.35 | inline | `internal/ingest/hlspull.go` (`checkExtinf`) | `time.Second` | **DERIVED.** EXTINF's printed resolution, 1 s / 10^digits. | none |
| KI.36 | `maxRedirects` | `internal/ingest/hlspull.go` | `10` | **DUP.** Authority: Go net/http's defaultCheckRedirect, which stops after 10; restated because the custom CheckRedirect replaces Go's and cannot call the unexported default. | none |
| KI.37 | `pullRequestBound` | `internal/ingest/hlspull.go` | 8 s | **DECIDED** (ADR-0015): the CMAF-Ingest door's schema default (`listeners.cue`, KN.38). Every bound an hls-pull input uses before T is read comes from it, whatever a CMAF-Ingest door declares. | `internal/ingest/hlspullbounds_test.go` |
| KI.38 | scanPlaylist's stand-in for an unread d | `internal/ingest/hlspull.go` (`scanPlaylist`) | `timing.MinSegmentDuration` = 1 s | **DUP.** The same stand-in as KC.11; the refusal text formats it ("this channel's window over 1s, the d an unread one counts as"). | `internal/ingest/hlspull_test.go` |
| KI.39 | `attemptWindow` | `internal/ingest/limits.go` | `time.Minute` | **DERIVED.** The schema names the window: `attemptsPerMinute` in listeners.cue, "attempts per source per minute" in the user guide. | none |
| KI.40 | `maxTrackedSources` | `internal/ingest/limits.go` | 4096 | **RATIFIED** as a memory bound: no bound of the door sizes how many sources attempt in a minute, and connections × attemptsPerMinute refused a backup encoder. Above it a source the door is not already tracking is refused (`attempts`) under a flood. | `internal/ingest/boundpins_test.go` |
| KI.41 | inline | `internal/ingest/oneway.go` (`ntpTime`) | `time.Second` | **DERIVED.** NTP fraction of 2^-32 s to ns: frac·1e9 >> 32 (RFC 3550 §4). | `internal/ingest/rtp_test.go` |
| KI.42 | `RateWindow` | `internal/ingest/rate.go` | `time.Second` | **RATIFIED.** The operator's input rate (MON-3) is averaged over it. | `internal/ingest/rate_test.go` |
| KI.43 | `refusalLogEvery` | `internal/ingest/refusallog.go` | `time.Minute` | **DECIDED** 2026-10-19: a recurring reason speaks at most once a minute, as the runbook states. The same value as `refusalAnnounceEvery` (KC.10), which the code comment names. | none |
| KI.44 | `defaultWindow` | `internal/ingest/reorder.go` | `16` | **RATIFIED.** Sixteen datagrams are "a few milliseconds of a contribution feed". | `internal/ingest/boundpins_test.go`, `internal/ingest/reorder_test.go` |
| KI.45 | inline | `internal/ingest/rtp.go` (`observeJitter`) | `time.Second` | **DERIVED.** Arrival delta in RTP clock units, RFC 3550 §6.4.1 / A.8. | `internal/ingest/composite_test.go` |
| KI.46 | inline | `internal/ingest/rtp.go` (`observeJitter`) | `time.Second` | **DERIVED.** Jitter from RTP clock units to Duration. | `internal/ingest/composite_test.go` |
| KI.47 | `srtReceiveBuffer` | `internal/ingest/srt.go` | `8192 * 1500` | **DECIDED** 2026-10-26: libsrt's SRTO_UDP_RCVBUF default. The runbook states it as 12,288,000. | `internal/ingest/srtbuffer_test.go` |
| KI.48 | inline | `internal/ingest/srt.go` (`stats`) | `time.Millisecond` | **DERIVED.** gosrt's MsRTT is in milliseconds. | `internal/ingest/srt_test.go` |
| KI.49 | `datagramSize` | `internal/ingest/udp.go` | `7 * demux.PacketSize` | **DERIVED.** 7 × 188 = 1316, the most whole TS packets under a 1500-byte MTU. | none |
| KI.50 | `readBufferSize` | `internal/ingest/udp.go` | `4*datagramSize + 1` | **DERIVED.** +1 makes a kernel-truncated oversized datagram an odd length, which the mod-188 check refuses. The factor 4 is margin with no stated source. | none |
| KI.51 | `sockbuf.UDP` | `internal/ingest/sockbuf/sockbuf.go` | `4 << 20` | **RATIFIED.** Argued from a 6 Mbps feed. A grant smaller than the ask is a WARN (decided 2026-11-18); that decision did not set the size. | `internal/ingest/srtbuffer_test.go`, `internal/ingest/handoff_test.go` |
| KI.52 | TS demux limits | `internal/demux/limits.go` | MaxSectionLen 1021, MaxEITSectionLen 4093, MaxCueSectionLen 4093, MaxPESFrame 8 MiB, MaxNALU 8 MiB, MaxPIDsPerProgram 64 | **RATIFIED.** 8 MiB is "several times the largest access unit" and 64 PIDs "a full DVB multiplex"; 1021 and 4093 are ISO/IEC 13818-1 §2.4.4.5 and EN 300 468 §5.1.4, and a splice_info_section is a private section, whose bound is 4093 too. A parameter set is held to 65,535 B on this path too (KI.22). | none |
| KI.53 | `MaxArrivalSilence` | `internal/demux/session.go`; `patInterval`, same file | 2 × `patInterval` (500 ms) = 1 s | **DERIVED.** Twice TR 101 290's PAT_error bound, so an input of any bitrate silent that long is not merely sparse, and below every loss timeout a transport-stream channel may carry: the loader refuses a lossTimeout at or under it on a channel with a UDP, RTP or SRT input (`checkArrivalSilence`, `internal/config/load.go`). | `internal/demux/boundpins_test.go`, `internal/config/arrivalsilence_test.go` |
| KI.54 | `MinAACChannelConfiguration` | `internal/paramsets/paramsets.go` | `1` | **DERIVED.** The codes are 14496-3's (1 = mono, 2 = stereo). The range [1, 2] is the channel set internal/slate has silence for, not a spec bound. | `internal/paramsets/paramsets_test.go`, `internal/paramsets/bounds_test.go` |
| KI.55 | `MaxAACChannelConfiguration` | `internal/paramsets/paramsets.go` | `2` | **DERIVED.** As `MinAACChannelConfiguration` (KI.54): the slate's mono and stereo silence. | `internal/paramsets/paramsets_test.go`, `internal/paramsets/bounds_test.go` |
| KI.56 | `maxCodedDimension` | `internal/paramsets/paramsets.go` | `32768` | **DERIVED.** 2 × the next power of two above 16 888, which is Sqrt(MaxLumaPs·8) at level 6.2 (ISO 14496-10 A.3.1, ISO 23008-2 A.4.1). It also keeps the product of two sides below 2^30. Preview uses a different bound for the same quantity (KP.18). | none |
| KI.57 | `maxWaitingCues` | `internal/demux/cue.go` | `16` | **DECIDED** 2026-12-31 as a memory bound (ING-12): SCTE-35 sections held for the next video unit. An encoder announces one or two splices at a time and a unit takes them every frame. | `internal/demux/cue_test.go` |
| KI.58 | `samePoint` | `internal/ads/breaks.go` | `10 * time.Millisecond` | **DERIVED.** Half a frame at 50 fps: two splice points closer than that name one picture. | `internal/ads/ads_test.go` |

### KI, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KI.S1 | `internal/ingest/arrivalstamp_darwin.go` | `inQueue` = `0x4004667f` | FIONREAD = _IOR('f', 127, int) in macOS `<sys/filio.h>`: 0x40000000 \| 4<<16 \| 'f'<<8 \| 127 | `internal/ingest/arrivalstamp_unix_test.go` |
| KI.S2 | `internal/ingest/cmafread.go` | `stsdPreamble` = `8`, `visualSampleEntryFields` = `78` | ISO/IEC 14496-12 §8.5.2: FullBox version+flags (4) + entry_count (4); ISO/IEC 14496-12 §12.1.3: SampleEntry 8 + VisualSampleEntry 70 | `internal/ingest/cmafnallength_test.go` |
| KI.S3 | `internal/ingest/ertmp.go` | `avcNALSliceIDR` = `5`, `avcNALSliceNonIDR` = `1`, `avcNALSPS` = `7`, `avcNALPPS` = `8`, `hevcNALVCLLast` = `31`, `hevcNALIRAPBegin` = `16`, `hevcNALIRAPEnd` = `23`, `hevcNALVPS` = `32`, `hevcNALSPS` = `33`, `hevcNALPPS` = `34` | ITU-T H.264 Table 7-1; ITU-T H.264 Table 7-1 (coded slice of a non-IDR picture, 1..5 range); ITU-T H.265 Table 7-1: VCL types 0..31; ITU-T H.265 Table 7-1: BLA_W_LP; ITU-T H.265 Table 7-1: RSV_IRAP_VCL23; ITU-T H.265 Table 7-1 | `internal/live/rtmp_live_test.go` (live), `internal/ingest/ertmp_test.go` |
| KI.S4 | `internal/ingest/oneway.go` | `ntpEpochOffset` = `2208988800` | Seconds from 1900-01-01 to 1970-01-01, RFC 5905 §6 (NTP prime epoch) / RFC 868 | none |
| KI.S5 | `internal/ingest/reorder.go` | `maxDropout` = `3000`, `maxMisorder` = `100` | RFC 3550 Appendix A.1 MAX_DROPOUT; RFC 3550 Appendix A.1 MAX_MISORDER | `internal/ingest/reorder_test.go` |
| KI.S6 | `internal/ingest/rtp.go` | `RTPHeaderSize` = `12`, `RTPVersion` = `2`, `RTPPayloadTypeMP2T` = `33`, `RTPClockRate` = `90000` | RFC 3550 §5.1 fixed header; RFC 3550 §5.1; RFC 3551 Table 5 (MP2T); RFC 3551 §4.5 / RFC 2250 §2, 90 kHz | `internal/live/rtp_live_test.go` (live), `internal/ingest/rtp_test.go`, `internal/ingest/composite_test.go` |
| KI.S7 | `internal/demux/es/ac3.go` | `ac3SamplesPerBlock` = `256`, `ac3HeaderLen` = `8`, `maxAC3BSID` = `8`, `minEAC3BSID` = `11`, `maxEAC3BSID` = `16`, `maxDec3DataRate` = `1<<13 - 1` | ETSI TS 102 366 §4.1: 256 samples per audio block; ETSI TS 102 366 §4.4.1/§E.1.2: the fields read reach bit 58, so 8 bytes; ETSI TS 102 366 §4.4.2.3 / Annex E (bsid ≤ 8 AC-3, 11..16 E-AC-3), Annex F.6 (dec3 data_rate, 13 bits) | `internal/demux/es/ac3_test.go`, `internal/demux/codeccapture_test.go` |
| KI.S8 | `internal/demux/es/adts.go` | `adtsHeaderLen` = `7`, `adtsHeaderCRCLen` = `9`, `samplesPerBlock` = `1024` | ISO/IEC 14496-3 §1.A.3.2: 56-bit fixed+variable header, +16-bit crc_check; ISO/IEC 14496-3 §4.5.2: 1024 samples per raw data block | `internal/demux/es/es_test.go` |
| KI.S9 | `internal/demux/es/adts.go` | `mpegTSTimescale` = `90000` | ISO/IEC 13818-1 §2.4.2.2, 90 kHz | `internal/demux/es/es_test.go` |
| KI.S10 | `internal/demux/es/avc.go` | `nalSliceIDR` = `5`, `nalSEI` = `6`, `nalSPS` = `7`, `nalPPS` = `8` | ITU-T H.264 Table 7-1 | `internal/demux/es/es_test.go` |
| KI.S11 | `internal/demux/es/avc.go` | `lengthPrefix` = `4` | ISO/IEC 14496-15 §5.3.2.1: lengthSizeMinusOne = 3, 4-byte lengths | `internal/demux/es/es_test.go` |
| KI.S12 | `internal/demux/es/hevc.go` | `hevcNALIRAPFirst` = `16`, `hevcNALIRAPLast` = `23`, `hevcNALVPS` = `32`, `hevcNALSPS` = `33`, `hevcNALPPS` = `34` | ITU-T H.265 Table 7-1 (BLA_W_LP 16 .. RSV_IRAP_VCL23 23; VPS 32, SPS 33, PPS 34) | `internal/demux/es/hevc_test.go` |
| KI.S13 | `internal/demux/es/hevc.go` | `hevcNALSEIPrefix` = `39` | ITU-T H.265 Table 7-1: PREFIX_SEI_NUT 39 | `internal/demux/es/hevc_test.go` |
| KI.S14 | `internal/demux/es/sps.go` | `maxRefFramesInPicOrderCntCycle` = `255` | ITU-T H.264 §7.4.2.1.1: num_ref_frames_in_pic_order_cnt_cycle 0..255 | `internal/demux/es/es_test.go` |
| KI.S15 | `internal/demux/pes/pes.go` | `ptsWrap` = `int64(1) << 33` | ISO/IEC 13818-1 §2.4.3.7: 33-bit PTS/DTS | `internal/demux/pes/pes_test.go` |
| KI.S16 | `internal/demux/psi/dvbtext.go` | `emphasisOn` = `0x86`, `emphasisOff` = `0x87`, `crlf` = `0x8A` | ETSI EN 300 468 Annex A.1, Table A.1 (0x86/0x87 emphasis, 0x8A CR/LF) | `internal/demux/psi/dvbtext_test.go` |
| KI.S17 | `internal/demux/psi/eit.go` | `EITPID` = `0x12` | ETSI EN 300 468 §5.1.3 Table 1: PID 0x0012 | `internal/demux/serviceinfo_test.go` |
| KI.S18 | `internal/demux/psi/eit.go` | `tableIDEITPFActual` = `0x4E`, `tableIDEITPFOther` = `0x4F`, `descriptorTagShortEvent` = `0x4D`, `eitFixedLen` = `14`, `eventEntryLen` = `12` | ETSI EN 300 468 §5.1.3 Table 2: 0x4E, 0x4F; ETSI EN 300 468 §6.2.37, Table 12: 0x4D; ETSI EN 300 468 §5.2.4: 14 bytes of fixed fields before the event loop; ETSI EN 300 468 §5.2.4: 12 bytes per event before its descriptors | `internal/demux/serviceinfo_test.go`, `internal/demux/psi/eit_test.go` |
| KI.S19 | `internal/demux/psi/psi.go` | `PATPID` = `0`, `sectionHeaderLen` = `3` | ISO/IEC 13818-1 §2.4.4.4-§2.4.4.5: PAT on PID 0x0000, 3-byte prefix, section_length ≤ 1021 | none |
| KI.S20 | `internal/demux/psi/psi.go` | `minSectionLen` = `9`, `tableIDPAT` = `0x00`, `tableIDPMT` = `0x02` | ISO/IEC 13818-1 §2.4.4.5 / §2.4.4.8: 5 bytes after section_length plus a 4-byte CRC_32; ISO/IEC 13818-1 Table 2-31: 0x00, 0x02 | `internal/demux/psi/psi_test.go` |
| KI.S21 | `internal/demux/psi/psi.go` | `pmtFixedLen` = `12` | ISO/IEC 13818-1 §2.4.4.8: 12 bytes before the program-info descriptors | `internal/demux/psi/psi_test.go` |
| KI.S22 | `internal/demux/psi/sdt.go` | `SDTPID` = `0x11` | ETSI EN 300 468 §5.1.3 Table 1: 0x0011 | `internal/demux/serviceinfo_test.go` |
| KI.S23 | `internal/demux/psi/sdt.go` | `tableIDSDTActual` = `0x42`, `tableIDSDTOther` = `0x46` | ETSI EN 300 468 §5.1.3 Table 2: 0x42, 0x46 | `internal/demux/serviceinfo_test.go` |
| KI.S24 | `internal/demux/psi/sdt.go` | `descriptorTagService` = `0x48`, `sdtFixedLen` = `11`, `serviceEntryLen` = `5` | ETSI EN 300 468 §6.2.33: 0x48; ETSI EN 300 468 §5.2.3: 11 bytes before the service loop; ETSI EN 300 468 §5.2.3: 5 bytes per service before its descriptors | `internal/demux/psi/sdt_test.go` |
| KI.S25 | `internal/demux/session.go` | `syncByte` = `0x47` | ISO/IEC 13818-1 §2.4.3.3: sync_byte 0x47 | `internal/live/smoke_live_test.go` |
| KI.S26 | `internal/demux/session.go` | `pcrWrap` = `int64(1) << 33 * 300` | ISO/IEC 13818-1 §2.4.2.2: 33-bit PCR base × 300 on the 27 MHz clock | `internal/demux/muxdelay_test.go` |
| KI.S27 | `internal/demux/streamtype.go` | `typeMPEG2Video` = `0x02`, `typeMPEG1Audio` = `0x03`, `typeMPEG2Audio` = `0x04`, `typePrivateSect` = `0x05`, `typePrivatePES` = `0x06`, `typeAACADTS` = `0x0F`, `typeAACLATM` = `0x11`, `typeAVC` = `0x1B`, `typeHEVC` = `0x24`, `typeSCTE35` = `0x86`, `typeSMPTE2038` = `0xC4`, `typeAC3ATSC` = `0x81`, `typeEAC3ATSC` = `0x87`, `descriptorAC3` = `0x6A`, `descriptorEAC3` = `0x7A`, `descriptorTTX` = `0x56`, `descriptorDVBSub` = `0x59` | ISO/IEC 13818-1 Table 2-34; ATSC A/52 Annex A (0x81, 0x87); ETSI EN 300 468 §6.1 Table 12 (0x56, 0x59, 0x6A, 0x7A); ANSI/SCTE 35 (0x86); SMPTE ST 2038 (0xC4) | `internal/demux/session_test.go` |
| KI.S28 | `internal/demux/streamtype.go` | `descriptorRegistration` = `0x05`, `descriptorDVBExtension` = `0x7F`, `extensionAC4` = `0x15` | ISO/IEC 13818-1 §2.6.8: registration_descriptor tag 5; ETSI EN 300 468 §6.2.16 (extension_descriptor 0x7F) and Table 109 / Annex D (AC-4 descriptor, tag_extension 0x15) | `internal/demux/session_test.go` |
| KI.S29 | `internal/paramsets/paramsets.go` | `maxHRDCpbCount` = `31` | ISO/IEC 14496-10 E.2.2: cpb_cnt_minus1 is in [0, 31] | `internal/paramsets/bounds_test.go` |
| KI.S30 | `internal/paramsets/paramsets.go` | `AACLCObjectType` = `2`, `MaxAACSampleEntryRate` = `1<<16 - 1` | 14496-3 object type 2; 14496-12 §12.2.3.2: the integer sample rate is 16 bits | `internal/paramsets/paramsets_test.go`, `internal/paramsets/bounds_test.go` |
| KI.S31 | `internal/paramsets/paramsets.go` | `unspecifiedCICP` = `2` | H.264 E.2.1 and H.265 E.3.1: the three fields are inferred to be 2 when colour_description_present_flag is 0 | `internal/paramsets/paramsets_test.go` |
| KI.S32 | `internal/paramsets/paramsets.go` | `TransferPQ` = `16`, `TransferHLG` = `18` | H.273 Table 3 | `internal/paramsets/paramsets_test.go` |
| KI.S33 | `internal/demux/psi/psi.go` | `SpliceTableID` = `0xFC` | SCTE 35: the splice_info_section's table_id | `internal/demux/cue_test.go` |
| KI.S34 | `internal/ads/section.go` | `commandInsert` = `0x05`, `commandTimeSignal` = `0x06`, `headerLen` = `14`, `crcLen` = `4`, `lengthUnstated` = `0xFFF`, `segmentationTag` = `0x02`, `identifierCUEI` = `"CUEI"` | SCTE 35: the splice_info_section and its segmentation_descriptor | `internal/ads/ads_test.go`, on sections TSDuck built |
| KI.S35 | `internal/ads/section.go`, `breaks.go` | `PTSWrap` = `1 << 33`, `ticksPerSecond` = `90000`, `longest` = `PTSWrap / ticksPerSecond` s | ISO/IEC 13818-1: a PTS is 33 bits at 90 kHz, and SCTE 35 counts splice times and durations the same way | `internal/ads/ads_test.go` |

## KT. Timing

`internal/timing`: the grid, the anchor and the pacing stage.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KT.1 | `maxGOPSteps` | `internal/timing/cadence.go` | `8` | **RATIFIED.** The steps a cadence may take before it locks. | `internal/timing/pinnedvalues_test.go` |
| KT.2 | `maxRateSteps` | `internal/timing/framerate.go` | `60` | **RATIFIED.** "The cost of admitting a feed whose timestamps cannot state its rate exactly". | `internal/timing/ratenaming_test.go` |
| KT.3 | inline | `internal/timing/grid.go` (`framesPerChunk`) | `time.Second` | **DERIVED.** Unit conversion: chunk ns × Num / (Den × 1e9). | `internal/timing/grid_test.go` |
| KT.4 | inline | `internal/timing/grid.go` (`SegmentHoldsWholeNanoseconds`) | `time.Second` | **DERIVED.** Unit conversion: Timescale / gcd(Timescale, 1e9) is the tick count that is a whole number of nanoseconds. | `internal/timing/grid_test.go` |
| KT.5 | inline | `internal/timing/grid.go` (`segmentStep`) | `time.Second` | **DERIVED.** Same unit conversion as KT.4. | `internal/timing/grid_test.go` |
| KT.6 | inline | `internal/timing/grid.go` (`nanosToTicks`) | `time.Second` | **DERIVED.** Whole seconds split off to avoid int64 overflow; 1e9 ns per second. | `internal/timing/grid_test.go` |
| KT.7 | inline | `internal/timing/grid.go` (`nanosToTicks`) | `time.Second` | **DERIVED.** Same conversion, the sub-second remainder. | `internal/timing/grid_test.go` |
| KT.8 | inline | `internal/timing/grid.go` (`nanosToTicks`) | `time.Second` | **DERIVED.** Same conversion, the remainder's scaling. | `internal/timing/grid_test.go` |
| KT.9 | inline | `internal/timing/grid.go` (`ticksToNanos`) | `time.Second` | **DERIVED.** The inverse conversion, whole seconds (first of two literals on the line). | `internal/timing/grid_test.go` |
| KT.10 | inline | `internal/timing/grid.go` (`ticksToNanos`) | `time.Second` | **DERIVED.** The inverse conversion, the remainder's scaling (second literal on the line). | `internal/timing/grid_test.go` |
| KT.11 | inline | `internal/timing/lostafter.go` (`LostAfter`) | `time.Second` | **DERIVED.** One frame interval = Den/Num s, in ns. A track is never lost before two of them. | `internal/timing/pacelost_test.go` |
| KT.12 | `OpenBound` | `internal/timing/projection.go` | `int64(math.MaxInt64)` | **DERIVED.** Sentinel: the largest int64, above every position. | none |
| KT.13 | `DeadlineGraceSegments` | `internal/timing/projection.go` | `int64(2)` | **DERIVED.** One segment of lateness plus ADR-0002's snap residual (≤ one segment), projection.go; three files meet at it (packager backstop, MissingSegments, fill). | `internal/timing/window_test.go` |
| KT.14 | `SheetTiles` | `internal/timing/projection.go` | `3` | **DECIDED** 2026-09-30 (ADR-0010): a 3×1 sheet. internal/preview/sheet.go aliases the constant rather than restating it. | `internal/timing/window_test.go` |
| KT.15 | `audioFrameLCM` | `internal/timing/ratenaming.go` | `3072` | **DERIVED.** lcm(1024, 1536) = 3072, so audio frames per picture sum in integers. Written as a literal rather than computed from the two. | `internal/timing/ratenaming_test.go` |
| KT.16 | `remapNoteEvery` | `internal/timing/reanchor.go` | `10 * time.Second` | **RATIFIED.** How often a re-mapping track's WARN repeats. One audio-only feed whose track re-mapped every eight units logged 12,147 lines in three minutes without a limit. | none |
| KT.17 | `maxTrackAnchorAVSkew` | `internal/timing/reanchor.go` | `20 * time.Millisecond` | **DERIVED.** Half of EBU R37's tighter side (audio 40 ms early), reanchor.go. | `internal/timing/pinnedvalues_test.go` |
| KT.18 | inline | `internal/timing/residual.go` (`sigma`) | `time.Second` | **DERIVED.** Unit conversion: σ in seconds × 1e9 ns. | `internal/timing/residual_test.go` |
| KT.19 | `noiseWeight` | `internal/timing/residual.go` | `256` | **DECIDED.** The EWMA weight of the noise estimator is 1/256, about ten seconds of frames at 25 fps. It is the weight the estimator's figures were measured with: 0 on a clean feed, 0.38 ms on OBS at 59.94 fps, 0.036 ms on a camera. | `internal/timing/pinnedvalues_test.go` |
| KT.20 | inline | `internal/timing/residual.go` (`residual`) | `time.Second` | **DERIVED.** Unit conversion: ticks / (timescale²) → ns. | `internal/timing/residual_test.go` |
| KT.21 | inline | `internal/timing/residual.go` (`halfFrame`) | `time.Second` | **DERIVED.** Unit conversion: frame ticks × 1e9 / (2 × timescale). | `internal/timing/residual_test.go` |
| KT.22 | fallback `o.SourceTimescale` | `internal/timing/stage.go` (`newStage`) | `MPEG2TSTimescale` | **DUP.** The default is the named const (stage.go). internal/channel/stages.go restates it in sourceTimescale, which never returns 0, so in production this fallback never fires. The channel's copy is the redundant one. | `internal/timing/stage_test.go` |
| KT.23 | `defaultPlausibilityTolerance` | `internal/timing/stage.go` | `60 * time.Second` | **RATIFIED.** "Two orders of magnitude past ordinary jitter". | `internal/timing/pinnedvalues_test.go`, `internal/timing/clampalert_test.go` |
| KT.24 | `DefaultMaxHeld` | `internal/timing/stage.go` | `512` | **RATIFIED.** "Generous against interleaving and tight against amplification". The refusal it drives, `rate-naming-past-held`, was decided 2026-11-11. | `internal/config/ratenaming_test.go` |
| KT.25 | `defaultMaxSuspect` | `internal/timing/stage.go` | `256` | **RATIFIED.** Only the floor of `suspectBound`, max(256, ⌈rate·2d⌉ + debounce) (`internal/timing/evidence.go`). | none |
| KT.26 | `defaultMaxLead` | `internal/timing/stage.go` | `30 * time.Second` | **RATIFIED.** An order of magnitude over a contribution feed's lead. | `internal/timing/defaultlead_test.go` |
| KT.27 | `defaultMaxPaced` | `internal/timing/stage.go` | ⌈maxLead × `fastestUnitRate`⌉ + 1, with `fastestUnitRate` = 48000/256: 5626 at the default 30 s lead | **DERIVED.** The count bound follows the duration bound, so the duration bound always meets a legal feed first; the fastest unit rate is E-AC-3 at 48 kHz with 256 samples a unit. A fixed 4096 would refuse a legal E-AC-3 track about 22 s ahead by count. | `internal/timing/pace_test.go` |
| KT.28 | inline | `internal/timing/ticker.go` (`awaitTaken`) | `time.Millisecond` | **DUP.** Same value and role as internal/testsupport/goroutines.go DefaultPollInterval, which this package cannot import. Any value up to the SettleTicks timeout is equivalent. | none |
| KT.29 | inline | `internal/timing/window.go` (`MinimumThumbnailWindow`) | `time.Second` | **DERIVED.** A GridConfig in nanoseconds (Timescale 1e9, SegmentDuration = d in ns) so SheetSpan can be read off d. | `internal/timing/window_test.go` |
| KT.30 | `maxPendingCues` | `internal/timing/cue.go` | `16` | **DUP.** The demuxer's bound (KI.57), for the cues of units the stage drops. | `internal/timing/cue_test.go` |

### KT, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KT.S1 | `internal/timing/grid.go` | `VideoTimescale` = `240000`, `AudioTimescale` = `48000` | REQUIREMENTS.md TIME-2 "Video timescale = 240000"; REQUIREMENTS.md TIME-2 "Audio keeps its own 48000 timescale" | `internal/timing/grid_test.go`, `internal/channel/sink_test.go` |
| KT.S2 | `internal/timing/grid.go` | `timestampQuantisation` = `time.Millisecond` | FLV and Enhanced RTMP timestamps are milliseconds (FLV E.4.1) | `internal/timing/rate_test.go` |
| KT.S3 | `internal/timing/projection.go` (`TargetDuration`) | inline = `time.Second` | RFC 8216 §4.4.3.1: EXT-X-TARGETDURATION is a decimal-integer of seconds; a floor of one keeps it non-zero | `internal/timing/targetduration_test.go` |
| KT.S4 | `internal/timing/ratenaming.go` | `ac3FrameSamples` = `1536` | ATSC A/52: an AC-3 frame is 1536 samples | `internal/timing/ratenaming_test.go` |
| KT.S5 | `internal/timing/ratenaming.go` | `aacFrameSamples` = `1024` | ISO/IEC 14496-3: an AAC-LC frame is 1024 samples | `internal/timing/ratenaming_test.go` |
| KT.S6 | `internal/timing/stage.go` | `MPEG2TSTimescale` = `90000`, `FLVTimescale` = `1000`, `ptsWrap` = `1 << 33` | ISO/IEC 13818-1 90 kHz, REQUIREMENTS.md DEMUX-4; FLV E.4.1 millisecond timestamps; 33-bit PTS (ISO/IEC 13818-1; REQUIREMENTS.md DEMUX-4) | `internal/timing/stage_test.go`, `internal/timing/pinnedvalues_test.go`, `internal/channel/unwrapdomain_test.go` |

## KC. Channel

`internal/channel`: the sink, the stages and a channel's stop.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KC.1 | `sapMissesForDefect` | `internal/channel/defect.go` | `3` | **DERIVED.** Formula in defect.go: two consecutive misses are one boundary-straddling event, three is the first count that cannot be one. Visible: the channel is STOPPED with hub.ErrPermanentDefect and the reason "does not begin on a random access point" (defect.go). | `internal/channel/segmentstart_test.go` |
| KC.2 | `firstInitVersion` | `internal/channel/generation.go` | `1` | **DERIVED.** The first of TIME-6's per-Configuration init versions. | `internal/channel/sink_test.go` |
| KC.3 | `firstInterval` | `internal/channel/generation.go` | `1` | **DUP.** Authority: pkg/api's 0-means-none (pkg/api/timinglock.go), restated as the same named const at internal/output/writer.go, which applies the same `max(firstInterval, …)` (writer.go; here generation.go). Two copies of one rule in two packages; a change to one alone would desync the writer's and the generation's numbering. | `internal/channel/sink_test.go` |
| KC.4 | `unoccupied` | `internal/channel/generation.go` | `int64(math.MinInt64)` | **DERIVED.** Sentinel below every representable grid position (TIME-1 counts from the epoch, so negative positions are real; generation.go). Internal; nothing outside sees it. | none |
| KC.5 | `missingLag` | `internal/channel/presence.go` | `2` | **DERIVED.** Formula in presence.go: one segment of interleave is TIME-4's normal state, so two (a whole segment produced elsewhere) is the first lag interleaving cannot explain. Counting it in deliveries was decided 2026-10-22 (ADR-0015). | `internal/channel/granular_test.go`, `internal/channel/pulleddelivery_test.go` |
| KC.6 | `granularLag` | `internal/channel/presence.go` | `1` | **DERIVED.** One whole delivery of arrival skew a segment-granular input adds (presence.go). | `internal/channel/granular_test.go` |
| KC.7 | inline | `internal/channel/sink.go` (`gridDuration`) | `time.Second` | **DERIVED.** Unit conversion, nanoseconds per second: d in ns × VideoTimescale / 1e9 = d in ticks. | `internal/channel/sink_test.go` |
| KC.8 | `maxObservationUnits` | `internal/channel/sink.go` | ⌈Σ declared tracks' `timing.UnitRate` × (start grace + d, plus the window when any input is hls-pull)⌉: 2850 at d = 2 s for one 50 fps video and one audio track | **DERIVED.** What the declared tracks carry over the start grace and one segment more, so a stream at its own pace meets the grace first at every d. For a channel with an hls-pull input the span adds the window, the extent of a resumed catch-up; the reader's playlist cap of W/d + 3 then bounds such a channel's hold. A fixed 4096 would fire before the grace on a ladder at d = 6 s. | `internal/channel/observationbound_test.go` |
| KC.9 | `startGraceSegments` | `internal/channel/sink.go` | `5` | **RATIFIED.** Five segments of start grace before a missing track or parameter set is filled. | none |
| KC.10 | `refusalAnnounceEvery` | `internal/channel/stages.go` | `time.Minute` | **RATIFIED.** A rate limit rather than once per process. internal/ingest's refusal log uses the same value (KI.43), and the runbook states "at most once a minute". | `internal/channel/stages_test.go` |
| KC.11 | playlistEntries' stand-in for an unread d | `internal/channel/stages.go` (`playlistEntries`); `timing.MinSegmentDuration`, `internal/timing/window.go` | `timing.MinSegmentDuration` = 1 s | **DUP.** The loader's 1 s floor on segmentDuration, exported from `internal/timing` (KN.10). Reached in production: an hls-pull channel's first read, before d is resolved, bounds the playlist at window/1 s + 3 segments. | `internal/channel/stages_test.go`, `cmd/open-origin/firstreadbound_test.go` |
| KC.12 | `noBoundary` | `internal/channel/stop.go` | `math.MinInt64` | **DERIVED.** Below every real position. -1 would not do: it is a real grid position, since an anchor before the epoch sits below zero, as `unoccupied` and `noNextUnit` also assume. | `internal/channel/stop_test.go` |
| KC.13 | `maxRecentCues` | `internal/channel/cue.go` | `64` | **DECIDED** 2026-12-31 as a memory bound: the logged cues a new one is compared with. A break is two and a sender repeats a cue within seconds, so it is many breaks back. | none |

### KC, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KC.S1 | `internal/channel/gen.go` | `sourceTimescale` = `90000` | ISO/IEC 13818-1 90 kHz system clock (DEMUX-4) | none |

## KP. Packaging and output

`internal/packager`, `internal/hls`, `internal/dash`, `internal/output` and `internal/preview`.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KP.1 | `announcedUpdateDivisor` | `internal/dash/number.go` | `4` | **RATIFIED.** A quarter, so a client reloads four times inside the boundary segment. | `internal/dash/announcement_test.go` |
| KP.2 | `adoptionRefreshes` | `internal/dash/number.go` | `int64(2)` | **RATIFIED.** Two refreshes either side of a handover. | `internal/dash/announcement_test.go` |
| KP.3 | `acmeObtainTimeout` | `internal/output/acme.go` | `2 * time.Minute` | **RATIFIED.** An HTTP-01 round trip under load. | none |
| KP.4 | `maxSegmentBytes` | `internal/output/origin.go` | `math.MaxInt64` | **DERIVED.** The "read until EOF" idiom: the store's EOF ends the read first, so no number is chosen. | none |
| KP.5 | `holdPoll` | `internal/output/origin.go` | `100 * time.Millisecond` | **RATIFIED.** Up to 100 ms added to a held manifest answer; it also sets the render rate. | none |
| KP.6 | `holdBound` | `internal/output/origin.go` | d + d/2 + the run's chunkDuration (zero for a row that states none): 3.5 s at d = 2 s and the default 500 ms chunk | **DERIVED.** d for the first segment to end on the grid, d/2 for the sink's deadline poll, then one chunkDuration for packaging and publishing the watermark, read from the run's ConfigurationOpened row. | `internal/output/hold_test.go` |
| KP.7 | `maxHolds` | `internal/output/origin.go` | `1024` | **RATIFIED.** A refusal limit; past it a request gets an immediate nothing-listed 404 and counts `manifest_holds_total{outcome="refused"}`; ~0.3 core is the comment's sizing note. | none |
| KP.8 | `firstInterval` | `internal/output/writer.go` | `1` | **DERIVED.** 0 means "no interval open" (pkg/api/timinglock.go, HasInterval is IntervalID != 0), so the first real ID is 1. | `internal/output/reanchor_test.go` |
| KP.9 | `noNextUnit` | `internal/packager/fragment.go` | `math.MinInt64` | **DERIVED.** The smallest int64, below any signed grid presentation. A stream anchored before the epoch has negative presentations (fragment.go). | none |
| KP.10 | emitHeld's duration with no measured cadence | `internal/packager/fragment.go` (`emitHeld`, `declaredFrame`) | one declared frame (video: the grid's FrameRate; audio: the codec's frame, AAC-LC 1024, AC-3 6 × 256, E-AC-3 blocks × 256), then 1 as a guard no accepted codec or grid reaches | **DERIVED** from the codecs' specs. The track's own declared frame, since an invented 1-tick duration would reach the trun and GEN-8's segEnd. The grid's FrameRate stands for the SPS's rate, which the node never reads. | `internal/packager/declaredframe_test.go` |
| KP.11 | `defaultTrackID` | `internal/packager/fragment.go` | `1` | **DUP.** The authority is mp4ff's AddEmptyTrack, which numbers the init's single trak 1 (init.go). The tfhd (14496-12 §8.8.7) must name that track. | `internal/packager/fragment_test.go` |
| KP.12 | `noSegment` | `internal/packager/fragment.go` | `math.MinInt64` | **DERIVED.** Below every real position, for the reason on `noBoundary` (KC.12). | `internal/packager/handover_test.go` |
| KP.13 | `DeadlineBackstop` | `internal/packager/fragment.go` | ⌈window / d⌉ overdue positions per check: 30 at the defaults; a zero window resolves every overdue position | **DERIVED.** The positions the channel's window holds; a backlog past the window is a caller that stopped polling for longer than anything the channel still lists. | `internal/packager/backstop_test.go` |
| KP.14 | conceal's lost-head step with no cadence | `internal/packager/gop.go` (`conceal`) | one declared frame, then 1 as a guard | **DERIVED** from the codecs' specs, as KP.10. | `internal/packager/declaredframe_test.go` |
| KP.15 | `nalLengthPrefix` | `internal/packager/init.go` | `4` | **DUP.** The authority is internal/demux/es/avc.go (ISO/IEC 14496-15 lengthSizeMinusOne = 3). The product only uses it as a capacity hint (init.go). The written width is AppendUint32's 4 (init.go), so product bytes would not move under a mutation. | `internal/packager/carriage_test.go` |
| KP.16 | `daemonProbeTimeout` | `internal/packager/oracle.go` | `10 * time.Second` | Tooling choice: how long the oracle target waits for Docker. | none |
| KP.17 | `maxAccessUnitNALUs` | `internal/preview/budget.go` | HEVC 699 (600 + 16 + 16 + 64 + 3); AVC MaxPixels/256 + 291: 35107 at the default 4096×2176 | **DERIVED** from the specs' limits. HEVC's MaxSliceSegmentsPerPicture (600 at level 6.x, H.265 Annex A) plus 16 VPS, 16 SPS, 64 PPS and three end-of-sequence, end-of-bitstream and AUD units; AVC one slice per 16×16 macroblock of a MaxPixels picture plus 32 SPS and 256 PPS (H.264 7.4.2.1.1, 7.4.2.2) and the same three. | `internal/preview/decoder_test.go` |
| KP.18 | `maxCodedDimension` | `internal/preview/budget.go` | `16384` | **DERIVED.** The side of preview.cue's `<=(16384 * 16384)` ceiling on maxPixels, so the product of two admitted sides cannot wrap. | `internal/preview/limits_test.go` |
| KP.19 | inline | `internal/preview/decoder.go` (`hardened`) | `time.Millisecond` | **DERIVED.** The unit is the histogram's name: `open_origin_preview_decode_duration_milliseconds` (decoder.go; the runbook). | none |
| KP.20 | `jpegQuality` | `internal/preview/jpeg.go` | `80` | **RATIFIED.** Chroma detail at about 70 kB a 1080p picture. | `internal/preview/golden_test.go` |
| KP.21 | `tileWidth` | `internal/preview/scale.go` | `320` | **DECIDED** 2026-09-30 (ADR-0010). The user guide says 320 px. internal/dash/thumbnail.go and internal/channel/thumbnail.go read it through TileSize. | `internal/preview/image_test.go` |

### KP, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KP.S1 | `internal/hls/media.go` | `mediaPlaylistVersion` = `6` | RFC 8216bis §8: EXT-X-MAP in a playlist that is not I-frames-only needs version 6 | `internal/hls/media_test.go`, `internal/hls/iframe_test.go` |
| KP.S2 | `internal/output/writer.go` (`perSecond`) | inline = `time.Second` | RFC 8216bis §4.4.6.2: BANDWIDTH and AVERAGE-BANDWIDTH are bits per second | `internal/output/bitrate_test.go` |
| KP.S3 | `internal/packager/fragment.go` (`producerReference`) | inline = `time.Second` | RFC 5905 NTP 32.32 timestamp: the sub-second part is taken over nanoseconds per second before the floor to 2^-32 s | `internal/packager/prft_test.go` |
| KP.S4 | `internal/packager/init.go` | `audioSampleSize` = `16` | ISO/IEC 14496-12 §12.2.3.2 AudioSampleEntry: the samplesize field is 16 | `internal/packager/fragment_test.go` |
| KP.S5 | `internal/preview/budget.go` | `maxTileColumns` = `20`, `maxTileRows` = `22` | H.265 Annex A general tier and level limits, levels 6–6.2: MaxTileCols 20; H.265 Annex A, levels 6–6.2: MaxTileRows 22 | none |
| KP.S6 | `internal/preview/budget.go` | `maxRefFramesInPicOrderCntCycle` = `255` | H.264 7.4.2.1.1: num_ref_frames_in_pic_order_cnt_cycle is in 0..255 | `internal/preview/poccycle_test.go` |

## KS. Store, timeline and filler

`internal/store`, `internal/timeline` and `internal/slate`.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KS.1 | `schemaVersion` | `internal/timeline/database.go` | `3` | **DERIVED.** The format's revision count: version 2 added IntervalDriftMeasured, version 3 SpliceCue (database.go). | `internal/timeline/database_test.go` |
| KS.2 | `watcherBuffer` | `internal/timeline/inproc.go` | `64` | **RATIFIED.** A burst can reach it (one resume appended about 65 rows), and a watcher it disconnects is designed to recover through WatchRecordsFrom. | none |
| KS.3 | `textBlock` | `internal/slate/appearance.go` | `8` | **DERIVED.** Not a spec field: it is hi264's 2x font cell (yuv.GridToPlaneGridBS at appearance.go), half the 16-sample macroblock. | `internal/slate/avc_test.go` |
| KS.4 | `clockCeiling` | `internal/slate/appearance.go` | `100*time.Hour - time.Second` | **DERIVED.** The largest HH:MM:SS with two-digit hours, which keeps the overlay a fixed width (appearance.go). It is visible on the slate. | `internal/slate/clockceiling_test.go` |
| KS.5 | `lengthPrefix` | `internal/slate/avc.go` | `4` | **DUP.** The authority is internal/demux/es/avc.go (14496-15 lengthSizeMinusOne = 3). The product uses it only as a capacity hint (avc.go, timecode.go). The written width is AppendUint32's (avc.go), so the bytes would not move under a mutation. | `internal/slate/hevc_test.go`, `internal/slate/lengthprefix_test.go` |
| KS.6 | `globalGain` | `internal/slate/gen.go` | `128` | Tooling choice: global_gain is a free field, chosen so the bytes look like a coded frame; the frame decodes to silence either way. | `make silence-check` |
| KS.7 | `derivedSeconds` | `internal/slate/gen_dolby.go` | `2` | Tooling choice: a length only the generator uses ("long enough … short enough"). | none |
| KS.8 | `primingFrames` | `internal/slate/gen_dolby.go` | `1` | **DERIVED.** ceil(encoder delay / 1536): the AC-3 encoder's MDCT lookahead fits in one syncframe (gen_dolby.go). | none |
| KS.9 | `ctu` | `internal/slate/hevc.go` | `16` | **DERIVED.** Not a spec value: H.265 §7.4.3.2.1 allows 16, 32 or 64. 16 is hi265's restriction for its pattern encoder (hevc.go). | `internal/slate/coldstart_hevc_test.go` |
| KS.10 | `tfraNumberSize` | `internal/store/mfra.go` | `3` | **DERIVED.** ISO/IEC 14496-12 §8.8.10 encodes length_size_of_*_num as bytes − 1. Four-byte numbers were chosen so Put can charge the quota before encoding (mfra.go). | `internal/store/spill_test.go` |
| KS.11 | `hotTailPartitions` | `internal/store/partition.go` | `2` | **DERIVED.** The partition being written plus the previous one, whose last segment spills after the next segment opens (partition.go). | `internal/store/spill_test.go` |
| KS.12 | `MinPartitionDuration` | `internal/store/partition.go` | 10 s | **RATIFIED.** At the default d of 2 s it already meets ADR-0009's "audio must not use a long pack" for every track class. ADR-0009 sets no figure, only a ceiling of "not an hour"; a shorter partition costs more packs for a shorter eviction cadence. | `internal/store/partition_test.go` |
| KS.13 | `packMagicV2` | `internal/store/spill.go` | `0x32_4b_43_41_50_58_4c_46` | **DERIVED.** ASCII "FLXPACK2" read little-endian: the pack format's own version tag. ADR-0009 keeps the footer bespoke. | `internal/store/recover_test.go` |
| KS.14 | `packMagicV1` | `internal/store/spill.go` | `0x31_4b_43_41_50_58_4c_46` | **DERIVED.** ASCII "FLXPACK1" read little-endian. | `internal/store/mfra_test.go` |
| KS.15 | `packEntrySize` | `internal/store/spill.go` | `24` | **DERIVED.** Seg, offset and length as int64: 3 × 8. | `internal/store/recover_test.go` |
| KS.16 | `packFooterSize` | `internal/store/spill.go` | `24` | **DERIVED.** Magic 8 + entries 4 + indexCRC 4 + indexOffset 8. | `internal/store/recover_test.go` |
| KS.17 | `packMarkerSize` | `internal/store/spill.go` | `packFreeHeaderSize + 20` | **DERIVED.** Free header 8 + seg 8 + length 8 + CRC32C 4 = 28 (spill.go). | `internal/store/recover_test.go` |
| KS.18 | `spillFileMode` | `internal/store/spill.go` | `0o644` | **RATIFIED.** An operator can `ls` and hexdump a pack without sudo. | `internal/store/spillmodes_test.go` |
| KS.19 | `spillDirMode` | `internal/store/spill.go` | `0o755` | **RATIFIED.** As spillFileMode. | `internal/store/spillmodes_test.go` |
| KS.20 | `packMagic` | `internal/store/spill.go` | `0x33_4b_43_41_50_58_4c_46` | **DERIVED.** ASCII "FLXPACK3" read little-endian. No live lane would catch a change, because the restart lanes run one build on both sides. | `internal/store/recover_test.go` |

### KS, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KS.S1 | `internal/slate/aac.go` | `samplesPerFrame` = `1024` | ISO/IEC 14496-3 GASpecificConfig with frameLengthFlag 0: an AAC-LC frame is 1024 samples (2048 with SBR) | `internal/slate/aac_test.go` |
| KS.S2 | `internal/slate/avc.go` | `macroblock` = `16`, `deblockOn` = `0` | H.264 §6.3: a macroblock is 16×16 luma samples; H.264 §7.4.3: disable_deblocking_filter_idc is inferred to be 0 when absent, so 0 means the same whether written or not | `internal/slate/avc_test.go` |
| KS.S3 | `internal/slate/gen.go` | `idSCE` = `0x0`, `idCPE` = `0x1`, `idEND` = `0x7` | ISO/IEC 14496-3 Table 4.71, as cited at gen.go; 14496-3 Table 4.71: ID_CPE; 14496-3 Table 4.71: ID_END | `make silence-check` |
| KS.S4 | `internal/slate/gen_dolby.go` | `ac3SamplesPerBlock` = `256`, `ac3SyncframeBlocks` = `6` | ATSC A/52: 256 samples per audio block; ATSC A/52: an AC-3 syncframe is 6 blocks | none |
| KS.S5 | `internal/slate/timecode.go` | `maxNFrames` = `511` | ISO/IEC 23008-2 D.2.27: n_frames is 9 bits | `internal/slate/timecode_test.go` |
| KS.S6 | `internal/slate/timecode.go` | `dropFrameDenominator` = `1001` | SMPTE ST 12-1: drop-frame applies to 30000/1001 and 60000/1001 only | `internal/slate/timecode_test.go` |
| KS.S7 | `internal/store/mfra.go` | `mfraHeaderSize` = `8`, `mfroSize` = `16`, `tfraHeaderSize` = `24`, `tfraEntrySize` = `28` | ISO/IEC 14496-12 §4.2 box header (size, type) of the mfra (§8.8.9); §8.8.11 mfro: a 12-byte full-box header plus 4-byte parent_size; §8.8.10 tfra version 1: box header 8 + version/flags 4 + track_ID 4 + reserved/length sizes 4 + number_of_entry 4; §8.8.10 version-1 entry: time 8 + moof_offset 8 + three 4-byte numbers | `internal/store/spill_test.go`, `internal/store/recover_test.go` |
| KS.S8 | `internal/store/spill.go` | `packFreeHeaderSize` = `8` | 14496-12 §4.2 box header (size + type) of a free box (§8.1.2) | `internal/store/recover_test.go` |

## KN. Control and configuration

`cmd/open-origin`, `internal/config` and its schema, `internal/hub`, `internal/monitor` and `pkg/api`.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KN.1 | inline | `cmd/open-origin/firstread.go` (`run`) | `time.Minute` | **RATIFIED.** How often the "first read of an hls-pull channel failed" WARN repeats while one cause lasts. | none |
| KN.2 | `exitUsage` | `cmd/open-origin/main.go` | `2` | **DUP.** Authority is Go's `flag.ExitOnError`, which exits 2 on a usage error (the usual usage status). | `cmd/open-origin/validateexit_test.go` |
| KN.3 | `warnIfTheRAMCannotHoldTheWindows` | `cmd/open-origin/serve.go`; `memoryTheProcessCanSee`, `cmd/open-origin/memory.go` | every channel's projected window, summed, against the memory the process can see (the cgroup's memory.max where set, else physical); zero memory judges nothing | **DERIVED.** The quota warning's rule with the machine as the quota; no threshold of its own. | `cmd/open-origin/memory_test.go` |
| KN.4 | `doorSecretFloor` | `cmd/open-origin/serve.go` | `10` | **DECIDED** 2026-10-07: SRT's 10-byte passphrase floor extended to eRTMP keys and CMAF credentials. The user guide says at least 10. | `cmd/open-origin/doorsecretfloor_test.go` |
| KN.5 | inline | `cmd/open-origin/serve.go` (`ingestBurst`) | `time.Second` | **DECIDED** 2026-09-29: the burst is the longest d any channel declares, with a 1 s floor; CMAF-Ingest only. | `cmd/open-origin/burst_test.go` |
| KN.6 | `removedSweepCadence` | `cmd/open-origin/serve.go` | `store.MinPartitionDuration` = 10 s | **DUP.** The store's partition floor, exported (KS.12). | none |
| KN.7 | `sameCutPositions` | `cmd/open-origin/takeover.go` | `5` | **DERIVED.** 3 positions the gate needs, +1 for a clock-paced feed, +1 for close and start-up. Whether the tests fail at 2 or 3 is not determined. The refusal names it; the user guide and ADR-0017 say five. | `cmd/open-origin/handoff_test.go` |
| KN.8 | `configHashLength` | `internal/config/channel.go` | `8` | **RATIFIED.** Operators read it in /api/streams and reconcile traces. | `internal/hub/reconcile_test.go` |
| KN.9 | `DefaultHLSWindowSegments` | `internal/config/channel.go` | `15` | **DECIDED** 2026-10-14. The user guide states 15×. | `internal/config/loadrules_test.go` |
| KN.10 | `MinSegmentDuration` | `internal/timing/window.go`; read by `internal/config/load.go` | 1 s | **DERIVED.** DASH @startNumber is an xs:unsignedInt and $Number$ counts from 1970 (OUT-8), so 2³²·d must outlast the date; at d = 1 s that holds until 2106. Every other use of the floor reads this constant. | `internal/config/loadrules_test.go` |
| KN.11 | `diskTierWindow` | `internal/config/load.go` | `4 * time.Hour` | **DECIDED** 2026-11-02: an hourly programme stays playable from its start for four hours. | `internal/config/loadrules_test.go` |
| KN.12 | `maxSchemaDepth` | `internal/config/load.go` | 8 | **DERIVED.** The depth of #Config's deepest value, the walk's complete depth: one step per field, map key, list element or disjunction branch. 7 finds today's 14 #SecretRef positions but cuts 32 values. | `internal/config/secretrefpositions_test.go` |
| KN.13 | `chunkDuration` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"500ms"` | **RATIFIED.** ADR-0002 assumes it. | `internal/config/load_test.go` |
| KN.14 | `window` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"60s"` | **DECIDED** 2026-11-02: "60s" on a RAM-only node, whose ring is the whole window (a node with a disk tier takes KN.11). The user guide agrees. | `internal/config/loadrules_test.go` |
| KN.15 | `startPolicy` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"strict"` | **RATIFIED.** ADR-0012 names both policies; the reason is the schema comment's. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.16 | `anchorSource` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"arrival-time"` | **DECIDED** (ADR-0002): anchoring on first-arrival time. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.17 | `switchBack` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"manual"` | **DECIDED** 2026-09-15: a failover has already moved an audience once, and moving it back unattended is the flapping the hysteresis exists to prevent. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.18 | `heartbeatInterval` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"5s"` | **RATIFIED.** Dates from milestone M0. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.19 | `_twiceTheGrid` default | `internal/config/schema/channel.cue` (`#Filler`) | `2` | **DECIDED** 2026-09-02: lossTimeout is 2×segmentDuration, kept relative so a 6 s grid does not get a 4 s timeout. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.20 | `hysteresis` default | `internal/config/schema/channel.cue` (`#Filler`) | `"5s"` | **RATIFIED.** GEN-7 asks for a debounce, not a figure. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.21 | `maxDuration` default | `internal/config/schema/channel.cue` (`#Filler`) | `"0s"` | **DECIDED** 2026-09-02: 0 means never declare dead, so filler is on by default with no config. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.22 | `gopPolicy` default | `internal/config/schema/channel.cue` (`#Filler`) | `"pad"` | **DECIDED** 2026-09-08: with "short", a short position's EXTINF contradicts the grid. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.23 | `pattern` default | `internal/config/schema/channel.cue` (`#FillerAppearance`) | `"bars"` | **DECIDED** 2026-09-02: bars with the overlay on. GEN-1 names SMPTE bars. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.24 | `color` default | `internal/config/schema/channel.cue` (`#FillerAppearance`) | `"#000000"` | **RATIFIED.** Read only when pattern is "color". | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.25 | `segmentDuration` default | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `"2s"` | **RATIFIED.** No reason for 2 s is recorded: ADR-0015 records where there is no default, not why the default is 2 s. | `internal/config/testdata/cases/channel-template/want-effective.txt` |
| KN.26 | `republish` default | `internal/config/schema/input.cue` (`#Address`) | `"refuse"` | **RATIFIED.** A stolen key must not take a channel off air (the schema comment). | `internal/config/testdata/cases/ertmp-door-key/want-effective.txt` |
| KN.27 | `role` default | `internal/config/schema/input.cue` (`#Input`) | `"active"` | **DECIDED** 2026-09-15: no role anywhere means N actives. | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.28 | `host` default | `internal/config/schema/listeners.cue` (`#IngestDoor`) | `""` | **DUP.** Authority is defaults.cue listeners.public.host "" ("as the delivery listener's does"). CUE cannot share one default across the two blocks. The runbook gives it for the origin only. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.29 | `readHeaderTimeout` default | `internal/config/schema/listeners.cue` (`#IngestDoor`) | `"10s"` | **DUP.** Authority is defaults.cue public readHeaderTimeout "10s" (one vocabulary on purpose). The user guide says 10 s. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.30 | `writeTimeout` default | `internal/config/schema/listeners.cue` (`#IngestDoor`) | `"0s"` | **DECIDED** 2026-09-23: SRT refuses any other value because the door writes nothing. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.31 | `connections` default | `internal/config/schema/listeners.cue` (`#DoorLimits`) | `0` | **DECIDED.** Zero means no bound: "each off until set and every refusal counted" (the user guide). A 0 off loopback is a warning at start (decided 2026-10-07). | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.32 | `attemptsPerMinute` default | `internal/config/schema/listeners.cue` (`#DoorLimits`) | `0` | **DECIDED.** As connections (KN.31), the warning at start included. The CMAF-Ingest door refuses 1, since it takes one request per track. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.33 | `bytesPerSecond` default | `internal/config/schema/listeners.cue` (`#DoorLimits`) | `0` | **DECIDED.** As connections (KN.31). The sizing rule is in the user guide. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.34 | listeners.srt `readTimeout` | `internal/config/schema/listeners.cue` (`#SRTListener`) | no default: absent, each connection takes the lossTimeout of the channel its streamid routes it to; "0s" switches it off | **DERIVED.** The bound a stalled capture wants is the channel's, not the door's, so the read clock ends it when its channel declares the input lost; a written value overrides it for every route on the door. | `internal/ingest/srtdeadline_test.go` |
| KN.35 | `readTimeout` default | `internal/config/schema/listeners.cue` (`#RTMPListener`) | `"0s"` | **DECIDED** 2026-09-23: the RTMP door refuses any other value, because idleTimeout is the read deadline. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.36 | `idleTimeout` default | `internal/config/schema/listeners.cue` (`#RTMPListener`) | `"5s"` | **DECIDED** 2026-09-21: matches SRT's 5 s peer-idle on purpose. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.37 | `readTimeout` default | `internal/config/schema/listeners.cue` (`#CMAFIngestListener`) | `"0s"` | **DECIDED** 2026-09-23: any positive value cuts a healthy chunked POST. | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.38 | `sourceIdleTimeout` default | `internal/config/schema/listeners.cue` (`#CMAFIngestListener`) | `"8s"` | **DERIVED.** The DASH-IF CMAF-Ingest fragment ceiling (Interface 1 §6.3 item 3, about 6 s) × 4/3 = 8 s (schema comment). Copied by hand as `sourceIdleDefault` (KI.14) and `pullRequestBound` (KI.37). | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.39 | `idleTimeout` default | `internal/config/schema/listeners.cue` (`#CMAFIngestListener`) | `"120s"` | **DUP.** Authority is defaults.cue public idleTimeout "120s" ("the value is unchanged"). | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.40 | `mode` default | `internal/config/schema/listeners.cue` (`#IngestAuth`) | `"none"` | **DECIDED** 2026-09-26: "none" is allowed only on loopback, otherwise refused, as the user guide and the runbook state. | `internal/config/testdata/cases/cmaf-ingest-auth-none-loopback/want-effective.txt` |
| KN.41 | `mode` default | `internal/config/schema/listeners.cue` (`#Auth`) | `"none"` | **DECIDED.** The control listener defaults to 127.0.0.1, and a bearer token is required off loopback (MON-10, SEC-1; the runbook). | `internal/config/testdata/cases/minimal/want-effective.txt` |
| KN.42 | `leaseTTL` default | `internal/config/schema/node.cue` (`#Postgres`) | `"15s"` | **DECIDED** (ADR-0003): "default ~10–15 s, tunable". The field is inert (HA-1) and seen only in the start log's `lease_ttl`. | `internal/config/load_test.go` |
| KN.43 | `maxPixels` floor | `internal/config/schema/preview.cue` (`#Preview`) | `64 * 64` | **RATIFIED.** The least the schema accepts, not the default: "admits nothing below 64×64" is a choice (one AVC macroblock is 16×16). | `internal/config/testdata/cases/preview-pixels-below-any-picture/want-error.txt` |
| KN.44 | `weightVideoSmall` | `internal/hub/cost.go` | `4` | **RATIFIED** as a model. "The 1:2:4 progression is a considered guess"; only the medium anchor has been priced. | `internal/hub/cost_test.go` |
| KN.45 | `weightVideoMedium` | `internal/hub/cost.go` | `8` | **RATIFIED** as a model. The 14-unit reference total (about 11–13 MB) was calibrated on 2026-09-14; how it splits is unmeasured. | `internal/hub/cost_test.go` |
| KN.46 | `weightVideoLarge` | `internal/hub/cost.go` | `16` | **RATIFIED** as a model. The progression's third step, unmeasured. | `internal/hub/cost_test.go` |
| KN.47 | `videoMediumFloorBits` | `internal/hub/cost.go` | `2_500_000` | **RATIFIED** as a model. The medium bucket's floor, unmeasured. The runbook table's bucket label renders from the constant. | `internal/hub/cost_test.go` |
| KN.48 | `videoLargeFloorBits` | `internal/hub/cost.go` | `9_000_000` | **RATIFIED** as a model. The large bucket's floor, unmeasured. The runbook table's bucket label renders from the constant. | `internal/hub/cost_test.go` |
| KN.49 | `weightAudio` | `internal/hub/cost.go` | `1` | **RATIFIED** as a model. "Unmeasured as a ratio". | `internal/hub/cost_test.go` |
| KN.50 | `weightThumbnails` | `internal/hub/cost.go` | `1` | **DECIDED** 2026-10-14: a floor of one over a measured 0.279 CPU / 0.465 RSS. The code comment notes that it under-prices RSS about 6.5 times. The user guide says "one unit". | `internal/hub/cost_test.go` |
| KN.51 | `weightInputUDP` | `internal/hub/cost.go` | `1` | **DERIVED.** The reference transport: every measured input term is a ratio against the udp arm, so udp is 1 by construction. weightForTransport (cost.go) also falls back to it. | `internal/hub/cost_test.go` |
| KN.52 | `weightInputRTP` | `internal/hub/cost.go` | `2` | **RATIFIED** as a model. "The only guess left among the input terms"; `make calibrate-weights` would settle it. | `internal/hub/cost_test.go` |
| KN.53 | `weightInputSRT` | `internal/hub/cost.go` | `2` | **DECIDED** 2026-11-10, on a measurement at a door with its socket buffer sized: RSS 0.92-1.12×, CPU 1.47-1.55× udp's. | `internal/hub/cost_test.go` |
| KN.54 | `weightInputRTMP` | `internal/hub/cost.go` | `1` | **DERIVED** from a measurement of 2026-10-25: max(RSS 1.16-1.19, CPU 0.65-0.68) ÷ udp, rounded, floor 1. | `internal/hub/cost_test.go` |
| KN.55 | `weightInputCMAFIngest` | `internal/hub/cost.go` | `1` | **DERIVED** from a measurement of 2026-10-24: max(1.17-1.21, 0.86-0.89), rounded, = 1. weightInputHLSPull aliases it. | `internal/hub/cost_test.go` |
| KN.56 | `weightChannelBase` | `internal/hub/cost.go` | `4` | **RATIFIED** as a model. Its share of the reference total of 14 is unmeasured. | `internal/hub/cost_test.go` |
| KN.57 | `maxLoggedRoute` | `internal/monitor/auth.go` | `128` | **RATIFIED.** Caps the route echoed in a rejected request's log line. | none |
| KN.58 | `historyWindow` | `internal/monitor/events.go` | `12 * time.Hour` | **DECIDED** 2026-10-30: the default span is capped at 12 h, about the shift an operator is asking about. A longer one is refused with a 400. | `internal/monitor/events_test.go`, `internal/monitor/schedule_test.go` |
| KN.59 | `maxConfigDocument` | `internal/monitor/handler.go` | `1 << 20` | **RATIFIED.** The 413 an operator posting a whole document can meet. | none |
| KN.60 | `nodeSlewSampleSpacing` | `internal/monitor/nodeclock.go` | nodeSlewWindow / 4096, about 146 ms: at most 4097 samples at any scrape cadence | **DERIVED.** Bounded by spacing, not count, so the fit always spans the window; a count cap of 4096 at 100 scrapes a second spans 41 s, under nodeSlewMinimumSpan, and the gauge would go absent. | `internal/monitor/nodeclock_test.go` |
| KN.61 | `nodeSlewWindow` | `internal/monitor/nodeclock.go` | `600 * time.Second` | **RATIFIED.** "A round number". It is bounded at all because an operator needs what the time daemon is doing now: a lifetime average was measured hiding a sign change. | `internal/monitor/nodeclock_test.go` |
| KN.62 | `nodeSlewMinimumSpan` | `internal/monitor/nodeclock.go` | `60 * time.Second` | **RATIFIED.** A 1 ms step is 16.7 ppm over a minute, which picks the minute. | `internal/monitor/nodeclock_test.go` |
| KN.63 | inline | `internal/monitor/prometheus.go` (`observe`) | `time.Millisecond` | **DERIVED.** The unit is in the metric name, `request_duration_milliseconds` (prometheus.go), with livesim2's ms buckets. A larger divisor fails. | `internal/monitor/handler_test.go` |
| KN.64 | `maxNameRunes` | `internal/monitor/reporter.go` | `64` | **RATIFIED.** "A screen's worth". | none |
| KN.65 | `seriesPoints` | `internal/monitor/series.go` | `240` | **DECIDED** 2026-10-30: step = span/240, about one point per two pixels of a chart. | `internal/monitor/series_test.go` |
| KN.66 | `seriesSpanBound` | `internal/monitor/series.go` | `24 * time.Hour` | **DECIDED** 2026-10-30: the longest choice the console offers (15m/1h/6h/24h). | `internal/monitor/series_test.go` |
| KN.67 | `prometheusTimeout` | `internal/monitor/series.go` | `5 * time.Second` | **DECIDED** 2026-10-30. The user guide says "slower than 5 s". | `internal/monitor/series_test.go` |
| KN.68 | `scrapeLookback` | `internal/monitor/series.go` | `5 * time.Minute` | **DUP.** Authority is Prometheus's default query lookback-delta of 5 m (series.go). The user guide says "in the last 5 m". | `internal/monitor/series_test.go` |
| KN.69 | `serviceStaleAfter` | `internal/monitor/streams.go` | `30 * time.Second` | **DERIVED.** ETSI TR 101 211: an SDT actual repeats at least every 2 s, ×15 missed repetitions; the factor 15 is chosen. | `internal/monitor/serviceinfo_test.go` |
| KN.70 | `rateStaleAfter` | `internal/monitor/streams.go` | max(lossTimeout/4, 2 × `ingest.RateWindow`): 2 s at the default lossTimeout of 4 s | **DERIVED.** A quarter of the channel's lossTimeout, so the page's account of an input stays ahead of the channel's switch to filler, and never under two of the meter's 1 s windows, since one window flags a live low-rate feed stale between readings. | `internal/monitor/streams_test.go` |
| KN.71 | inline | `internal/monitor/streams.go` (`because`) | `time.Millisecond` | **RATIFIED.** The display precision of the age in the /readyz reason. | none |
| KN.72 | `maxChannelDocument` | `internal/monitor/transaction.go` | `64 << 10` | **RATIFIED.** The 413 on `PUT /api/config/channels/{id}`. | none |
| KN.73 | JudgeFrames for a lock logged without it | `pkg/api/timinglock.go` (`DerivedJudgeFrames`) | `api.DerivedJudgeFrames` = 1 | **DECIDED** 2026-10-26: one frame after a keyframe whose offset moved, the least that tells a jump from jitter. Reached when adopting or replaying a timeline logged before the field existed. The channel's classificationPolicy reads the same constant. | `pkg/api/timinglock_test.go`, `internal/channel/timingcontract_test.go` |

### KN, values a spec fixes

| ID | Where | Values | Spec | Held by |
|---|---|---|---|---|
| KN.S1 | `cmd/open-origin/main.go` | `exitOK` = `0`, `exitFailure` = `1` | POSIX success status; C/POSIX EXIT_FAILURE | `internal/live/drain_live_test.go` (live), `cmd/open-origin/validateexit_test.go` |
| KN.S2 | `internal/config/load.go` | `acmeDefaultChallengePort` = `80` | RFC 8555 §8.3: http-01 on port 80; also certmagic's solver default | `internal/config/loadrules_test.go` |
| KN.S3 | `internal/config/load.go` | `hevcCoding` = `8` | ISO/IEC 23008-2 §7.4.3.2.1: the smallest MinCbSizeY is 8 | `internal/config/coldstart_test.go` |
| KN.S4 | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `periodPolicy` default = `"configuration"` | PKG-14: "default = continuous single-period" | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.S5 | `internal/config/schema/channel.cue` (`#ChannelConfig`) | `carriage` default = `"out-of-band"` | PKG-1's codec-choice policy: avc1/hvc1 for the encrypted/FairPlay/Safari path | `internal/config/testdata/cases/channel-inputs/want-effective.txt` |
| KN.S6 | `internal/config/schema/input.cue` (`#Address`) | `latency` default = `"120ms"` | SRT's default TSBPD latency (libsrt SRTO_LATENCY 120 ms), the same as gosrt DefaultConfig PeerLatency/ReceiverLatency (gosrt v0.17.0 config.go) | `internal/config/testdata/cases/srt-input-latency-defaults/want-effective.txt` |
| KN.S7 | `internal/config/schema/listeners.cue` (`#SRTListener`) | `latency` default = `"120ms"` | SRT's default latency 120 ms (gosrt config.go) | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.S8 | `internal/config/schema/listeners.cue` (`#SRTListener`) | `idleTimeout` default = `"5s"` | SRT's peer-idle default of 5000 ms (libsrt SRTO_PEERIDLETIMEO); gosrt DefaultConfig PeerIdleTimeout 5 s (config.go) | `internal/config/testdata/cases/ingest-doors/want-effective.txt` |
| KN.S9 | `internal/config/schema/readiness.cue` (`#Readiness`) | `policy` default = `"node"` | MON-14: "node has ≥1 channel producing" | `internal/config/testdata/cases/minimal/want-effective.txt` |

## KX. Schedule

`internal/schedule`: the programme schedule's defaults.

| ID | Name | Where | Value | Source | Held by |
|---|---|---|---|---|---|
| KX.1 | inline | `internal/schedule/schedule.go` (`hourly`) | `time.Hour` | **DECIDED** 2026-10-26: the generated schedule's entries start on the UTC hour. The user guide documents the hourly default. | `internal/schedule/schedule_test.go` |
| KX.2 | `PollInterval` | `internal/schedule/schedule.go` | `30 * time.Second` | **DECIDED** 2026-10-22: polled every 30 s, the cadence of serviceStaleAfter (KN.69). | none |
| KX.3 | inline | `internal/schedule/schedule.go` (`hourly`) | `time.Hour` | **DECIDED** 2026-10-26: step to the next hourly entry. | `internal/schedule/schedule_test.go` |
| KX.4 | inline | `internal/schedule/schedule.go` (`hourly`) | `time.Hour` | **DECIDED** 2026-10-26: programme length of the hourly default. | `internal/schedule/schedule_test.go` |
