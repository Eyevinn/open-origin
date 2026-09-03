# Sections this package parses that it did not write

A parser's own fixtures agree with it by construction. That is how a table parser
passes its whole suite and then fails on air: the bytes it is tested against were
laid out by the same reading of the specification that the parser implements, so
a shared misreading is invisible. The only fixture that can catch one is a
section some other program produced.

## `sdt-actual-ffmpeg.section`

One complete SDT actual section (table_id 0x42, 40 bytes including its CRC),
lifted out of `internal/demux/testdata/capture-ac3.ts` — PID 0x11, the first
payload-unit start on it. Every TS capture committed in this repository carries
one; they are all byte-identical, and this is that section.

It was produced by ffmpeg's mpegts muxer, not by this package. That makes it a
real third-party encoding of EN 300 468's service loop and service descriptor:
it announces service 1 on original_network_id 0xFF01 with provider "FFmpeg" and
service name "Service01", running_status 4. If this package's idea of where
service_id, running_status or the descriptor loop length sit is wrong, this
fixture disagrees with it. A synthesised section cannot.

What it is **not** is a capture from a DVB multiplex. Its text is pure ASCII in
the default character table, so it exercises none of the character-set work, and
it carries one service and no EIT.

## What is missing, and stated rather than papered over

**No EIT section from any producer is available.** Nothing in this repository
emits one — ffmpeg's mpegts muxer does not write EIT, and PID 0x12 is absent
from all seven committed captures — and no DVB capture is on hand to take one
from. Every EIT fixture in `eit_test.go` is therefore **synthesised**, and so is
every SDT fixture that exercises a character set, a hostile length, or more than
one service.

That gap is real and is not closed by reasoning about it. The right shape of
answer is a captured multiplex — one SDT/EIT pair off a real DVB-S or DVB-T
transponder, with a non-ASCII service name — added here and pinned by a test.
