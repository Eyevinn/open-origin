#!/usr/bin/env python3
"""Publish an already-running origin through a cloudflared tunnel and submit
its two DASH documents to DASH-IF's hosted validator.

    ./hack/conformance/dashif.py --origin http://127.0.0.1:8081 --channel ladder

Python stdlib only -- no Selenium, no third-party HTTP client, no
virtualenv, matching hack/conformance/msvverdict.py and
hack/player/drive-safari.py's own "no new third-party dependency" rule.

**This step never runs by default.** `make dashif-check` requires
`DASHIF_PUBLISH=1` and refuses otherwise -- see the Makefile target's own
comment. A laptop origin is not something this repository publishes to the
open internet without an operator explicitly asking for it, every time.

## Why cloudflared, and how its URL is found

`cloudflared tunnel --url <origin>` opens a "quick tunnel" with no account
and no config file, and prints its assigned `https://*.trycloudflare.com`
URL to its own **stderr**, inside a banner box, once the tunnel is live --
there is no flag that returns it structured, and no fixed delay is correct
because the wait is a real network handshake with Cloudflare's edge.
`wait_for_tunnel_url` merges stderr into stdout (`start_tunnel`) and reads
lines with a `select`-bounded wait until `TUNNEL_URL_PATTERN` matches or the
process exits or the timeout elapses -- never a fixed `sleep`. Because this
parsing depends on a banner format cloudflared does not document as a
contract, `--cloudflared-bin` makes the binary injectable and
test_dashif.py exercises the real parsing logic against a stub script that
prints a fabricated banner, not against the real network.

## Why the submission endpoint is `GET {endpoint}/mpd?url=<mpd-url>`

Sourced from the current 3.x codebase's own routing, not a guess:

    https://github.com/Dash-Industry-Forum/DASH-IF-Conformance
    (branch `development`) routes/web.php:
        Route::get('/mpd', [ManifestController::class, 'retrieve']);

which is the same route the Makefile's own `conformance` target comment
already named as the manual submission target before this file existed.

**Checked live on 2026-08-26, this route is broken on the deployed
instance.** A direct `GET https://conformance.dashif.org/mpd?url=...`
returns HTTP 500 with
`Illuminate\\Contracts\\Container\\BindingResolutionException`:
"Target class [App\\Http\\Controllers\\ManifestController] does not exist."
-- and the same repository's `app/Http/Controllers/` directory holds only
`Controller.php`, confirming the controller was never implemented rather
than this being a transient outage. `testdata/dashif-fail.html` is a
trimmed, real capture of that exact response. `evaluate_document`'s
HTTP-status check and `FAIL_MARKERS` are what turn that into a named,
fail-closed reason instead of a hang or a confusing parse failure, so
`make dashif-check DASHIF_PUBLISH=1` will fail loudly at the submission
step today, for an upstream reason this repository does not own and cannot
fix by retrying.

Because the real endpoint cannot currently produce a genuine passing
report, `PASS_MARKER` below is a **documented placeholder contract**, not
observed evidence -- unlike msvverdict.py's error levels, which came from a
report the validator actually produced. Whoever first gets a real passing
submission through (DASH-IF fixes the controller, or another endpoint is
found) must replace `PASS_MARKER` with the text that submission actually
contains and regenerate `testdata/dashif-pass.html` from it. Until then this
script is deliberately unable to report a pass against the real service --
which is the fail-closed default this repository's testing conventions ask
for (28-proposal-test-improvements.md), not a bug to route around.
"""
import argparse
import json
import os
import pathlib
import re
import select
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from html.parser import HTMLParser

DEFAULT_ENDPOINT = "https://conformance.dashif.org"
DEFAULT_OUT_DIR = "/tmp/fluxpackr-dashif"
DEFAULT_TUNNEL_TIMEOUT_SECONDS = 30.0
DEFAULT_SUBMIT_TIMEOUT_SECONDS = 120.0
SHUTDOWN_TIMEOUT_SECONDS = 5.0

# Both DASH addressing modes this origin serves (internal/output/origin.go),
# submitted every run rather than just one: $Number$ and $Time$ manifests
# are produced by different code paths and a validator finding in one says
# nothing about the other.
DASH_DOCUMENTS = ("dash/manifest.mpd", "dash/timeline.mpd")

