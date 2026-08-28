"""Tests for dashif.py -- no cloudflared, no network, no real DASH-IF
traffic.

cloudflared is not installed on this machine (verified with `command -v
cloudflared`), so the teardown claims in dashif.py's docstrings --
"cloudflared is always terminated, on every exit path" -- are proved here
against a **stub `cloudflared` binary**: a short shell script, written into
a `tempfile.TemporaryDirectory()`, that prints a fabricated quick-tunnel
banner and then sleeps. `TeardownTest` runs `dashif.run()` against that
real (stub) child process and polls its real pid afterward with
`os.kill(pid, 0)` -- not the returncode alone, which start_tunnel/stop_tunnel
could report without the process having actually exited -- on four exit
paths: pass, forced parser failure, an exception raised out of `submit`,
and a signal delivered mid-run. This is the only way this suite can prove
teardown without cloudflared installed; see the handover this session
inherited (31-handover-phase-5-closed.md) for the same constraint
hack/player/test_drive_safari.py already worked under for safaridriver.

`unittest discover` (not `python3 -m unittest hack.conformance.test_dashif`)
is what actually runs this file: nothing under hack/ has an __init__.py,
so the dotted form cannot import (Makefile's conformance-verdict-check
comment and player-driver-check's own comment both record the same
finding; the discover form is `make conformance-verdict-check`'s existing
recipe, and this file joins that lane by living beside msvverdict.py).
"""
import io
import os
import pathlib
import signal
import tempfile
import time
import unittest
import urllib.error
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

import dashif

TESTDATA = pathlib.Path(__file__).with_name("testdata")


def load_fixture(name):
    return (TESTDATA / name).read_text(encoding="utf-8")


PASS_FIXTURE = load_fixture("dashif-pass.html")
FAIL_FIXTURE = load_fixture("dashif-fail.html")


# ---------------------------------------------------------------------------
# resolve_cloudflared: same PATH-then-known-locations shape as
# drive-safari.py's resolve_safaridriver, tested the same way.
# ---------------------------------------------------------------------------
class ResolveCloudflaredTest(unittest.TestCase):
    def test_prefers_a_binary_found_on_path(self):
        found = dashif.resolve_cloudflared(which=lambda name: "/usr/bin/cloudflared" if name == "cloudflared" else None)
        self.assertEqual("/usr/bin/cloudflared", found)

    def test_falls_back_to_the_known_locations_when_not_on_path(self):
        found = dashif.resolve_cloudflared(
            which=lambda name: None,
            candidates=("/opt/homebrew/bin/cloudflared",),
            isfile=lambda path: path == "/opt/homebrew/bin/cloudflared",
            access=lambda path, mode: True,
        )
        self.assertEqual("/opt/homebrew/bin/cloudflared", found)

    def test_returns_none_when_nowhere_is_found(self):
        found = dashif.resolve_cloudflared(which=lambda name: None, candidates=(), isfile=lambda p: False, access=lambda p, m: False)
        self.assertIsNone(found)


# ---------------------------------------------------------------------------
# visible_text: the extractor evaluate_document() relies on to read a page
# the way a person would, not as raw tag soup a <script> string could trip.
# ---------------------------------------------------------------------------
class VisibleTextTest(unittest.TestCase):
    def test_strips_script_and_style_content_but_keeps_surrounding_text(self):
        html = "<body><p>before</p><script>var msg = 'does not exist';</script><p>after</p></body>"
        text = dashif.visible_text(html)
        self.assertEqual("before after", text)

    def test_collapses_whitespace_between_nodes(self):
        html = "<body>\n  <p>one</p>\n\n  <p>two</p>\n</body>"
        self.assertEqual("one two", dashif.visible_text(html))


