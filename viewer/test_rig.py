"""rig.py's schedule, the title drawtext reads, the cue it writes, its port refusal (#1601) and the
successor it follows after a press (#2399)."""
import contextlib
import http.server
import io
import json
import os
import re
import signal
import socket
import subprocess
import tempfile
import threading
import unittest
import xml.etree.ElementTree as ET

import rig


class Schedule(unittest.TestCase):
    def test_programmes_sit_on_the_grid_back_to_back(self):
        progs = rig.schedule(1_800_000_123.4, hours=1)
        self.assertEqual(len(progs), 12)
        self.assertEqual(progs[0]["start"] % rig.PROGRAMME_SECONDS, 0)
        self.assertLessEqual(progs[0]["start"], 1_800_000_123.4)
        self.assertLess(1_800_000_123.4, progs[0]["end"])
        for a, b in zip(progs, progs[1:]):
            self.assertEqual(a["end"], b["start"])
            self.assertNotEqual(a["title"], b["title"])

    def test_the_title_turns_at_the_programme_end(self):
        progs = rig.schedule(1_800_000_000, hours=1)
        end = progs[0]["end"]
        self.assertEqual(rig.airing(progs, end - 0.001), progs[0]["title"])
        self.assertEqual(rig.airing(progs, end), progs[1]["title"])
        self.assertEqual(rig.airing(progs, progs[-1]["end"]), "")

    def test_the_xmltv_names_each_programme_in_utc_seconds(self):
        progs = rig.schedule(1_800_000_000, hours=1)
        doc = rig.xmltv(progs, "test.open-origin.test")
        rows = re.findall(r'<programme channel="test.open-origin.test" start="(\d{14}) \+0000" '
                          r'stop="(\d{14}) \+0000"><title>([^<]+)</title>', doc)
        self.assertEqual(len(rows), 12)
        self.assertEqual(rows[0][2], progs[0]["title"])
        self.assertEqual(rows[0][1], rows[1][0])

    def test_the_xmltv_gives_each_programme_its_titles_desc_and_category(self):
        progs = rig.schedule(1_800_000_000, hours=1)
        root = ET.fromstring(rig.xmltv(progs, "test.open-origin.test"))
        got = {(p.findtext("title"), p.findtext("category"), p.findtext("desc")) for p in root.iter("programme")}
        self.assertEqual(got, {(title, *rig.ABOUT[title]) for title in {p["title"] for p in progs}})
        self.assertTrue(all(category and desc for _, category, desc in got))


class Cue(unittest.TestCase):
    def test_a_longer_window_is_every_channels_and_the_quota_follows_it(self):
        # --window (user, 2026-11-04: 4 h on the trial box for a morning demo); 2 h stays the default
        doc = rig.cue("/run", svt1=True, hours=4)
        self.assertEqual(re.findall(r'window: +"(\d+)h"', doc), ["4", "4"])
        declared = sum(int(b) for b in re.findall(r"bandwidth: (\d+)", doc))
        mib = int(re.search(r'segdirQuota: "(\d+)MiB"', doc).group(1))
        self.assertGreaterEqual(mib * 8 * 1024 * 1024, declared * 4 * 3600)
        self.assertEqual(re.findall(r'window: +"(\d+)h"', rig.cue("/run", svt1=True)), ["2", "2"])

    def test_the_quota_holds_every_declared_track_for_the_window(self):
        for svt1_all in (False, True):
            with self.subTest(svt1_all=svt1_all):
                self.quota_holds(rig.cue("/run", svt1=True, svt1_all=svt1_all))

    def quota_holds(self, doc):
        declared = sum(int(b) for b in re.findall(r"bandwidth: (\d+)", doc))
        mib = int(re.search(r'segdirQuota: "(\d+)MiB"', doc).group(1))
        self.assertGreaterEqual(mib * 8 * 1024 * 1024, declared * rig.WINDOW_HOURS * 3600)
        self.assertLess((mib - 1) * 8 * 1024 * 1024, declared * rig.WINDOW_HOURS * 3600)

    def test_svt1_and_prometheus_only_when_asked(self):
        bare = rig.cue("/run", prometheus=False, svt1=False)
        self.assertNotIn("svt1", bare)
        self.assertNotIn("prometheus", bare)
        full = rig.cue("/run", prometheus=True, svt1=True)
        self.assertIn('svt1: {', full)
        self.assertIn('prometheus: url: "http://127.0.0.1:18593"', full)

    def test_the_viewer_is_given_the_public_listener_and_no_control_listener(self):
        # #2394: the page reads /channels off the public listener, never control (MON-10).
        argv = rig.viewer()
        self.assertEqual(argv[argv.index("--delivery") + 1], "http://127.0.0.1:18590")
        self.assertNotIn("--control", argv)
        self.assertFalse(any(str(rig.PORTS["control"]) in a for a in argv), argv)

    def test_svt1_all_takes_every_rendition_and_stays_on_loopback(self):
        laptop = rig.cue("/run")
        demo = rig.cue("/run", svt1_all=True)
        svt1 = lambda doc: re.findall(r'\{name: "([^"]+)", kind: "[^"]+", bandwidth: \d+, [^}]*rendition: ',
                                      doc[doc.index("svt1: {"):])
        self.assertEqual(svt1(laptop), ["v360", "v720", "a-swe"])
        self.assertEqual(svt1(demo), [t[0] for t in rig.SVT1_ALL_TRACKS])
        # MON-10: the node refuses a control listener off loopback with no token.
        self.assertEqual(re.findall(r'(control|public): \{host: "([^"]+)"', demo),
                         [("control", "127.0.0.1"), ("public", "127.0.0.1")])

    def test_svt1s_tracks_are_svt1_pull_cues(self):
        here = os.path.dirname(os.path.abspath(__file__))
        with open(os.path.join(here, "..", "fieldtrial", "svt1-pull.cue")) as f:
            pull = f.read()
        self.assertEqual(len(rig.SVT1_ALL_TRACKS), len(re.findall(r'\{name: "[^"]+", kind: "', pull)))
        for name, kind, bandwidth, rendition, fmt in rig.SVT1_ALL_TRACKS:
            row = re.search(r'\{name: "%s", kind: "%s", bandwidth: ([\d_]+), (.*)\}' % (name, kind), pull)
            self.assertIsNotNone(row, name)
            self.assertEqual(int(row.group(1).replace("_", "")), bandwidth)
            self.assertIn(f'rendition: "{rendition}"', row.group(2))
            self.assertIn(fmt, row.group(2))

    def test_the_cue_is_balanced(self):
        doc = rig.cue("/run", prometheus=True)
        self.assertEqual(doc.count("{"), doc.count("}"))


