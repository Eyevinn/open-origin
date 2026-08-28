#!/usr/bin/env python3
"""Drive Safari's native HLS engine through Apple's WebDriver endpoint.

Python stdlib only -- no Selenium, no third-party HTTP client, no
virtualenv, matching hack/conformance/msvverdict.py's convention and this
repository's "no new third-party dependency" rule.

safaridriver ships with macOS but is not reliably on PATH (it lives under
/System/Cryptexes/App/usr/bin, which a minimal launchd-style PATH will not
carry) and needs a one-time system permission
(`safaridriver --enable`) before it will create a session at all. Both are
handled explicitly below rather than assumed.

The third precondition this script needs and does not create is the player
page itself: it drives an origin somebody already started. `preflight_reason`
checks that page before safaridriver is launched, so a dead --base-url is
named as itself rather than surfacing twenty seconds later as a JavaScript
error inside a browser window that then has to be torn down.

Safari has no rendition-switch API of its own, so the claim this script
makes is deliberately narrow: native HLS starts, plays at 1.0x, and keeps
advancing through whatever origin scenario is already running when it is
pointed at native.html. It says nothing about ABR switch behavior -- that
evidence comes from hack/player/drive.mjs against hls.js/dash.js, not from
here. Do not read a Safari pass in this file as a ladder pass.

    ./hack/player/drive-safari.py --base-url http://127.0.0.1:8000 --channel ladder

Every session this script opens is torn down on every exit path -- success,
a WebDriver error, or a signal -- because a leaked Safari Automation session
leaves a Safari window owning the machine (see run_check, stop_safaridriver,
and the SIGTERM handler installed in main()).

`DELETE /session` alone is not that teardown, even though it ends the
WebDriver session cleanly: measured directly across repeated invocations,
the Safari.app process WebDriver launched keeps running afterward, with zero
windows open -- the same way most macOS apps outlive their last window
closing. `run_check` also calls `quit_automation_safari`, which kills
exactly the Safari process(es) that appeared during this run's own session
(diffed against `automation_safari_pids()` taken before it), never a
concurrent run's Safari and never a person's own interactively-opened one
-- which carries no `--automation` flag at all, the one WebDriver always
launches with and the one this diff keys on.
"""
import argparse
import json
import os
import signal
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_TIMEOUT_SECONDS = 20.0
DEFAULT_WAIT_SECONDS = 8.0
PREFLIGHT_TIMEOUT_SECONDS = 5.0

# The one name for the structured surface native.html defines and this script
# evaluates. Both the script below and preflight_reason's "is this actually
# native.html" check are built from it, so the two cannot drift apart: rename
# it in native.html alone and test_drive_safari.py's
# test_the_committed_native_html_satisfies_preflight fails here, rather than a
# Safari run failing later with the surface simply missing.
HARNESS_SURFACE = "window.fluxpackrNative"
SNAPSHOT_SCRIPT = f"return {HARNESS_SURFACE}.snapshot();"

# Asks whether the page Safari actually ended up on is native.html, in a form
# that cannot itself throw -- `window.x` is a plain property read even when
# nothing defined it, so a wrong page answers `present: false` instead of
# raising. That is the entire difference this script is after: SNAPSHOT_SCRIPT
# against a page that is not native.html comes back as "undefined is not an
# object (evaluating 'window.fluxpackrNative.snapshot')", which names the
# JavaScript that failed rather than the condition an operator can act on.
# `href`/`title` are carried because on the common failure -- nothing serving
# the page -- they are what says so: Safari's own connection-error page.
PROBE_SCRIPT = (
    "return {"
    "present: !!" + HARNESS_SURFACE + " && typeof " + HARNESS_SURFACE + ".snapshot === 'function',"
    "href: String(location.href),"
    "title: String(document.title),"
    "hasVideo: !!document.querySelector('video')"
    "};"
)

# Measured directly: even with webkit:alwaysAllowAutoplay granted (see
# build_session_request), a WebDriver-navigated Safari session does not run
# native.html's `<video autoplay>` attribute itself -- the element sits at
# readyState 4 with tens of seconds already buffered and stays `paused`
# indefinitely. One explicit play() call resolves immediately (the granted
# capability is what lets it resolve without a user gesture) and playback
# starts normally from there. This is the same nudge an operator's own first
# click already gives an interactively-opened tab; it is not a substitute for
# the autoplay claim -- run_check only ever asserts on *continued* playback
# after this one call, never asserts the attribute alone worked.
PLAY_SCRIPT = (
    "var v = document.querySelector('video');"
    "if (v && v.paused) { v.play().catch(function() {}); }"
    "return null;"
)

