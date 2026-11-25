import os
import random
import socket
import struct
import subprocess
import sys
import unittest

import sample
import tsfeed


def encode_pts(pts):
    """The five PES header bytes of a 33-bit PTS, markers included."""
    return bytes([0x21 | ((pts >> 29) & 0x0E), (pts >> 22) & 0xFF,
                  0x01 | ((pts >> 14) & 0xFE), (pts >> 7) & 0xFF,
                  0x01 | ((pts << 1) & 0xFE)])


def decode_pts(b):
    return (((b[0] >> 1) & 0x7) << 30 | b[1] << 22 | (b[2] >> 1) << 15
            | b[3] << 7 | (b[4] >> 1))


def pes_packet(pts, pusi=True, adaptation=b""):
    """One transport packet on PID 0x100 opening a PES header that carries `pts`."""
    afc = 0x30 if adaptation else 0x10
    header = bytes([0x47, (0x40 if pusi else 0x00) | 0x01, 0x00, afc])
    if adaptation:
        header += bytes([len(adaptation)]) + adaptation
    pes = b"\x00\x00\x01\xe0\x00\x00\x80\x80\x05" + encode_pts(pts)
    packet = header + pes
    return packet + b"\xff" * (tsfeed.PKT - len(packet))


class TSFeedTest(unittest.TestCase):
    def test_a_pts_flip_moves_the_timestamp_by_one_high_bit_and_nothing_else(self):
        pts = 0x1_2345_6789 & ((1 << 33) - 1)
        for seed in range(40):
            for adaptation in (b"", b"\x10" + b"\x00" * 6):
                original = pes_packet(pts, adaptation=adaptation)
                off = tsfeed.pts_offset(bytearray(original), 0)
                self.assertIsNotNone(off)
                damaged = tsfeed.corrupt("pts", original, random.Random(seed), 1.0)
                self.assertNotEqual(original, damaged, "prob=1.0 and a PES header, yet nothing moved")
                delta = abs(decode_pts(damaged[off:off + 5]) - pts)
                self.assertIn(delta, [1 << bit for bit in tsfeed.PTS_BITS],
                              f"seed {seed}: the PTS moved by {delta}, not by one bit in {tsfeed.PTS_BITS}")
                self.assertEqual(damaged[off] >> 4, 0x2, "the PTS prefix nibble was damaged")
                for marker in (0, 2, 4):
                    self.assertEqual(damaged[off + marker] & 0x1, 1, "a marker bit was cleared")
                self.assertEqual(original[:off], damaged[:off], "bytes before the PTS changed")
                self.assertEqual(original[off + 5:], damaged[off + 5:], "bytes after the PTS changed")

    def test_a_pts_flip_leaves_packets_without_a_pes_header_alone(self):
        pts = 90000 * 3600
        no_pusi = pes_packet(pts, pusi=False)
        psi = bytes([0x47, 0x40, 0x00, 0x10, 0x00, 0x00, 0xB0, 0x0D]) + b"\xff" * (tsfeed.PKT - 8)
        no_pts = bytes([0x47, 0x41, 0x00, 0x10]) + b"\x00\x00\x01\xe0\x00\x00\x80\x00\x00" + b"\xff" * (tsfeed.PKT - 13)
        for packet in (no_pusi, psi, no_pts):
            self.assertIsNone(tsfeed.pts_offset(bytearray(packet), 0))
            self.assertEqual(packet, tsfeed.corrupt("pts", packet, random.Random(1), 1.0))

    def test_pts_start_moves_every_pts_and_dts_by_one_shift_across_the_wrap(self):
        # Two PES packets carrying a PTS alone, one carrying PTS and DTS, and a
        # packet that opens no PES; the second PTS lands past 2**33 once moved.
        with_dts = bytearray(pes_packet(4000))
        off = tsfeed.pts_offset(with_dts, 0)
        with_dts[off - 2], with_dts[off - 1] = 0xC0, 10
        with_dts[off:off + 10] = (bytes([0x31]) + encode_pts(5000)[1:]
                                  + bytes([0x11]) + encode_pts(1000)[1:])
        no_pes = pes_packet(0, pusi=False)
        data = pes_packet(1000) + pes_packet(10000) + bytes(with_dts) + no_pes

        start = (1 << 33) - 3000
        moved, shift = tsfeed.rebase_pts(data, start)
        self.assertEqual(shift, start - 1000)

        stamps = [tsfeed.read_pts(moved, at) for at in tsfeed.pes_stamps(moved)]
        self.assertEqual(stamps, [start, (10000 + shift) % (1 << 33),
                                  (5000 + shift) % (1 << 33), (1000 + shift) % (1 << 33)])
        self.assertLess(stamps[1], stamps[0], "the second PTS did not wrap")
        self.assertEqual(len(moved), len(data))
        self.assertEqual(moved[-tsfeed.PKT:], no_pes)
        for at in tsfeed.pes_stamps(moved):
            # The prefix nibble and the three marker bits are the original's.
            self.assertEqual(moved[at] & 0xF1, data[at] & 0xF1)
            self.assertEqual(moved[at + 2] & 1, 1)
            self.assertEqual(moved[at + 4] & 1, 1)

    def test_signal_at_flags_one_video_pes_and_moves_every_timestamp_from_it_on(self):
        # Video PES at 0, 1, 2, 3 and 4 s, the 2 s and 4 s ones with no
        # adaptation field: 1 s is too early and 2 s has no flags byte, so the
        # 3 s one is flagged. An audio PES (stream 0xC0) before it is not moved.
        flags = b"\x00"
        audio = bytearray(pes_packet(150000))
        audio[tsfeed.pts_offset(audio, 0) - 6] = 0xC0
        packets = [pes_packet(0, adaptation=flags), pes_packet(90000, adaptation=flags),
                   pes_packet(180000), bytes(audio), pes_packet(270000, adaptation=flags),
                   pes_packet(360000)]
        data = b"".join(packets)

        moved, at, pts = tsfeed.signal_at(data, 1.5, 9000)
        self.assertEqual((at, pts), (4 * tsfeed.PKT, 270000))
        self.assertEqual(len(moved), len(data))
        for i in range(len(packets)):
            base = i * tsfeed.PKT
            flagged = bool(moved[base + 3] & 0x20 and moved[base + 5] & 0x80)
            self.assertEqual(flagged, i == 4, f"packet {i}'s discontinuity_indicator")
        stamps = [tsfeed.read_pts(moved, off) for off in tsfeed.pes_stamps(moved)]
        self.assertEqual(stamps, [0, 90000, 180000, 150000, 279000, 369000])

        self.assertEqual(tsfeed.signal_at(data, 10, 9000), (data, None, None))

        # Unsignalled: the same step at the same packet, and no indicator.
        quiet, at, _ = tsfeed.signal_at(data, 1.5, 9000, signalled=False)
        self.assertEqual(at, 4 * tsfeed.PKT)
        self.assertEqual(quiet[at + 5] & 0x80, 0)
        self.assertEqual([tsfeed.read_pts(quiet, off) for off in tsfeed.pes_stamps(quiet)], stamps)

    def test_signal_at_off_the_pes_start_flags_the_pcr_pids_last_packet_that_opens_none(self):
        # The PCR rides on the audio PID, 0x101; the video PID's adaptation field
        # comes first and carries none, so 0x100 is not the PCR PID. Between the
        # 1 s video PES start and the 2 s one the instant names, the qualifying
        # packet (adaptation-only, or a continuation carrying a PCR) is passed
        # over by nothing after it: a 0x101 continuation whose adaptation field
        # carries no PCR, a 0x100 continuation carrying one (not the PCR PID), and
        # a 0x101 PES start carrying one (it opens a PES). So the qualifying
        # packet is flagged, the step runs from it, and the video's next PES
        # start is still the 2 s one.
        pcr = b"\x10" + bytes(6)
        flags = b"\x00"

        def packet(pid, adaptation=b"", payload=True):
            afc = (0x20 if adaptation else 0) | (0x10 if payload else 0)
            header = bytes([0x47, pid >> 8, pid & 0xFF, afc])
            if adaptation:
                header += bytes([len(adaptation)]) + adaptation
            return header + b"\xff" * (tsfeed.PKT - len(header))

        def audio(pts, adaptation=b""):
            out = bytearray(pes_packet(pts, adaptation=adaptation))
            out[2] = 0x01
            out[tsfeed.pts_offset(out, 0) - 6] = 0xC0
            return bytes(out)

        for name, shape in [("an adaptation-only packet", packet(0x101, flags + b"\xff" * 182, payload=False)),
                            ("a PCR-bearing continuation", packet(0x101, pcr))]:
            with self.subTest(name):
                packets = [pes_packet(0, adaptation=flags), audio(45000, adaptation=pcr),
                           pes_packet(90000, adaptation=flags), shape, packet(0x101, flags),
                           packet(0x100, pcr), audio(150000, adaptation=pcr),
                           pes_packet(180000, adaptation=pcr), pes_packet(270000)]
                data = b"".join(packets)

                moved, at, pts = tsfeed.signal_at(data, 1.5, 9000, off_pes_start=True)
                self.assertEqual((at, pts), (3 * tsfeed.PKT, 180000))
                for i in range(len(packets)):
                    base = i * tsfeed.PKT
                    flagged = bool(moved[base + 3] & 0x20 and moved[base + 5] & 0x80)
                    self.assertEqual(flagged, i == 3, f"packet {i}'s discontinuity_indicator")
                stamps = [tsfeed.read_pts(moved, off) for off in tsfeed.pes_stamps(moved)]
                self.assertEqual(stamps, [0, 45000, 90000, 159000, 189000, 279000])

                quiet, at, _ = tsfeed.signal_at(data, 1.5, 9000, signalled=False, off_pes_start=True)
                self.assertEqual(at, 3 * tsfeed.PKT)
                self.assertEqual(quiet[at + 5] & 0x80, 0)

        # A qualifying packet before the previous video PES start is not taken:
        # the video's next PES start would then not be the one the instant names.
        # The video starts at 1 s, so 0.5 s on is the 2 s PES start, the 1 s one
        # is the previous one, and nothing qualifies between them.
        data = b"".join([audio(0, adaptation=pcr), packet(0x101, pcr), pes_packet(90000, adaptation=flags),
                         pes_packet(180000, adaptation=pcr)])
        self.assertEqual(tsfeed.signal_at(data, 0.5, 9000, off_pes_start=True), (data, None, None))

    def test_pts_is_a_plan_mode(self):
        self.assertIn("pts", tsfeed.MODES)
        self.assertEqual([("bitflip", 4), ("pts", 4)], tsfeed.parse_plan("bitflip:4,pts:4"))

    def test_duration_scales_the_whole_plan(self):
        phases = tsfeed.parse_plan("clean:8,drop:4,clean:8", 100)
        self.assertEqual([("clean", 40), ("drop", 20), ("clean", 40)], phases)

    def test_plan_rejects_nonpositive_durations(self):
        with self.assertRaisesRegex(ValueError, "positive"):
            tsfeed.parse_plan("clean:0")
        with self.assertRaisesRegex(ValueError, "positive"):
            tsfeed.parse_plan("clean:8", 0)

    def test_the_send_period_scales_with_the_requested_clock_skew(self):
        # The nominal period: 1316 bytes at 1.5 Mbit/s, which is the file's own
        # mux rate and what a zero-ppm feeder waits.
        nominal = tsfeed.send_period()
        self.assertAlmostEqual(1316 / (1_500_000 / 8.0), nominal, places=12)
        self.assertEqual(nominal, tsfeed.send_period(0))

        # Positive ppm is a fast source clock, so the datagram leaves *sooner*:
        # the period is shorter by exactly that fraction. This is the sign
        # convention the runbook's A16 rule reads.
        fast = tsfeed.send_period(50)
        slow = tsfeed.send_period(-50)
        self.assertLess(fast, nominal)
        self.assertGreater(slow, nominal)
        self.assertAlmostEqual(nominal / (1 + 50 / 1e6), fast, places=15)
        self.assertAlmostEqual(nominal / (1 - 50 / 1e6), slow, places=15)

        # And the skew the feeder realises over a run is the ppm asked for,
        # which is what makes the lane's expected correction count computable:
        # a thousand datagrams of media delivered in a thousand periods.
        for ppm in (50, -50):
            realised = (nominal / tsfeed.send_period(ppm) - 1) * 1e6
            self.assertAlmostEqual(ppm, realised, places=6)

    def test_the_realised_rate_is_the_send_rate_and_not_the_last_overshoot(self):
        # #1420: a 660 s run at +30 ppm on the absolute schedule, each send a
        # millisecond late, the last sleep overshooting by 3 ms more. The wall
        # elapsed reads that overshoot as 4.5 ppm of shortfall; the fitted send
        # rate reads the schedule the datagrams kept. A host that falls behind
        # by 66 ms over the run, though, is a source 100 ppm slower, and the fit
        # reads that too.
        nominal, period = tsfeed.send_period(0), tsfeed.send_period(30)
        n = round(660 / period)
        for behind, want in ((0.0, 30.0), (0.066, 30.0 - 100.0)):
            rate = tsfeed.SendRate()
            for i in range(n):
                rate.add(i, i * period + 0.001 + behind * i / n + (0.003 if i == n - 1 else 0))
            realised = (n * nominal / rate.elapsed() - 1) * 1e6
            self.assertAlmostEqual(want, realised, delta=0.1)
        wall = (n * nominal / (n * period + 0.004) - 1) * 1e6
        self.assertLess(wall, 26)

    def test_a_splice_starts_at_the_first_pat_at_or_after_the_position(self):
        # The transport-layer splice's whole correctness is where it starts. A
        # decoder handed a stream from an arbitrary byte has payload for a
        # program it was never told about; handed one from a PAT it has a
        # complete stream from the first packet. And "at or after" is the half
        # that keeps the timeline monotonic: a splice that wrapped back to the
        # file's first PAT would step the media clock to the start of the media,
        # which is a re-anchor and not an absorbed format change.
        stream = ts_stream(["pat", "video", "video", "pat", "video", "pat"])

        self.assertEqual([0, 3 * 188, 5 * 188], tsfeed.pat_offsets(stream))
        # From the very start, and from one byte into the first PAT's packet:
        # the second is the case a feeder actually asks, because its position is
        # wherever the first encode had got to.
        self.assertEqual(0, tsfeed.splice_offset(stream, 0))
        self.assertEqual(3 * 188, tsfeed.splice_offset(stream, 1))
        self.assertEqual(3 * 188, tsfeed.splice_offset(stream, 3 * 188))
        self.assertEqual(5 * 188, tsfeed.splice_offset(stream, 3 * 188 + 1))
        # Past the last PAT there is no splice to make, which is not the same
        # answer as "splice at the beginning".
        self.assertIsNone(tsfeed.splice_offset(stream, 5 * 188 + 1))

        # Every offset is a packet boundary, so a feeder starting there never
        # splits a packet across the switch.
        for offset in tsfeed.pat_offsets(stream):
            self.assertEqual(0, offset % 188)

    def test_only_a_pat_that_opens_a_section_is_a_splice_point(self):
        # PID 0 with the payload-unit-start indicator clear is the continuation
        # of a PAT too long for one packet, and a continuation is not a place a
        # decoder can be handed a stream. The PMT is PID 0x1000 here, which is
        # ffmpeg's default: a splice into it would hand the decoder a program
        # map with no program association above it.
        self.assertEqual([], tsfeed.pat_offsets(
            ts_stream(["pat-continuation", "pmt", "video", "audio"])))
        # And a packet whose sync byte is gone is not a packet at all, whatever
        # its PID bits happen to say -- which is the corruption modes' doing and
        # must not become a splice point.
        self.assertEqual([188], tsfeed.pat_offsets(ts_stream(["desynced-pat", "pat"])))

    def test_rtp_packet_uses_mp2t_header_and_sequence(self):
        packet = tsfeed.rtp_packet(b"transport", 0x1234, 0x89ABCDEF, 0x01020304)
        self.assertEqual((2, 33, 0x1234, 0x89ABCDEF, 0x01020304),
                         (packet[0] >> 6, packet[1] & 0x7F,
                          *struct.unpack("!HII", packet[2:12])))
        self.assertEqual(b"transport", packet[12:])

    def test_an_rtp_reorder_swaps_the_selected_packet_with_its_successor(self):
        impairment = tsfeed.RTPImpairment(reorder_every=2)
        emitted = impairment.push(0, b"zero")
        emitted += impairment.push(1, b"one")
        emitted += impairment.push(2, b"two")
        self.assertEqual([b"zero", b"two", b"one"], emitted)
        self.assertEqual(1, impairment.reordered)

    def test_an_rtp_loss_omits_only_the_selected_packet(self):
        impairment = tsfeed.RTPImpairment(loss_every=3)
        emitted = impairment.push(0, b"zero")
        emitted += impairment.push(1, b"one")
        emitted += impairment.push(2, b"two")
        emitted += impairment.push(3, b"three")
        self.assertEqual([b"zero", b"one", b"three"], emitted)
        self.assertEqual(1, impairment.lost)

    def test_an_rtp_loss_collision_releases_the_held_packet_before_flush(self):
        impairment = tsfeed.RTPImpairment(loss_every=3, reorder_every=2)
        emitted = impairment.push(0, b"zero")
        emitted += impairment.push(1, b"one")
        emitted += impairment.push(2, b"two")
        self.assertEqual([b"zero", b"one"], emitted)
        self.assertEqual([], impairment.flush())
        self.assertEqual(1, impairment.lost)
        self.assertEqual(1, impairment.reordered)

        pending = tsfeed.RTPImpairment(reorder_every=2)
        pending.push(0, b"zero")
        pending.push(1, b"one")
        self.assertEqual([b"one"], pending.flush())
        self.assertEqual([], pending.flush())


