"""Tests for drive-safari.py -- no Safari, no safaridriver, no network.

Following hack/conformance/test_msvverdict.py's convention of a stdlib-only
sibling import, except drive-safari.py's filename carries a hyphen (to match
how it is invoked as a script: `python3 hack/player/drive-safari.py ...`,
mirroring hack/conformance/msvverdict.py's own script convention) and a
hyphenated name cannot be `import`ed directly. It is loaded here by path
with importlib instead -- still no third-party dependency, still exercised
as the exact module the Makefile target runs.
"""
import importlib.util
import io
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
    call, and records every request made -- so a test can both fabricate a
    WebDriver conversation and assert exactly what was sent."""

    def __init__(self, responses):
        self._responses = list(responses)
        self.calls = []

    def __call__(self, request, timeout=None):
        self.calls.append({"method": request.get_method(), "url": request.full_url, "body": request.data})
        item = self._responses.pop(0)
        if isinstance(item, Exception):
            raise item
        return item


def session_response(session_id="abc123"):
    return FakeHTTPResponse(200, '{"value": {"sessionId": "%s", "capabilities": {}}}' % session_id)


def snapshot_response(**fields):
    import json

    return FakeHTTPResponse(200, json.dumps({"value": fields}))


class BuildRequestTest(unittest.TestCase):
    def test_session_request_asks_for_safari_with_autoplay_allowed(self):
        # Regression: measured directly against real Safari -- without
        # webkit:alwaysAllowAutoplay, native.html's muted autoplay video
        # loads fully and never leaves `paused`. See build_session_request's
        # doc comment.
        self.assertEqual(
            drive_safari.build_session_request(),
            {
                "capabilities": {
                    "alwaysMatch": {
                        "browserName": "safari",
                        "webkit:alwaysAllowAutoplay": True,
                    }
                }
            },
        )

    def test_execute_request_carries_script_and_args(self):
        self.assertEqual(
            drive_safari.build_execute_request("return 1;", [1, "two"]),
            {"script": "return 1;", "args": [1, "two"]},
        )

    def test_execute_request_defaults_args_to_empty_list(self):
        self.assertEqual(drive_safari.build_execute_request("return 1;"), {"script": "return 1;", "args": []})


class ParseResponseTest(unittest.TestCase):
    def test_parses_the_value_field_on_success(self):
        value = drive_safari.parse_webdriver_response(200, '{"value": {"sessionId": "x"}}')
        self.assertEqual(value, {"sessionId": "x"})

    def test_raises_on_a_4xx_status(self):
        with self.assertRaises(drive_safari.WebDriverError):
            drive_safari.parse_webdriver_response(404, '{"value": {}}')

    def test_raises_when_value_is_missing(self):
        with self.assertRaises(drive_safari.WebDriverError):
            drive_safari.parse_webdriver_response(200, '{"nope": true}')

    def test_raises_on_non_json_body(self):
        with self.assertRaises(drive_safari.WebDriverError):
            drive_safari.parse_webdriver_response(200, "not json")

    def test_the_not_enabled_shape_is_recognized_from_an_error_body(self):
        with self.assertRaises(drive_safari.WebDriverError) as ctx:
            drive_safari.parse_webdriver_response(500, '{"value": {"error": "Enable Remote Automation"}}')
        self.assertTrue(drive_safari.is_not_enabled(str(ctx.exception)))


class WebDriverClientTest(unittest.TestCase):
    def test_new_session_sends_the_capability_body_and_stores_the_session_id(self):
        opener = FakeOpener([session_response("s-1")])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        session_id = client.new_session()
        self.assertEqual(session_id, "s-1")
        self.assertEqual(client.session_id, "s-1")
        call = opener.calls[0]
        self.assertEqual(call["method"], "POST")
        self.assertEqual(call["url"], "http://127.0.0.1:9999/session")
        self.assertIn(b"browserName", call["body"])

    def test_navigate_posts_to_the_sessions_url_endpoint(self):
        opener = FakeOpener([session_response("s-1"), FakeHTTPResponse(200, '{"value": null}')])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        client.new_session()
        client.navigate("http://example.test/native.html")
        call = opener.calls[1]
        self.assertEqual(call["url"], "http://127.0.0.1:9999/session/s-1/url")
        self.assertIn(b"example.test", call["body"])

    def test_execute_script_posts_to_execute_sync(self):
        opener = FakeOpener([session_response("s-1"), snapshot_response(currentTime=1.0)])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        client.new_session()
        value = client.execute_script("return 1;")
        self.assertEqual(value, {"currentTime": 1.0})
        call = opener.calls[1]
        self.assertEqual(call["url"], "http://127.0.0.1:9999/session/s-1/execute/sync")

    def test_delete_session_issues_a_delete_and_clears_the_session_id(self):
        opener = FakeOpener([session_response("s-1"), FakeHTTPResponse(200, '{"value": null}')])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        client.new_session()
        client.delete_session()
        call = opener.calls[1]
        self.assertEqual(call["method"], "DELETE")
        self.assertEqual(call["url"], "http://127.0.0.1:9999/session/s-1")
        self.assertIsNone(client.session_id)

    def test_delete_session_is_a_no_op_when_no_session_was_ever_created(self):
        opener = FakeOpener([])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        client.delete_session()  # must not raise, must not call the opener
        self.assertEqual(opener.calls, [])

    # A read timeout is the failure Phase 6's composed macOS lane actually
    # hit, and it is not a URLError: urllib wraps connection-establishment
    # failures, but socket.timeout on the read afterwards propagates raw.
    # Before _request caught OSError, main()'s `except WebDriverError` missed
    # it and the whole run reported a Python traceback where the report
    # wanted one named cause. Delete the `except OSError` clause in
    # drive-safari.py and this test fails with the bare socket.timeout
    # instead of a WebDriverError.
    def test_a_read_timeout_becomes_a_named_webdriver_error_not_a_traceback(self):
        opener = FakeOpener([session_response("s-1"), socket.timeout("timed out")])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener, timeout=20)
        client.new_session()
        with self.assertRaises(drive_safari.WebDriverError) as ctx:
            client.execute_script("return 1")
        message = str(ctx.exception)
        self.assertIn("/session/s-1/execute/sync", message)
        self.assertIn("20", message)
        self.assertIn("timed out", message)

    # The same clause must not swallow a URLError into the less specific
    # wording: "could not reach" names a host that never answered, which is a
    # different operator action than a request that answered too slowly.
    def test_an_unreachable_endpoint_keeps_its_own_could_not_reach_wording(self):
        opener = FakeOpener([urllib.error.URLError("Connection refused")])
        client = drive_safari.WebDriverClient("http://127.0.0.1:9999", opener=opener)
        with self.assertRaises(drive_safari.WebDriverError) as ctx:
            client.new_session()
        self.assertIn("could not reach", str(ctx.exception))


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
            "title": "fluxpackr — Safari native HLS",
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


class RunCheckTest(unittest.TestCase):
    def test_a_healthy_run_reports_ok_and_tears_down_the_session(self):
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},  # readiness poll
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},  # after wait
        ])
        result = drive_safari.run_check(
            client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5, sleep=lambda s: None,
            list_pids=lambda: set(),
        )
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
            drive_safari.run_check(
                client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5, sleep=lambda s: None,
                list_pids=lambda: set(),
            )
        self.assertEqual(client.delete_calls, 1, "delete_session must run even when the driven run raises")

    def test_never_reaching_readyState_reports_ok_false_without_raising(self):
        client = FakeClient([{"readyState": 0, "currentTime": 0}])
        clock = {"t": 0.0}

        def now():
            return clock["t"]

        def sleep(seconds):
            clock["t"] += 1.0  # advance past the timeout after one poll

        result = drive_safari.run_check(
            client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=0.5, sleep=sleep, now=now,
            list_pids=lambda: set(),
        )
        self.assertFalse(result["ok"])
        self.assertIn("readyState", result["reason"])
        self.assertEqual(client.delete_calls, 1)

    def test_a_safari_process_that_appeared_during_the_session_is_killed_after_delete_session(self):
        # Coordinator-requested regression: DELETE /session ending the
        # WebDriver session is not the same thing as the Safari.app process
        # actually being gone (measured directly -- see quit_automation_safari's
        # own doc comment). This proves run_check closes that gap: a pid
        # that appears only *during* the session (not present in the
        # before-snapshot, present in the after-snapshot) is killed, and
        # killing happens strictly after delete_session, never before.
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

        drive_safari.run_check(
            client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5, sleep=lambda s: None,
            now=lambda: 0.0, list_pids=list_pids, kill=kill,
        )
        self.assertIn((4242, drive_safari.signal.SIGTERM), killed)
        self.assertNotIn((4242, drive_safari.signal.SIGKILL), killed, "SIGTERM alone was enough; SIGKILL must not fire once the pid is confirmed gone")
        self.assertEqual(order.index("delete_session"), 0, "the WebDriver session must end before Safari itself is killed")

    def test_no_pid_appears_between_before_and_after_snapshots_means_nothing_is_killed(self):
        # The common case: run_check's own session is the only thing that
        # ever ran, so before/after snapshots are identical and
        # quit_automation_safari has nothing to do -- proving this never
        # fires on an ordinary healthy run, only on the leak it exists to
        # close.
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        killed = []
        drive_safari.run_check(
            client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5, sleep=lambda s: None,
            now=lambda: 0.0, list_pids=lambda: {9999}, kill=lambda pid, sig: killed.append((pid, sig)),
        )
        self.assertEqual(killed, [])

    def test_never_kills_a_pid_that_was_already_running_before_the_session_started(self):
        # A concurrent make safari-check invocation's own Safari (or a
        # person's own, unrelated automation session) must never be touched
        # -- only a pid that is new since before_pids was captured.
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        killed = []
        drive_safari.run_check(
            client, "http://127.0.0.1:8000", "ladder", wait_seconds=0, timeout_seconds=5, sleep=lambda s: None,
            now=lambda: 0.0, list_pids=lambda: {5555}, kill=lambda pid, sig: killed.append((pid, sig)),
        )
        self.assertEqual(killed, [], "a pid present before the session even started must never be killed")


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


class ResolveSafaridriverTest(unittest.TestCase):
    def test_prefers_a_binary_found_on_path(self):
        found = drive_safari.resolve_safaridriver(which=lambda name: "/usr/bin/safaridriver")
        self.assertEqual(found, "/usr/bin/safaridriver")

    def test_falls_back_to_the_known_locations_when_not_on_path(self):
        found = drive_safari.resolve_safaridriver(
            which=lambda name: None,
            candidates=("/System/Cryptexes/App/usr/bin/safaridriver",),
            isfile=lambda p: p == "/System/Cryptexes/App/usr/bin/safaridriver",
            access=lambda p, mode: True,
        )
        self.assertEqual(found, "/System/Cryptexes/App/usr/bin/safaridriver")

    def test_returns_none_when_nowhere_is_found(self):
        found = drive_safari.resolve_safaridriver(
            which=lambda name: None, candidates=(), isfile=lambda p: False, access=lambda p, m: False
        )
        self.assertIsNone(found)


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
        run = mock.Mock(return_value=FakeCompletedProcess("111\n222\n"))
        pids = drive_safari.automation_safari_pids(run=run)
        self.assertEqual(pids, {111, 222})
        # The pattern must key on --automation, the flag safaridriver alone
        # launches Safari with -- never matching a person's own Safari.
        args, kwargs = run.call_args
        self.assertIn(drive_safari.AUTOMATION_SAFARI_PATTERN, args[0])

    def test_returns_empty_set_when_pgrep_finds_nothing(self):
        run = mock.Mock(return_value=FakeCompletedProcess(""))
        self.assertEqual(drive_safari.automation_safari_pids(run=run), set())

    def test_returns_empty_set_rather_than_raising_when_pgrep_itself_is_missing(self):
        run = mock.Mock(side_effect=OSError("no such file"))
        self.assertEqual(drive_safari.automation_safari_pids(run=run), set())

    def test_returns_empty_set_rather_than_raising_on_a_timeout(self):
        import subprocess as subprocess_module

        run = mock.Mock(side_effect=subprocess_module.TimeoutExpired(cmd="pgrep", timeout=5))
        self.assertEqual(drive_safari.automation_safari_pids(run=run), set())


class QuitAutomationSafariTest(unittest.TestCase):
    def test_kills_nothing_when_no_new_pid_appeared(self):
        killed = []
        drive_safari.quit_automation_safari(
            {111}, list_pids=lambda: {111}, kill=lambda pid, sig: killed.append((pid, sig))
        )
        self.assertEqual(killed, [])

    def test_sigterms_a_pid_that_appeared_since_before_pids_was_captured(self):
        killed = []
        # First list_pids() call (inside quit_automation_safari's own body,
        # before signaling) sees the pid; the confirmation poll after
        # SIGTERM sees it gone, as a real process table would once SIGTERM
        # actually took effect -- the escalation loop then confirms and
        # stops immediately rather than looping on a clock that never moves.
        calls = {"n": 0}

        def list_pids():
            calls["n"] += 1
            return {111, 222} if calls["n"] == 1 else {111}

        drive_safari.quit_automation_safari(
            {111},
            list_pids=list_pids,
            kill=lambda pid, sig: killed.append((pid, sig)),
            sleep=lambda s: None,
            now=lambda: 0.0,
        )
        self.assertIn((222, drive_safari.signal.SIGTERM), killed)
        self.assertNotIn((222, drive_safari.signal.SIGKILL), killed)

    def test_never_kills_a_pid_present_before_the_session_started(self):
        killed = []
        drive_safari.quit_automation_safari(
            {111}, list_pids=lambda: {111}, kill=lambda pid, sig: killed.append((pid, sig))
        )
        self.assertEqual(killed, [])
        drive_safari.quit_automation_safari(
            {111, 222}, list_pids=lambda: {111, 222}, kill=lambda pid, sig: killed.append((pid, sig))
        )
        self.assertEqual(killed, [], "both 111 and 222 pre-date this run's own before_pids snapshot")

    def test_escalates_to_sigkill_only_once_the_timeout_elapses_with_the_pid_still_present(self):
        clock = {"t": 0.0}
        killed = []

        def now():
            return clock["t"]

        def sleep(seconds):
            clock["t"] += 10.0  # jump straight past any reasonable timeout

        drive_safari.quit_automation_safari(
            set(),
            list_pids=lambda: {222},  # never reports the pid as gone
            kill=lambda pid, sig: killed.append((pid, sig)),
            sleep=sleep,
            now=now,
            timeout=1.0,
        )
        self.assertIn((222, drive_safari.signal.SIGTERM), killed)
        self.assertIn((222, drive_safari.signal.SIGKILL), killed)

    def test_a_missing_process_between_signal_and_confirmation_is_not_an_error(self):
        # The process could exit on its own between SIGTERM and the next
        # poll; os.kill on an already-gone pid raises ProcessLookupError,
        # which must be swallowed, not propagated. list_pids() reflects the
        # same reality on its very next call (222 already gone), so the
        # confirmation poll exits immediately with no real-time wait.
        calls = {"n": 0}

        def list_pids():
            calls["n"] += 1
            return {111, 222} if calls["n"] == 1 else {111}

        def kill(pid, sig):
            raise ProcessLookupError()

        drive_safari.quit_automation_safari({111}, list_pids=list_pids, kill=kill)  # must not raise


class StartSafaridriverTest(unittest.TestCase):
    def test_raises_with_the_not_enabled_hint_recognizable_when_the_process_exits_early(self):
        class FakeProcess:
            def __init__(self):
                self.returncode = 1
                self._polled = False
                self.stderr = io.StringIO("Enable Remote Automation in the Develop menu\n")

            def poll(self):
                return self.returncode

        with self.assertRaises(drive_safari.SafaridriverNotReady) as ctx:
            drive_safari.start_safaridriver(
                "/fake/safaridriver", 65000, timeout=1, popen=lambda *a, **k: FakeProcess(), sleep=lambda s: None
            )
        self.assertTrue(drive_safari.is_not_enabled(str(ctx.exception)))

    def test_returns_the_process_once_the_port_accepts_a_connection(self):
        server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server.bind(("127.0.0.1", 0))
        server.listen(1)
        port = server.getsockname()[1]
        try:
            class FakeProcess:
                def poll(self):
                    return None

            fake = FakeProcess()
            result = drive_safari.start_safaridriver(
                "/fake/safaridriver", port, timeout=2, popen=lambda *a, **k: fake, sleep=lambda s: None
            )
            self.assertIs(result, fake)
        finally:
            server.close()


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
        drive_safari.run_check(
            client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5,
            sleep=lambda s: None, list_pids=lambda: set(),
        )
        self.assertEqual(client.navigated_to, drive_safari.player_page_url("http://127.0.0.1:8000", "demo"))

    def test_a_trailing_slash_on_the_base_url_does_not_double_up(self):
        self.assertEqual(drive_safari.player_page_url("http://127.0.0.1:8000/", "demo"), PAGE_URL)


class PreflightTest(unittest.TestCase):
    """Regression for the M1 incident this function exists to answer.

    `make safari-check` was run with neither hack/player/serve.py nor the
    origin it proxies to running. Safari navigated to a connection-refused
    error page -- which WebDriver reports as a *successful* navigation --
    PLAY_SCRIPT's `if (v && v.paused)` guard made it a silent no-op on that
    page, and the first unguarded statement, SNAPSHOT_SCRIPT, came back as
    `undefined is not an object (evaluating 'window.fluxpackrNative.snapshot')`.
    That names the JavaScript that failed and not one thing the operator can
    act on. Every test here asserts the condition is named instead.
    """

    def test_a_refused_connection_names_the_unreachable_address(self):
        opener = FakeOpener([urllib.error.URLError("Connection refused")])
        reason = drive_safari.preflight_reason(PAGE_URL, opener=opener)
        self.assertIsNotNone(reason)
        self.assertIn("could not reach", reason)
        self.assertIn("127.0.0.1:8000", reason)
        self.assertIn("Connection refused", reason)

    def test_an_http_error_status_is_named_rather_than_treated_as_a_page(self):
        opener = FakeOpener([urllib.error.HTTPError(PAGE_URL, 404, "Not Found", {}, None)])
        reason = drive_safari.preflight_reason(PAGE_URL, opener=opener)
        self.assertIsNotNone(reason)
        self.assertIn("404", reason)

    # Same clause the WebDriverClient._request tests cover, for the same
    # reason: socket.timeout is a bare OSError, not a URLError, so a
    # `except URLError` alone lets it out as a traceback.
    def test_a_read_timeout_becomes_a_named_reason_not_a_traceback(self):
        opener = FakeOpener([socket.timeout("timed out")])
        reason = drive_safari.preflight_reason(PAGE_URL, opener=opener, timeout=3)
        self.assertIsNotNone(reason)
        self.assertIn("3", reason)
        self.assertIn("timed out", reason)

    def test_a_page_from_some_other_server_is_named_by_what_it_is_missing(self):
        opener = FakeOpener([FakeHTTPResponse(200, "<html><body>some other server</body></html>")])
        reason = drive_safari.preflight_reason(PAGE_URL, opener=opener)
        self.assertIsNotNone(reason)
        self.assertIn(drive_safari.HARNESS_SURFACE, reason)

    # Structural, not incidental: the surface name the driver evaluates and
    # the surface name the page defines are one constant, and this proves the
    # committed native.html satisfies it. Rename it in only one of the two
    # files and this fails rather than a Safari run failing later.
    def test_the_committed_native_html_satisfies_preflight(self):
        body = MODULE_PATH.with_name("native.html").read_text(encoding="utf-8")
        opener = FakeOpener([FakeHTTPResponse(200, body)])
        self.assertIsNone(drive_safari.preflight_reason(PAGE_URL, opener=opener))
        self.assertIn(drive_safari.HARNESS_SURFACE, drive_safari.SNAPSHOT_SCRIPT)

    def test_preflight_gets_the_page_it_was_given(self):
        opener = FakeOpener([FakeHTTPResponse(200, "")])
        drive_safari.preflight_reason(PAGE_URL, opener=opener)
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

        body = b"<html><script>window.fluxpackrNative = {snapshot() {}};</script></html>"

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
    """The hint is one committed file shared by this script,
    hack/player/preflight.mjs and the Makefile's `conformance` guard, so the
    three lanes with the same posture cannot answer the same question three
    different ways. preflight.test.mjs asserts the other side of this."""

    def test_the_hint_is_the_committed_shared_file_not_a_copy_of_its_words(self):
        on_disk = MODULE_PATH.parent.parent.joinpath("origin-down.txt").read_text(encoding="utf-8")
        self.assertEqual(drive_safari.origin_down_hint(), on_disk)

    def test_the_shared_hint_names_the_commands_that_start_each_missing_piece(self):
        hint = drive_safari.origin_down_hint()
        for needle in ("ffmpeg", "fluxpackr serve", "serve.py",
                       "make conformance", "make player-check", "make safari-check"):
            self.assertIn(needle, hint)

    def test_a_missing_hint_file_degrades_to_a_short_answer_instead_of_raising(self):
        hint = drive_safari.origin_down_hint(path="/nonexistent/origin-down.txt")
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
        result = drive_safari.run_check(
            client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5,
            sleep=lambda s: None, list_pids=lambda: set(),
        )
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
        drive_safari.run_check(
            client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5,
            sleep=lambda s: None, list_pids=lambda: set(),
        )
        self.assertEqual(client.probe_calls, 1)
        self.assertEqual(client.play_calls, 0)

    def test_a_healthy_page_is_probed_once_and_then_driven_normally(self):
        client = FakeClient([
            {"readyState": 4, "currentTime": 1.0},
            {"currentTime": 9.0, "playbackRate": 1.0, "paused": False, "mediaError": None},
        ])
        result = drive_safari.run_check(
            client, "http://127.0.0.1:8000", "demo", wait_seconds=0, timeout_seconds=5,
            sleep=lambda s: None, list_pids=lambda: set(),
        )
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
        self.assertIn("fluxpackr serve", stderr_text)


if __name__ == "__main__":
    unittest.main()
