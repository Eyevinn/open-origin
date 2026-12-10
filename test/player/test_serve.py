"""hack/player/serve.py's /channels proxy: HEAD is forwarded, and the node's Date is the only one (#2626).

dash.js times itself by a HEAD of the MPD (the node's UTCTiming http-head source) and reads its Date
header. A proxy that refuses HEAD leaves the player on the direct source, whose value goes stale after
a segment 404; one that sends its own Date beside the node's hands the player "d1, d2", which
Date.parse cannot read. Every live-player lane plays through this proxy (internal/live, startPlayerProxy).
"""
import functools
import http.client
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import serve

NODE_DATE = "Wed, 09 Dec 2026 12:00:00 GMT"
MPD = b"<MPD/>"


class _Node(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.seen.append((self.command, self.path))
        ok = self.path.startswith("/channels/ch/dash/")
        self.send_response(200 if ok else 404)
        self.send_header("Content-Length", str(len(MPD) if ok else 0))
        self.end_headers()
        if ok and self.command == "GET":
            self.wfile.write(MPD)

    do_HEAD = do_GET

    def date_time_string(self, timestamp=None):
        return NODE_DATE  # the node's clock, which the proxy's own must not join

    def log_message(self, *a):
        pass


def _start(server):
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    return server


class ProxyTest(unittest.TestCase):
    def setUp(self):
        self.node = _start(ThreadingHTTPServer(("127.0.0.1", 0), _Node))
        self.node.seen = []
        self.proxy = _start(ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(serve.Handler, directory=serve.HERE)))
        self.proxy.origin = f"http://127.0.0.1:{self.node.server_address[1]}"
        self.proxy.verbose = False
        for s in (self.node, self.proxy):
            self.addCleanup(s.server_close)
            self.addCleanup(s.shutdown)

    def ask(self, method, path):
        conn = http.client.HTTPConnection("127.0.0.1", self.proxy.server_address[1], timeout=5)
        self.addCleanup(conn.close)
        conn.request(method, path)
        r = conn.getresponse()
        return r.status, r.msg.get_all("Date"), r.getheader("Content-Length"), r.read()

    def test_a_head_of_the_mpd_reaches_the_node_and_carries_its_one_date(self):
        for doc in ("manifest.mpd", "timeline.mpd"):
            path = f"/channels/ch/dash/{doc}"
            self.assertEqual(self.ask("HEAD", path), (200, [NODE_DATE], str(len(MPD)), b""), path)
            self.assertEqual(self.ask("GET", path), (200, [NODE_DATE], str(len(MPD)), MPD), path)
        self.assertEqual(self.node.seen[0], ("HEAD", "/channels/ch/dash/manifest.mpd"))

    def test_the_nodes_refusal_is_passed_on_with_its_date(self):
        status, dates, _, body = self.ask("HEAD", "/channels/ch/1/v/7.m4s")
        self.assertEqual((status, dates, body), (404, [NODE_DATE], b""))

    def test_a_head_outside_channels_is_still_the_static_servers(self):
        status, dates, _, body = self.ask("HEAD", "/index.html")
        self.assertEqual((status, len(dates), body), (200, 1, b""))
        self.assertEqual(self.node.seen, [])


if __name__ == "__main__":
    unittest.main()
