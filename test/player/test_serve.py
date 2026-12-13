"""hack/player/serve.py serves the page and /vendor/ and nothing of a channel (#2750).

Since #2690 the delivery listener's answers carry Access-Control-Allow-Origin: * and expose Date, so the
page's players fetch the origin straight (index.html's origin=) and this server proxies nothing. The proxy
helper, Handler.proxy, stays for hack/fieldtrial/serve.py and hack/viewer/serve.py, whose tests hold its
HEAD and one-Date behaviour (#2626).
"""
import functools
import http.client
import subprocess
import sys
import threading
import unittest
from http.server import ThreadingHTTPServer

import serve


class PageTest(unittest.TestCase):
    def setUp(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(serve.Handler, directory=serve.HERE))
        self.server.verbose = False
        threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def ask(self, method, path):
        conn = http.client.HTTPConnection("127.0.0.1", self.server.server_address[1], timeout=5)
        self.addCleanup(conn.close)
        conn.request(method, path)
        r = conn.getresponse()
        return r.status, r.getheader("Cache-Control"), r.read()

    def test_the_page_is_served_at_the_root_and_never_cached(self):
        status, cache, body = self.ask("GET", "/?channel=ladder&origin=http://127.0.0.1:8081")
        self.assertEqual((status, cache), (200, "no-store"))
        self.assertIn(b"openOriginHarness", body)

    def test_a_channel_path_is_not_served_in_either_method(self):
        # The old proxy answered these from the origin; a caller still pointing at it must fail loudly.
        for method in ("GET", "HEAD"):
            for path in ("/channels/ladder/dash/manifest.mpd", "/channels/ladder/hls/index.m3u8"):
                self.assertEqual(self.ask(method, path)[0], 404, f"{method} {path}")

    def test_there_is_no_origin_flag_to_proxy_to(self):
        done = subprocess.run([sys.executable, serve.__file__, "--origin", "http://127.0.0.1:1"],
                              capture_output=True, text=True, timeout=10)
        self.assertEqual(done.returncode, 2)
        self.assertIn("--origin", done.stderr)


if __name__ == "__main__":
    unittest.main()
