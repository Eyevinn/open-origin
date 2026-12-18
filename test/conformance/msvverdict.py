#!/usr/bin/env python3
"""Turn a mediastreamvalidator report into an exit status.

`make conformance` calls this on the JSON the validator writes:

    ./hack/conformance/msvverdict.py /tmp/open-origin-conformance/ladder.json

It exists because **mediastreamvalidator exits 0 while printing "MUST fix
issues"** — observed on 1.24.5 (686.23b-241115) both against a deliberately
broken playlist and against a real three-rendition ladder from this origin. A
recipe that trusted the exit status would report a passing gate over a failing
stream, which is the one thing a conformance gate must not do.

Every message counts as a failure. Each carries an ``errorRequirementLevel`` and
the scale is not documented anywhere the tool ships; the two values seen so far
are ``4`` under the heading "CRITICAL MUST fix issues" and ``1`` under "MUST fix
issues", and both of those are must-fix. Passing an unseen level would be a guess
in the direction that lets a broken stream through, so the rule is: a conformant
run has no messages at all.

Messages are not in one place, which is the other reason this is a script rather
than one jq expression. The multivariant's own findings sit at ``.messages``, and
a per-segment finding sits at
``.variants[].discontinuities[].segments[].messages[]``. On the first live run a
top-level scan saw 4 of 36: it missed every "Framerate change without
discontinuity tag detected" the console had reported. So the walk is recursive
over the whole document, and identical findings are folded by their comment with
one detail line each, because 32 copies of one sentence is not a report.

**A clean report is not the same as a report.** Found on 2026-09-02: a run in
which the validator started the root playlist download and then stopped wrote a
report with no variants, no segments and no messages — and this script called it
clean, so `make conformance` printed "validated clean" over a validator that had
downloaded nothing. That is the exact failure mode this file exists to prevent,
one level up: the tool's own no-op looked like a pass. So a report must now also
*contain a measurement* — at least one variant carrying at least one segment —
and a report that does not is refused by name rather than passed.

Python 3 only — no packages, no virtualenv, like the rest of hack/.
"""
import collections
import json
import sys


def messages(node):
    """Yield every message object anywhere in the report."""
    if isinstance(node, dict):
        if "errorComment" in node:
            yield node
            return
        for value in node.values():
            yield from messages(value)
    elif isinstance(node, list):
        for value in node:
            yield from messages(value)


def segments_measured(document):
    """Count the segments the validator actually downloaded and parsed.

    Segments live at ``.variants[].discontinuities[].segments[]``. Counting them
    rather than trusting ``.variants`` alone matters because a validator that
    reached the multivariant playlist and no further still writes the variant
    list it parsed out of it.
    """
    total = 0
    for variant in document.get("variants") or []:
        for discontinuity in variant.get("discontinuities") or []:
            total += len(discontinuity.get("segments") or [])
    return total


def verdict(document):
    """Return every finding and a stable grouping for report rendering."""
    found = list(messages(document))
    grouped = collections.OrderedDict()
    for message in found:
        key = (message.get("errorRequirementLevel"), message.get("errorComment"))
        grouped.setdefault(key, []).append(message.get("errorDetail"))
    return found, grouped


def main(path):
    with open(path, encoding="utf-8") as report:
        document = json.load(report)
    found, grouped = verdict(document)

    measured = segments_measured(document)
    if measured == 0:
        print(f"{path} records no segments at all: mediastreamvalidator wrote a report "
              f"without downloading anything, so this run measured nothing. That is not a "
              f"clean stream, it is an absent one — check the origin was serving and that "
              f"the multivariant playlist had advertised positions before the validator started.")
        return 2

    if not found:
        return 0

    print(f"{len(found)} validator messages in {path}:")
    for (level, comment), details in grouped.items():
        print(f"  level {level} x{len(details)}: {comment}")
        for detail in collections.OrderedDict.fromkeys(d for d in details if d):
            print(f"      {detail}")
    return 1


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: msvverdict.py <validation-data.json>")
    sys.exit(main(sys.argv[1]))
