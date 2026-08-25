# The only build path (NFR-7). CI runs `make check` and holds no build knowledge
# a developer does not have, so a release build is reproducible locally by
# definition and the ldflags stamping recipe exists in exactly one place.
#
# A clean clone needs the Go toolchain and Python 3 stdlib: golangci-lint and cue
# are pinned as tool dependencies in go.mod and run through `go tool`, while the
# conformance verdict unit tests deliberately have no Python package dependencies.

VERSION ?= $(shell git describe --tags --always --dirty)
COMMIT  ?= $(shell git rev-parse HEAD)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  = -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

# The nightly fuzzing lane's enumeration and its one knob. The list is a file
# rather than a variable here because a Go test has to read it too —
# internal/fuzztargets_test.go fails `make check` when it and the source
# disagree, which is what stops the lane from silently covering one target fewer
# than the tree has.
FUZZ_TARGETS := internal/fuzz-targets.txt
FUZZTIME    ?= 1m

# Where `make conformance` points Apple's validator. The origin is a running
# one — this target never starts a channel (see its comment) — so both are
# variables with the defaults examples/single-track.cue produces.
ORIGIN  ?= http://127.0.0.1:8081
CHANNEL ?= demo
# mediastreamvalidator's own --timeout, in seconds: how long it follows a live
# playlist before reporting. The default is its own; a soak sets it to the soak.
MSV_TIMEOUT ?= 300
MSV_OUT     ?= /tmp/fluxpackr-conformance

LIVE_REPEAT ?= 12
LIVE_REPORT_DIR ?= /tmp/fluxpackr-live
LIVE_DIAG_DURATION ?= 5m

PKG ?= ./...
RUN ?=
GO_TEST_RUN = $(if $(RUN),-run '$(RUN)',)

.PHONY: check build test golden race cover conformance-verdict-check handover-facts lint api-deps api-freeze generate oracle oracle-check fixtures fixtures-check fuzz-targets fuzz conformance live live-diagnose clean

## check: build, test, lint, and the two pkg/api gates — the one command CI runs
check: build test lint api-deps api-freeze conformance-verdict-check

## build: the single static pure-Go binary, version-stamped
build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' ./cmd/fluxpackr

## test: the whole test suite
test:
	go test ./...

## golden: rewrite every golden fixture from the current output.
## This target always fails: -update rewrites expectations, so the run that
## rewrote them proves nothing. Review the diff, then run `make test`.
golden:
	@git diff --quiet -- ':(glob)**/testdata/**' || { \
		echo "golden fixtures are already dirty; review them before updating again"; exit 2; }
	@if go test $(PKG) $(GO_TEST_RUN) -update; then \
		echo "-update unexpectedly passed; the golden guard is not active"; exit 1; fi
	@git diff --stat -- ':(glob)**/testdata/**'
	@go test $(PKG) $(GO_TEST_RUN)
	@git diff --quiet -- ':(glob)**/testdata/**' || { \
		echo "goldens updated and verified; review the diff, then run make test"; exit 1; }

## race: repeat the whole suite under the race detector.
race:
	go test -race -count=2 ./...

## cover: write whole-tree coverage and print the per-function report.
cover:
	go test -coverpkg=./... -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

## conformance-verdict-check: the fail-closed Apple report parser's stdlib tests.
conformance-verdict-check:
	python3 -m unittest discover -s hack/conformance -p 'test_*.py'

## handover-facts: print the reproducible state after both verification gates.
handover-facts: check oracle-check
	@printf 'sha: '; git rev-parse HEAD
	@printf 'tree: '; test -z "$$(git status --short)" && echo clean || git status --short
	@printf 'freeze: '; grep -m1 -E '[0-9]+ frozen.*[0-9]+ provisional' docs/interface-freeze.md
	@echo 'check: green'
	@echo 'oracle-check: green and current'

## live: run the evidence-driven live scenarios with repository-built code.
## NEEDS FFMPEG. It is intentionally outside check.
live: build
	@command -v ffmpeg >/dev/null || { echo "make live needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live needs python3"; exit 1; }
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr LIVE_REPEAT=$(LIVE_REPEAT) \
		LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		go test -tags live -count=1 -v ./internal/live $(GO_TEST_RUN)