# ts_stream builds a transport stream out of named 188-byte packets, so a test
# about where a splice may begin is written against packets rather than against
# a committed capture. The header is the four real bytes -- sync, PID and flags,
# and a continuity counter -- and the payload is filler: nothing here reads past
# the header, and a fixture that carried a real payload would suggest something
# does.
def ts_stream(kinds):
    shapes = {
        "pat": (0x0000, tsfeed.PUSI),
        "pat-continuation": (0x0000, 0x00),
        "pmt": (0x1000, tsfeed.PUSI),
        "video": (0x0100, tsfeed.PUSI),
        "audio": (0x0101, tsfeed.PUSI),
    }
    out = bytearray()
    for kind in kinds:
        sync = 0x47
        if kind == "desynced-pat":
            # A PAT whose sync byte was overwritten, which is what
            # tsfeed's own `syncloss` mode produces.
            kind, sync = "pat", 0x00
        pid, flags = shapes[kind]
        out += bytes([sync, flags | (pid >> 8), pid & 0xFF, 0x10])
        out += b"\xff" * (188 - 4)
    return bytes(out)


def packetize(pid, pes, cc=0):
    """One PES split across transport packets, the last one stuffed with an
    adaptation field, as a muxer writes it."""
    out = bytearray()
    first = True
    while pes:
        room = tsfeed.PKT - 4
        if len(pes) >= room:
            chunk, pes = pes[:room], pes[room:]
            out += bytes([0x47, (tsfeed.PUSI if first else 0) | (pid >> 8), pid & 0xFF, 0x10 | cc & 0xF])
        else:
            chunk, pes = pes, b""
            stuffing = room - len(chunk) - 1
            adaptation = bytes([stuffing]) + (b"\x00" + b"\xff" * (stuffing - 1) if stuffing else b"")
            out += bytes([0x47, (tsfeed.PUSI if first else 0) | (pid >> 8), pid & 0xFF, 0x30 | cc & 0xF])
            out += adaptation
        out += chunk
        first = False
        cc += 1
    return bytes(out)