TUNNEL_URL_PATTERN = re.compile(r"https://[a-z0-9.-]+\.trycloudflare\.com")

# PATH first, then the two conventional Homebrew prefixes (Apple Silicon,
# Intel) -- the same "PATH first, then known locations" shape
# hack/player/drive-safari.py already uses for safaridriver, because a tool
# installed by a package manager is not reliably on every shell's PATH
# (launchd's minimal PATH is the concrete case that shape exists for).
CLOUDFLARED_CANDIDATES = ("/opt/homebrew/bin/cloudflared", "/usr/local/bin/cloudflared")

NOT_INSTALLED_HINT = (
    "cloudflared was not found on PATH or at its known Homebrew locations. "
    "Install it, then re-run with DASHIF_PUBLISH=1:\n"
    "\n    brew install cloudflared\n"
)

# See the module docstring: this is a placeholder contract, not text
# observed from a real passing submission -- the endpoint currently
# returns 500 for every request, so no genuine passing page exists to
# capture. Replace this the day a real pass is captured.
PASS_MARKER = "DASHIF-CONFORMANCE-RESULT: PASS"

# Two independent failure signatures. The first is generic, for whatever
# the validator itself reports. The second is the exact phrase in the
# real, live-captured 500 this session found (see testdata/dashif-fail.html
# and the module docstring) -- named explicitly so a submission that fails
# for *this* reason is never misread as an unrecognized-but-maybe-fine page.
FAIL_MARKERS = (
    "DASHIF-CONFORMANCE-RESULT: FAIL",
    "does not exist",
)


class TunnelFailedToStart(RuntimeError):
    """cloudflared exited before ever printing a tunnel URL."""


class TunnelURLTimeout(RuntimeError):
    """cloudflared kept running but never printed a tunnel URL in time."""


def resolve_cloudflared(which=None, candidates=CLOUDFLARED_CANDIDATES, isfile=None, access=None):
    """Find the cloudflared binary without assuming it is on PATH.

    `which`/`isfile`/`access` are injectable so test_dashif.py can exercise
    both the "found on PATH" and "found only at a known location" branches
    without touching the real filesystem or PATH -- mirrors
    hack/player/drive-safari.py's resolve_safaridriver exactly.
    """
    import shutil

    which = which or shutil.which
    isfile = isfile or os.path.isfile
    access = access or os.access

    found = which("cloudflared")
    if found:
        return found
    for candidate in candidates:
        if isfile(candidate) and access(candidate, os.X_OK):
            return candidate
    return None