class Feed(unittest.TestCase):
    def test_every_leg_reaches_its_port_and_the_title_file_is_drawn(self):
        argv = rig.feed("/run/title.txt")
        graph = argv[argv.index("-filter_complex") + 1]
        self.assertIn("textfile='/run/title.txt':reload=1", graph)
        self.assertIn("setpts=RTCTIME,drawtext", graph)
        self.assertEqual(argv.count("-readrate_initial_burst"), 2)
        self.assertEqual(argv[argv.index("-readrate_initial_burst") + 1], "0")
        for leg in rig.UDP:
            self.assertIn(f"udp://127.0.0.1:{rig.PORTS[leg]}?pkt_size=1316", argv)

    def test_every_leg_carries_the_audio_so_their_timestamps_agree(self):
        argv = rig.feed("/run/title.txt")
        outputs = " ".join(argv[argv.index("-filter_complex") + 2:]).split("-f mpegts ")
        self.assertEqual(len(outputs), len(rig.UDP) + 1)
        for leg in outputs[:-1]:
            self.assertIn("-map 1:a", leg)

    def test_each_leg_is_held_to_its_declared_bandwidth(self):
        argv = rig.feed("/run/title.txt")
        outputs = " ".join(argv[argv.index("-filter_complex") + 2:]).split("-f mpegts ")
        for leg, out in zip(rig.UDP, outputs):
            self.assertIn(f"-maxrate {rig.TEST_TRACKS[leg][0][2]}", out)


class Write(unittest.TestCase):
    def test_a_written_file_is_readable_by_other_users(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "prometheus.yml")
            rig.write(path, "x")
            self.assertEqual(os.stat(path).st_mode & 0o777, 0o644)
            self.assertEqual(os.listdir(d), ["prometheus.yml"])


class Ports(unittest.TestCase):
    def test_a_held_port_is_refused_before_anything_starts(self):
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            s.listen()
            port = s.getsockname()[1]
            with self.assertRaises(SystemExit) as e:
                rig.refuse_held_ports({"control": port})
            self.assertIn(f"control {port}", str(e.exception))

    def test_a_held_udp_leg_is_refused(self):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
            with self.assertRaises(SystemExit):
                rig.refuse_held_ports({"hi": port})

    def test_a_wildcard_listener_is_refused(self):
        with socket.socket() as s:
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            s.bind(("0.0.0.0", 0))
            s.listen()
            port = s.getsockname()[1]
            with self.assertRaises(SystemExit):
                rig.refuse_held_ports({"prometheus": port})

    def test_only_macos_needs_the_wildcard_probe(self):
        # Linux refuses a loopback bind beside a wildcard listener, so loopback finds both there,
        # and a listener on another address is no conflict: tailscale serve fronting the rig's
        # loopback ports on the tailnet held the wildcard probe (the trial box, 2026-11-04)
        self.assertEqual(rig.probe_addresses("linux"), ("127.0.0.1",))
        self.assertEqual(rig.probe_addresses("darwin"), ("127.0.0.1", "0.0.0.0"))

    def test_a_wildcard_udp_socket_is_refused(self):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.bind(("0.0.0.0", 0))
            port = s.getsockname()[1]
            with self.assertRaises(SystemExit):
                rig.refuse_held_ports({"hi": port})

    def test_a_closed_connection_in_time_wait_is_not_a_held_port(self):
        with socket.socket() as srv:
            srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            srv.bind(("0.0.0.0", 0))  # as refuse_held_ports checks (#1656)
            srv.listen()
            port = srv.getsockname()[1]
            cli = socket.create_connection(("127.0.0.1", port))
            conn, _ = srv.accept()
            conn.close()  # the server closes first, so its end waits in TIME_WAIT
            cli.close()
        rig.refuse_held_ports({"viewer": port})

    def test_free_ports_pass(self):
        with socket.socket() as s:
            s.bind(("0.0.0.0", 0))  # as refuse_held_ports checks: macOS gives loopback a port held on the LAN (#1656)
            port = s.getsockname()[1]
        rig.refuse_held_ports({"control": port})


