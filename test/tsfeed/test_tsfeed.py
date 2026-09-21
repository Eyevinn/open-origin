import os
import random
import struct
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
        # convention the runbook's A16 rule and the drift lanes both read.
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


# sample.py is the other half of what `make tsfeed-check` covers, and the fd
# reader is the part of it with a wrong answer that looks right: a soak asserts
# the count flat, and a reader that silently returns the same number every
# second -- because lsof printed nothing, or because it counted its own header
# row -- passes that assertion while measuring nothing.
class SampleTest(unittest.TestCase):
    def test_the_lsof_header_row_is_not_a_descriptor(self):
        self.assertEqual(2, sample.parse_lsof(
            "COMMAND PID USER   FD   TYPE\n"
            "fluxpackr 1 kun cwd DIR\n"
            "fluxpackr 1 kun txt REG\n"))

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
