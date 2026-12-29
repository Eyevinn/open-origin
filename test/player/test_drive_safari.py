"""Tests for drive-safari.py -- no Safari, no safaridriver, no network.

Following test/conformance/test_msvverdict.py's convention of a stdlib-only
sibling import, except drive-safari.py's filename carries a hyphen (to match
how it is invoked as a script: `python3 test/player/drive-safari.py ...`,
mirroring test/conformance/msvverdict.py's own script convention) and a
hyphenated name cannot be `import`ed directly. It is loaded here by path
with importlib instead -- still no third-party dependency, still exercised
as the exact module the Makefile target runs.

Scope, deliberately: the pure verdicts (evaluate_snapshot,
missing_surface_reason, is_not_enabled), the preflight that answers before a
browser exists, and the teardown guarantees (run_check always deletes the
session; quit_automation_safari kills exactly the leaked Safari and nothing
else). Plumbing -- request bodies, endpoint paths, response parsing -- is
exercised only through those, via unittest.mock, never through injected
parameters on the production functions.
"""
import importlib.util
import io
import itertools
import pathlib
import socket
import unittest
import urllib.error
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

MODULE_PATH = pathlib.Path(__file__).with_name("drive-safari.py")


def _load_module():
    spec = importlib.util.spec_from_file_location("drive_safari", MODULE_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


drive_safari = _load_module()


class FakeHTTPResponse:
    """A minimal stand-in for the object urllib.request.urlopen's context
    manager yields: .status and .read()."""

    def __init__(self, status, body):
        self.status = status
        self._body = body.encode("utf-8") if isinstance(body, str) else body

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def read(self):
        return self._body


class FakeOpener:
    """Replays a canned sequence of responses (or raised errors), one per
    call, and records every request made -- so a test can both fabricate an
    HTTP conversation and assert exactly what was sent. Swapped in by
    patching default_opener_for, never by a parameter on the code under
    test."""

    def __init__(self, responses):
        self._responses = list(responses)
        self.calls = []

    def __call__(self, request, timeout=None):
        self.calls.append({"method": request.get_method(), "url": request.full_url, "body": request.data})
        item = self._responses.pop(0)
        if isinstance(item, Exception):
            raise item
        return item


class EvaluateSnapshotTest(unittest.TestCase):
    def test_passes_when_advancing_at_1x_with_no_media_error(self):
        before = {"currentTime": 10.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        after = {"currentTime": 18.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        verdict = drive_safari.evaluate_snapshot(before, after)
        self.assertTrue(verdict["ok"])

    def test_fails_on_a_named_media_error_even_if_time_advanced(self):
        before = {"currentTime": 10.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        after = {"currentTime": 18.0, "playbackRate": 1.0, "paused": False, "mediaError": "MEDIA_ERR_NETWORK", "mediaErrorMessage": "boom"}
        verdict = drive_safari.evaluate_snapshot(before, after)
        self.assertFalse(verdict["ok"])
        self.assertIn("MEDIA_ERR_NETWORK", verdict["reason"])

    def test_fails_when_currentTime_never_advances(self):
        before = {"currentTime": 10.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        after = {"currentTime": 10.05, "playbackRate": 1.0, "paused": False, "mediaError": None}
        verdict = drive_safari.evaluate_snapshot(before, after)
        self.assertFalse(verdict["ok"])

    def test_fails_when_playback_rate_is_not_1x(self):
        before = {"currentTime": 10.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        after = {"currentTime": 18.0, "playbackRate": 2.0, "paused": False, "mediaError": None}
        verdict = drive_safari.evaluate_snapshot(before, after)
        self.assertFalse(verdict["ok"])

    def test_fails_when_paused(self):
        before = {"currentTime": 10.0, "playbackRate": 1.0, "paused": False, "mediaError": None}
        after = {"currentTime": 18.0, "playbackRate": 1.0, "paused": True, "mediaError": None}
        verdict = drive_safari.evaluate_snapshot(before, after)
        self.assertFalse(verdict["ok"])


class FakeClient:
    """A duck-typed stand-in for WebDriverClient used to test run_check's
    control flow (in particular, that it always tears down) without any
    HTTP machinery at all. Script-aware: run_check also fires PLAY_SCRIPT
    (see its doc comment), which must not consume the snapshot queue or
    count toward `fail_at` -- only SNAPSHOT_SCRIPT calls do either."""

    def __init__(self, snapshots, fail_at=None, probe=None):
        self.session_id = None
        self._snapshots = list(snapshots)
        self._fail_at = fail_at
        self.navigated_to = None
        self.delete_calls = 0
        self.play_calls = 0
        self.probe_calls = 0
        self.snapshot_calls = 0
        # A page that does define the harness surface is the ordinary case;
        # a test that wants the other one passes `probe` explicitly.
        self.probe = probe if probe is not None else {
            "present": True,
            "href": "http://127.0.0.1:8000/native.html?channel=ladder",
            "title": "open-origin — Safari native HLS",
            "hasVideo": True,
        }

    def new_session(self):
        self.session_id = "s-1"
        return self.session_id

    def navigate(self, url):
        self.navigated_to = url

    def execute_script(self, script, args=None):
        if script == drive_safari.PROBE_SCRIPT:
            self.probe_calls += 1
            return self.probe
        if script == drive_safari.PLAY_SCRIPT:
            self.play_calls += 1
            return None
        self.snapshot_calls += 1
        if self._fail_at is not None and self.snapshot_calls == self._fail_at:
            raise drive_safari.WebDriverError("execute failed")
        return self._snapshots.pop(0)

    def delete_session(self):
        self.delete_calls += 1
        self.session_id = None


def run_check_quietly(client, base_url, channel, **kwargs):
    """run_check with an empty process table and no real waiting -- no
    pgrep, no signals, no sleep."""
    with mock.patch.object(drive_safari, "automation_safari_pids", return_value=set()), \
         mock.patch("time.sleep"):
        return drive_safari.run_check(client, base_url, channel, **kwargs)


class RunCheckTest(unittest.TestCase):
    def test_a_healthy_run_reports_ok_and_tears_down_the_session(self):
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},  # readiness poll
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},  # after wait
        ])
        result = run_check_quietly(client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5)
        self.assertTrue(result["ok"])
        self.assertEqual(client.delete_calls, 1)
        self.assertEqual(client.navigated_to, "http://127.0.0.1:8000/native.html?channel=ladder")
        # Regression: measured directly against real Safari -- even with
        # webkit:alwaysAllowAutoplay granted, native.html's own <video
        # autoplay> attribute never actually starts playback under
        # WebDriver navigation; run_check must nudge it once itself.
        self.assertGreaterEqual(client.play_calls, 1)

    def test_session_teardown_still_happens_when_execute_script_raises(self):
        client = FakeClient([{"readyState": 4, "currentTime": 1.0}], fail_at=2)
        with self.assertRaises(drive_safari.WebDriverError):
            run_check_quietly(client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5)
        self.assertEqual(client.delete_calls, 1, "delete_session must run even when the driven run raises")

    def test_never_reaching_readyState_reports_ok_false_without_raising(self):
        client = FakeClient([{"readyState": 0, "currentTime": 0}])
        # The clock jumps a full second per look, so the 0.5s budget expires
        # after one poll.
        with mock.patch.object(drive_safari, "automation_safari_pids", return_value=set()), \
             mock.patch("time.sleep"), \
             mock.patch("time.monotonic", side_effect=itertools.count(0.0, 1.0)):
            result = drive_safari.run_check(
                client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=0.5,
            )
        self.assertFalse(result["ok"])
        self.assertIn("readyState", result["reason"])
        self.assertEqual(client.delete_calls, 1)

    def test_a_safari_process_that_appeared_during_the_session_is_killed_after_delete_session(self):
        # Regression: DELETE /session ending the WebDriver session is not the
        # same thing as the Safari.app process actually being gone (measured
        # directly -- see quit_automation_safari's own doc comment). This
        # proves run_check closes that gap: a pid that appears only *during*
        # the session (not present in the before-snapshot, present in the
        # after-snapshot) is killed, and killing happens strictly after
        # delete_session, never before.
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        # Call 1: before-session snapshot (empty). Call 2: after-session
        # snapshot (4242 appeared). Call 3+: quit_automation_safari's own
        # SIGTERM->SIGKILL confirmation poll -- empty again, as a real
        # process table would report once SIGTERM actually took effect, so
        # the escalation loop confirms and stops without ever reaching
        # SIGKILL.
        calls = {"n": 0}

        def list_pids():
            calls["n"] += 1
            return {4242} if calls["n"] == 2 else set()

        order = []
        killed = []
        real_delete = client.delete_session

        def delete_session():
            order.append("delete_session")
            real_delete()

        client.delete_session = delete_session

        def kill(pid, sig):
            order.append(("kill", pid, sig))
            killed.append((pid, sig))

        with mock.patch.object(drive_safari, "automation_safari_pids", side_effect=list_pids), \
             mock.patch("time.sleep"), \
             mock.patch("time.monotonic", return_value=0.0), \
             mock.patch("os.kill", side_effect=kill):
            drive_safari.run_check(client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5)
        self.assertIn((4242, drive_safari.signal.SIGTERM), killed)
        self.assertNotIn((4242, drive_safari.signal.SIGKILL), killed, "SIGTERM alone was enough; SIGKILL must not fire once the pid is confirmed gone")
        self.assertEqual(order.index("delete_session"), 0, "the WebDriver session must end before Safari itself is killed")


class IsNotEnabledTest(unittest.TestCase):
    def test_recognizes_the_remote_automation_phrase(self):
        self.assertTrue(drive_safari.is_not_enabled("Enable Remote Automation in the Develop menu"))

    def test_recognizes_enable_plus_safaridriver(self):
        self.assertTrue(drive_safari.is_not_enabled("run safaridriver --enable as root"))

    def test_does_not_misfire_on_an_unrelated_message(self):
        self.assertFalse(drive_safari.is_not_enabled("connection refused"))

    def test_handles_empty_input(self):
        self.assertFalse(drive_safari.is_not_enabled(""))
        self.assertFalse(drive_safari.is_not_enabled(None))


class AllocateLoopbackPortTest(unittest.TestCase):
    def test_the_returned_port_is_immediately_rebindable(self):
        port = drive_safari.allocate_loopback_port()
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            sock.bind(("127.0.0.1", port))  # must not raise "address in use"
        finally:
            sock.close()


class FakeCompletedProcess:
    """Stand-in for subprocess.run's return value -- only .stdout is read."""

    def __init__(self, stdout=""):
        self.stdout = stdout


class AutomationSafariPidsTest(unittest.TestCase):
    def test_parses_whitespace_separated_pids_from_pgrep_stdout(self):
        with mock.patch("subprocess.run", return_value=FakeCompletedProcess("111\n222\n")) as run:
            pids = drive_safari.automation_safari_pids()
        self.assertEqual(pids, {111, 222})
        # The pattern must key on --automation, the flag safaridriver alone
        # launches Safari with -- never matching a person's own Safari.
        args, kwargs = run.call_args
        self.assertIn(drive_safari.AUTOMATION_SAFARI_PATTERN, args[0])

    def test_returns_empty_set_when_pgrep_finds_nothing(self):
        with mock.patch("subprocess.run", return_value=FakeCompletedProcess("")):
            self.assertEqual(drive_safari.automation_safari_pids(), set())

    def test_returns_empty_set_rather_than_raising_when_pgrep_itself_is_missing(self):
        with mock.patch("subprocess.run", side_effect=OSError("no such file")):
            self.assertEqual(drive_safari.automation_safari_pids(), set())

    def test_returns_empty_set_rather_than_raising_on_a_timeout(self):
        import subprocess as subprocess_module

        with mock.patch("subprocess.run", side_effect=subprocess_module.TimeoutExpired(cmd="pgrep", timeout=5)):
            self.assertEqual(drive_safari.automation_safari_pids(), set())


class QuitAutomationSafariTest(unittest.TestCase):
    def test_kills_nothing_when_no_new_pid_appeared(self):
        with mock.patch.object(drive_safari, "automation_safari_pids", return_value={111}), \
             mock.patch("os.kill") as kill:
            drive_safari.quit_automation_safari({111})
        kill.assert_not_called()

    def test_sigterms_a_pid_that_appeared_since_before_pids_was_captured(self):
        killed = []
        # First automation_safari_pids() call (inside quit_automation_safari's
        # own body, before signaling) sees the pid; the confirmation poll
        # after SIGTERM sees it gone, as a real process table would once
        # SIGTERM actually took effect -- the escalation loop then confirms
        # and stops immediately rather than looping on a clock that never
        # moves.
        with mock.patch.object(drive_safari, "automation_safari_pids", side_effect=[{111, 222}, {111}]), \
             mock.patch("time.sleep"), \
             mock.patch("time.monotonic", return_value=0.0), \
             mock.patch("os.kill", side_effect=lambda pid, sig: killed.append((pid, sig))):
            drive_safari.quit_automation_safari({111})
        self.assertIn((222, drive_safari.signal.SIGTERM), killed)
        self.assertNotIn((222, drive_safari.signal.SIGKILL), killed)

    def test_never_kills_a_pid_present_before_the_session_started(self):
        with mock.patch.object(drive_safari, "automation_safari_pids", return_value={111, 222}), \
             mock.patch("os.kill") as kill:
            drive_safari.quit_automation_safari({111, 222})
        kill.assert_not_called()

    def test_escalates_to_sigkill_only_once_the_timeout_elapses_with_the_pid_still_present(self):
        clock = {"t": 0.0}
        killed = []

        def sleep(seconds):
            clock["t"] += 10.0  # jump straight past the quit timeout

        with mock.patch.object(drive_safari, "automation_safari_pids", return_value={222}), \
             mock.patch("time.sleep", side_effect=sleep), \
             mock.patch("time.monotonic", side_effect=lambda: clock["t"]), \
             mock.patch("os.kill", side_effect=lambda pid, sig: killed.append((pid, sig))):
            drive_safari.quit_automation_safari(set())
        self.assertIn((222, drive_safari.signal.SIGTERM), killed)
        self.assertIn((222, drive_safari.signal.SIGKILL), killed)

    def test_a_missing_process_between_signal_and_confirmation_is_not_an_error(self):
        # The process could exit on its own between SIGTERM and the next
        # poll; os.kill on an already-gone pid raises ProcessLookupError,
        # which must be swallowed, not propagated. automation_safari_pids
        # reflects the same reality on its very next call (222 already gone),
        # so the confirmation poll exits immediately with no real-time wait.
        with mock.patch.object(drive_safari, "automation_safari_pids", side_effect=[{111, 222}, {111}]), \
             mock.patch("os.kill", side_effect=ProcessLookupError):
            drive_safari.quit_automation_safari({111})  # must not raise


class MainNotFoundPathTest(unittest.TestCase):
    def test_main_prints_the_enable_hint_and_exits_nonzero_when_safaridriver_is_missing(self):
        with mock.patch.object(drive_safari, "resolve_safaridriver", return_value=None):
            out, err = io.StringIO(), io.StringIO()
            with redirect_stdout(out), redirect_stderr(err):
                code = drive_safari.main(["--base-url", "http://127.0.0.1:8000"])
        self.assertEqual(code, 1)
        self.assertIn("safaridriver --enable", err.getvalue())


PAGE_URL = "http://127.0.0.1:8000/native.html?channel=demo"


class PlayerPageUrlTest(unittest.TestCase):
    # run_check navigates to this URL and preflight_reason fetches it. They
    # were two separate f-strings once; a check that fetches a different URL
    # than the one Safari is sent to can pass while the run fails.
    def test_the_url_preflight_fetches_is_the_url_run_check_navigates_to(self):
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        run_check_quietly(client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5)
        self.assertEqual(client.navigated_to, drive_safari.player_page_url("http://127.0.0.1:8000", "demo"))

    def test_a_trailing_slash_on_the_base_url_does_not_double_up(self):
        self.assertEqual(drive_safari.player_page_url("http://127.0.0.1:8000/", "demo"), PAGE_URL)


def preflight_with(opener, url=PAGE_URL, **kwargs):
    """preflight_reason with the HTTP opener replaced -- fabricated
    responses, nothing listening anywhere."""
    with mock.patch.object(drive_safari, "default_opener_for", lambda target: opener):
        return drive_safari.preflight_reason(url, **kwargs)


class PreflightTest(unittest.TestCase):
    """Regression for the M1 incident this function exists to answer.

    `make safari-check` was run with neither test/player/serve.py nor the
    origin it proxies to running. Safari navigated to a connection-refused
    error page -- which WebDriver reports as a *successful* navigation --
    PLAY_SCRIPT's `if (v && v.paused)` guard made it a silent no-op on that
    page, and the first unguarded statement, SNAPSHOT_SCRIPT, came back as
    `undefined is not an object (evaluating 'window.openOriginNative.snapshot')`.
    That names the JavaScript that failed and not one thing the operator can
    act on. Every test here asserts the condition is named instead.
    """

    def test_a_refused_connection_names_the_unreachable_address(self):
        reason = preflight_with(FakeOpener([urllib.error.URLError("Connection refused")]))
        self.assertIsNotNone(reason)
        self.assertIn("could not reach", reason)
        self.assertIn("127.0.0.1:8000", reason)
        self.assertIn("Connection refused", reason)

    def test_an_http_error_status_is_named_rather_than_treated_as_a_page(self):
        reason = preflight_with(FakeOpener([urllib.error.HTTPError(PAGE_URL, 404, "Not Found", {}, None)]))
        self.assertIsNotNone(reason)
        self.assertIn("404", reason)

    # socket.timeout is a bare OSError, not a URLError, so a
    # `except URLError` alone lets it out as a traceback.
    def test_a_read_timeout_becomes_a_named_reason_not_a_traceback(self):
        reason = preflight_with(FakeOpener([socket.timeout("timed out")]), timeout=3)
        self.assertIsNotNone(reason)
        self.assertIn("3", reason)
        self.assertIn("timed out", reason)

    def test_a_page_from_some_other_server_is_named_by_what_it_is_missing(self):
        reason = preflight_with(FakeOpener([FakeHTTPResponse(200, "<html><body>some other server</body></html>")]))
        self.assertIsNotNone(reason)
        self.assertIn(drive_safari.HARNESS_SURFACE, reason)

    # Structural, not incidental: the surface name the driver evaluates and
    # the surface name the page defines are one constant, and this proves the
    # committed native.html satisfies it. Rename it in only one of the two
    # files and this fails rather than a Safari run failing later.
    def test_the_committed_native_html_satisfies_preflight(self):
        body = MODULE_PATH.with_name("native.html").read_text(encoding="utf-8")
        self.assertIsNone(preflight_with(FakeOpener([FakeHTTPResponse(200, body)])))
        self.assertIn(drive_safari.HARNESS_SURFACE, drive_safari.SNAPSHOT_SCRIPT)

    def test_preflight_gets_the_page_it_was_given(self):
        opener = FakeOpener([FakeHTTPResponse(200, "")])
        preflight_with(opener)
        self.assertEqual(opener.calls[0]["method"], "GET")
        self.assertEqual(opener.calls[0]["url"], PAGE_URL)


class LoopbackProxyTest(unittest.TestCase):
    """Regression, found while writing PreflightTest above and measured on
    this machine: with a macOS system proxy configured, Python routes even
    127.0.0.1 through it -- `urllib.request.proxy_bypass('127.0.0.1:8000')`
    is False. A preflight made that way answers with what the proxy thinks of
    the origin, so a machine whose proxy is down would fail a run whose
    player page is perfectly fine. That is a worse failure than the unnamed
    one this whole change removes: it is a false negative, not a vague one.
    """

    def test_loopback_forms_are_recognized(self):
        for url in ("http://127.0.0.1:8000/native.html", "http://localhost:8000/x",
                    "http://127.5.5.5:1/x", "http://[::1]:8000/x"):
            self.assertTrue(drive_safari.is_loopback_url(url), url)

    def test_a_real_host_is_not_treated_as_loopback(self):
        for url in ("http://example.com:8000/x", "http://10.0.0.4:8000/x"):
            self.assertFalse(drive_safari.is_loopback_url(url), url)

    def test_a_loopback_page_is_reached_even_when_a_dead_proxy_is_configured(self):
        import http.server
        import threading

        body = b"<html><script>window.openOriginNative = {snapshot() {}};</script></html>"

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        port = server.server_address[1]
        # Port 1 is nothing's proxy. Without the loopback bypass this GET
        # goes there and preflight names a failure for a page that is up.
        with mock.patch.dict("os.environ", {"http_proxy": "http://127.0.0.1:1"}):
            try:
                reason = drive_safari.preflight_reason(
                    f"http://127.0.0.1:{port}/native.html?channel=demo", timeout=5
                )
            finally:
                server.shutdown()
                server.server_close()
        self.assertIsNone(reason, f"loopback preflight went through the proxy: {reason}")


class OriginDownHintTest(unittest.TestCase):
    """The hint is one committed file shared by this script, drive.mjs's
    inline preflight and the Makefile's `conformance` guard, so the three
    lanes with the same posture cannot answer the same question three
    different ways."""

    def test_the_hint_is_the_committed_shared_file_not_a_copy_of_its_words(self):
        on_disk = MODULE_PATH.parent.parent.joinpath("origin-down.txt").read_text(encoding="utf-8")
        self.assertEqual(drive_safari.origin_down_hint(), on_disk)

    def test_the_shared_hint_names_the_commands_that_start_each_missing_piece(self):
        hint = drive_safari.origin_down_hint()
        for needle in ("ffmpeg", "open-origin serve", "serve.py",
                       "make conformance", "make player-check", "make safari-check"):
            self.assertIn(needle, hint)

    def test_a_missing_hint_file_degrades_to_a_short_answer_instead_of_raising(self):
        with mock.patch.object(drive_safari, "HINT_PATH", "/nonexistent/origin-down.txt"):
            hint = drive_safari.origin_down_hint()
        self.assertIn("Running it", hint)


class RunCheckProbeTest(unittest.TestCase):
    """Preflight runs before Safari launches, so it cannot see what the
    *browser* ended up on -- a redirect, a cached page, or native.html's own
    script throwing before line 73 all still produce a page with no harness
    surface. run_check asks once, in a script that cannot throw, so that case
    is a named verdict rather than the same raw JavaScript error."""

    def test_a_page_without_the_surface_is_a_named_verdict_not_a_javascript_error(self):
        client = FakeClient([], probe={
            "present": False,
            "href": "http://127.0.0.1:8000/native.html?channel=demo",
            "title": "Safari can't connect to the server",
            "hasVideo": False,
        })
        result = run_check_quietly(client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5)
        self.assertFalse(result["ok"])
        self.assertIn(drive_safari.HARNESS_SURFACE, result["reason"])
        self.assertIn("native.html", result["reason"])
        self.assertIn("Safari can't connect to the server", result["reason"])
        # The whole point: the script that raises the unreadable error is
        # never reached once the probe has already answered.
        self.assertEqual(client.snapshot_calls, 0)
        self.assertEqual(client.delete_calls, 1)

    def test_the_probe_runs_before_the_play_nudge_and_before_any_snapshot(self):
        client = FakeClient([], probe={"present": False, "href": PAGE_URL, "title": "", "hasVideo": False})
        run_check_quietly(client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5)
        self.assertEqual(client.probe_calls, 1)
        self.assertEqual(client.play_calls, 0)

    def test_a_healthy_page_is_probed_once_and_then_driven_normally(self):
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        result = run_check_quietly(client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5)
        self.assertTrue(result["ok"])
        self.assertEqual(client.probe_calls, 1)


class MissingSurfaceReasonTest(unittest.TestCase):
    def test_the_reason_carries_where_safari_actually_is(self):
        reason = drive_safari.missing_surface_reason(PAGE_URL, {"href": "about:blank", "title": "", "hasVideo": False})
        self.assertIn("about:blank", reason)
        self.assertIn(drive_safari.HARNESS_SURFACE, reason)

    def test_a_probe_that_came_back_empty_still_produces_a_readable_reason(self):
        reason = drive_safari.missing_surface_reason(PAGE_URL, None)
        self.assertIn(drive_safari.HARNESS_SURFACE, reason)
        self.assertIn(PAGE_URL, reason)


class MainPreflightPathTest(unittest.TestCase):
    def test_an_unreachable_page_is_named_and_no_safari_is_ever_launched(self):
        # A real connection-refused against loopback -- no mock of the
        # function under test, so this covers main()'s wiring too. Port 1 is
        # not something this repository ever binds.
        launched = []

        def fake_start(*args, **kwargs):
            launched.append(args)
            raise AssertionError("safaridriver must not be launched when the page is unreachable")

        with mock.patch.object(drive_safari, "resolve_safaridriver", return_value="/fake/safaridriver"), \
             mock.patch.object(drive_safari, "start_safaridriver", fake_start):
            out, err = io.StringIO(), io.StringIO()
            with redirect_stdout(out), redirect_stderr(err):
                code = drive_safari.main(["--base-url", "http://127.0.0.1:1", "--channel", "demo"])
        self.assertEqual(code, 1)
        self.assertEqual(launched, [])
        stderr_text = err.getvalue()
        self.assertIn("could not reach", stderr_text)
        self.assertIn("127.0.0.1:1", stderr_text)
        # The hint has to name the two things an operator starts, or the
        # named reason is still not an action.
        self.assertIn("serve.py", stderr_text)
        self.assertIn("open-origin serve", stderr_text)


if __name__ == "__main__":
    unittest.main()