# Verified on this machine (see the Phase 5 handover): the real binary is
# here, and /usr/bin/safaridriver is a symlink to it. PATH is checked first
# in case a more conventional layout is ever true elsewhere; these two are
# the fallback rather than the only answer.
SAFARIDRIVER_CANDIDATES = (
    "/System/Cryptexes/App/usr/bin/safaridriver",
    "/usr/bin/safaridriver",
)

NOT_ENABLED_HINT = (
    "safaridriver needs a one-time system permission before it will drive "
    "Safari. Run once, with the privileges to grant it:\n"
    "\n    safaridriver --enable\n"
)

# The counterpart hint for the other precondition this script does not create
# for itself. `make safari-check` drives an origin the operator already
# started (see the Makefile's own note above PLAYER_ORIGIN) and starts
# nothing, so "nothing is serving the page" is an ordinary way to run it, not
# an exotic one -- it deserves the same by-name answer the Automation
# permission already gets.
#
# The text is one committed file rather than a string here, because three
# lanes owe this same answer -- `make conformance`'s curl guard, drive.mjs's
# preflight, and this one -- and three copies of an operator instruction in
# three languages is exactly the shape that drifts until they disagree about
# which port serve.py listens on. hack/player/preflight.mjs reads the same
# file; the Makefile prints it.
HINT_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "origin-down.txt")

# A missing hint file must not turn a named failure into a traceback -- the
# whole point here is that the operator gets an answer. The fallback is
# deliberately short: if hack/origin-down.txt is gone, something is wrong with
# the checkout, and restating its contents here would be the fourth copy the
# shared file exists to prevent.
HINT_FALLBACK = (
    "Nothing is serving the URL this lane drives. It measures an origin you "
    "already started and starts none of it itself. See hack/player/README.md's "
    "\"Running it\".\n"
)


def origin_down_hint(path=HINT_PATH, read=None):
    """The shared operator instruction, read at run time.

    `path`/`read` are injectable so test_drive_safari.py can exercise the
    missing-file fallback without moving a committed file out of the way.
    """
    if read is None:
        def read(target):
            with open(target, "r", encoding="utf-8") as handle:
                return handle.read()
    try:
        return read(path)
    except OSError:
        return HINT_FALLBACK


class WebDriverError(RuntimeError):
    """A WebDriver endpoint answered, but with an error shape."""


class SafaridriverNotReady(RuntimeError):
    """safaridriver did not open its port (or exited) within the timeout."""


def resolve_safaridriver(which=None, candidates=SAFARIDRIVER_CANDIDATES, isfile=None, access=None):
    """Find the safaridriver binary without assuming it is on PATH.

    `which`/`isfile`/`access` are injectable so test_drive_safari.py can
    exercise both the "found on PATH" and "found only at a known location"
    branches without touching the real filesystem or PATH.
    """
    import os
    import shutil

    which = which or shutil.which
    isfile = isfile or os.path.isfile
    access = access or os.access

    found = which("safaridriver")
    if found:
        return found
    for candidate in candidates:
        if isfile(candidate) and access(candidate, os.X_OK):
            return candidate
    return None


def is_not_enabled(text):
    """Recognize safaridriver's own refusal, from either its stderr (the
    process-never-opens-its-port shape) or a WebDriver error body (the
    session-creation-refused shape), so both are answered with the same
    direct instruction rather than a generic timeout message."""
    if not text:
        return False
    lowered = text.lower()
    return "remote automation" in lowered or ("enable" in lowered and "safaridriver" in lowered)


def allocate_loopback_port():
    """Kernel-assigned, released immediately before safaridriver binds it --
    the same allocate-then-release pattern internal/live's Go harness uses
    for its own ports, for the same reason: a fixed port collides with a
    concurrent run."""
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]
    finally:
        sock.close()


def build_session_request():
    """Safari's default WebDriver capabilities include
    `webkit:alwaysAllowAutoplay: false`. Measured directly: with the
    default, native.html's `<video muted autoplay>` loads fully (readyState
    4, tens of seconds buffered) and never actually starts -- `paused`
    stays true indefinitely, which is a driver capability gap, not a
    playback finding, and no sleep fixes it. Requesting the capability here
    is what makes autoplay behave the way it already does in an
    interactively-opened Safari window."""
    return {
        "capabilities": {
            "alwaysMatch": {
                "browserName": "safari",
                "webkit:alwaysAllowAutoplay": True,
            }
        }
    }


