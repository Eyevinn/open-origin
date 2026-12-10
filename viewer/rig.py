#!/usr/bin/env python3
"""A laptop rig for the viewer page and the console (#1601): one node, a test channel and SVT1.

  ./hack/viewer/rig.py [--out DIR] [--no-svt1] [--svt1-all]

Run it from a tree with ./open-origin built (`make build`) and hack/player's modules installed
(`npm ci --prefix hack/player`). It stays in the foreground; Ctrl-C, SIGTERM or SIGHUP stops
everything it started. Its own pid is in `<out>/rig.pid` while it runs, so a rig started under
setsid is stopped with `kill $(cat <out>/rig.pid)`.

- `test`: a local ffmpeg feed (three renditions) with the UTC wall clock to the millisecond and the
  airing programme's title drawn in the middle of the picture, on an XMLTV schedule of 5 min
  programmes on the wall clock's 5 min grid.
- `svt1`: SVT1 pulled by the node (hls-pull, two renditions and Swedish audio), its schedule from
  hack/fieldtrial/svt-eit.py. `--no-svt1` leaves it out.
  `--svt1-all` gives it all of svt1-pull.cue's renditions instead (a live demo from a box, #1599).
- Both keep a 2 h window in `<out>/segdir`, sized by segdirQuota (the declared bandwidths times the
  window, about 8 GB, or 18 GB with --svt1-all). The viewer page (hack/viewer/serve.py) and the
  console (the control port) on 127.0.0.1, and a Prometheus in Docker for the console's trends when Docker has the pinned image.

A port already held is refused before anything starts. The console's Restart hands the node over to
a serve --takeover it starts (#2397); the rig follows that successor by the pid /api/streams names,
and stops it with the rest.
"""
import argparse
import contextlib
import datetime as dt
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
TREE = os.path.dirname(os.path.dirname(HERE))

PORTS = {"public": 18590, "control": 18591, "viewer": 18592, "prometheus": 18593,
         "hi": 18571, "mid": 18572, "lo": 18573}
UDP = ("hi", "mid", "lo")
SPLIT = {"hi": ("hi", None), "mid": ("m", "960:540"), "lo": ("l", "640:360")}  # feed()'s split label and scale
WINDOW_HOURS = 2
PROGRAMME_SECONDS = 300
TITLES = ["Morning News", "Weather", "The Quiz", "Nature Hour", "Sport Today", "Late Film",
          "Music Live", "Kids Club"]
# Each title's XMLTV <category> and <desc>, so the page has a programme's metadata to show.
ABOUT = {
    "Morning News": ("News", "The night's headlines and the day ahead, read over the test pattern."),
    "Weather": ("Weather", "Five minutes of clear skies over the colour wheel."),
    "The Quiz": ("Entertainment", "Contestants race the burnt-in clock, to the millisecond."),
    "Nature Hour": ("Documentary", "The test pattern in its natural habitat, filmed at 25 frames a second."),
    "Sport Today": ("Sport", "Results, highlights and a frame counter that never misses a beat."),
    "Late Film": ("Film", "A five-minute feature in three renditions."),
    "Music Live": ("Music", "A 440 Hz sine, live and in mono."),
    "Kids Club": ("Children", "Counting frames together, twenty-five a second."),
}
# The console lane's Prometheus and scrape interval (user decisions on #1513).
PROMETHEUS_IMAGE = "prom/prometheus@sha256:fa3302279710be2f21a8301ec17a8b4f2301fd829bd113839b3b6b02b6f191a2"
PROMETHEUS_NAME = "open-origin-laptop-rig-prometheus"
SVT1_MASTER = "https://svt-live-channel.akamaized.net/l4/se/svt1/master-fmp4.m3u8?format=hls-cmaf-live"

TEST_TRACKS = {
    "hi": [("v720", "video", 1_800_000), ("a-main", "audio", 128_000)],
    "mid": [("v540", "video", 900_000)],
    "lo": [("v360", "video", 500_000)],
}
# svt1-pull.cue's renditions and bandwidths, all of them for --svt1-all (user, #1599).
# The anchor needs the whole media format declared: each video track's resolution, the audio's channels.
SVT1_ALL_TRACKS = [
    ("v252", "video", 1_285_000, "448x252p50", 'resolution: "448x252"'),
    ("v360", "video", 2_045_000, "640x360p50", 'resolution: "640x360"'),
    ("v540", "video", 3_212_000, "960x540p50", 'resolution: "960x540"'),
    ("v720", "video", 4_374_000, "1280x720p50", 'resolution: "1280x720"'),
    ("v1080", "video", 6_493_000, "1920x1080p50", 'resolution: "1920x1080"'),
    ("a-swe", "audio", 135_000, "aac-sv-2ch", "channels: 2"),
    ("a-tal", "audio", 135_000, "aac-sv-tts-2ch", "channels: 2"),
]
# On a laptop, two of its five video renditions and Swedish audio.
SVT1_TRACKS = [t for t in SVT1_ALL_TRACKS if t[0] in ("v360", "v720", "a-swe")]


