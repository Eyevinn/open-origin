import struct
import unittest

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


if __name__ == "__main__":
    unittest.main()