class Press(unittest.TestCase):
    """A press on the console's Restart (#2397): the old node exits 0 and a successor the rig did not
    start serves on; the rig follows it by the pid /api/streams names (#2399)."""

    def serve(self, doc):
        """A stand-in for the node's control listener, answering /api/streams with doc()."""
        class H(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                body = json.dumps(doc()).encode()
                self.send_response(200)
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *a):
                pass
        srv = http.server.HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return f"http://127.0.0.1:{srv.server_address[1]}/api/streams"

    def orphan(self):
        """A process that is not this one's child, as a successor is not the rig's: its own parent,
        the old node, has exited."""
        pid = int(subprocess.run(["sh", "-c", "sleep 300 >/dev/null 2>&1 & echo $!"],
                                 capture_output=True, text=True, check=True).stdout)
        def kill():
            with contextlib.suppress(ProcessLookupError):
                os.kill(pid, signal.SIGKILL)
        self.addCleanup(kill)
        return pid

    def test_after_a_press_the_rig_runs_on_and_its_checks_and_teardown_reach_the_successor(self):
        old = subprocess.Popen(["true"])
        old.wait()  # the old node, exited 0 once its successor answered
        successor = self.orphan()
        feed = subprocess.Popen(["sleep", "300"])
        self.addCleanup(feed.wait)
        self.addCleanup(feed.kill)
        serving = {"pid": successor}
        api = self.serve(lambda: {"node": serving})
        procs = [("node", old), ("feed", feed)]
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rig.follow(procs, api, "/out")
        self.assertEqual([(n, p.pid) for n, p in procs], [("node", successor), ("feed", feed.pid)])
        self.assertIn(f"pid {old.pid} to pid {successor}", out.getvalue())
        rig.follow(procs, api, "/out")  # the next check finds the successor running: no exit
        node = procs[0][1]
        node.terminate()  # the teardown's signal, to the pid /api/streams names
        node.wait(timeout=5)
        self.assertIsNotNone(node.poll())
        with self.assertRaises(ProcessLookupError):
            os.kill(successor, 0)
        node.kill()  # gone already: no error, so the teardown's finally runs on (review r1 N2 on #2473)
        self.assertIsNone(feed.poll())
        serving["pid"] = None  # no node answers now: the successor's exit is the node's
        with self.assertRaises(SystemExit) as e:
            rig.follow(procs, api, "/out", wait=0.5)
        self.assertIn("node exited", str(e.exception))

    def test_a_node_that_exits_with_no_successor_stops_the_rig(self):
        old = subprocess.Popen(["sh", "-c", "exit 3"])
        old.wait()
        api = self.serve(lambda: {"node": {"pid": old.pid}})  # the old pid still named: nothing took it over
        with self.assertRaises(SystemExit) as e:
            rig.follow([("node", old)], api, "/out", wait=0.5)
        self.assertEqual(str(e.exception), "node exited (3); see /out/node.log")

    def test_a_successor_no_api_names_is_never_signalled(self):
        stray = self.orphan()
        api = self.serve(lambda: {"node": {}})
        node = rig.Successor(stray, api)
        with contextlib.redirect_stdout(io.StringIO()):
            node.terminate()
        node.wait(timeout=1)
        self.assertIsNone(node.poll())
        self.assertTrue(node.left)  # the rig's closing line names it (review r1 N3 on #2473)
        os.kill(stray, 0)  # still running


@unittest.skipUnless(subprocess.run(["sh", "-c", "command -v ffmpeg"], capture_output=True).returncode == 0,
                     "no ffmpeg")
class Drawtext(unittest.TestCase):
    def test_the_filter_graph_parses(self):
        argv = rig.feed("/dev/null")
        graph = argv[argv.index("-filter_complex") + 1]
        filters = subprocess.run(["ffmpeg", "-hide_banner", "-filters"], capture_output=True, text=True).stdout
        if not re.search(r"\bdrawtext\b", filters):
            self.skipTest("this ffmpeg has no drawtext")
        r = subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i",
                            "testsrc2=size=1280x720:rate=25", "-filter_complex", graph,
                            *[a for leg in rig.UDP for a in ("-map", f"[{leg}]", "-frames:v", "2", "-f", "null", "-")]], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)


if __name__ == "__main__":
    unittest.main()