def probe_addresses(platform=sys.platform):
    """The addresses a port is tried on. macOS lets the wildcard bind beside a loopback listener and
    the loopback beside a wildcard one, so both are tried there (hack/fieldtrial/rig.py's held()).
    Linux refuses the loopback bind beside a wildcard listener, so loopback alone finds both, and a
    listener on another address is no conflict for a rig that binds loopback: tailscale serve
    fronting these ports on the tailnet held the wildcard probe (the trial box, 2026-11-04)."""
    return ("127.0.0.1", "0.0.0.0") if platform == "darwin" else ("127.0.0.1",)


def refuse_held_ports(ports=PORTS):
    """Raise SystemExit naming every port something else holds, TCP or (for the feed legs) UDP."""
    held = []
    for name, port in ports.items():
        kind = socket.SOCK_DGRAM if name in UDP else socket.SOCK_STREAM
        for addr in probe_addresses():
            with socket.socket(socket.AF_INET, kind) as s:
                if kind == socket.SOCK_STREAM:  # as the servers bind: TIME_WAIT holds nothing
                    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    s.bind((addr, port))
                except OSError:
                    held.append(f"{name} {port}")
                    break
    if held:
        raise SystemExit("ports held, nothing started: " + ", ".join(held))


def serving_pid(api):
    """node.pid from /api/streams (#2397): the pid of the process serving now, or None when none answers."""
    try:
        with urllib.request.urlopen(api, timeout=1) as r:
            return json.load(r)["node"]["pid"] or None
    except (OSError, ValueError, KeyError, TypeError):
        return None


class Successor:
    """A node a press on the console's Restart started (#2399): serve --takeover, the old node's child
    and not the rig's, so known by the pid /api/streams names. Popen's poll, terminate, wait and kill,
    for the rig's checks and its teardown; a signal goes only to the pid /api/streams names."""

    def __init__(self, pid, api):
        self.pid, self.api, self.returncode, self.stopping, self.left = pid, api, None, False, False

    def poll(self):
        if self.returncode is None:
            try:
                os.kill(self.pid, 0)
            except (ProcessLookupError, PermissionError):  # gone, or the pid is another user's now
                self.returncode = "not the rig's child, status unknown"
        return self.returncode

    def terminate(self):
        named = serving_pid(self.api)
        if named is None:
            print(f"node pid {self.pid}: /api/streams does not answer, so it is not stopped", flush=True)
            self.left = True
            return
        self.pid, self.stopping = named, True
        with contextlib.suppress(ProcessLookupError, PermissionError):  # gone already: Popen's terminate, too
            os.kill(named, signal.SIGTERM)

    def wait(self, timeout):
        deadline = time.time() + timeout
        while self.stopping and self.poll() is None:
            if time.time() > deadline:
                raise subprocess.TimeoutExpired(f"pid {self.pid}", timeout)
            time.sleep(0.1)

    def kill(self):
        with contextlib.suppress(ProcessLookupError, PermissionError):
            os.kill(self.pid, signal.SIGKILL)


def follow(procs, api, out, wait=5.0):
    """Raise SystemExit naming the first of the rig's processes that exited, but for svt-eit.py, which
    exits when its first fetch fails (offline; SVT1 then has no guide, and the test channel runs on).
    A node that exited while /api/streams names another pid was taken over by a press (#2397): that
    successor takes its place in procs, and the rig runs on beside it."""
    for i, (name, p) in enumerate(procs):
        if p.poll() is None or name == "svt-eit":
            continue
        pid, deadline = None, time.time() + wait  # read again for `wait` s, should the successor be slow to answer
        while name == "node" and pid in (None, p.pid) and time.time() < deadline:
            pid = serving_pid(api)
            time.sleep(0.2)
        if pid in (None, p.pid):
            raise SystemExit(f"{name} exited ({p.returncode}); see {out}/{name}.log")
        procs[i] = ("node", Successor(pid, api))
        print(f"node taken over by a press on the console: pid {p.pid} to pid {pid}, beside the same feed, "
              "page and Prometheus", flush=True)