# ---------------------------------------------------------------------------
# evaluate_document: the unstable HTML parser, so it is the tested part.
#
# Mutation-checked, by name:
#   - delete `if found_fail: return not-ok` from evaluate_document() and
#     test_a_page_with_both_markers_is_not_a_pass fails, because the page
#     would then pass on PASS_MARKER alone with the failure marker ignored.
#   - delete `if PASS_MARKER not in text: return not-ok` and
#     test_a_page_with_neither_marker_is_not_a_pass (and
#     test_an_empty_page_is_not_a_pass) fail, because a page with neither
#     marker would fall through to a pass once status/FAIL_MARKERS are
#     clear.
# ---------------------------------------------------------------------------
class EvaluateDocumentTest(unittest.TestCase):
    def test_the_pass_fixture_is_accepted(self):
        verdict = dashif.evaluate_document(200, PASS_FIXTURE)
        self.assertTrue(verdict["ok"], verdict["reason"])

    def test_the_fail_fixture_is_rejected_on_status_alone(self):
        # The real capture is HTTP 500, which fails closed before the
        # marker check ever runs -- belt and suspenders over the marker
        # match below.
        verdict = dashif.evaluate_document(500, FAIL_FIXTURE)
        self.assertFalse(verdict["ok"])
        self.assertIn("500", verdict["reason"])

    def test_the_fail_fixture_is_rejected_by_its_marker_alone_even_at_200(self):
        # A future deployment could start answering 200 with the same
        # validator-reported error body; the marker check must not depend
        # on the transport status agreeing with it.
        verdict = dashif.evaluate_document(200, FAIL_FIXTURE)
        self.assertFalse(verdict["ok"])
        self.assertIn("does not exist", verdict["reason"])

    def test_an_empty_page_is_not_a_pass(self):
        verdict = dashif.evaluate_document(200, "")
        self.assertFalse(verdict["ok"])

    def test_an_unrecognized_page_is_not_a_pass(self):
        verdict = dashif.evaluate_document(200, "<html><body>Nothing recognizable about this response.</body></html>")
        self.assertFalse(verdict["ok"])

    def test_a_page_with_both_markers_is_not_a_pass(self):
        html = f"<html><body><p>{dashif.PASS_MARKER}</p><p>does not exist</p></body></html>"
        verdict = dashif.evaluate_document(200, html)
        self.assertFalse(verdict["ok"])

    def test_a_page_with_neither_marker_is_not_a_pass(self):
        html = "<html><body><p>An ordinary page carrying neither marker.</p></body></html>"
        verdict = dashif.evaluate_document(200, html)
        self.assertFalse(verdict["ok"])

    def test_a_non_200_status_is_not_a_pass_even_with_the_pass_marker_present(self):
        html = f"<html><body><p>{dashif.PASS_MARKER}</p></body></html>"
        verdict = dashif.evaluate_document(503, html)
        self.assertFalse(verdict["ok"])


# ---------------------------------------------------------------------------
# wait_for_tunnel_url: fake process/select/reader/clock, no real fd, no
# real waiting -- and one case (test_a_multi_line_banner_delivered_in_one_
# chunk_is_still_found) that pins the exact race this function's own
# docstring names: a select()-ready event followed by a read that returns
# every currently buffered line at once, several of which are not the
# match.
# ---------------------------------------------------------------------------
class _FakeStdout:
    def fileno(self):
        return -1  # never touches a real fd: reader/select_fn/set_blocking are all faked below


class _FakeProcess:
    def __init__(self, exits_immediately=False):
        self.stdout = _FakeStdout()
        self.returncode = 1 if exits_immediately else None

    def poll(self):
        return self.returncode


def _always_ready(rlist, wlist, xlist, timeout):
    return (rlist, [], [])


def _never_ready(rlist, wlist, xlist, timeout):
    return ([], [], [])


def _fake_reader(chunks):
    """Each call returns the next queued chunk, or b"" once exhausted --
    the shape of one os.read() call per readiness event, which is exactly
    what lets a test fabricate "five lines arrived in one chunk"."""
    remaining = list(chunks)

    def reader(fd, size):
        return remaining.pop(0) if remaining else b""

    return reader


def _noop_set_blocking(fd, blocking):
    pass


