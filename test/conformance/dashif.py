#!/usr/bin/env python3
"""Run the released DASH-IF CLI over committed MPDs without network access.

The validator image is built from ``dashif.Dockerfile``. Validation itself runs
with ``--network=none`` and a read-only mount containing exactly one manifest.
The CLI exits zero even when its JSON verdict is FAIL, so this wrapper treats
the process status as transport evidence and the complete verdict tree as the
conformance evidence. Missing, unknown, or malformed verdicts fail closed.
"""

import argparse
import json
import pathlib
import shutil
import subprocess
import sys


ROOT = pathlib.Path(__file__).resolve().parents[2]
DEFAULT_IMAGE = "fluxpackr-dashif:v2.4.1-4f818a06"
DEFAULT_EXPECTED = pathlib.Path(__file__).with_name("testdata") / "dashif-offline.json.golden"
DEFAULT_OUT_DIR = pathlib.Path("/tmp/fluxpackr-dashif")
MANIFEST_ROOT = ROOT / "internal" / "dash" / "testdata"
DASHIF_VERSION = "v2.4.1"
DASHIF_REVISION = "4f818a06ea10861e33e2f42ec24ce4026e4d938f"
BASE_IMAGE = "eclipse-temurin:8-jre-jammy@sha256:d53aa7811eba390450721b1037978605992f5d9467c4af629384f23a49f78436"
UBUNTU_SNAPSHOT = "20260829T000000Z"
RUN_TIMEOUT_SECONDS = 180
REQUIRED_OUTCOMES = {
    ("$", "verdict"),
    ("$.MPEG-DASH Common", "verdict"),
    ("$.MPEG-DASH Common.BeforeMPD", "verdict"),
    ("$.MPEG-DASH Common.LiveMPD", "verdict"),
    ("$.MPEG-DASH Common.MPD", "verdict"),
    ("$.Schematron", "verdict"),
    ("$.Schematron.MPD", "verdict"),
    ("$.Schematron.MPD.test[0]", "state"),
}


class ValidationError(RuntimeError):
    """The validator did not produce an explicit passing result."""


def manifests(root=MANIFEST_ROOT):
    found = sorted(path for path in pathlib.Path(root).rglob("*.mpd.golden") if path.is_file())
    if not found:
        raise ValidationError(f"no committed MPD goldens found under {root}")
    return found


def docker_command(manifest, image=DEFAULT_IMAGE):
    manifest = pathlib.Path(manifest).resolve()
    return [
        "docker", "run", "--rm", "--network=none",
        "--volume", f"{manifest.parent}:/work:ro",
        image, "-C", f"file:///work/{manifest.name}",
    ]


def require_docker(which=shutil.which, runner=subprocess.run):
    if which("docker") is None:
        raise ValidationError(
            "docker is not on PATH; the offline DASH-IF lane is deliberately outside `make check`"
        )
    probe = runner(["docker", "info"], capture_output=True, text=True, timeout=10)
    if probe.returncode != 0:
        detail = probe.stderr.strip() or probe.stdout.strip() or f"exit {probe.returncode}"
        raise ValidationError(f"docker is installed but its daemon is not reachable: {detail}")


def _outcomes(value, path="$", found=None):
    found = [] if found is None else found
    if isinstance(value, dict):
        for key, child in value.items():
            child_path = f"{path}.{key}"
            if key in ("verdict", "state"):
                if child not in ("PASS", "FAIL"):
                    raise ValidationError(f"unknown {key} {child!r} at {child_path}")
                found.append({"path": path, "kind": key, "result": child})
            else:
                _outcomes(child, child_path, found)
    elif isinstance(value, list):
        for index, child in enumerate(value):
            _outcomes(child, f"{path}[{index}]", found)
    return found


