#!/usr/bin/env python3
"""Poll the control listener once a second and print one line per sample.

  ./sample.py --pid $(cat server.pid) --duration 95 --tracks v1080,v720,a-main
"""
import argparse, re, subprocess, time, urllib.request


def scrape(url):
    try:
        with urllib.request.urlopen(url, timeout=2) as r:
            return r.read().decode()
    except Exception as e:
        return f"#ERR {e}"


def rss_kb(pid):
    try:
        out = subprocess.run(["ps", "-o", "rss=", "-p", str(pid)],
                             capture_output=True, text=True).stdout.strip()
        return int(out) if out else -1
    except Exception:
        return -1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--control", default="http://127.0.0.1:8080")
    ap.add_argument("--pid", type=int, required=True)
    ap.add_argument("--duration", type=float, default=60)
    ap.add_argument("--channel", default="demo")
    ap.add_argument("--tracks", default="v720,a-main",
                    help="the tracks whose freshness is printed, in order")
    args = ap.parse_args()

    tracks = [t for t in args.tracks.split(",") if t]
    mine = re.compile(r'channel="%s"' % re.escape(args.channel))

    t0 = time.monotonic()
    header = "/".join(tracks)
    # "goroutines" reads the standard go_goroutines series -- no labels, so
    # it is not filtered by `mine` (channel="...") the way every other
    # series here is. internal/monitor/prometheus.go registers the Go
    # runtime collector specifically so a soak can watch this (OPS-3): a
    # released fixed sample interval that leaks a goroutine per iteration
    # shows up here as a slope, not just a single end-of-run number.
    print(f"{'t':>6} {'state':>9} {'restarts':>8} {'fresh(' + header + ')':>26} "
          f"{'dropped':>8} {'refused':>8} {'rssMB':>6} {'goroutines':>10}  streams", flush=True)
    while time.monotonic() - t0 < args.duration:
        t = time.monotonic() - t0
        body = scrape(args.control + "/metrics")
        state, restarts, fresh, dropped, refused, goroutines = "?", "?", {}, 0, 0, -1
        for line in body.splitlines():
            if line.startswith("go_goroutines"):
                value = line.rsplit(" ", 1)[1]
                try:
                    goroutines = int(float(value))
                except ValueError:
                    pass
                continue
            if line.startswith("#") or not mine.search(line):
                continue
            value = line.rsplit(" ", 1)[1]
            if line.startswith("fluxpackr_channel_state{") and value == "1":
                m = re.search(r'state="([^"]+)"', line)
                if m:
                    state = m.group(1)
            elif line.startswith("fluxpackr_channel_restarts_total{"):
                restarts = value
            elif line.startswith("fluxpackr_segment_freshness_seconds{"):
                m = re.search(r'track="([^"]+)"', line)
                if m:
                    fresh[m.group(1)] = float(value)
            elif line.startswith("fluxpackr_dropped_units_total{"):
                dropped += float(value)
            elif line.startswith("fluxpackr_segments_refused_total{"):
                refused += float(value)
        streams = scrape(args.control + "/api/streams")
        health = ",".join(sorted(set(re.findall(r'"health":\s*"([^"]+)"', streams)))) or "-"
        lifecycle = ",".join(sorted(set(re.findall(r'"lifecycle":\s*"([^"]+)"', streams)))) or "-"
        f = "/".join(f"{fresh.get(k, float('nan')):.1f}" for k in tracks)
        print(f"{t:6.1f} {state:>9} {restarts:>8} {f:>26} {dropped:8.0f} {refused:8.0f} "
              f"{rss_kb(args.pid)/1024:6.1f} {goroutines:10d}  {lifecycle}/{health}", flush=True)
        time.sleep(1)


if __name__ == "__main__":
    main()