class TunnelURLParsingTest(unittest.TestCase):
    def test_returns_the_url_once_a_matching_line_is_read(self):
        process = _FakeProcess()
        reader = _fake_reader([
            b"2024-01-01T00:00:00Z INF some banner text\n",
            b"2024-01-01T00:00:00Z INF https://fake-name.trycloudflare.com\n",
        ])
        url = dashif.wait_for_tunnel_url(
            process, timeout=5, now=lambda: 0.0, select_fn=_always_ready,
            reader=reader, set_blocking=_noop_set_blocking,
        )
        self.assertEqual("https://fake-name.trycloudflare.com", url)

    def test_a_multi_line_banner_delivered_in_one_chunk_is_still_found(self):
        # Regression for the race wait_for_tunnel_url's own docstring
        # names: one os.read() handing back cloudflared's whole banner at
        # once, matching line last. A version that only ever inspected the
        # first line of a chunk would miss this.
        process = _FakeProcess()
        reader = _fake_reader([
            b"line one\nline two\nhttps://fake-name.trycloudflare.com\nline four\n",
        ])
        url = dashif.wait_for_tunnel_url(
            process, timeout=5, now=lambda: 0.0, select_fn=_always_ready,
            reader=reader, set_blocking=_noop_set_blocking,
        )
        self.assertEqual("https://fake-name.trycloudflare.com", url)

    def test_raises_tunnel_failed_to_start_when_the_process_exits_first(self):
        process = _FakeProcess(exits_immediately=True)
        with self.assertRaises(dashif.TunnelFailedToStart):
            dashif.wait_for_tunnel_url(
                process, timeout=5, now=lambda: 0.0, select_fn=_always_ready,
                reader=_fake_reader([]), set_blocking=_noop_set_blocking,
            )

    def test_raises_tunnel_url_timeout_when_nothing_matches_before_the_deadline(self):
        process = _FakeProcess()
        clock = {"t": 0.0}

        def advancing_now():
            clock["t"] += 1.0
            return clock["t"]

        with self.assertRaises(dashif.TunnelURLTimeout):
            dashif.wait_for_tunnel_url(
                process, timeout=2, now=advancing_now, select_fn=_never_ready,
                reader=_fake_reader([b"no url on this line\n"]), set_blocking=_noop_set_blocking,
            )


# ---------------------------------------------------------------------------
# The stub cloudflared: a real child process, so wait_for_tunnel_url and
# stop_tunnel/run() are proved against genuine subprocess behavior, not
# only fakes -- and TeardownTest can poll a real pid afterward.
# ---------------------------------------------------------------------------
# `exec sleep 300`, not a plain `sleep 300` -- found the hard way, mid
# session: a plain trailing command runs as a *forked child* of this
# script's own /bin/sh, so SIGTERM (stop_tunnel's first escalation step)
# kills the shell and leaves that `sleep` orphaned and still running for
# its own 300s, invisible to poll()/wait() because it was never this
# process's child to begin with -- reparented to init instead. A dozen
# stress-test iterations left a hundred-plus real `sleep 300` processes on
# this machine before this line read `exec`. `exec` replaces the shell's
# own process image with `sleep` *in place*, same pid, so the one SIGTERM
# stop_tunnel already sends is the one signal that actually needs sending.
STUB_CLOUDFLARED_SCRIPT = """#!/bin/sh
echo "2024-01-01T00:00:00Z INF +----------------------------------------------------------------------------+"
echo "2024-01-01T00:00:00Z INF |  Your quick Tunnel has been created! Visit it at:                           |"
echo "2024-01-01T00:00:00Z INF |  https://fake-tunnel-abc123.trycloudflare.com                               |"
echo "2024-01-01T00:00:00Z INF +----------------------------------------------------------------------------+"
exec sleep 300
"""


def _write_stub_cloudflared(directory):
    path = pathlib.Path(directory) / "cloudflared"
    path.write_text(STUB_CLOUDFLARED_SCRIPT, encoding="utf-8")
    path.chmod(0o755)
    return str(path)


