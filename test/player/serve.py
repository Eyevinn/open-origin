#!/usr/bin/env python3
"""Serve the player page and the delivery origin from one HTTP origin.

hls.js and dash.js fetch manifests and segments with XHR, so the browser applies
the same-origin policy to them, and fluxpackr's delivery listener sends no
Access-Control-* headers — nothing in M1 asks it to, and it serves no static
files either, so there is no page it could send them to. Proxying /channels
through the port that serves the page removes the question entirely, which is
better than a browser started with its security switched off: the bytes under
test are unmodified, and the run is one somebody else can repeat.

Safari's native HLS engine needs none of this — a media element loads a media
resource without a CORS check — so item 1's Safari half can point straight at
the origin. The JS players cannot.

  ./hack/player/serve.py --origin http://127.0.0.1:8081 --port 8000
  open 'http://127.0.0.1:8000/?channel=ladder'

hls.js and dash.js themselves come from /vendor/..., served straight out of
`npm ci --prefix hack/player`'s node_modules rather than a CDN — see
README.md for why a pinned local copy replaced jsDelivr.

Python 3 only — no packages, no virtualenv.
"""
import argparse
import os
import sys
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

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

# Enough of a MIME map for what node_modules actually holds under /vendor;
# anything else falls back to octet-stream rather than guessing.
VENDOR_MIME = {
    ".js": "text/javascript; charset=utf-8",
    ".mjs": "text/javascript; charset=utf-8",
    ".map": "application/json",
    ".css": "text/css; charset=utf-8",
    ".txt": "text/plain; charset=utf-8",
}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "fluxpackr-player-proxy"

    def do_GET(self):
        if self.path.startswith("/channels/"):
            self.proxy()
        elif self.path.startswith("/vendor/"):
            self.vendor()
        else:
            self.page()

    def proxy(self):
        url = self.server.origin + self.path
        request = urllib.request.Request(url, method="GET")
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
            self.send_response(upstream.status)
            for key, value in upstream.headers.items():
                if key.lower() not in SKIP:
                    self.send_header(key, value)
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

    def page(self):
        path = "index.html" if self.path.split("?")[0] in ("/", "") else self.path.split("?")[0].lstrip("/")
        full = os.path.normpath(os.path.join(HERE, path))
        if not full.startswith(HERE) or not os.path.isfile(full):
            self.send_error(404, "no such file")
            return
        kind = "text/html; charset=utf-8" if full.endswith(".html") else "application/octet-stream"
        with open(full, "rb") as f:
            body = f.read()
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)

    def vendor(self):
        # A missing node_modules is not "the file is not here" — it is "the
        # dependency was never installed", and a bare 404 would read to
        # whoever is watching the page as a player/product failure rather
        # than a setup step nobody ran yet.
        if not os.path.isdir(VENDOR_ROOT):
            self.send_error(503, VENDOR_INSTALL_HINT)
            return
        rel = self.path[len("/vendor/"):].split("?")[0]
        full = os.path.normpath(os.path.join(VENDOR_ROOT, rel))
        if not full.startswith(VENDOR_ROOT) or not os.path.isfile(full):
            self.send_error(404, "no such vendor file")
            return
        ext = os.path.splitext(full)[1]
        kind = VENDOR_MIME.get(ext, "application/octet-stream")
        with open(full, "rb") as f:
            body = f.read()
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        if self.server.verbose:
            sys.stderr.write("%s %s\n" % (self.address_string(), fmt % args))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--origin", default="http://127.0.0.1:8081",
                    help="the delivery listener to proxy /channels to")
    ap.add_argument("--port", type=int, default=8000)
    ap.add_argument("--verbose", action="store_true",
                    help="log every proxied request")
    args = ap.parse_args()

    server = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    server.origin = args.origin.rstrip("/")
    server.verbose = args.verbose
    server.daemon_threads = True
    print(f"player page  http://127.0.0.1:{args.port}/?channel=ladder", flush=True)
    print(f"proxying     /channels/* -> {server.origin}", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
