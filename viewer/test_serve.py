"""hack/viewer/serve.py: what it serves, what it proxies where, and what it refuses (#1504)."""
import http.client
import inspect
import os
import re
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import serve


NODE_DATE = "Wed, 09 Dec 2026 12:00:00 GMT"


class _Upstream(BaseHTTPRequestHandler):
    """A node listener that answers every GET with its own name and the path it was asked for."""

    def do_GET(self):
        self.server.seen.append((self.path, dict(self.headers)))
        body = f"{self.server.name} {self.path}".encode()
        self.send_response_only(200)
        self.send_header("Date", NODE_DATE)  # the node's clock, not the proxy's
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    do_HEAD = do_GET

    def log_message(self, fmt, *args):
        pass


def _start(server):
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    return server


def _upstream(name):
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Upstream)
    server.name, server.seen = name, []
    return _start(server)


class ViewerServer(unittest.TestCase):
    def setUp(self):
        self.delivery = _upstream("delivery")
        self.viewer = _start(serve.make_server("127.0.0.1", 0, f"http://127.0.0.1:{self.delivery.server_address[1]}"))
        for s in (self.delivery, self.viewer):
            self.addCleanup(s.server_close)
            self.addCleanup(s.shutdown)

    def get(self, path, method="GET", headers=None):
        conn = http.client.HTTPConnection("127.0.0.1", self.viewer.server_address[1], timeout=5)
        self.addCleanup(conn.close)
        conn.request(method, path, headers=headers or {})
        r = conn.getresponse()
        return r.status, r.getheader("Content-Type"), r.read()

    def test_the_page_and_its_module_are_served(self):
        for path in ("/", "/index.html"):
            status, ctype, body = self.get(path)
            self.assertEqual((status, ctype), (200, "text/html"), path)
            self.assertIn(b"from './viewer.mjs'", body)
        status, ctype, body = self.get("/viewer.mjs")
        self.assertEqual((status, ctype), (200, "text/javascript"))
        self.assertIn(b"export function documentURL", body)

    def test_the_probe_is_hack_players_module_served_as_javascript(self):
        # #2420: one probe for both pages; a module served as anything else does not run.
        status, ctype, body = self.get("/probe.mjs")
        self.assertEqual((status, ctype), (200, "text/javascript"))
        with open(os.path.join(serve.PLAYER_DIR, "probe.mjs"), "rb") as f:
            self.assertEqual(body, f.read())
        self.assertEqual(serve.player.Handler.extensions_map[".mjs"], "text/javascript")

    def test_the_delivery_routes_go_to_the_delivery_listener_verbatim(self):
        for path in ("/channels", "/channels?nowMS=1", "/channels/svt1/programmes",
                     "/channels/svt1/hls/index.m3u8",
                     "/channels/svt1/programmes/2026-11-02T10:00:00Z/hls/index.m3u8",
                     "/channels/svt1/programmes/2026-11-02T10:00:00Z/dash/timeline.mpd",
                     "/channels/svt1/1/v720/893352601.m4s"):
            status, _, body = self.get(path)
            self.assertEqual((status, body), (200, f"delivery {path}".encode()), path)

    def test_the_documents_answer_head_with_the_nodes_one_date(self):
        # #2626: dash.js times itself by a HEAD of the MPD (UTCTiming http-head)
        # and reads Date; a second Date beside the node's joins into a value no
        # clock parses, and a refused HEAD leaves it the stale direct source.
        for method in ("HEAD", "GET"):
            for path in ("/channels/svt1/dash/manifest.mpd",
                         "/channels/svt1/programmes/2026-11-02T10:00:00Z/dash/timeline.mpd"):
                conn = http.client.HTTPConnection("127.0.0.1", self.viewer.server_address[1], timeout=5)
                self.addCleanup(conn.close)
                conn.request(method, path)
                r = conn.getresponse()
                body = r.read()
                self.assertEqual((r.status, r.msg.get_all("Date")), (200, [NODE_DATE]), f"{method} {path}")
                want = b"" if method == "HEAD" else f"delivery {path}".encode()
                self.assertEqual((body, r.getheader("Content-Length")), (want, str(len(f"delivery {path}"))))
        self.assertEqual([p for p, _ in self.delivery.seen].count("/channels/svt1/dash/manifest.mpd"), 2)

    def test_an_empty_listener_is_not_replaced_by_the_player_servers_own_origin(self):
        # hack/player/serve.py's proxy falls back to server.origin only for no
        # origin at all: an empty one is the viewer's to be wrong about (#1566).
        viewer = _start(serve.make_server("127.0.0.1", 0, ""))
        viewer.origin = f"http://127.0.0.1:{self.delivery.server_address[1]}"
        viewer.handle_error = lambda *args: None  # the refusal's traceback is not the test's output
        self.addCleanup(viewer.server_close)
        self.addCleanup(viewer.shutdown)
        conn = http.client.HTTPConnection("127.0.0.1", viewer.server_address[1], timeout=5)
        self.addCleanup(conn.close)
        conn.request("GET", "/channels/svt1/programmes")
        with self.assertRaises(http.client.HTTPException):
            conn.getresponse()
        self.assertEqual(self.delivery.seen, [])

    def test_the_channel_list_comes_from_the_delivery_listener_with_no_credential(self):
        status, _, body = self.get("/channels", headers={"Authorization": "Bearer t", "Cookie": "c=1"})
        self.assertEqual((status, body), (200, b"delivery /channels"))
        sent = {k.lower() for k in self.delivery.seen[0][1]}
        self.assertNotIn("authorization", sent)
        self.assertNotIn("cookie", sent)

    def test_there_is_no_control_listener_to_reach(self):
        # #2394: the page reads the public listener only (MON-10), so a node
        # with a control token lists its channels to it.
        self.assertEqual(list(inspect.signature(serve.make_server).parameters), ["bind", "port", "delivery"])
        self.assertFalse(hasattr(self.viewer, "control"))
        status, _, _ = self.get("/api/streams")
        self.assertEqual(status, 404)
        self.assertEqual(self.delivery.seen, [])

    def test_other_paths_are_refused_and_reach_no_listener(self):
        for path in ("/serve.py", "/test_serve.py", "/README.md", "/viewer.test.mjs",
                     "/api/config", "/api/streams", "/api/streams/x", "/metrics", "/preview.jpg", "/healthz",
                     "/vendor/hls.js/package.json", "/vendor/../serve.py", "/vendor/hls.js/dist/../../../serve.py",
                     "/index.html/../serve.py", "/channelsx", "/node_modules/hls.js/dist/hls.min.js"):
            status, _, _ = self.get(path)
            self.assertEqual(status, 404, path)
        status, _, _ = self.get("/serve.py", method="HEAD")
        self.assertEqual(status, 405)
        self.assertEqual(self.delivery.seen, [])

    def test_the_players_are_hack_players_pinned_copies(self):
        with tempfile.TemporaryDirectory() as root:
            for rel in serve.VENDOR:
                path = os.path.join(root, "node_modules", rel[len("/vendor/"):])
                os.makedirs(os.path.dirname(path))
                with open(path, "w") as f:
                    f.write(f"// {rel}")
            saved = serve.PLAYER_DIR, serve.player.VENDOR_ROOT
            serve.PLAYER_DIR, serve.player.VENDOR_ROOT = root, os.path.join(root, "node_modules")
            try:
                for rel in sorted(serve.VENDOR):
                    status, _, body = self.get(rel)
                    self.assertEqual((status, body), (200, f"// {rel}".encode()), rel)
                serve.player.VENDOR_ROOT = os.path.join(root, "missing")
                status, _, _ = self.get(sorted(serve.VENDOR)[0])
                self.assertEqual(status, 503, "a missing node_modules says how to install it")
            finally:
                serve.PLAYER_DIR, serve.player.VENDOR_ROOT = saved

    def test_the_page_follows_a_player_on_one_kept_alive_connection(self):
        # A browser fetches the players and then viewer.mjs on one HTTP/1.1
        # connection, which is one handler: the players' directory must not
        # outlive their request, or viewer.mjs is looked for under hack/player.
        with tempfile.TemporaryDirectory() as root:
            rel = sorted(serve.VENDOR)[0]
            path = os.path.join(root, "node_modules", rel[len("/vendor/"):])
            os.makedirs(os.path.dirname(path))
            with open(path, "w") as f:
                f.write("// player")
            saved = serve.PLAYER_DIR, serve.player.VENDOR_ROOT
            serve.PLAYER_DIR, serve.player.VENDOR_ROOT = root, os.path.join(root, "node_modules")
            try:
                conn = http.client.HTTPConnection("127.0.0.1", self.viewer.server_address[1], timeout=5)
                self.addCleanup(conn.close)
                for want in (rel, "/viewer.mjs", "/"):
                    conn.request("GET", want)
                    r = conn.getresponse()
                    r.read()
                    self.assertEqual(r.status, 200, want)
            finally:
                serve.PLAYER_DIR, serve.player.VENDOR_ROOT = saved

    def test_the_page_loads_only_the_players_the_server_serves(self):
        with open(os.path.join(serve.HERE, "index.html"), encoding="utf-8") as f:
            srcs = set(re.findall(r'<script src="([^"]+)"', f.read()))
        self.assertEqual(srcs, serve.VENDOR)


if __name__ == "__main__":
    unittest.main()
