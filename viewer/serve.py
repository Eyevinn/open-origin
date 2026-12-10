#!/usr/bin/env python3
"""Serve the viewer page (#1504), and proxy what it reads, from one HTTP origin.

  ./hack/viewer/serve.py [--delivery http://127.0.0.1:8081] [--port 8001]
  open http://127.0.0.1:8001/

GET /, /index.html, /viewer.mjs
                    the page, and its logic as a module
GET /vendor/hls.js/dist/hls.min.js, /vendor/dashjs/dist/modern/umd/dash.all.min.js
                    the two players hack/player pins, from its node_modules
GET /probe.mjs      the harness's probe, hack/player's own module (#2420)
GET /channels, /channels/*
                    proxied from the delivery listener: the channel list, the programme
                    list, the live and programme documents, and their media
HEAD /channels/*    the same, proxied: dash.js times itself by a HEAD of the MPD (#2626)

Every other path is 404, /api/streams among them: the page reads the node's public listener
only, never its control listener (MON-10, #2394). The proxy is hack/player/serve.py's, reused
as the field-trial portal reuses it (hack/fieldtrial/serve.py), and like the portal's it holds
no credential: it forwards only range, accept, accept-encoding and user-agent. Python 3 stdlib only.
"""
import argparse
import functools
import importlib.util
import os
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))


def _player_serve():
    spec = importlib.util.spec_from_file_location("player_serve", os.path.join(HERE, "..", "player", "serve.py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


player = _player_serve()
PLAYER_DIR = player.HERE
PAGES = {"/": "/index.html", "/index.html": "/index.html", "/viewer.mjs": "/viewer.mjs"}
VENDOR = {"/vendor/hls.js/dist/hls.min.js", "/vendor/dashjs/dist/modern/umd/dash.all.min.js"}
PROBE = "/probe.mjs"  # hack/player's file, not a script src: the page imports it


class Handler(player.Handler):
    server_version = "open-origin-viewer"
    # A module script must be served as JavaScript, whatever this Python's mimetypes says.
    extensions_map = {**SimpleHTTPRequestHandler.extensions_map, ".mjs": "text/javascript"}

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path in PAGES:
            # A kept-alive connection is one handler: a player request before
            # this one left its directory on hack/player.
            self.directory = HERE
            self.path = PAGES[path]
            SimpleHTTPRequestHandler.do_GET(self)
        elif path in VENDOR or path == PROBE:
            # hack/player's handler maps /vendor/ onto its node_modules, and says
            # how to install them when they are missing; /probe.mjs is its own file.
            self.directory = PLAYER_DIR
            player.Handler.do_GET(self)
        elif path == "/channels" or path.startswith("/channels/"):
            self.proxy(self.server.delivery)
        else:
            self.send_error(404)

    def do_HEAD(self):
        # The live and programme documents answer HEAD, as the node does: dash.js
        # times itself by a HEAD of the MPD (UTCTiming http-head, #2626).
        path = self.path.split("?", 1)[0]
        if path.startswith("/channels/"):
            self.proxy(self.server.delivery, method="HEAD")
        else:
            self.send_error(405)

    def log_message(self, fmt, *args):
        pass


def make_server(bind, port, delivery):
    server = ThreadingHTTPServer((bind, port), functools.partial(Handler, directory=HERE))
    server.daemon_threads = True
    server.delivery = delivery.rstrip("/")
    return server


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--delivery", default="http://127.0.0.1:8081", help="the node's delivery listener")
    ap.add_argument("--bind", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8001)
    args = ap.parse_args()

    server = make_server(args.bind, args.port, args.delivery)
    print(f"viewer  http://{args.bind}:{args.port}/  (delivery {server.delivery})", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