def access_unit(pts, slice_type, body, stream_id=0xE0):
    """An Annex-B access unit in a PES: AUD, then SPS and PPS for an IDR, then
    one slice NAL of slice_type carrying body."""
    es = b"\x00\x00\x00\x01\x09\xf0"
    if slice_type == 5:
        es += b"\x00\x00\x00\x01\x67\x64\x00\x0c\xac" + b"\x00\x00\x00\x01\x68\xeb\xe3\xcb"
    es += b"\x00\x00\x01" + bytes([0x60 | slice_type]) + body
    return b"\x00\x00\x01" + bytes([stream_id]) + b"\x00\x00\x80\x80\x05" + encode_pts(pts) + es


def slice_body(seed):
    """Slice bytes as an encoder writes them: no 00 00 0x in the clear, so a
    00 00 is always followed by an emulation-prevention 03, and with bytes from
    0xFC up in it, the ones the rot leaves alone."""
    rng = random.Random(seed)
    body = bytearray()
    while len(body) < 700:
        b = rng.randrange(1, 256)
        body.append(b)
        if rng.random() < 0.02:
            body += b"\x00\x00\x03"
    return bytes(body) + b"\xfe\xff\xfc\x80"


class DamageIDRTest(unittest.TestCase):
    def stream(self):
        aus = [(9000, 5, slice_body(1)), (12600, 1, slice_body(2)), (16200, 5, slice_body(3)),
               (19800, 5, slice_body(4))]
        out = bytearray()
        for n, (pts, kind, body) in enumerate(aus):
            out += packetize(0x100, access_unit(pts, kind, body), cc=n)
            out += packetize(0x101, access_unit(pts, 5, slice_body(9), stream_id=0xC0), cc=n)
        return bytes(out), aus

    @staticmethod
    def elementary(data):
        return [b"".join(data[o:o + n] for o, n in chunks) for _, chunks in tsfeed.video_pes(data)]

    def test_one_idr_picture_is_rotted_and_every_boundary_and_header_is_kept(self):
        data, aus = self.stream()
        out, damaged = tsfeed.damage_idrs(data, 1, 1)
        # The second IDR in file order is the third access unit: the P slice
        # between them is not an IDR and is not counted.
        self.assertEqual([(1, 16200)], [(i, pts) for i, pts, _ in damaged])
        self.assertGreater(damaged[0][2], 0)
        self.assertEqual(len(data), len(out))

        changed = {i // tsfeed.PKT for i in range(len(data)) if data[i] != out[i]}
        for packet in changed:
            base = packet * tsfeed.PKT
            self.assertEqual(data[base:base + 4], out[base:base + 4], "a TS header changed")
            pid = ((out[base + 1] & 0x1F) << 8) | out[base + 2]
            self.assertEqual(0x100, pid, "a packet of another PID changed")

        before, after = self.elementary(data), self.elementary(out)
        self.assertEqual(len(aus), len(before))
        for n in (0, 1, 3):
            self.assertEqual(before[n], after[n], f"access unit {n} changed")

        def starts(es):
            return [i for i in range(len(es) - 2) if es[i:i + 3] == b"\x00\x00\x01"]

        def patterns(es):
            return [i for i in range(len(es) - 2) if es[i:i + 2] == b"\x00\x00" and es[i + 2] <= 3]

        self.assertEqual(starts(before[2]), starts(after[2]), "a NAL boundary moved")
        self.assertLessEqual(len(patterns(after[2])), len(patterns(before[2])),
                             "the rot wrote a start code or an emulation-prevention pattern")
        header, end = tsfeed.idr_slices(before[2])[0]
        self.assertEqual(before[2][:header + (end - header) // 2], after[2][:header + (end - header) // 2],
                         "the slice header or the parameter sets changed")
        for i in range(header + (end - header) // 2, end):
            want = before[2][i] if before[2][i] >= 0xFC else before[2][i] ^ 0xFF
            self.assertEqual(want, after[2][i], f"slice byte {i}")

    def test_a_run_is_consecutive_idrs_and_stops_where_the_file_does(self):
        data, _ = self.stream()
        _, damaged = tsfeed.damage_idrs(data, 0, 2)
        self.assertEqual([0, 1], [i for i, _, _ in damaged])
        _, damaged = tsfeed.damage_idrs(data, 2, 5)
        self.assertEqual([2], [i for i, _, _ in damaged])


TESTDATA = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "internal", "channel", "testdata")


def capture(name):
    with open(os.path.join(TESTDATA, name), "rb") as f:
        return f.read()


def pes_rows(data):
    """(pid, stream_id, pts, dts or None) of each PES header in file order."""
    rows = []
    for base in range(0, len(data) - tsfeed.PKT + 1, tsfeed.PKT):
        off = tsfeed.pts_offset(data, base)
        if off is None:
            continue
        pid = ((data[base + 1] & 0x1F) << 8) | data[base + 2]
        dts = tsfeed.read_pts(data, off + 5) if data[off - 2] & 0x40 and off + 10 <= base + tsfeed.PKT else None
        rows.append((pid, data[off - 6], tsfeed.read_pts(data, off), dts))
    return rows


def signed(ticks):
    """A 33-bit difference as the shorter way round the clock."""
    return (ticks + tsfeed.PTS_WRAP // 2) % tsfeed.PTS_WRAP - tsfeed.PTS_WRAP // 2


def video_steps(rows):
    """Presentation-order PTS steps of the first video stream, modulo 2**33.

    ptsdeltas.py's method (the timing study's): sort the PTS, take the steps. The
    sort is on the unwrapped PTS, so a run across 2**33 sorts as it plays."""
    pts = [pts for _, sid, pts, _ in rows if 0xE0 <= sid <= 0xEF]
    unwrapped = pts[:1]
    for a, b in zip(pts, pts[1:]):
        unwrapped.append(unwrapped[-1] + signed(b - a))
    order = sorted(unwrapped)
    return [b - a for a, b in zip(order, order[1:])]


class JitterTest(unittest.TestCase):
    """--jitter (#1255, criterion 1 and the byte-level half of criterion 3)."""

    def test_jitter_steps_a_clean_25fps_capture_by_40_ms_give_or_take_2(self):
        data = capture("capture.ts")
        clean, jittered = pes_rows(data), pes_rows(tsfeed.jitter_pts(data, 1, random.Random(20260820)))
        self.assertEqual(set(video_steps(clean)), {3600}, "the capture is not a clean 25 fps one")
        steps = video_steps(jittered)
        self.assertTrue(all(3600 - 180 <= s <= 3600 + 180 for s in steps), sorted(set(steps)))
        self.assertGreater(len(set(steps)), 1, "--jitter 1 moved no step")
        # The residual against the clean lattice is the draw itself: whole
        # milliseconds, every one of -1, 0 and +1 drawn, and zero-mean.
        residual = [b[2] - a[2] for a, b in zip(clean, jittered)]
        histogram = {r: residual.count(r) for r in set(residual)}
        self.assertEqual(set(histogram), {-90, 0, 90}, histogram)
        self.assertLess(abs(sum(residual) / len(residual)), 0.2 * 90, histogram)

    def test_jitter_keeps_pts_minus_dts_and_decode_order(self):
        data = capture("capture-bframes.ts")
        clean, jittered = pes_rows(data), pes_rows(tsfeed.jitter_pts(data, 1, random.Random(7)))
        with_dts = [(a, b) for a, b in zip(clean, jittered) if a[3] is not None]
        self.assertGreater(len(with_dts), 100, "capture-bframes.ts carries no DTS to keep")
        for a, b in with_dts:
            self.assertEqual(a[2] - a[3], b[2] - b[3], f"PTS - DTS moved: {a} -> {b}")
        self.assertTrue(any(a[2] != b[2] for a, b in with_dts), "--jitter 1 moved nothing")
        for pid in {row[0] for row in jittered}:
            decode = [dts if dts is not None else pts for p, _, pts, dts in jittered if p == pid]
            self.assertTrue(all(b > a for a, b in zip(decode, decode[1:])), f"PID {pid:#x} decode order broke")

    def test_the_draw_is_clamped_so_decode_order_stays_monotonic(self):
        # Two PES on one PID 2 ms apart and a draw of ±5 ms: unclamped, the
        # second could land before the first.
        data = pes_packet(9000) + pes_packet(9180)
        for seed in range(200):
            first, second = (row[2] for row in pes_rows(tsfeed.jitter_pts(data, 5, random.Random(seed))))
            self.assertGreater(second, first, f"seed {seed}")
            self.assertLessEqual(abs(second - 9180), 5 * 90, f"seed {seed}: the clamp went past ±5 ms")

    def test_jitter_0_is_the_file_byte_for_byte(self):
        data = capture("capture.ts")
        self.assertEqual(data, tsfeed.jitter_pts(data, 0, random.Random(1)))

    def test_jitter_stacks_with_pts_start_across_the_wrap(self):
        data = capture("capture.ts")
        moved, _ = tsfeed.rebase_pts(data, tsfeed.PTS_WRAP - 2 * 90000)
        rows = pes_rows(tsfeed.jitter_pts(moved, 1, random.Random(20260820)))
        video = [pts for _, sid, pts, _ in rows if 0xE0 <= sid <= 0xEF]
        self.assertTrue(any(b < a for a, b in zip(video, video[1:])), "the feed never crossed 2**33")
        self.assertTrue(all(3600 - 180 <= s <= 3600 + 180 for s in video_steps(rows)))


# The CLI end to end: what main() sends is the file at --jitter 0 and the
# rewrites in their stated order otherwise, with --ppm changing only when.
class JitterCLITest(unittest.TestCase):
    def send(self, *extra):
        receiver = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        receiver.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4 << 20)
        receiver.bind(("127.0.0.1", 0))
        self.addCleanup(receiver.close)
        subprocess.run([sys.executable, os.path.join(os.path.dirname(os.path.abspath(__file__)), "tsfeed.py"),
                        "--file", os.path.join(TESTDATA, "capture.ts"), "--port", str(receiver.getsockname()[1]),
                        "--plan", "clean:0.7", *extra], check=True, capture_output=True)
        receiver.setblocking(False)
        out = bytearray()
        while True:
            try:
                out += receiver.recv(65536)
            except BlockingIOError:
                return bytes(out)

    def test_main_applies_jitter_after_pts_start_and_leaves_jitter_0_alone(self):
        data = capture("capture.ts")
        plain, zero = self.send(), self.send("--jitter", "0")
        self.assertGreater(len(plain), 50 * tsfeed.DGRAM)
        n = min(len(plain), len(zero))
        self.assertEqual(data[:n], plain[:n])
        self.assertEqual(data[:n], zero[:n], "--jitter 0 changed a byte")

        start = str((tsfeed.PTS_WRAP - 27000) / 90000)  # 0.3 s before the wrap
        stacked = self.send("--jitter", "1", "--pts-start", start, "--ppm", "500")
        moved, _ = tsfeed.rebase_pts(data, round(float(start) * 90000))
        want = tsfeed.jitter_pts(moved, 1, random.Random(20260820))
        self.assertGreater(len(stacked), 50 * tsfeed.DGRAM)
        self.assertEqual(want[:len(stacked)], stacked)


# sample.py is the other half of what `make tsfeed-check` covers, and the fd
# reader is the part of it with a wrong answer that looks right: a soak asserts
# the count flat, and a reader that silently returns the same number every
# second -- because lsof printed nothing, or because it counted its own header
# row -- passes that assertion while measuring nothing.
class SampleTest(unittest.TestCase):
    def test_the_lsof_header_row_is_not_a_descriptor(self):
        self.assertEqual(2, sample.parse_lsof(
            "COMMAND PID USER   FD   TYPE\n"
            "open-origin 1 user cwd DIR\n"
            "open-origin 1 user txt REG\n"))

    def test_an_lsof_that_declined_to_answer_is_not_a_process_with_no_descriptors(self):
        self.assertEqual(-1, sample.parse_lsof(""))
        self.assertEqual(-1, sample.parse_lsof("COMMAND PID USER   FD   TYPE\n"))
        self.assertEqual(-1, sample.parse_lsof("\n  \n"))

    def test_a_pid_neither_reader_can_answer_for_counts_nothing(self):
        # 0 is never a process this can open /proc for and never one lsof lists.
        self.assertEqual(-1, sample.fd_count(0))

    def test_the_reader_counts_this_process_own_descriptors(self):
        count = sample.fd_count(os.getpid())
        if count < 0:
            self.skipTest("neither /proc/<pid>/fd nor lsof answers here")
        self.assertGreater(count, 0)


if __name__ == "__main__":
    unittest.main()