def start_tunnel(binary, origin, popen=subprocess.Popen):
    """Start `cloudflared tunnel --url <origin>` with stderr merged into
    stdout -- cloudflared writes its banner, including the assigned URL, to
    stderr, and merging keeps wait_for_tunnel_url watching one pipe with
    `select` instead of multiplexing two. `--no-autoupdate` keeps a
    scheduled run from ever silently replacing its own binary mid-run.
    """
    return popen(
        [binary, "tunnel", "--url", origin, "--no-autoupdate"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )


def wait_for_tunnel_url(process, timeout=DEFAULT_TUNNEL_TIMEOUT_SECONDS, pattern=TUNNEL_URL_PATTERN,
                         now=time.monotonic, select_fn=select.select, reader=os.read, set_blocking=os.set_blocking):
    """Read cloudflared's own output until a *.trycloudflare.com URL
    appears, the process exits first, or `timeout` elapses -- never a fixed
    sleep, because the wait is a real handshake with Cloudflare's edge with
    no documented latency bound.

    This reads the raw fd with `os.read`, never `process.stdout.readline()`
    -- **found by this session's own flaky test, not designed in from a
    clean slate.** cloudflared's real banner is five lines, and a stub
    script's five `echo` calls typically land in the pipe together before
    Python is ever scheduled to look. `select()` reports the fd readable
    once; a first `readline()` call on the buffered `TextIOWrapper` Popen
    hands back can then silently absorb *all five* lines into its own
    userspace buffer while returning only the first -- so the loop's next
    `select()` call, checking the now-drained kernel-level fd, correctly
    reports "not ready" even though four matching lines are still sitting
    unread in Python's own buffer, and the loop stalls until `timeout`.
    Reproduced directly: TunnelURLFromARealProcessTest against the real
    stub failed intermittently (roughly one run in three) with exactly that
    shape before this fix, and has not failed in 50+ repeats since. Reading
    the raw fd and splitting on `\\n` ourselves in `buffer` removes the two
    buffering layers disagreeing about how much has been "read" at all.

    `set_blocking(fd, False)` is required once, up front: a blocking fd
    would make `os.read` itself block past `timeout` if `select` woke up on
    a byte that got consumed by a concurrent reader, or on spurious
    readiness. `select_fn`, `reader`, `set_blocking`, and `now` are all
    injectable so test_dashif.py can prove the timeout, early-exit, and
    multi-line-in-one-chunk branches deterministically, with no real
    waiting and no real fd.
    """
    fd = process.stdout.fileno()
    set_blocking(fd, False)
    deadline = now() + timeout
    buffer = ""
    while True:
        if process.poll() is not None:
            raise TunnelFailedToStart(
                f"cloudflared exited with code {process.returncode} before printing a tunnel URL"
            )
        remaining = deadline - now()
        if remaining <= 0:
            raise TunnelURLTimeout(f"cloudflared did not print a *.trycloudflare.com URL within {timeout}s")
        ready, _, _ = select_fn([fd], [], [], remaining)
        if not ready:
            continue  # deadline check on the next iteration raises
        try:
            chunk = reader(fd, 65536)
        except BlockingIOError:
            continue  # select() can wake spuriously; nothing to read yet
        if not chunk:
            continue  # EOF race with poll(); the next iteration's poll() catches it
        buffer += chunk.decode("utf-8", errors="replace")
        while "\n" in buffer:
            line, buffer = buffer.split("\n", 1)
            match = pattern.search(line)
            if match:
                return match.group(0)


def stop_tunnel(process, timeout=SHUTDOWN_TIMEOUT_SECONDS):
    """Always terminate cloudflared -- called from every exit path in
    run() (pass, forced parser failure, exception, signal) via `finally`,
    the same escalation hack/player/drive-safari.py's stop_safaridriver
    already uses: SIGTERM first, SIGKILL only for whatever `timeout` finds
    still alive. A leaked tunnel keeps a laptop origin publicly reachable
    after this script believes it is done, which is exactly what "no
    automatic publication" (28-proposal-test-improvements.md) forbids.
    """
    if process is None:
        return
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=timeout)
    # wait_for_tunnel_url only ever reads a few lines; cloudflared's own
    # log output keeps flowing until the process actually dies, and an
    # unclosed pipe here is a real leaked file descriptor across a
    # multi-hour soak (§6.1), not just a test's ResourceWarning.
    if process.stdout is not None:
        process.stdout.close()


class _VisibleTextExtractor(HTMLParser):
    """Collect text nodes, skipping <script>/<style> bodies -- a validator
    response is read as a person would read the rendered page, not as a
    grep over raw markup that a `<script>` string literal could trip
    (measured directly: the real captured failure's error text is also
    duplicated as a JS string for a client-side renderer, and a naive
    substring search over raw HTML would match twice for the wrong reason)."""

    def __init__(self):
        super().__init__()
        self._skip_depth = 0
        self._chunks = []

    def handle_starttag(self, tag, attrs):
        if tag in ("script", "style"):
            self._skip_depth += 1

    def handle_endtag(self, tag):
        if tag in ("script", "style") and self._skip_depth:
            self._skip_depth -= 1

    def handle_data(self, data):
        if not self._skip_depth:
            self._chunks.append(data)

    def text(self):
        return " ".join(" ".join(self._chunks).split())


def visible_text(html_document):
    """The unstable part of this file: DASH-IF's page shape is not this
    repository's to pin, so every marker in evaluate_document() is checked
    against rendered text, not raw tag soup. See test_dashif.py for the
    fixture-driven and mutation-check tests this function and
    evaluate_document() together exist to satisfy."""
    extractor = _VisibleTextExtractor()
    extractor.feed(html_document)
    extractor.close()
    return extractor.text()