def build_execute_request(script, args=None):
    return {"script": script, "args": list(args or [])}


def parse_webdriver_response(status, body_text):
    """Every WebDriver response used here is JSON with a top-level "value".
    A non-2xx status or a body missing "value" is raised as WebDriverError,
    carrying the raw text so a caller can recognize the not-enabled shape
    with is_not_enabled()."""
    try:
        parsed = json.loads(body_text) if body_text else {}
    except json.JSONDecodeError as exc:
        raise WebDriverError(f"non-JSON response (status {status}): {body_text!r}") from exc
    if status >= 400 or "value" not in parsed:
        raise WebDriverError(f"WebDriver error (status {status}): {body_text}")
    return parsed["value"]


class WebDriverClient:
    """Python-stdlib HTTP calls to a WebDriver endpoint.

    `opener` defaults to urllib.request.urlopen and is injectable so
    test_drive_safari.py can fabricate responses with no real HTTP traffic
    and no safaridriver running.
    """

    def __init__(self, base_url, opener=None, timeout=10):
        self.base_url = base_url.rstrip("/")
        self.opener = opener or urllib.request.urlopen
        self.timeout = timeout
        self.session_id = None

    def _request(self, method, path, body=None):
        url = self.base_url + path
        data = json.dumps(body).encode("utf-8") if body is not None else None
        request = urllib.request.Request(url, data=data, method=method)
        if data is not None:
            request.add_header("Content-Type", "application/json")
        try:
            with self.opener(request, timeout=self.timeout) as response:
                status = response.status if hasattr(response, "status") else response.getcode()
                text = response.read().decode("utf-8")
        except urllib.error.HTTPError as err:
            status = err.code
            text = err.read().decode("utf-8") if err.fp is not None else ""
        except urllib.error.URLError as err:
            raise WebDriverError(f"could not reach {url}: {err.reason}") from err
        except OSError as err:
            # urllib wraps errors it hits while *establishing* the connection
            # in URLError, but a timeout on the socket read afterwards
            # propagates raw -- socket.timeout is a bare OSError subclass, not
            # a URLError. Phase 6's composed macOS lane found this the
            # expensive way: driving Safari concurrently with three PTS relay
            # goroutines, mediastreamvalidator following the live edge and a
            # headless Chrome run made execute_script's read time out, and
            # main()'s `except WebDriverError` did not catch it -- so a
            # contended run reported a 30-line Python traceback instead of one
            # named reason. The report then had to record a traceback as its
            # evidence (blocked-not-failed with no readable cause), which is
            # exactly the shape this repository's "no silent optional steps"
            # rule exists to prevent. Note the process reaping was never at
            # risk: stop_safaridriver runs from main()'s `finally`, and no
            # Safari --automation process leaked across the runs that hit this.
            raise WebDriverError(f"{method} {path} failed after {self.timeout}s: {err}") from err
        return parse_webdriver_response(status, text)

    def new_session(self):
        value = self._request("POST", "/session", build_session_request())
        self.session_id = value["sessionId"]
        return self.session_id

    def navigate(self, url):
        self._request("POST", f"/session/{self.session_id}/url", {"url": url})

    def execute_script(self, script, args=None):
        return self._request(
            "POST",
            f"/session/{self.session_id}/execute/sync",
            build_execute_request(script, args),
        )

    def delete_session(self):
        """Idempotent: safe to call when no session was ever created, and
        safe to call twice -- run_check's finally block always calls this,
        whether or not new_session() succeeded."""
        if self.session_id is None:
            return
        session_id, self.session_id = self.session_id, None
        self._request("DELETE", f"/session/{session_id}")


def player_page_url(base_url, channel):
    """The one URL both halves of this script mean by "the player page".

    run_check navigates to it and preflight_reason fetches it; a preflight
    that checked a different URL than the one Safari is sent to could pass
    while the run it was supposed to protect fails.
    """
    return f"{base_url.rstrip('/')}/native.html?channel={channel}"


def is_loopback_url(url):
    host = (urllib.parse.urlsplit(url).hostname or "").lower()
    return host == "localhost" or host == "::1" or host.startswith("127.")


