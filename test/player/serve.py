#!/usr/bin/env python3
"""Serve the player page and the pinned players it loads.

The delivery listener serves media routes and no static files, so there is no page it
could serve a player from. Since #2690 every answer it sends carries
Access-Control-Allow-Origin: * and Access-Control-Expose-Headers: Date, so hls.js and
dash.js fetch it, and read the Date of a UTCTiming HEAD, from this page on another
origin. This server therefore does nothing with a channel: it serves the page and
/vendor/, and the page's origin= names the delivery listener it reads, straight.

  ./hack/player/serve.py --port 8000
  open 'http://127.0.0.1:8000/?channel=ladder&origin=http://127.0.0.1:8081'

origin= defaults to the node's default public listener, http://127.0.0.1:8081.
Safari's native HLS engine loads a media resource with no CORS check, so native.html
points at the origin the same way.

hls.js and dash.js themselves come from /vendor/..., served straight out of
`npm ci --prefix hack/player`'s node_modules rather than a CDN — see
README.md for why a pinned local copy replaced jsDelivr.

Static files go through http.server.SimpleHTTPRequestHandler — path
traversal guarding, MIME types and Content-Length are its job, not this
file's. Handler.proxy is not this server's: hack/fieldtrial/serve.py and
hack/viewer/serve.py subclass Handler and forward /channels with it, since a page
of theirs cannot reach a delivery listener bound to loopback, or wants one origin.

Python 3 only — no packages, no virtualenv.
"""
import argparse
from datetime import datetime, timezone
import functools
import os
import sys
import urllib.error
import urllib.request
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
VENDOR_ROOT = os.path.join(HERE, "node_modules")
VENDOR_INSTALL_HINT = (
    "hack/player/node_modules is missing. hls.js and dash.js are pinned "
    "there, not on a CDN. Run: npm ci --prefix hack/player"
)
CHUNK = 64 * 1024

# Hop-by-hop headers plus the two that describe a body this proxy re-frames.
SKIP = {"connection", "keep-alive", "transfer-encoding", "te", "trailer",
        "proxy-authorization", "proxy-authenticate", "upgrade", "content-length"}


class Handler(SimpleHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "open-origin-player"
    # The page's probe.mjs is a module script, which a browser runs only when it is
    # served as JavaScript, whatever this Python's mimetypes says.
    extensions_map = {**SimpleHTTPRequestHandler.extensions_map, ".mjs": "text/javascript"}

    def do_GET(self):
        if self.path.startswith("/vendor/"):
            # A missing node_modules is not "the file is not here" — it is
            # "the dependency was never installed", and a bare 404 would read
            # to whoever is watching the page as a player/product failure
            # rather than a setup step nobody ran yet.
            if not os.path.isdir(VENDOR_ROOT):
                self.send_error(503, VENDOR_INSTALL_HINT)
                return
            self.path = "/node_modules/" + self.path[len("/vendor/"):]
        elif self.path.split("?")[0] in ("/", ""):
            self.path = "/index.html"
        super().do_GET()

    def end_headers(self):
        # The page and vendor bundles must never go stale mid-iteration; a subclass's
        # proxied /channels responses carry the origin's own headers instead.
        if not self.path.startswith("/channels/"):
            self.send_header("Cache-Control", "no-store")
        super().end_headers()

    def proxy(self, origin, method="GET"):
        # origin is the listener to fetch from; the subclass passes its own.
        url = origin + self.path
        request = urllib.request.Request(url, method=method)
        # Range matters for a byte-range playlist and costs nothing otherwise.
        for header in ("range", "accept", "accept-encoding", "user-agent"):
            value = self.headers.get(header)
            if value:
                request.add_header(header, value)
        try:
            upstream = urllib.request.urlopen(request, timeout=30)
        except urllib.error.HTTPError as err:
            # A 404 at the live edge or past the window is a real answer and the
            # player is entitled to see it as one.
            upstream = err
        except Exception as err:  # noqa: BLE001 — the origin being down is a result
            self.send_error(502, f"origin: {err}")
            return

        with upstream:
            length = upstream.headers.get("content-length")
            # send_response would add this server's own Date beside the node's,
            # and a player joins the two into one value no clock parses: the
            # node's Date is the one a UTCTiming http-head source reads (#2626).
            self.log_request(upstream.status)
            self.send_response_only(upstream.status)
            self.send_header("Server", self.version_string())
            if "date" not in upstream.headers:
                self.send_header("Date", self.date_time_string())
            for key, value in upstream.headers.items():
                if key.lower() not in SKIP:
                    self.send_header(key, value)
            if method == "HEAD":
                if length is not None:
                    self.send_header("Content-Length", length)
                self.end_headers()
                return
            if length is not None:
                self.send_header("Content-Length", length)
            else:
                # A segment still growing at the live edge arrives without a
                # length; close the connection to frame it rather than guess.
                self.send_header("Connection", "close")
                self.close_connection = True
            self.end_headers()
            try:
                while True:
                    chunk = upstream.read(CHUNK)
                    if not chunk:
                        break
                    self.wfile.write(chunk)
                    self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError):
                pass  # the player seeked or switched rendition mid-fetch

    def log_message(self, fmt, *args):
        # UTC to the millisecond, the way the node stamps its own log, so a
        # request in this log can be placed against the channel's timeline —
        # "fetches behind the edge *after* the seek" is a question about order,
        # and a line with no instant cannot answer it (#224).
        if self.server.verbose:
            at = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f")[:-3] + "Z"
            sys.stderr.write("%s %s %s\n" % (at, self.address_string(), fmt % args))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8000)
    ap.add_argument("--verbose", action="store_true",
                    help="log every request")
    args = ap.parse_args()

    server = ThreadingHTTPServer(
        ("127.0.0.1", args.port), functools.partial(Handler, directory=HERE)
    )
    server.verbose = args.verbose
    server.daemon_threads = True
    print(f"player page  http://127.0.0.1:{args.port}/?channel=ladder&origin=http://127.0.0.1:8081", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
