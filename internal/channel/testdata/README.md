# internal/channel/testdata

This directory holds two layouts that look like one flat pile but are not, and
the split is intentional rather than accidental. Reading it as one convention —
"everything here is this package's fixtures" — leads to the wrong instinct the
first time either layout needs to change.

## Layout 1: generator-owned, cross-package captures

```
capture.ts            capture-bframes.ts            capture-mono.ts
units.fixture          units-bframes.fixture          units-mono.fixture
units.golden            units-bframes.golden            units-mono.golden
```

These nine files are `internal/channel/gen.go`'s output. `gen.go` enumerates
exactly these three captures (its `captures` slice) and derives each one's
`.fixture` (the binary replay input) and `.golden` (the reviewable per-unit
digest listing) from the committed `.ts`. There are three, not two: `capture.ts`
is `-bf 0`, decode order equals presentation order; `capture-bframes.ts` is the
same six seconds with adaptive B-frames so composition offsets vary within the
clip; `capture-mono.ts` changes only `-ac 2` to `-ac 1` so channel-count
propagation is exercised past the stereo value the packager once hardcoded. The
exact ffmpeg commands are in `docs/internal/ffmpeg-references.md`.

They are owned by the generator, not by any one test, because they are read by
name from outside this package:

- `internal/demux/capture_test.go:39-42` reads `capture.ts`, `units.golden`,
  `capture-mono.ts`, and `units-mono.golden` directly — this is the cross-phase
  check: `internal/channel`'s golden was derived offline by ffmpeg and mp4ff,
  and `internal/demux` has to reproduce the same units through the demuxer this
  phase adds, so the two are never judged by the same code.
- `internal/ingest/composite_test.go:30` reads `capture.ts` to prove the
  composite source is wired to a real transport.
- `internal/packager/reorder_test.go:42` reads `units-bframes.fixture` to prove
  a reordered fixture actually reorders.

None of these copy the file into their own `testdata`. As
`internal/demux/capture_test.go` puts it: "A second copy of a 1 MB fixture is a
second thing to keep in step, and the whole value of this test is that there is
exactly one expectation." That is why this layout is flat and lives here rather
than under the packages that read it — it is genuinely cross-package, not
mis-filed.

Two more references are worth naming so a `grep` does not overcount the
consumers above: `internal/packager/fragment.go:46` and the doc comment at
`internal/packager/reorder_test.go:31` both *mention* `capture-bframes.ts` in
prose, explaining why the fixture exists. Neither opens the file — production
code does not depend on this directory, and the only test-side dependency is
the one at `reorder_test.go:42` already listed above.

Generator-owned files change through the generator, not through hand edits:

```
make fixtures         # rederive units{,-bframes,-mono}.{fixture,golden} from the captures
make fixtures-check   # verify the committed files are still what the captures derive
```

Both need ffmpeg and are therefore Make targets rather than `go test` cases;
see `Makefile`'s `fixtures`/`fixtures-check` recipes and `internal/channel/gen.go`.

## Layout 2: test-owned `internal/testgolden` output

```
TestTheTrunkProducesPlayableBytes/
TestTheTrunkWritesSegmentsAndBoundaryEvents/
```

Each of these directories is one test's golden output, written and read by
`internal/testgolden` (`GoldenPath` joins `testdata`, `t.Name()`, and the
fixture's own name). Nothing outside the owning test in `internal/channel`
reads a file under either directory, and nothing outside `internal/testgolden`
decides where they live — the directory name is `t.Name()` by construction, so
a renamed test moves its own fixtures without anyone editing a path.

Test-owned goldens change through the owning test, scoped rather than
whole-tree:

```
make golden PKG=./internal/channel RUN=TestTheTrunkWritesSegmentsAndBoundaryEvents
```

This updates only that test's directory under `-update`, then reruns without
it and requires the diff to be reviewed — see `Makefile`'s `golden` target.

## The rule

If a fixture is read by package name from outside `internal/channel`, it
belongs in the flat generator-owned layout and changes through `make fixtures`.
If a fixture is read only by the test that produced it, it belongs in a
`<TestName>/` directory and changes through scoped `make golden`. Moving either
layout into the other would churn paths across `internal/demux`,
`internal/ingest`, `internal/packager`, and `internal/channel/gen.go` itself for
no behavioral gain, which is why the two layouts are documented here rather
than normalized into one.

## Outside both: `previousformat/`, a previous binary's volume

```
previousformat/segdir/         a segdir origin/main's binary wrote at 52995d73
previousformat/served.sha256   the digest of each v720 and a-main segment that binary served
```

Neither generator-owned nor a golden: `segdir/` is what a released binary left on
disk (FLXPACK2 packs and `.configuration`, no `.state/`), and `served.sha256` is
what that binary served from it on the v720 and a-main playlists (the
v720-iframe track is on the volume but has no digest), so nothing in this tree
can rederive either.
Only `previousformat_test.go` reads them; its header comment says how they were
written. They change only by re-capturing with a released binary.