def default_opener_for(url):
    """urlopen, with the system HTTP proxy taken out of the path for a
    loopback address.

    Measured on a machine with a macOS system proxy configured
    (`urllib.request.getproxies()` -> `{'http': 'http://127.0.0.1:8888', ...}`):
    Python routes even 127.0.0.1 through it, because
    `urllib.request.proxy_bypass('127.0.0.1:8000')` is False. A preflight GET
    made that way reports what the proxy says about the origin rather than
    whether the origin is up -- and on a machine where the proxy itself is
    down, it turns a perfectly good player page into a spurious named
    failure. That is a worse bug than the unnamed error this preflight
    exists to remove, so loopback goes direct.

    serve.py binds 127.0.0.1 and PLAYER_PROXY defaults to it, so loopback is
    the case that matters. A non-loopback --base-url keeps the system's own
    proxy settings, the way the browser being driven would.
    """
    if is_loopback_url(url):
        return urllib.request.build_opener(urllib.request.ProxyHandler({})).open
    return urllib.request.urlopen


def preflight_reason(url, opener=None, timeout=PREFLIGHT_TIMEOUT_SECONDS):
    """Name why the player page cannot be loaded, or None if it can.

    Runs before safaridriver is started, so the common setup miss -- nothing
    listening on --base-url -- is answered without launching Safari at all,
    and answered as itself rather than as a JavaScript error thrown twenty
    seconds later inside a browser window that then has to be torn down.

    `opener` defaults to urllib.request.urlopen and is injectable so
    test_drive_safari.py can fabricate every branch with no real HTTP
    traffic and nothing listening anywhere.

    A reason is returned rather than raised because the caller's job is to
    print it beside ORIGIN_DOWN_HINT and exit, not to unwind a stack.
    """
    opener = opener or default_opener_for(url)
    try:
        with opener(urllib.request.Request(url, method="GET"), timeout=timeout) as response:
            body = response.read()
    except urllib.error.HTTPError as err:
        # Checked before URLError, which it subclasses: a server that
        # answered with a status is a different operator action than one
        # that never answered at all.
        return f"{url} answered HTTP {err.code} ({err.reason}), so there is no player page there"
    except urllib.error.URLError as err:
        return f"could not reach {url}: {err.reason}"
    except OSError as err:
        # socket.timeout is a bare OSError, not a URLError -- the same trap
        # WebDriverClient._request documents at length. Without this clause a
        # slow origin makes this function raise where every other failure it
        # has returns a named string.
        return f"{url} did not answer within {timeout}s: {err}"
    if HARNESS_SURFACE.encode("utf-8") not in body:
        return (
            f"{url} answered, but the page it returned does not define "
            f"{HARNESS_SURFACE} -- that is not hack/player/native.html. "
            "Check that --base-url points at hack/player/serve.py"
        )
    return None


def missing_surface_reason(page_url, probe):
    """The verdict for a page Safari loaded that is not native.html.

    Separate from run_check so the wording is testable without a session,
    and tolerant of a probe that came back empty or malformed -- a reason
    that itself fails to render would reproduce the very problem it exists
    to fix.
    """
    probe = probe or {}
    href = probe.get("href") or "an unknown location"
    title = probe.get("title")
    where = f"Safari is on {href}" + (f" (page title {title!r})" if title else "")
    return (
        f"{page_url} loaded, but the page there does not define {HARNESS_SURFACE}, "
        f"so it is not hack/player/native.html. {where}. "
        "The usual cause is that nothing is serving the page: hack/player/serve.py, "
        "and the origin it proxies to, both have to be running before this check is."
    )


def evaluate_snapshot(before, after, min_advance_seconds=0.5):
    """Pure verdict over two window.fluxpackrNative.snapshot() calls taken
    apart in time. Playback is accepted only at 1.0x, with currentTime
    having advanced, unpaused, and with no named MEDIA_ERR_*.

    Deliberately limited to "does native HLS start and keep playing" -- see
    the module docstring for why rendition-switch claims never belong here.
    """
    media_error = after.get("mediaError")
    if media_error:
        return {
            "ok": False,
            "reason": f"named media error: {media_error} ({after.get('mediaErrorMessage')})",
        }
    rate = after.get("playbackRate")
    if rate != 1.0:
        return {"ok": False, "reason": f"playbackRate is {rate!r}, not 1.0"}
    if after.get("paused"):
        return {"ok": False, "reason": "video is paused"}
    advanced = after.get("currentTime", 0) - before.get("currentTime", 0)
    if advanced <= min_advance_seconds:
        return {"ok": False, "reason": f"currentTime advanced only {advanced:.3f}s"}
    return {
        "ok": True,
        "reason": (
            f"advancing at 1.0x, currentTime {before.get('currentTime', 0):.2f}s "
            f"-> {after.get('currentTime', 0):.2f}s"
        ),
    }