def schedule(now, hours=26, length=PROGRAMME_SECONDS):
    """Programmes of `length` seconds on the wall clock's grid, from the one airing at `now`."""
    first = int(now) // length * length
    return [{"title": TITLES[(first // length + i) % len(TITLES)],
             "start": first + i * length, "end": first + (i + 1) * length}
            for i in range(hours * 3600 // length)]


def airing(progs, now):
    return next((p["title"] for p in progs if p["start"] <= now < p["end"]), "")


def xmltv(progs, channel):
    def t(epoch):
        return dt.datetime.fromtimestamp(epoch, dt.timezone.utc).strftime("%Y%m%d%H%M%S +0000")
    rows = [f'  <programme channel="{channel}" start="{t(p["start"])}" stop="{t(p["end"])}">'
            f'<title>{p["title"]}</title><desc lang="en">{ABOUT[p["title"]][1]}</desc>'
            f'<category lang="en">{ABOUT[p["title"]][0]}</category></programme>' for p in progs]
    return '<?xml version="1.0" encoding="UTF-8"?>\n<tv>\n' + "\n".join(rows) + "\n</tv>\n"


def quota_mib(bandwidths, hours=WINDOW_HOURS):
    """svt1-pull.cue's rule: the declared sum times the window, rounded up to MiB."""
    return -(-sum(bandwidths) * hours * 3600 // (8 * 1024 * 1024))


def cue(out, ports=PORTS, prometheus=False, svt1=True, svt1_all=False, hours=WINDOW_HOURS):
    def tracks(ts):
        return ", ".join(f'{{name: "{n}", kind: "{k}", bandwidth: {b}'
                         + (', language: "en"' if k == "audio" else "") + "}" for n, k, b in ts)
    legs = "\n".join(f'\t\t\t{leg}: {{address: {{transport: "udp", host: "127.0.0.1", port: {ports[leg]}}}, '
                     f'tracks: [{tracks(ts)}]}}' for leg, ts in TEST_TRACKS.items())
    bandwidths = [b for ts in TEST_TRACKS.values() for _, _, b in ts]
    channels = f"""	test: {{
		inputs: {{
{legs}
		}}
		segmentDuration: "2s"
		chunkDuration:   "500ms"
		window:          "{hours}h"
		startPolicy:     "strict"
		thumbnails:      true
		schedule: xmltv: {{file: "{out}/test.xml", channel: "test.open-origin.test", refresh: "1h"}}
	}}
"""
    if svt1:
        svt1_tracks = SVT1_ALL_TRACKS if svt1_all else SVT1_TRACKS
        bandwidths += [t[2] for t in svt1_tracks]
        svt = ", ".join(f'{{name: "{n}", kind: "{k}", bandwidth: {b}, {fmt}, rendition: "{r}"}}'
                        for n, k, b, r, fmt in svt1_tracks)
        # As svt1-pull.cue: the source's own segment duration, and an 800 ms chunk that divides it.
        channels += f"""	svt1: {{
		anchorSource: "hls-program-date-time"
		frameRate:    "50"
		inputs: main: {{address: {{transport: "hls-pull", url: "{SVT1_MASTER}"}}, tracks: [{svt}]}}
		chunkDuration: "800ms"
		window:        "{hours}h"
		thumbnails:    true
		schedule: xmltv: {{file: "{out}/svt1.xml", channel: "ch-svt1", refresh: "900s"}}
	}}
"""
    prom = f'prometheus: url: "http://127.0.0.1:{ports["prometheus"]}"\n' if prometheus else ""
    return f"""// Written by hack/viewer/rig.py.
listeners: {{
	control: {{host: "127.0.0.1", port: {ports["control"]}}}
	public: {{host: "127.0.0.1", port: {ports["public"]}}}
}}
logging: {{handler: "text", level: "info", utc: true}}
node: {{role: "all-in-one", segdir: "{out}/segdir", segdirQuota: "{quota_mib(bandwidths, hours)}MiB"}}
{prom}channels: {{
{channels}}}
"""


def feed(title_path, ports=PORTS, legs=UDP):
    """ffmpeg drawing the wall clock and the title file, then one UDP leg per rendition in `legs`:
    all three here, `hi` alone for hack/fieldtrial/rig.py's `local` start (#2562).

    The clock is the wall clock when the frame is drawn: settb to microseconds and setpts=RTCTIME
    before drawtext, then the frame's number at 1/25 for the encoders. RTCSTART plus the pts ran
    about 0.5 s ahead of the wall clock at the draw, measured against drawtext's own %{gmtime}.
    """
    text = "font=monospace:fontsize=h/12:fontcolor=white:box=1:boxcolor=black@0.6:boxborderw=16:x=(w-tw)/2"
    clock = r"%{pts\:gmtime\:0\:%Y-%m-%d %H\\\:%M\\\:%S}.%{eif\:mod(floor(t*1000)\,1000)\:d\:3} UTC"
    graph = (f"[0:v]settb=AVTB,setpts=RTCTIME,"
             f"drawtext={text}:y=h/2-th-12:text='{clock}',"
             f"drawtext={text}:y=h/2+12:textfile='{title_path}':reload=1,"
             f"settb=1/25,setpts=N,split={len(legs)}" + "".join(f"[{SPLIT[leg][0]}]" for leg in legs)
             + "".join(f";[{SPLIT[leg][0]}]scale={SPLIT[leg][1]}[{leg}]" for leg in legs if SPLIT[leg][1]))
    # No initial burst (-re's default reads 0.5 s ahead), so the first frames are drawn when they show.
    paced = ["-re", "-readrate_initial_burst", "0"]
    argv = ["ffmpeg", "-hide_banner", "-loglevel", "error",
            *paced, "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25",
            *paced, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-filter_complex", graph]
    video = ["-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency",
             "-g", "50", "-keyint_min", "50", "-sc_threshold", "0"]
    # Audio on every leg, though only hi declares it: ffmpeg shifts each output by its earliest
    # packet, AAC's priming among them, so a leg without audio puts its IDRs 21 ms off hi's grid.
    for leg in legs:
        # Each leg's video held to its declared bandwidth, which segdirQuota is sized from.
        rate = TEST_TRACKS[leg][0][2]
        argv += ["-map", f"[{leg}]", "-map", "1:a", "-c:a", "aac", "-b:a", "96k", "-af", "volume=-20dB", *video,
                 "-b:v", str(rate), "-maxrate", str(rate), "-bufsize", str(rate),
                 "-f", "mpegts", f"udp://127.0.0.1:{ports[leg]}?pkt_size=1316"]
    return argv


def viewer(ports=PORTS):
    """hack/viewer/serve.py on the node's public listener alone: the page reads no control route (#2394)."""
    return [sys.executable, os.path.join(HERE, "serve.py"), "--port", str(ports["viewer"]),
            "--delivery", f"http://127.0.0.1:{ports['public']}"]


def write(path, text):
    """By rename, so the node and drawtext never read half a file; 0644, as mkstemp's 0600 travels
    with `docker cp` and Prometheus, another user in its container, could not read its config."""
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path))
    with os.fdopen(fd, "w") as f:
        f.write(text)
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)


def docker_ok():
    try:
        return subprocess.run(["docker", "image", "inspect", PROMETHEUS_IMAGE],
                              capture_output=True).returncode == 0
    except FileNotFoundError:
        return False


def start_prometheus(out, ports=PORTS):
    """As the console lane starts it: Docker Desktop reaches the host's loopback by name."""
    info = subprocess.run(["docker", "info", "--format", "{{.OperatingSystem}}"],
                          capture_output=True, text=True).stdout
    if "Docker Desktop" in info:
        target = f"host.docker.internal:{ports['control']}"
        net = ["-p", f"127.0.0.1:{ports['prometheus']}:9090", PROMETHEUS_IMAGE]
        listen = []
    else:
        target = f"127.0.0.1:{ports['control']}"
        net = ["--network", "host", PROMETHEUS_IMAGE]
        listen = [f"--web.listen-address=127.0.0.1:{ports['prometheus']}"]
    yml = os.path.join(out, "prometheus.yml")
    write(yml, "global:\n  scrape_interval: 5s\nscrape_configs:\n  - job_name: open-origin\n"
               f"    static_configs:\n      - targets: [\"{target}\"]\n")
    subprocess.run(["docker", "create", "--name", PROMETHEUS_NAME, *net,
                    "--config.file=/etc/prometheus/prometheus.yml", *listen], check=True, capture_output=True)
    subprocess.run(["docker", "cp", yml, f"{PROMETHEUS_NAME}:/etc/prometheus/prometheus.yml"], check=True)
    subprocess.run(["docker", "start", PROMETHEUS_NAME], check=True, capture_output=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--out", default=os.path.join(tempfile.gettempdir(), "open-origin-laptop-rig"),
                    help="run directory: the cue, the logs and the segdir (default under $TMPDIR)")
    ap.add_argument("--no-svt1", action="store_true", help="the test channel alone")
    ap.add_argument("--svt1-all", action="store_true", help="all of svt1-pull.cue's renditions for svt1")
    ap.add_argument("--window", type=int, default=WINDOW_HOURS,
                    help=f"hours each channel keeps, and the quota is sized for (default {WINDOW_HOURS})")
    args = ap.parse_args()
    out = os.path.abspath(args.out)
    if "'" in out:
        raise SystemExit("--out: a quote would end the feed's filter graph; pick another directory")
    node = os.path.join(TREE, "open-origin")
    if not os.access(node, os.X_OK):
        raise SystemExit(f"no {node}: run make build first")
    refuse_held_ports()
    os.makedirs(os.path.join(out, "segdir"), exist_ok=True)

    progs = schedule(time.time())
    write(os.path.join(out, "test.xml"), xmltv(progs, "test.open-origin.test"))
    title = os.path.join(out, "title.txt")
    write(title, airing(progs, time.time()))
    prometheus = docker_ok()
    write(os.path.join(out, "rig.cue"), cue(out, prometheus=prometheus, svt1=not args.no_svt1,
                                            svt1_all=args.svt1_all, hours=args.window))

    procs = []

    def spawn(name, argv, mode="w"):
        with open(os.path.join(out, f"{name}.log"), mode) as log:
            # Its own session, so Ctrl-C reaches the rig alone and the teardown below sets the order.
            procs.append((name, subprocess.Popen(argv, stdout=log, stderr=subprocess.STDOUT, cwd=out,
                                                 start_new_session=True)))

    for sig in (signal.SIGTERM, signal.SIGHUP):  # a closed terminal stops the rig as Ctrl-C does
        signal.signal(sig, lambda *_: sys.exit(0))
    pidfile = os.path.join(out, "rig.pid")  # so a rig under setsid can be stopped (#1599)
    write(pidfile, f"{os.getpid()}\n")
    api = f"http://127.0.0.1:{PORTS['control']}/api/streams"
    try:
        if prometheus:
            subprocess.run(["docker", "rm", "-f", PROMETHEUS_NAME], capture_output=True)
            start_prometheus(out)
        else:
            print(f"no Prometheus, so the console shows no trends: docker pull {PROMETHEUS_IMAGE}")
        if not args.no_svt1:
            xml = os.path.join(out, "svt1.xml")
            spawn("svt-eit", [sys.executable, os.path.join(TREE, "hack/fieldtrial/svt-eit.py"),
                              "--channel", "ch-svt1", "--json", os.path.join(out, "svt1.json"),
                              "--xmltv", xml, "--refresh", "900"])
            # The node reads a schedule file again only at its refresh, 15 min on.
            for _ in range(60):
                if os.path.exists(xml):
                    break
                time.sleep(0.5)
            else:
                print(f"no SVT1 schedule yet; see {out}/svt-eit.log")
        spawn("node", [node, "serve", "-config", os.path.join(out, "rig.cue")])
        for _ in range(60):
            try:
                urllib.request.urlopen(api, timeout=1).close()
                break
            except OSError:
                if procs[-1][1].poll() is not None:
                    raise SystemExit(f"the node exited; see {out}/node.log")
                time.sleep(0.5)
        else:
            raise SystemExit(f"the node did not answer {api} in 30 s; see {out}/node.log")
        spawn("feed", feed(title))
        spawn("viewer", viewer())
        print(f"viewer  http://127.0.0.1:{PORTS['viewer']}/\nconsole http://127.0.0.1:{PORTS['control']}/\n"
              f"logs    {out}\nCtrl-C stops it all, or kill $(cat {pidfile})", flush=True)
        while True:
            # Wake on the programme's end, so the picture's title turns on the guide's boundary.
            now = time.time()
            end = next((p["end"] for p in progs if p["start"] <= now < p["end"]), now + 1)
            time.sleep(max(0.0, min(1.0, end - now)))
            write(title, airing(progs, time.time()))
            follow(procs, api, out)
    except KeyboardInterrupt:
        pass
    finally:
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):  # a second Ctrl-C skips no step
            signal.signal(sig, signal.SIG_IGN)
        # A press since the last check: the node is the successor /api/streams names (Successor).
        named = serving_pid(api)
        procs[:] = [(n, Successor(named, api) if n == "node" and named not in (None, p.pid) else p) for n, p in procs]
        # The node first: it drains while its feed still runs, so no filler ends the window.
        for _, p in sorted(procs, key=lambda np: np[0] != "node"):
            p.terminate()
            try:
                p.wait(timeout=10)
            except subprocess.TimeoutExpired:
                p.kill()
        if prometheus:
            subprocess.run(["docker", "rm", "-f", PROMETHEUS_NAME], capture_output=True)
        os.remove(pidfile)
        left = [p.pid for _, p in procs if getattr(p, "left", False)]
        print("stopped: every process and container the rig started" + "".join(f", but for node pid {n}" for n in left))

if __name__ == "__main__":
    main()
