import contextlib
import io
import json
import pathlib
import unittest

import msvverdict


TESTDATA = pathlib.Path(__file__).with_name("testdata")


def load_fixture(name):
    with (TESTDATA / name).open(encoding="utf-8") as fixture:
        return json.load(fixture)


class VerdictTest(unittest.TestCase):
    def test_clean_report_passes_without_output(self):
        found, grouped = msvverdict.verdict(load_fixture("clean.json"))
        self.assertEqual([], found)
        self.assertEqual({}, grouped)

        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            status = msvverdict.main(TESTDATA / "clean.json")
        self.assertEqual(0, status)
        self.assertEqual("", output.getvalue())

    def test_a_report_that_downloaded_nothing_is_refused_rather_than_clean(self):
        """The validator's own no-op must not read as a passing stream.

        Measured on 2026-09-02: a run that started the root playlist download and
        then stopped wrote a report with no variants, no segments and no
        messages, and this script exited 0 — so `make conformance` printed
        "validated clean" over a validator that had downloaded nothing. A gate
        built because the tool exits 0 while printing "MUST fix issues" has to
        survive the tool doing nothing at all, which is the same mistake one
        level up.

        The fixture beside this one, clean.json, is why the case was missed:
        until this was written it carried "variants": [] and asserted a pass, so
        the gate's own idea of clean was a report with nothing in it.
        """
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            status = msvverdict.main(TESTDATA / "nothing-downloaded.json")
        self.assertEqual(2, status)
        self.assertIn("records no segments at all", output.getvalue())

    def test_segments_measured_counts_across_variants_and_discontinuities(self):
        self.assertEqual(4, msvverdict.segments_measured(load_fixture("clean.json")))
        self.assertEqual(0, msvverdict.segments_measured(load_fixture("nothing-downloaded.json")))

    def test_nested_findings_are_not_missed_and_are_grouped(self):
        found, grouped = msvverdict.verdict(load_fixture("nested-findings.json"))
        repeated = (4, "Framerate change without discontinuity tag")

        self.assertEqual(5, len(found))
        self.assertEqual(
            ["variant v720 segment 4", "variant v720 segment 5"],
            grouped[repeated],
        )
        self.assertEqual(4, len(grouped))

        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            status = msvverdict.main(TESTDATA / "nested-findings.json")
        rendered = output.getvalue()
        self.assertEqual(1, status)
        self.assertIn("5 validator messages", rendered)
        self.assertIn("level 4 x2: Framerate change without discontinuity tag", rendered)
        self.assertEqual(1, rendered.count("variant v720 segment 4"))
        self.assertEqual(1, rendered.count("variant v720 segment 5"))

    def test_deepest_segment_finding_fails_on_its_own(self):
        document = load_fixture("nested-findings.json")
        deepest = document["variants"][0]["discontinuities"][0]["segments"][1]
        document["messages"] = []
        document["variants"][0]["messages"] = []
        document["variants"][0]["discontinuities"][0]["messages"] = []
        document["variants"][0]["discontinuities"][0]["segments"] = [deepest]

        found, _ = msvverdict.verdict(document)
        self.assertEqual([deepest["messages"][0]], found)


if __name__ == "__main__":
    unittest.main()