SAFARI_QUIT_TIMEOUT_SECONDS = 5.0
AUTOMATION_SAFARI_PATTERN = "Safari.app/Contents/MacOS/Safari .*--automation"


def automation_safari_pids(run=None):
    """PIDs of every Safari process carrying safaridriver's own
    `--automation` flag -- present only on a WebDriver-launched Safari,
    never on one a person opened by hand, which is what makes killing by
    this pattern safe rather than a guess at a PID from safaridriver's own
    (unstable, undocumented) process tree.

    Shells out to `pgrep` -- a standard macOS/BSD utility, not a new Python
    dependency, matching this file's own "stdlib only" rule -- rather than
    reading /proc, which macOS does not have. `run` is injectable so
    test_drive_safari.py can fabricate `pgrep` output with no real process
    table.
    """
    run = run or subprocess.run
    try:
        result = run(
            ["pgrep", "-f", AUTOMATION_SAFARI_PATTERN],
            capture_output=True, text=True, timeout=5,
        )
    except (OSError, subprocess.TimeoutExpired):
        return set()
    return {int(token) for token in result.stdout.split() if token.strip().isdigit()}


def quit_automation_safari(before_pids, timeout=SAFARI_QUIT_TIMEOUT_SECONDS, sleep=time.sleep, now=time.monotonic, list_pids=None, kill=None):
    """Kill exactly the `--automation` Safari process(es) that appeared
    since `before_pids` was captured -- never a concurrent run's own Safari,
    and never a person's own interactively-opened Safari, which carries no
    `--automation` flag at all.

    `DELETE /session` (WebDriverClient.delete_session) ends the WebDriver
    session, but measured directly across repeated `make safari-check`
    invocations, does not quit Safari.app itself: like most macOS apps, it
    keeps running with zero windows open once its automated window closes.
    That is the leaked-process shape this function exists to close --
    hack/player/README.md and this file's own module docstring both promise
    every session is torn down on every exit path, and `DELETE /session`
    ending the WebDriver session while the browser process keeps running is
    an incomplete teardown, not a boundary this file stops at.

    SIGTERM first, SIGKILL only for whatever is still alive after `timeout`
    -- the same escalation stop_safaridriver already uses for the driver
    process itself. `list_pids`/`kill`/`sleep`/`now` are injectable so
    test_drive_safari.py can exercise this with no real process table and no
    real signals sent.
    """
    list_pids = list_pids or automation_safari_pids
    kill = kill or os.kill
    leaked = list_pids() - before_pids
    if not leaked:
        return
    for pid in leaked:
        try:
            kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
    deadline = now() + timeout
    remaining = leaked & list_pids()
    while remaining and now() < deadline:
        sleep(0.2)
        remaining = leaked & list_pids()
    for pid in remaining:
        try:
            kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass


def run_check(client, base_url, channel, wait_seconds=DEFAULT_WAIT_SECONDS, timeout_seconds=DEFAULT_TIMEOUT_SECONDS, sleep=time.sleep, now=time.monotonic, list_pids=None, kill=None):
    """Drive one native-HLS run end to end: create a session, navigate to
    native.html, wait for playback to actually start, sample twice
    `wait_seconds` apart, and judge the result.

    Always tears the session down, including when navigate()/execute_script()
    raises -- a leaked session, or a leaked Safari.app process after the
    session itself is gone (see quit_automation_safari), leaves a Safari
    window owning the machine. `sleep`/`now`/`list_pids`/`kill` are
    injectable so test_drive_safari.py can run this with no real waiting, no
    network, no real process table, and no real signal sent.
    """
    list_pids = list_pids or automation_safari_pids
    before_pids = list_pids()
    try:
        client.new_session()
        page_url = player_page_url(base_url, channel)
        client.navigate(page_url)
        # Asked once, not polled: WebDriver's default page load strategy
        # returns from navigate() only at document.readyState "complete", and
        # native.html defines the surface from a parser-blocking inline
        # <script>, so it is there by then or it is not coming. Asked at all
        # because preflight_reason ran before the browser existed and so
        # cannot see a redirect, a cached page, or native.html's own script
        # throwing before it reaches the surface.
        probe = client.execute_script(PROBE_SCRIPT)
        if not (probe or {}).get("present"):
            return {"ok": False, "reason": missing_surface_reason(page_url, probe), "probe": probe}
        client.execute_script(PLAY_SCRIPT)
        deadline = now() + timeout_seconds
        before = None
        while now() < deadline:
            snapshot = client.execute_script(SNAPSHOT_SCRIPT)
            if snapshot.get("readyState", 0) >= 2 and not snapshot.get("paused"):
                before = snapshot
                break
            if snapshot.get("readyState", 0) >= 2 and snapshot.get("paused"):
                client.execute_script(PLAY_SCRIPT)  # belt and suspenders: nudge again if still paused
            sleep(0.5)
        if before is None:
            return {"ok": False, "reason": f"native playback never left readyState<2/paused within {timeout_seconds}s"}
        sleep(wait_seconds)
        after = client.execute_script(SNAPSHOT_SCRIPT)
        verdict = evaluate_snapshot(before, after)
        verdict["before"] = before
        verdict["after"] = after
        return verdict
    finally:
        client.delete_session()
        quit_automation_safari(before_pids, sleep=sleep, now=now, list_pids=list_pids, kill=kill)


