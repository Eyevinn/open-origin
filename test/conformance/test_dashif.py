"""Fail-closed tests for the containerized DASH-IF verdict wrapper."""

import json
import pathlib
import tempfile
import unittest

import dashif


TESTDATA = pathlib.Path(__file__).with_name("testdata")
PASS_REPORT = (TESTDATA / "dashif-pass.json").read_text(encoding="utf-8")
FAIL_REPORT = (TESTDATA / "dashif-fail.json").read_text(encoding="utf-8")


def report(verdict="PASS", nested="PASS"):
    return json.dumps({
        "verdict": verdict,
        "Schematron": {
            "verdict": nested,
            "MPD": {"verdict": nested, "test": [{"state": nested}]},
        },
        "MPEG-DASH Common": {
            "verdict": "PASS",
            "BeforeMPD": {"verdict": "PASS"},
            "MPD": {"verdict": "PASS"},
            "LiveMPD": {"verdict": "PASS"},
        },
        "Stats": {"LastWritten": "changes every run"},
    })


class _Completed:
    def __init__(self, returncode=0, stdout="", stderr=""):
        self.returncode = returncode
        self.stdout = stdout
        self.stderr = stderr


class EvaluateOutputTest(unittest.TestCase):
    def test_accepts_the_captured_passing_report(self):
        outcomes = dashif.evaluate_output(PASS_REPORT)
        self.assertEqual(8, len(outcomes))
        self.assertTrue(all(item["result"] == "PASS" for item in outcomes))

    # Fixture claim: dashif-common-attribute-placement.
    def test_rejects_the_captured_schematron_failure(self):
        # The claim names a specific adversity -- a manifest that puts a common
        # attribute on both AdaptationSet and Representation -- so the test has
        # to read the captured message, not merely observe that some FAIL was
        # refused. Asserting only on "verdict=FAIL" would keep passing if the
        # fixture were replaced with any other Schematron failure, and the claim
        # would quietly become about nothing.
        failure = json.loads(FAIL_REPORT)["Schematron"]["MPD"]["test"][0]
        self.assertEqual("FAIL", failure["state"])
        self.assertEqual(
            ["Common attributes for AdaptationSet and Representation shall either"
             " be in one of the elements but not in both."],
            failure["messages"],
        )
        with self.assertRaisesRegex(dashif.ValidationError, r"\$\.Schematron\.MPD\.test\[0\] state=FAIL"):
            dashif.evaluate_output(FAIL_REPORT)

    def test_rejects_a_nested_validation_failure_even_when_the_top_level_passes(self):
        with self.assertRaisesRegex(dashif.ValidationError, "Schematron"):
            dashif.evaluate_output(report(nested="FAIL"))

    def test_rejects_malformed_json(self):
        with self.assertRaisesRegex(dashif.ValidationError, "not one JSON"):
            dashif.evaluate_output("not json")

    def test_rejects_a_missing_top_level_verdict(self):
        with self.assertRaisesRegex(dashif.ValidationError, "top-level verdict"):
            dashif.evaluate_output(json.dumps({"Schematron": {"verdict": "PASS"}}))

    def test_rejects_a_pass_that_omits_the_expected_modules(self):
        with self.assertRaisesRegex(dashif.ValidationError, "omits required outcomes"):
            dashif.evaluate_output(json.dumps({"verdict": "PASS"}))

    def test_rejects_an_unknown_verdict_instead_of_treating_it_as_a_pass(self):
        with self.assertRaisesRegex(dashif.ValidationError, "unknown verdict"):
            dashif.evaluate_output(json.dumps({"verdict": "WARN"}))


class DockerBoundaryTest(unittest.TestCase):
    def test_runtime_has_no_network_and_mounts_only_the_manifest_directory_read_only(self):
        manifest = pathlib.Path("/tmp/fixture/manifest.mpd.golden")
        command = dashif.docker_command(manifest, "validator:test")
        self.assertIn("--network=none", command)
        self.assertTrue(command[command.index("--volume") + 1].endswith("/tmp/fixture:/work:ro"), command)
        self.assertEqual(["validator:test", "-C", "file:///work/manifest.mpd.golden"], command[-3:])

    def test_missing_docker_fails_by_name(self):
        with self.assertRaisesRegex(dashif.ValidationError, "docker is not on PATH"):
            dashif.require_docker(which=lambda _name: None)

    def test_an_unreachable_daemon_fails_by_name(self):
        runner = lambda *args, **kwargs: _Completed(1, stderr="daemon unavailable")
        with self.assertRaisesRegex(dashif.ValidationError, "daemon unavailable"):
            dashif.require_docker(which=lambda _name: "/usr/bin/docker", runner=runner)

    def test_a_nonzero_validator_process_is_not_parsed_as_a_result(self):
        runner = lambda *args, **kwargs: _Completed(125, stderr="image missing")
        with self.assertRaisesRegex(dashif.ValidationError, "image missing"):
            dashif.validate_manifest("/tmp/manifest.mpd.golden", runner=runner)

    def test_the_nondeterministic_stats_timestamp_is_not_archived(self):
        runner = lambda *args, **kwargs: _Completed(stdout=report())
        manifest = dashif.ROOT / "internal" / "dash" / "testdata" / "synthetic.mpd.golden"
        result, normalized = dashif.validate_manifest(manifest, runner=runner)
        self.assertEqual("PASS", result["verdict"])
        self.assertNotIn("Stats", normalized)

class EvidenceDriftTest(unittest.TestCase):
    def test_committed_evidence_drift_fails(self):
        summary = {"results": []}
        with tempfile.TemporaryDirectory() as scratch:
            expected = pathlib.Path(scratch) / "expected.json"
            expected.write_text("{}\n", encoding="utf-8")
            with self.assertRaisesRegex(dashif.ValidationError, "has drifted"):
                dashif.check_or_write(summary, expected)

    def test_write_then_check_is_stable(self):
        summary = {"results": [{"document": "one.mpd", "verdict": "PASS"}]}
        with tempfile.TemporaryDirectory() as scratch:
            expected = pathlib.Path(scratch) / "expected.json"
            dashif.check_or_write(summary, expected, write=True)
            dashif.check_or_write(summary, expected)


if __name__ == "__main__":
    unittest.main()