## live-diagnose: reproduce and retain evidence for the known gap finding.
live-diagnose: build
	@command -v ffmpeg >/dev/null || { echo "make live-diagnose needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-diagnose needs python3"; exit 1; }
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_DIAGNOSE=1 \
		LIVE_DIAG_DURATION=$(LIVE_DIAG_DURATION) \
		go test -tags live -count=1 -v ./internal/live \
		-run '^TestReproducesOpenEveryPositionMarkedFinding$$'

## lint: vet plus the pinned golangci-lint
lint:
	go vet ./...
	go tool golangci-lint run

## api-deps: pkg/api compiles against the standard library and nothing else.
## This is the whole of NFR-10's boundary discipline as one command: the adapter
## boundary is the package boundary, so `go get .../pkg/api` pulls no transitive
## dependency and an upstream release cannot break our public surface. A unit
## test asserts the same rule over the package's own imports; this one asserts
## it over the transitive graph, which is the property that actually matters.
api-deps:
	@offenders=$$(go list -deps ./pkg/api \
		| grep -v '^github.com/Eyevinn/fluxpackr' \
		| grep '^[^/]*\.' || true); \
	if [ -n "$$offenders" ]; then \
		echo "pkg/api must import the standard library only (NFR-10, NFR-11)."; \
		echo "These are not stdlib:"; \
		echo "$$offenders" | sed 's/^/  /'; \
		exit 1; \
	fi

## api-freeze: docs/interface-freeze.md still says what pkg/api's doc comments say.
## The freeze table is generated so it cannot become a second source of truth, and
## generated files rot unless something fails when they are stale (NFR-11). This
## is that something, and it lives here rather than in the workflow so a developer
## finds out before the push. Regenerate with `make generate`.
api-freeze:
	cd pkg/api && go run gen.go -check

## generate: rewrite the committed generated files.
generate:
	go generate ./pkg/api

## oracle: regenerate PKG-15's conformance oracles by reading this package's
## committed boxes with an independent tool (GPAC's MP4Box today; see oracle.go for
## why Shaka is not in the list yet).
##
## NEEDS DOCKER, and that is the whole reason it is not in `check`. A test that
## silently skipped when docker was absent would silently stop covering, and
## running containers per pull request would put knowledge in CI that a developer
## on a laptop does not have. So the fixtures are committed, ordinary `go test`
## diffs them, and this target is the cadence that keeps them honest.
oracle:
	cd internal/packager && go run oracle.go

## oracle-check: the committed oracles still match what this packager produces.
## NEEDS DOCKER. Drift fails the job; regenerate with `make oracle`.
oracle-check:
	cd internal/packager && go run oracle.go -check

## fixtures: rederive the golden unit streams from the committed TS captures.
##
## NEEDS FFMPEG. The captures are committed and the commands that produced them are
## in docs/ffmpeg-references.md, so this is reproducible — but it is not hermetic,
## which is why it is a target rather than a test.
##
## Three captures. capture.ts is `-bf 0` because the fixture every trunk test runs
## first should test one thing at a time; capture-bframes.ts is the same six seconds
## with `-bf 3 -b_strategy 1`, because for four phases the first one being the only
## one meant nothing in this tree carried a composition offset. capture-mono.ts
## changes only `-ac 2` to `-ac 1`, guarding channel-count propagation through
## demux and packaging. See docs/ffmpeg-references.md.
fixtures:
	cd internal/channel && go run gen.go

## fixtures-check: the committed unit streams are still what the captures derive.
## NEEDS FFMPEG.
fixtures-check:
	cd internal/channel && go run gen.go -check

## fuzz-targets: print every native Go fuzz target as "<directory> <name>".
##
## The nightly job builds its matrix from this and knows nothing else about
## fuzzing, which is the same rule `check` follows: if CI needs a step, this file
## is missing a target. The enumeration cannot go stale — internal/fuzz-targets.txt
## is compared against the source by an ordinary Go test in `make check`
## (internal/fuzztargets_test.go), so a ninth target fails a developer's `check`
## rather than being silently skipped by a nightly run that still reports green.
fuzz-targets:
	@sed -e 's/#.*//' -e '/^[[:space:]]*$$/d' $(FUZZ_TARGETS)