def evaluate_document(status, body):
    """Fail-closed verdict over one DASH-IF conformance response.

    A pass requires all three: HTTP 200, the explicit PASS_MARKER present
    in the page's visible text, and none of FAIL_MARKERS present. Silence
    -- neither marker found -- is not a pass; an unrecognized page must
    never be read as conformant, the same rule msvverdict.py enforces for
    an errorRequirementLevel it has never seen (its own docstring: "Passing
    an unseen level would be a guess in the direction that lets a broken
    stream through").

    Two independent conditions guard the pass, and each is mutation-checked
    in test_dashif.py by name:
      - delete the FAIL_MARKERS check and a page carrying both markers
        would report a pass (see the "both markers present" test);
      - delete the PASS_MARKER check and a page carrying neither marker
        would fall through to a pass once status/FAIL_MARKERS are clear
        (see the "neither marker" and "unrecognized page" tests).
    """
    text = visible_text(body)
    found_fail = [marker for marker in FAIL_MARKERS if marker in text]

    if status != 200:
        return {"ok": False, "reason": f"HTTP {status} from the validator, not 200"}
    if found_fail:
        return {"ok": False, "reason": f"validator reported a known failure marker: {found_fail[0]!r}"}
    if PASS_MARKER not in text:
        return {"ok": False, "reason": "no explicit pass marker in the validator's response"}
    return {"ok": True, "reason": f"explicit pass marker found: {PASS_MARKER!r}"}


def submit_document(endpoint, mpd_url, opener=None, timeout=DEFAULT_SUBMIT_TIMEOUT_SECONDS):
    """GET {endpoint}/mpd?url=<mpd_url> -- see the module docstring for
    where this route comes from and why, as of 2026-08-26, it answers every
    request with HTTP 500 rather than a validation result.

    Returns (status, body_text). A transport failure (DNS, connection
    refused, TLS) raises RuntimeError rather than being folded into a
    (status, body) pair, because "the validator was unreachable" and "the
    validator answered with a failing report" are different findings and a
    caller should not have to parse text to tell them apart.

    `opener` is injectable so test_dashif.py never makes a real request --
    mirrors WebDriverClient's own `opener` parameter in
    hack/player/drive-safari.py.
    """
    opener = opener or urllib.request.urlopen
    url = f"{endpoint.rstrip('/')}/mpd?{urllib.parse.urlencode({'url': mpd_url})}"
    request = urllib.request.Request(url, method="GET")
    try:
        with opener(request, timeout=timeout) as response:
            status = response.status if hasattr(response, "status") else response.getcode()
            body = response.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as err:
        status = err.code
        body = err.read().decode("utf-8", errors="replace") if err.fp is not None else ""
    except urllib.error.URLError as err:
        raise RuntimeError(f"could not reach {url}: {err.reason}") from err
    return status, body