def evaluate_output(stdout):
    try:
        report = json.loads(stdout)
    except json.JSONDecodeError as exc:
        raise ValidationError(f"validator stdout is not one JSON document: {exc}") from exc
    if not isinstance(report, dict) or "verdict" not in report:
        raise ValidationError("validator JSON has no top-level verdict")
    outcomes = _outcomes(report)
    if not outcomes:
        raise ValidationError("validator JSON contains no verdicts")
    observed = {(item["path"], item["kind"]) for item in outcomes}
    missing = sorted(REQUIRED_OUTCOMES - observed)
    if missing:
        detail = ", ".join(f"{path} {kind}" for path, kind in missing)
        raise ValidationError(f"validator JSON omits required outcomes: {detail}")
    failures = [item for item in outcomes if item["result"] != "PASS"]
    if failures:
        detail = ", ".join(f"{item['path']} {item['kind']}={item['result']}" for item in failures)
        raise ValidationError(f"validator reported failure: {detail}")
    return sorted(outcomes, key=lambda item: (item["path"], item["kind"]))


def validate_manifest(manifest, image=DEFAULT_IMAGE, runner=subprocess.run):
    completed = runner(
        docker_command(manifest, image), capture_output=True, text=True, timeout=RUN_TIMEOUT_SECONDS
    )
    if completed.returncode != 0:
        detail = completed.stderr.strip() or completed.stdout.strip() or f"exit {completed.returncode}"
        raise ValidationError(f"validator process failed for {manifest}: {detail}")
    try:
        checks = evaluate_output(completed.stdout)
        report = json.loads(completed.stdout)
    except ValidationError as exc:
        stderr = completed.stderr.strip()
        suffix = f"; stderr: {stderr}" if stderr else ""
        raise ValidationError(f"{manifest}: {exc}{suffix}") from exc
    report.pop("Stats", None)
    result = {
        "document": pathlib.Path(manifest).resolve().relative_to(ROOT).as_posix(),
        "verdict": "PASS",
        "checks": checks,
    }
    return result, report


def build_summary(paths, image=DEFAULT_IMAGE, out_dir=DEFAULT_OUT_DIR, runner=subprocess.run):
    out = pathlib.Path(out_dir)
    out.mkdir(parents=True, exist_ok=True)
    results = []
    for path in paths:
        result, report = validate_manifest(path, image=image, runner=runner)
        evidence = out / (result["document"].replace("/", "-") + ".dashif.json")
        evidence.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"dashif-check: {result['document']}: PASS ({len(result['checks'])} explicit outcomes)")
        results.append(result)
    summary = {
        "schema": 1,
        "validator": {
            "name": "DASH-IF Conformance",
            "version": DASHIF_VERSION,
            "revision": DASHIF_REVISION,
            "base_image": BASE_IMAGE,
            "ubuntu_snapshot": UBUNTU_SNAPSHOT,
            "runtime_network": "none",
            "segments": False,
        },
        "results": results,
    }
    (out / "dashif-summary.json").write_text(encoded(summary), encoding="utf-8")
    return summary


def encoded(summary):
    return json.dumps(summary, indent=2, sort_keys=True, ensure_ascii=True) + "\n"


def check_or_write(summary, expected=DEFAULT_EXPECTED, write=False):
    expected = pathlib.Path(expected)
    produced = encoded(summary)
    if write:
        expected.parent.mkdir(parents=True, exist_ok=True)
        expected.write_text(produced, encoding="utf-8")
        print(f"dashif-check: wrote {expected}")
        return
    try:
        committed = expected.read_text(encoding="utf-8")
    except FileNotFoundError as exc:
        raise ValidationError(f"{expected} is missing; run `make dashif`") from exc
    if committed != produced:
        raise ValidationError(f"{expected} has drifted; run `make dashif` and review the diff")
    print(f"dashif-check: {len(summary['results'])} manifests pass and the committed evidence is current")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default=DEFAULT_IMAGE)
    parser.add_argument("--out-dir", default=str(DEFAULT_OUT_DIR))
    parser.add_argument("--write", action="store_true")
    args = parser.parse_args(argv)

    try:
        require_docker()
        summary = build_summary(manifests(), image=args.image, out_dir=args.out_dir)
        check_or_write(summary, DEFAULT_EXPECTED, args.write)
    except (ValidationError, subprocess.TimeoutExpired) as exc:
        print(f"dashif-check: FAIL: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