## fuzz: run one native Go fuzz target for FUZZTIME (ING-12's continuous lane).
##
##	make fuzz FUZZ=FuzzParsePAT FUZZTIME=10m
##
## One target, not one package: `go test -fuzz` fuzzes a single target at a time,
## and three of the eight live in internal/demux/psi, so a package-at-a-time
## recipe would cover one of them and skip two. The package is looked up in the
## enumeration rather than passed, so a caller cannot pair a name with the wrong
## directory, and `-run='^$$'` keeps the run to the target and its committed seeds
## — the unit tests beside it already ran in `make check`.
##
## Not in `check`: seconds of fuzzing prove nothing and minutes are not a
## pre-commit gate. The committed corpus under testdata/fuzz/ is what `make check`
## runs, and it grows one crasher at a time — the toolchain writes a failing input
## to the package's own testdata/fuzz/<name>/, which is what the nightly job
## uploads. It uploads rather than commits because a committed seed is a `make
## check` case: landing one on its own turns every developer's `check` red before
## the fix that answers it exists, so the seed belongs in the commit that fixes
## the bug.
fuzz:
	@test -n "$(FUZZ)" || { \
		echo "usage: make fuzz FUZZ=<target> [FUZZTIME=$(FUZZTIME)]; names come from \`make fuzz-targets\`"; \
		exit 2; \
	}
	@pkg=$$($(MAKE) --no-print-directory fuzz-targets | awk '$$2 == "$(FUZZ)" { print $$1 }'); \
	if [ -z "$$pkg" ]; then \
		echo "$(FUZZ) is not in $(FUZZ_TARGETS); run \`make fuzz-targets\` for the eight that are"; \
		exit 2; \
	fi; \
	echo "go test -run='^$$' -fuzz='^$(FUZZ)$$' -fuzztime=$(FUZZTIME) ./$$pkg"; \
	go test -run='^$$' -fuzz='^$(FUZZ)$$' -fuzztime=$(FUZZTIME) "./$$pkg"

