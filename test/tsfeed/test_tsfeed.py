import os
import struct
import unittest

import sample
import tsfeed


class TSFeedTest(unittest.TestCase):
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