def start_safaridriver(binary, port, timeout=10.0, popen=subprocess.Popen, sleep=time.sleep, now=time.monotonic):
    process = popen([binary, "-p", str(port)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    deadline = now() + timeout
    while now() < deadline:
        if process.poll() is not None:
            stderr_text = process.stderr.read() if process.stderr else ""
            raise SafaridriverNotReady(
                stderr_text or f"safaridriver exited with code {process.returncode} before opening its port"
            )
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.5):
                return process
        except OSError:
            sleep(0.2)
    process.terminate()
    raise SafaridriverNotReady(f"safaridriver did not open port {port} within {timeout}s")


def stop_safaridriver(process):
    if process is None or process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


class _Interrupted(KeyboardInterrupt):
    """Raised from the SIGTERM handler so `finally` blocks run on it the
    same way they already do for SIGINT's default KeyboardInterrupt --
    Python's default SIGTERM action skips Python-level cleanup entirely."""


def _install_signal_handlers():
    def handler(signum, _frame):
        raise _Interrupted(f"received signal {signum}")

    signal.signal(signal.SIGTERM, handler)


def main(argv=None):
    _install_signal_handlers()
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--base-url", required=True, help="hack/player's serve.py origin")
    parser.add_argument("--channel", default="ladder")
    parser.add_argument("--timeout-seconds", type=float, default=DEFAULT_TIMEOUT_SECONDS)
    parser.add_argument("--wait-seconds", type=float, default=DEFAULT_WAIT_SECONDS)
    args = parser.parse_args(argv)

    binary = resolve_safaridriver()
    if binary is None:
        print("safaridriver was not found on PATH or at its known locations.", file=sys.stderr)
        print(NOT_ENABLED_HINT, file=sys.stderr)
        return 1
    print(f"using safaridriver at {binary}", file=sys.stderr)

    # Before anything is launched. Resolving safaridriver above only read the
    # filesystem; from here on a failure costs a Safari window that has to be
    # torn down, and twenty seconds of polling a page that was never there.
    page_url = player_page_url(args.base_url, args.channel)
    reason = preflight_reason(page_url)
    if reason is not None:
        print(f"the player page is not loadable: {reason}", file=sys.stderr)
        print(origin_down_hint(), file=sys.stderr)
        return 1

    port = allocate_loopback_port()
    try:
        process = start_safaridriver(binary, port)
    except SafaridriverNotReady as exc:
        message = str(exc)
        print(f"safaridriver did not start: {message}", file=sys.stderr)
        if is_not_enabled(message):
            print(NOT_ENABLED_HINT, file=sys.stderr)
        return 1

    client = WebDriverClient(f"http://127.0.0.1:{port}")
    try:
        try:
            result = run_check(client, args.base_url, args.channel, wait_seconds=args.wait_seconds, timeout_seconds=args.timeout_seconds)
        except WebDriverError as exc:
            message = str(exc)
            print(f"Safari WebDriver session failed: {message}", file=sys.stderr)
            if is_not_enabled(message):
                print(NOT_ENABLED_HINT, file=sys.stderr)
            return 1
    finally:
        stop_safaridriver(process)

    print(json.dumps(result, indent=2))
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