def _process_is_alive(pid):
    """poll(), not a cached returncode -- os.kill(pid, 0) asks the kernel
    directly whether the pid still exists, which is what TeardownTest
    actually needs proved."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


def _capturing_popen(captured):
    """Wrap the real subprocess.Popen so a test can inspect the exact
    process object dashif.run() started, without dashif.run() itself
    returning one."""
    import subprocess

    def _popen(*args, **kwargs):
        process = subprocess.Popen(*args, **kwargs)
        captured.append(process)
        return process

    return _popen


class TunnelURLFromARealProcessTest(unittest.TestCase):
    def test_wait_for_tunnel_url_reads_a_real_subprocess_and_stop_tunnel_reaps_it(self):
        with tempfile.TemporaryDirectory() as scratch:
            stub = _write_stub_cloudflared(scratch)
            process = dashif.start_tunnel(stub, "http://127.0.0.1:1")
            try:
                url = dashif.wait_for_tunnel_url(process, timeout=5)
                self.assertEqual("https://fake-tunnel-abc123.trycloudflare.com", url)
            finally:
                dashif.stop_tunnel(process)
                if process.poll() is None:
                    # Defense in depth -- see TeardownTest._run's own
                    # comment on why this suite never trusts stop_tunnel
                    # alone to guarantee a clean machine.
                    try:
                        os.kill(process.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
            self.assertFalse(_process_is_alive(process.pid))


# ---------------------------------------------------------------------------
# submit_document: fake opener, mirrors WebDriverClient's own opener
# pattern in hack/player/drive-safari.py -- no real HTTP traffic.
# ---------------------------------------------------------------------------
class _FakeHTTPResponse:
    def __init__(self, status, body):
        self.status = status
        self._body = body.encode("utf-8")

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def read(self):
        return self._body


class SubmitDocumentTest(unittest.TestCase):
    def test_sends_a_get_with_the_mpd_url_query_encoded(self):
        calls = []

        def opener(request, timeout=None):
            calls.append(request)
            return _FakeHTTPResponse(200, PASS_FIXTURE)

        dashif.submit_document("https://conformance.example", "https://tunnel.example/channels/demo/dash/manifest.mpd", opener=opener)
        self.assertEqual(1, len(calls))
        self.assertEqual("GET", calls[0].get_method())
        self.assertEqual(
            "https://conformance.example/mpd?url=https%3A%2F%2Ftunnel.example%2Fchannels%2Fdemo%2Fdash%2Fmanifest.mpd",
            calls[0].full_url,
        )

    def test_returns_status_and_body_on_success(self):
        status, body = dashif.submit_document(
            "https://conformance.example", "https://tunnel.example/x.mpd",
            opener=lambda request, timeout=None: _FakeHTTPResponse(200, PASS_FIXTURE),
        )
        self.assertEqual(200, status)
        self.assertEqual(PASS_FIXTURE, body)

    def test_returns_status_and_body_on_an_http_error_response(self):
        def opener(request, timeout=None):
            raise urllib.error.HTTPError(request.full_url, 500, "Internal Server Error", None, io.BytesIO(FAIL_FIXTURE.encode("utf-8")))

        status, body = dashif.submit_document("https://conformance.example", "https://tunnel.example/x.mpd", opener=opener)
        self.assertEqual(500, status)
        self.assertEqual(FAIL_FIXTURE, body)

    def test_raises_runtime_error_when_the_endpoint_is_unreachable(self):
        def opener(request, timeout=None):
            raise urllib.error.URLError("connection refused")

        with self.assertRaises(RuntimeError):
            dashif.submit_document("https://conformance.example", "https://tunnel.example/x.mpd", opener=opener)


# ---------------------------------------------------------------------------
# run(): teardown proved on every exit path, against a real (stub) child
# process. This is the section 23-...md and the plan's own success
# criterion ("tears down its tunnel on both pass and forced parser
# failure") actually need, and the only form this session can run without
# cloudflared installed.
# ---------------------------------------------------------------------------
def _fake_submit(status, body):
    def submit(endpoint, mpd_url, timeout=None):
        return status, body

    return submit


def _raising_submit(exc):
    def submit(endpoint, mpd_url, timeout=None):
        raise exc

    return submit


class TeardownTest(unittest.TestCase):
    def setUp(self):
        self._original_sigterm_handler = signal.getsignal(signal.SIGTERM)

    def tearDown(self):
        signal.signal(signal.SIGTERM, self._original_sigterm_handler)

    # run()'s progress lines go to a throwaway buffer rather than the real
    # stdout: conformance-verdict-check is wired into `make check`, and a
    # hermetic gate that prints a dozen "tunnel up at
    # https://fake-tunnel-abc123.trycloudflare.com" lines on every green
    # build teaches an operator to skim past its output. No test here
    # asserts on these lines -- MainTest owns the operator-facing wording.
    def _run(self, submit, out_dir):
        captured = []
        with tempfile.TemporaryDirectory() as scratch:
            stub = _write_stub_cloudflared(scratch)
            code_or_exc = None
            try:
                with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    code_or_exc = dashif.run(
                        "http://127.0.0.1:1", "demo", stub,
                        out_dir=out_dir, tunnel_timeout_seconds=5,
                        popen=_capturing_popen(captured), submit=submit,
                    )
            finally:
                self.assertEqual(1, len(captured), "dashif.run() never started the stub cloudflared process")
                still_alive = _process_is_alive(captured[0].pid)
                if still_alive:
                    # Defense in depth: this suite leaked a hundred-plus
                    # real `sleep 300` processes onto this machine earlier
                    # in this same session (a forked-not-exec'd stub
                    # script, fixed in _write_stub_cloudflared's own
                    # comment) before a test caught it. A SIGKILL here
                    # means a *regression* costs one leaked process for the
                    # length of this test run, never for the full 300s the
                    # stub would otherwise sleep.
                    try:
                        os.kill(captured[0].pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                self.assertFalse(still_alive, "the stub cloudflared process outlived run()")
            return code_or_exc

    def test_teardown_happens_on_the_pass_path(self):
        with tempfile.TemporaryDirectory() as out_dir:
            code = self._run(_fake_submit(200, PASS_FIXTURE), out_dir)
        self.assertEqual(0, code)

    def test_teardown_happens_on_a_forced_parser_failure(self):
        with tempfile.TemporaryDirectory() as out_dir:
            code = self._run(_fake_submit(200, "<html><body>Nothing recognizable.</body></html>"), out_dir)
        self.assertEqual(1, code)

    def test_teardown_happens_when_submit_raises(self):
        with tempfile.TemporaryDirectory() as out_dir:
            with self.assertRaises(RuntimeError):
                self._run(_raising_submit(RuntimeError("network exploded (simulated)")), out_dir)

    def test_teardown_happens_on_a_signal_delivered_mid_run(self):
        dashif._install_signal_handlers()

        def self_terminating_submit(endpoint, mpd_url, timeout=None):
            os.kill(os.getpid(), signal.SIGTERM)
            time.sleep(0.05)
            raise AssertionError("SIGTERM's handler should have raised before this line ran")

        with tempfile.TemporaryDirectory() as out_dir:
            with self.assertRaises(dashif._Interrupted):
                self._run(self_terminating_submit, out_dir)


# ---------------------------------------------------------------------------
# main(): the not-installed path -- the one this session can exercise
# end to end, since cloudflared genuinely is not on this machine.
# ---------------------------------------------------------------------------
class MainNotFoundPathTest(unittest.TestCase):
    def test_main_names_cloudflared_and_the_install_command_when_it_is_missing(self):
        with mock.patch.object(dashif, "resolve_cloudflared", return_value=None):
            out, err = io.StringIO(), io.StringIO()
            with redirect_stdout(out), redirect_stderr(err):
                code = dashif.main(["--origin", "http://127.0.0.1:8081"])
        self.assertEqual(1, code)
        self.assertIn("cloudflared", err.getvalue())
        self.assertIn("brew install cloudflared", err.getvalue())


if __name__ == "__main__":
    unittest.main()