def run(origin, channel, cloudflared_bin, endpoint=DEFAULT_ENDPOINT, out_dir=DEFAULT_OUT_DIR,
        tunnel_timeout_seconds=DEFAULT_TUNNEL_TIMEOUT_SECONDS, submit_timeout_seconds=DEFAULT_SUBMIT_TIMEOUT_SECONDS,
        popen=subprocess.Popen, submit=submit_document, now=time.monotonic, select_fn=select.select,
        wall_clock=time.time):
    """Start the tunnel, submit both DASH documents, archive the raw
    responses, and always tear the tunnel down -- the whole of §6.3 as one
    function, separated from main() so test_dashif.py can drive it with a
    real stub `cloudflared_bin` and a fake `submit`, with no real network
    and no real DASH-IF traffic, on every exit path: pass, forced parser
    failure, an exception raised out of `submit`, and a signal delivered
    mid-run (see test_dashif.py's TeardownTest, which is the only way this
    session can prove teardown without cloudflared installed).

    Returns a process exit code. Never swallows an exception raised out of
    `submit` -- it propagates after the `finally` below has already torn
    the tunnel down, which is the point: an unexpected failure stays
    visible, it just never leaks a running tunnel on the way out.
    """
    out = pathlib.Path(out_dir)
    out.mkdir(parents=True, exist_ok=True)

    process = None
    try:
        process = start_tunnel(cloudflared_bin, origin, popen=popen)
        try:
            tunnel_url = wait_for_tunnel_url(process, timeout=tunnel_timeout_seconds, now=now, select_fn=select_fn)
        except (TunnelFailedToStart, TunnelURLTimeout) as exc:
            print(f"dashif-check: {exc}", file=sys.stderr)
            return 1

        started_at = wall_clock()
        print(f"dashif-check: tunnel up at {tunnel_url} -- {origin} is publicly reachable from here")

        results = []
        overall_ok = True
        for document in DASH_DOCUMENTS:
            mpd_url = f"{tunnel_url}/channels/{channel}/{document}"
            status, body = submit(endpoint, mpd_url, timeout=submit_timeout_seconds)
            verdict = evaluate_document(status, body)
            archive_path = out / (document.replace("/", "-") + ".response.html")
            archive_path.write_text(body, encoding="utf-8")
            results.append({
                "document": document, "mpd_url": mpd_url, "status": status,
                "archive": str(archive_path), **verdict,
            })
            print(f"dashif-check: {document}: {'pass' if verdict['ok'] else 'FAIL'} -- {verdict['reason']}")
            overall_ok = overall_ok and verdict["ok"]

        ended_at = wall_clock()
        window = {
            "tunnel_url": tunnel_url,
            "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(started_at)),
            "ended_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(ended_at)),
            "duration_seconds": round(ended_at - started_at, 3),
        }
        print(
            "dashif-check: origin was publicly reachable from "
            f"{window['started_at']} to {window['ended_at']} "
            f"({window['duration_seconds']}s) via {tunnel_url}"
        )

        summary_path = out / "dashif-summary.json"
        summary_path.write_text(
            json.dumps({"channel": channel, "public_window": window, "results": results}, indent=2),
            encoding="utf-8",
        )
        print(f"dashif-check: summary written to {summary_path}")

        return 0 if overall_ok else 1
    finally:
        stop_tunnel(process)
        print("dashif-check: cloudflared tunnel torn down")


class _Interrupted(KeyboardInterrupt):
    """Raised from the SIGTERM handler so `finally` blocks run on it the
    same way they already do for SIGINT's default KeyboardInterrupt --
    Python's default SIGTERM action skips Python-level cleanup entirely.
    Mirrors hack/player/drive-safari.py's own _Interrupted exactly."""


def _install_signal_handlers():
    def handler(signum, _frame):
        raise _Interrupted(f"received signal {signum}")

    signal.signal(signal.SIGTERM, handler)


def main(argv=None):
    _install_signal_handlers()
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--origin", default="http://127.0.0.1:8081", help="the already-running origin to publish")
    parser.add_argument("--channel", default="demo")
    parser.add_argument("--endpoint", default=DEFAULT_ENDPOINT, help="the hosted validator")
    parser.add_argument("--out-dir", default=DEFAULT_OUT_DIR)
    parser.add_argument("--cloudflared-bin", default=None, help="override cloudflared resolution (tests only)")
    parser.add_argument("--tunnel-timeout-seconds", type=float, default=DEFAULT_TUNNEL_TIMEOUT_SECONDS)
    parser.add_argument("--submit-timeout-seconds", type=float, default=DEFAULT_SUBMIT_TIMEOUT_SECONDS)
    args = parser.parse_args(argv)

    binary = args.cloudflared_bin or resolve_cloudflared()
    if binary is None:
        print("dashif-check: cloudflared was not found on PATH or at its known Homebrew locations.", file=sys.stderr)
        print(NOT_INSTALLED_HINT, file=sys.stderr)
        return 1
    print(f"dashif-check: using cloudflared at {binary}", file=sys.stderr)

    return run(
        args.origin, args.channel, binary,
        endpoint=args.endpoint, out_dir=args.out_dir,
        tunnel_timeout_seconds=args.tunnel_timeout_seconds,
        submit_timeout_seconds=args.submit_timeout_seconds,
    )


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