## conformance: Apple's mediastreamvalidator over a channel that is already
## serving. The HLS half of the milestone gate.
##
## IT IS NOW GREEN, and knowing what it cost beats rediscovering it. Its first
## live run (2026-08-24, examples/abr-ladder.cue over three legs) returned four
## distinct MUST-fix findings, all of them ours rather than the target's. All four
## are closed:
##
##   - A declared FRAME-RATE of 12.5 against 21.6-22.3 measured, observeRate's
##     PTS-step blind spot reaching a manifest. Fixed; the ladder now declares
##     25.000 and the validator agrees.
##   - A measured peak above the declared BANDWIDTH, which is exactly the gate
##     Decision 7 predicted for a bandwidth taken from configuration rather than
##     from bytes. The manifests now state max(declared, measured), and the
##     figures they state are the ones the validator independently measures --
##     3301580, 6257232, 1304596 and 137700 bit/s matched to the byte on a 180 s
##     run. Reproduced deliberately by declaring the ladder ~30 % under its feed:
##     three findings at 35.99 %, 40.18 % and 54.28 % before, none after, same
##     feed and same configuration.
##   - LANGUAGE="und" rejected as an unrecognized primary subtag. The attribute
##     is optional and is now omitted unless a track declares one.
##   - "Framerate change without discontinuity tag" (errorStatusCode -50041) on
##     most segments of every video rendition -- 131 of them on the 180 s
##     three-leg run, 49 of 89 segments on a single-track 150 s run, 44 on a
##     deterministic replay of one captured source. It needs B-frames: the
##     baseline feed in docs/ffmpeg-references.md carries -tune zerolatency, which
##     disables them, and validates completely clean. Re-run that feed with
##     `-bf 3 -b_strategy 1` and it fires.
##
##     The media looked flawless and was not. 28 consecutive segments pulled off
##     the live edge each held 50 samples of uniform 9600-tick duration, a tfdt
##     stepping by exactly 480000 and an earliest presentation time exactly on the
##     grid -- while the validator measured 21.552, 22.321, 23.148, 24.038 or
##     25.000 fps depending on the segment. What it measures is the sum of a
##     segment's *fragments'* presentation spans, and 89 of 89 collected segments
##     fit that account exactly. Chunks were cut on a frame count, which is a
##     decode-order quantity: with reordering a cut inside a reorder group leaves
##     two fragments of one segment overlapping in presentation, and the sum comes
##     out larger than the segment. Fixed in internal/packager/fragment.go's
##     cutsCleanlyBefore. Same feed, same configuration, after: 0 messages and
##     82 of 82 segments measured at exactly 25.000 -- and the baseline feed still
##     validates clean, which is the half that proves the cut did not move for a
##     stream that does not reorder.
##
## The lane that exists to catch that one did not, for the third time, and the
## reason is one sentence: every fixture in this tree carried PTS == DTS, so
## `make oracle-check` had never been shown a composition offset -- and `MP4Box
## -info`, its only reading, does not print one anyway. Both halves are fixed:
## internal/channel/testdata/capture-bframes.ts is a committed capture with
## adaptive B-frames, and oracle.go grew a `-diso` row that diffs the box tree
## attribute by attribute. See internal/packager/reorder_test.go.
##
##	make conformance ORIGIN=http://127.0.0.1:8091 CHANNEL=ladder MSV_TIMEOUT=7200
##
## MANUAL AND macOS-ONLY. mediastreamvalidator ships with Apple's HTTP Live
## Streaming Tools, which have no Linux build — so unlike `oracle`, this one is
## not merely absent from `check`, it is absent from the nightly job too. There is
## no runner that can hold it. A person runs it on a Mac.
##
## It needs a running origin and deliberately does not start one. The startup
## order is a live trap — ffmpeg first, then the origin, or the 10 s start
## deadline fails the channel by name — and a target that hid it would be the only
## place in this file that hides that kind of knowledge. docs/ffmpeg-references.md
## carries the feeds; hack/player/serve.py carries the browser half of the soak,
## which no target drives either. --timeout is how long the validator follows the
## live edge, so the multi-hour soak is this target with MSV_TIMEOUT set to the
## soak.
##
## Only the multivariant playlist is named: the validator follows every
## EXT-X-STREAM-INF and EXT-X-MEDIA URI itself, so "every media playlist" is one
## invocation and one report. The verdict is read out of that report rather than
## from the exit status, because **mediastreamvalidator exits 0 while printing
## "MUST fix issues"** — observed on 1.24.5 twice, against a deliberately broken
## playlist and against a real ladder from this origin. hack/conformance/msvverdict.py
## is the verdict, and its docstring carries the rest of the finding: the messages
## are not all in one place in the JSON, and the requirement level is not a scale
## anything documents, so every message fails.
##
## hlsreport, the HLS Authoring Specification pass over the same JSON, is a
## separate manual run and deliberately not conditional here: a step that ran only
## when a tool happened to be installed would report the same green whether it
## checked anything or not.
##
## DASH-IF conformance is the other half of the gate and is not wired here,
## because nothing runnable exists to wire (checked 2026-08-24, the same way the
## Shaka coordinates were in internal/packager/oracle.go). The conformance
## software is a PHP web application: the current 3.x line has no CLI at all
## (routes/web.php serves GET /mpd?url=…, and the one artisan command in
## routes/console.php is broken PHP), the image its own deploy workflow pushes to
## ghcr.io/dash-industry-forum/dash-if-conformance refuses an anonymous pull, and
## Docker Hub answers 404 for dashif/conformance, dashif/dash-if-conformance and
## dashif/dashifconformance. The last CLI is v2.4.1's Utils/Process_cli.php, which
## has no hosted version and would have to be built from source with composer. So
## the DASH-IF half is a manual submission to https://conformance.dashif.org/,
## which needs a publicly reachable MPD URL — a laptop origin is not one. Wiring
## it is one of those three becoming resolvable, and one row here.
conformance:
	@command -v mediastreamvalidator >/dev/null 2>&1 || { \
		echo "mediastreamvalidator is not on PATH; it ships with Apple's HTTP Live Streaming Tools, macOS only"; \
		exit 1; \
	}
	@curl -fsS -o /dev/null $(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8 || { \
		echo "no multivariant playlist at $(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8"; \
		echo "this target validates a channel that is already serving; start the feed, then the origin"; \
		exit 1; \
	}
	@mkdir -p $(MSV_OUT)
	mediastreamvalidator --timeout $(MSV_TIMEOUT) \
		--validation-data-path $(MSV_OUT)/$(CHANNEL).json \
		$(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8
	@python3 hack/conformance/msvverdict.py $(MSV_OUT)/$(CHANNEL).json
	@echo "conformance: $(CHANNEL) validated clean; the report is $(MSV_OUT)/$(CHANNEL).json"
	@echo "conformance: run hlsreport over it for the HLS Authoring Specification pass, and submit"
	@echo "conformance: $(ORIGIN)/channels/$(CHANNEL)/dash/{manifest,timeline}.mpd to conformance.dashif.org by hand"

clean:
	rm -f fluxpackr coverage.out
