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

# dashif-check's own opt-in and coordinates -- see its own comment for why
# DASHIF_PUBLISH defaults empty rather than the target simply not existing:
# "no silent optional steps" (28-proposal-test-improvements.md) means an
# operator who runs the target unmodified gets an explicit
# blocked-not-failed line, never a false pass.
DASHIF_PUBLISH  ?=
DASHIF_ENDPOINT ?= https://conformance.dashif.org
DASHIF_OUT      ?= /tmp/fluxpackr-dashif

LIVE_REPEAT ?= 12
LIVE_REPORT_DIR ?= /tmp/fluxpackr-live
LIVE_DIAG_DURATION ?= 5m
# How many live harnesses may run at once: every live scenario calls
# t.Parallel(), and each harness owns three libx264 ultrafast encodes at
# <=360p. Eight-way was measured fine on a dev laptop; 4 is the default so a
# small CI box's encoder contention cannot push product facts past WaitFor
# deadlines. LIVE_PARALLEL=1 is the sequential lane.
LIVE_PARALLEL ?= 4

# The player lane gets its own width, and its default is 1. LIVE_PARALLEL's
# budget above counts encoders and nothing else, because until TestPlayers*
# existed a harness was only ffmpeg plus a node. Every player harness also
# owns a Chrome, and Chrome is not a rounding error beside three ultrafast
# encodes: measured on 2026-08-27, `-parallel 4` wedged serve.py hard enough
# that every route -- the static page included, not just the proxied ones --
# answered curl with an empty reply, drive.mjs never got a page to drive, and
# all three scenarios were SIGKILLed at runDriver's own 6-minute deadline
# (exitCode=-1, empty stderr, twice, at 377.04s and 378.56s). Nothing about
# that reads as a product defect from the log, which is what made it worth a
# default rather than a note: the same drive.mjs invocation, run alone against
# the same origin, passes in 12 seconds. Raise it on a machine with the cores
# to spare; the sequential lane is what the committed evidence was measured on.
LIVE_PLAYER_PARALLEL ?= 1

# `go test`'s own -timeout, for the player lane only. Its default is 10
# minutes, and that is *below* what this lane is allowed to spend: runDriver
# grants 6 minutes per scenario (8 for the two --control ones), and
# TestPlayers* is four tests carrying six scenarios between them, so a
# serial run's own budget is ~40 minutes of driver time before a single
# harness start is counted. Left at the default, Go panics the package
# mid-run and dumps every goroutine -- observed 2026-08-27 at 600.500s, on
# top of the contention above and indistinguishable from it in the log until
# both were separated. macos-check already carries an explicit -timeout 30m
# for the same reason; this is that decision, made once more, where the
# deadlines are longer.
LIVE_PLAYER_TIMEOUT ?= 45m

# macos-check/macos-soak's one report root and one soak-window knob (see
# hack/macos/README.md). MACOS_SOAK_SECONDS maps onto MSV_TIMEOUT --
# mediastreamvalidator's own --timeout IS the soak duration, how long it
# follows the live edge -- so the Go test's own internal deadlines (the
# RSS/goroutine sampler's generous upper bound, the make-conformance child
# process timeout) derive from that one number rather than a second
# hardcoded one. 7200 is the plan's own soak criterion.
MACOS_REPORT_DIR   ?= $(HOME)/Library/Logs/fluxpackr-verification
MACOS_SOAK_SECONDS ?= 7200

# hack/player's standalone driver targets (player-check, player-diagnose,
# safari-check) run drive.mjs/drive-safari.py against an origin the operator
# already started by hand -- see hack/player/README.md's "Running it". They
# never start a channel themselves, the same posture `conformance` takes
# toward mediastreamvalidator, so PLAYER_ORIGIN/PLAYER_PROXY default to the
# same loopback addresses examples/abr-ladder.cue and serve.py's own
# --origin/--port defaults produce. PLAYER_CONTROL is empty by default: it is
# not part of the plan's own sketch, added here because kill-rendition,
# encoder-restart and reconfiguration need a --control endpoint to measure
# anything beyond blocked-not-failed, and the only committed implementation
# of that endpoint lives inside internal/live/player_live_test.go's composed
# harness (test-only, unexported) -- so a standalone run without one is safe
# by construction (README.md: absent --control can only ever report
# blocked-not-failed, never a false pass) rather than silently skipped.
PLAYER_ORIGIN   ?= http://127.0.0.1:8081
PLAYER_PROXY    ?= http://127.0.0.1:8000
PLAYER_CONTROL  ?=
PLAYER_SCENARIO ?= abr-settle
PLAYER_REPEAT   ?= 3

PKG ?= ./...
RUN ?=
GO_TEST_RUN = $(if $(RUN),-run '$(RUN)',)

.PHONY: check build test golden race cover conformance-verdict-check handover-facts lint api-deps api-freeze test-inventory test-inventory-check generate oracle oracle-check fixtures fixtures-check fuzz-targets fuzz conformance dashif-check live live-diagnose player-driver-check player-check player-diagnose safari-check live-player live-player-diagnose macos-check macos-soak clean

## check: build, test, lint, the two pkg/api gates, the test-inventory
## staleness gate, and the conformance-verdict tests — the one command CI runs
check: build test lint api-deps api-freeze test-inventory-check conformance-verdict-check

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
		go test -tags live -count=1 -v -parallel $(LIVE_PARALLEL) ./internal/live $(GO_TEST_RUN)

## live-diagnose: interrupt the leg that carries the audio track and check
## that every position the channel could not fill was advertised EXT-X-GAP,
## and that none it could not fill was advertised without one. NEEDS FFMPEG.
##
## This was a characterization target while its expected signature was
## "120-of-120 audio positions marked EXT-X-GAP" on a feed it never
## interrupted — an expectation no correct build could meet, so its verdict was
## information and never a pass/fail. It is a regression guard now: it cuts the
## `hi` leg of a `ladder` channel for twelve seconds while `mid` and `lo` keep
## producing, and it fails on an unmarked miss, on an outage that cost the
## audio track nothing, and on a run whose healthy phases were not healthy.
## LIVE_DIAG_DURATION shortens it; the recovery phase has to outlast the
## channel's window or the test says so and stops.
live-diagnose: build
	@command -v ffmpeg >/dev/null || { echo "make live-diagnose needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-diagnose needs python3"; exit 1; }
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_DIAGNOSE=1 \
		LIVE_DIAG_DURATION=$(LIVE_DIAG_DURATION) \
		go test -tags live -count=1 -v ./internal/live \
		-run '^TestReproducesOpenEveryPositionMarkedFinding$$'

## player-driver-check: hack/player's assertion state machine and Safari
## WebDriver client, without a browser. NEEDS Node/npm/hack/player/node_modules
## (npm ci --prefix hack/player); it never launches Chrome or Safari (see
## hack/player/README.md, "Testing the drivers without a browser").
##
## The plan's own sketch of this target runs `python3 -m unittest
## hack.player.test_drive_safari`. That form cannot work: hack/ has no
## __init__.py anywhere in this tree, so there is no dotted package path for
## unittest to import, and running it fails before a single test executes.
## This target instead uses conformance-verdict-check's own convention
## (discover a directory for test_*.py), which is what actually runs
## hack/player/test_drive_safari.py alongside the .test.mjs files.
##
## The Node glob stays quoted so node expands it, not the shell: `node --test
## <dir>` treats its argument as a module to run rather than a directory to
## search (measured on Node 26 — it exits MODULE_NOT_FOUND), so a directory is
## not the discovery form on this side the way -s is for unittest.
player-driver-check:
	@command -v node >/dev/null || { echo "make player-driver-check needs Node; see hack/player/README.md"; exit 1; }
	@command -v npm >/dev/null || { echo "make player-driver-check needs npm; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node --test 'hack/player/*.test.mjs'
	python3 -m unittest discover -s hack/player -p 'test_*.py'

## player-check: drive real Chrome through one scenario against an origin
## the operator already started (hack/player/README.md, "Running it").
## NEEDS Node/hack/player/node_modules and a system-installed Google Chrome;
## drive.mjs itself refuses loudly, by name, if Chrome is not there (it never
## falls back to Playwright's bundled Chromium — see .npmrc). PLAYER_CONTROL
## is empty by default: kill-rendition/encoder-restart/reconfiguration run
## here as blocked-not-failed absent one, never a false pass; real evidence
## for those three comes from `make live-player`, which owns the only
## committed --control server.
player-check:
	@command -v node >/dev/null || { echo "make player-check needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node hack/player/drive.mjs --base-url $(PLAYER_PROXY) --channel $(CHANNEL) \
		--scenario $(PLAYER_SCENARIO) --repeat $(PLAYER_REPEAT) \
		$(if $(PLAYER_CONTROL),--control $(PLAYER_CONTROL),)

## player-diagnose: the same driver invocation as player-check, but
## --expect-verdict makes the *expected* ledger verdict the success
## condition (drive.mjs's own outcomeForExpectation) rather than "passed" —
## so a known-failing scenario that unexpectedly starts passing fails this
## target loudly instead of silently reading as green. kill-rendition and
## dvr-seek are never PLAYER_SCENARIO's default for exactly this reason: they
## belong here, not in player-check's default green run.
##
## kill-rendition's ledger entry read as a live contradiction for weeks —
## 23-manual-verification-players-phase-6.md recording FAIL for both players
## against a re-measurement recording passed for both — and it was not one.
## The two runs measured different scenarios: the hand runs hard-pinned the
## rendition through index.html's buttons, and the driver settled players by
## bandwidth cap with `auto` still enabled, so nothing was pinned and hls.js
## escaped upward. The driver pins now, and on the dash.js side there was no
## pass to reverse: its assertion could not fail on the freeze it saw. Both are
## fixed; the ledger's live-scenario rows carry the measurements.
##
## What is left here is what this target was always for: run it with
## PLAYER_CONTROL pointed at a running --control endpoint (only
## `make live-player`'s composed harness has one) and read what it measures
## rather than trusting a record uncritically.
player-diagnose:
	@command -v node >/dev/null || { echo "make player-diagnose needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node hack/player/drive.mjs --base-url $(PLAYER_PROXY) --channel $(CHANNEL) \
		--scenario $(PLAYER_SCENARIO) --repeat $(PLAYER_REPEAT) \
		$(if $(PLAYER_CONTROL),--control $(PLAYER_CONTROL),) \
		--expect-verdict measured-not-passed

## safari-check: Safari's native HLS engine, via Apple's own WebDriver, over
## an origin the operator already started. NEEDS python3 only —
## drive-safari.py resolves safaridriver itself (checking PATH, then the two
## locations verified on this machine; see its own docstring) rather than
## this target duplicating that resolution, but it still fails loudly, by
## name, with `safaridriver --enable` when the one-time Safari Automation
## permission has not been granted.
safari-check:
	@command -v python3 >/dev/null || { echo "make safari-check needs python3"; exit 1; }
	python3 hack/player/drive-safari.py --base-url $(PLAYER_PROXY) --channel $(CHANNEL)

LIVE_PLAYER_RUN = $(if $(RUN),$(RUN),^TestPlayers)

## live-player: the composed live+player lane — internal/live/player_live_test.go
## starts a real "ladder" channel, hack/player/serve.py, and this test
## package's own --control server, then drives real Chrome through
## drive.mjs. NEEDS FFMPEG, Python 3, and Node/hack/player/node_modules; the
## Go tests themselves also skip (never silently, always by name) if Node or
## node_modules is missing, the same shape multicast/live-diagnose already
## use for their own opt-in facts. Not part of default `make live` — see
## player_live_test.go's own header comment for why — so LIVE_PLAYER=1 is
## what turns TestPlayers* on.
##
## This lane runs sequentially and carries its own `go test -timeout`, both
## for reasons that are about Chrome rather than about the product:
## LIVE_PLAYER_PARALLEL and LIVE_PLAYER_TIMEOUT above carry the measurement
## each default came from. Both are knobs, not constants.
live-player: build
	@command -v ffmpeg >/dev/null || { echo "make live-player needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-player needs python3"; exit 1; }
	@command -v node >/dev/null || { echo "make live-player needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_PLAYER=1 \
		go test -tags live -count=1 -v -parallel $(LIVE_PLAYER_PARALLEL) -timeout $(LIVE_PLAYER_TIMEOUT) ./internal/live \
		-run '$(LIVE_PLAYER_RUN)'

## live-player-diagnose: measure the pinned dead-rendition scenario through the
## one committed --control server, and retain the evidence. Same prerequisites
## as live-player.
##
## Its --expect-verdict measured-not-passed is baked in, so this target goes red
## if the scenario ever starts passing. That expectation is now met by a verdict
## the instrument could have withheld: dash.js, genuinely pinned, freezes and
## does not recover. It is worth knowing why the target's green is meaningful
## and was not before — see player-diagnose's comment above.
live-player-diagnose: build
	@command -v ffmpeg >/dev/null || { echo "make live-player-diagnose needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-player-diagnose needs python3"; exit 1; }
	@command -v node >/dev/null || { echo "make live-player-diagnose needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_PLAYER=1 LIVE_PLAYER_DIAGNOSE=1 \
		go test -tags live -count=1 -v -timeout $(LIVE_PLAYER_TIMEOUT) ./internal/live \
		-run '^TestPlayersKillRenditionAgainstTheKnownFinding$$'

## macos-check: one composed macOS-only report -- Darwin multicast,
## the live harness, Apple's mediastreamvalidator + hlsreport, Chrome and
## Safari player drivers, and an RSS/goroutine sample, written to a dated
## Markdown report plus raw evidence under MACOS_REPORT_DIR. See
## hack/macos/README.md for the full step-by-step and the player step's own
## reporting decision (combineVerdicts is never modified; this report reads
## its per-player, per-attempt breakdown instead).
##
## hack/macos/run-verification.sh is a prerequisite checker ONLY --
## internal/live/macos_live_test.go's TestMacOSVerification owns the
## long-lived harness and invokes every child (make conformance, hlsreport,
## drive.mjs, drive-safari.py, sample.py) against it, because a harness
## started in one process cannot hand its children to another.
##
## NEVER `build`, `live`, `live-player`, `live-player-diagnose` or `check`
## from in here or from the composed test while the harness is up -- those
## targets (or their prerequisites) rebuild ./fluxpackr, and a rebuild
## underneath a running node corrupts the run (a soak holds that node for
## hours). `conformance`, `hlsreport`, `drive.mjs`, `drive-safari.py` and
## `player-driver-check` all have no `build` prerequisite, which is what
## makes them safe to invoke as children -- this target itself depends on
## `build` exactly once, before the Go test starts anything, the same shape
## `live: build` and `live-player: build` already use.
##
## NEEDS macOS, mediastreamvalidator, hlsreport, safaridriver, ffmpeg,
## Node/npm/hack/player/node_modules, and Google Chrome --
## run-verification.sh checks every one of them by name before the harness
## starts. MANUAL: expect a long run (mediastreamvalidator alone follows
## the live edge for MSV_TIMEOUT seconds).
macos-check: build
	./hack/macos/run-verification.sh
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr MACOS_REPORT_DIR=$(MACOS_REPORT_DIR) MACOS_CHECK=1 \
		MSV_TIMEOUT=$(MSV_TIMEOUT) \
		go test -tags 'live darwin' -count=1 -v -timeout 30m ./internal/live \
		-run '^TestMacOSVerification$$'

## macos-soak: the same composed report, held open for MACOS_SOAK_SECONDS
## (default 7200s, the plan's own soak criterion) instead of MSV_TIMEOUT's
## ordinary default. `go test`'s own -timeout is derived from
## MACOS_SOAK_SECONDS plus a 30-minute margin so a real multi-hour soak is
## not killed by Go's own default 10-minute test timeout -- the trap a
## fixed -timeout here would otherwise be.
##
## The plan's own success criterion is written `make macos-soak
## MSV_TIMEOUT=7200`, which cannot work: this recipe assigns
## MSV_TIMEOUT=$(MACOS_SOAK_SECONDS) in the child environment, so a
## command-line MSV_TIMEOUT is overwritten and silently ignored -- and with
## MACOS_SOAK_SECONDS's default already 7200, that exact invocation appears
## to work by coincidence while `MSV_TIMEOUT=3600` would quietly soak for
## two hours. Rather than accept a knob that lies, the recipe refuses a
## command-line MSV_TIMEOUT by name and prints the MACOS_SOAK_SECONDS
## invocation the operator meant.
##
##	make macos-soak MACOS_SOAK_SECONDS=7200
##
## Same prerequisites and the same "never rebuild while the harness is up"
## rule as macos-check.
macos-soak: build
	@if [ "$(origin MSV_TIMEOUT)" = "command line" ]; then \
		echo "make macos-soak sets MSV_TIMEOUT itself, from MACOS_SOAK_SECONDS -- your MSV_TIMEOUT=$(MSV_TIMEOUT) would be silently discarded."; \
		echo "Say what you meant instead:"; \
		echo ""; \
		echo "    make macos-soak MACOS_SOAK_SECONDS=$(MSV_TIMEOUT)"; \
		echo ""; \
		exit 2; \
	fi
	./hack/macos/run-verification.sh
	FLUXPACKR_BIN=$(CURDIR)/fluxpackr MACOS_REPORT_DIR=$(MACOS_REPORT_DIR) MACOS_SOAK=1 \
		MSV_TIMEOUT=$(MACOS_SOAK_SECONDS) \
		go test -tags 'live darwin' -count=1 -v -timeout $$(( $(MACOS_SOAK_SECONDS) + 1800 ))s ./internal/live \
		-run '^TestMacOSSoak$$'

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

## test-inventory: rewrite docs/test-inventory.md from internal/testinventory's
## AST scan of the whole test suite (§8.1/§8.2). Same shape as `generate`'s
## api-freeze half: a generated document, so it cannot become a second source
## of truth, and `test-inventory-check` is what fails when it drifts.
test-inventory:
	go run hack/testinventory.go

## test-inventory-check: docs/test-inventory.md still says what the tree
## currently contains. Drift fails the job; regenerate with `make
## test-inventory`. This is a staleness gate and only that, the same shape
## api-freeze's is. The layout convention itself — every required header and
## duplicate-basename sibling reference — is gated separately by an ordinary Go
## test, TestTheSuiteOwesNoHeaderOrSiblingReference in internal/testinventory,
## because the two must fail for different reasons: a stale document is fixed
## by regenerating it, and a deleted header must not be.
test-inventory-check:
	go run hack/testinventory.go -check

## generate: rewrite the committed generated files.
generate:
	go generate ./pkg/api
	go run hack/testinventory.go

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
## serving. The HLS half of the milestone gate. Current tool coordinates,
## closed findings, and known gaps live in docs/m1-conformance-record.md.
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
## carries the feeds. --timeout is how long the validator follows the live edge,
## so the multi-hour soak is this target with MSV_TIMEOUT set to the soak (see
## `macos-soak`, which composes it with the rest of that report).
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
## checked anything or not. DASH-IF submission is automated by `make dashif-check`;
## see its own comment for what it found.
conformance:
	@command -v mediastreamvalidator >/dev/null 2>&1 || { \
		echo "mediastreamvalidator is not on PATH; it ships with Apple's HTTP Live Streaming Tools, macOS only"; \
		exit 1; \
	}
	@curl_err=$$(curl -fsS -o /dev/null $(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8 2>&1) || { \
		echo "the channel is not loadable: no multivariant playlist at $(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8$${curl_err:+ -- $$curl_err}"; \
		cat hack/origin-down.txt; \
		exit 1; \
	}
	@mkdir -p $(MSV_OUT)
	mediastreamvalidator --timeout $(MSV_TIMEOUT) \
		--validation-data-path $(MSV_OUT)/$(CHANNEL).json \
		$(ORIGIN)/channels/$(CHANNEL)/hls/index.m3u8
	@python3 hack/conformance/msvverdict.py $(MSV_OUT)/$(CHANNEL).json
	@echo "conformance: $(CHANNEL) validated clean; the report is $(MSV_OUT)/$(CHANNEL).json"
	@echo "conformance: run hlsreport over it for the HLS Authoring Specification pass, and run"
	@echo "conformance: \`make dashif-check\` to submit $(ORIGIN)/channels/$(CHANNEL)/dash/{manifest,timeline}.mpd"

## dashif-check: the DASH-IF half of `conformance`'s last line, automated --
## publish an already-running origin through a cloudflared quick tunnel and
## submit both DASH documents to https://conformance.dashif.org/mpd.
##
## EXPLICITLY OPT-IN. Without DASHIF_PUBLISH=1 this prints
## blocked-not-failed and exits 0 -- it never claims a pass, and it never
## opens a tunnel. "No automatic publication of a laptop origin"
## (28-proposal-test-improvements.md) is a rule about this target
## specifically: a public HTTPS URL pointed at whatever this machine is
## currently serving is not something `make check`, `make dashif-check` by
## itself, or a scheduled run gets to decide on an operator's behalf.
##
## NEEDS cloudflared and a running origin (same posture as `conformance`:
## this target never starts a channel). Unlike `conformance`, there is no
## curl pre-check for the origin here: cloudflared opens the tunnel before
## anything reaches the origin at all, so a dead origin surfaces once
## DASH-IF's own fetch through the tunnel fails -- the summary and archived
## response still name it, just one step later than a pre-check would.
## hack/conformance/dashif.py resolves cloudflared itself (PATH, then the
## two conventional Homebrew prefixes) and fails loudly, by name, with the
## install command, rather than this recipe duplicating that resolution.
##
## Every response is archived under DASHIF_OUT, and the tunnel is always
## torn down -- on a pass, on a fail-closed parser verdict, on an
## exception, and on a signal (see dashif.py's run() and its own
## TeardownTest, which proves this against a stub binary; cloudflared is
## not installed on this development machine, so that stub is the only
## way this repository could prove teardown before a person runs this for
## real).
##
## THE HOSTED VALIDATOR'S OWN SUBMISSION ROUTE IS CONFIRMED BROKEN as of
## 2026-08-26: GET /mpd is wired to App\Http\Controllers\ManifestController
## in Dash-Industry-Forum/DASH-IF-Conformance's routes/web.php, but that
## controller does not exist in the same repository -- a live request
## returns HTTP 500, not a validation result. This target still fails
## loudly and by name when that happens (dashif.py's evaluate_document()
## treats a non-200 status as fail-closed), rather than hanging or
## reporting a false pass. See dashif.py's module docstring for the full
## finding and testdata/dashif-fail.html for the captured evidence.
## One shell invocation for the whole recipe, not one per line (matching
## `fuzz`'s own shape above) -- Make's default is a fresh shell per recipe
## *line*, so `exit 0` on its own line only ends that line's shell and
## Make happily runs every line after it. An early build of this target
## learned that the hard way: DASHIF_PUBLISH unset still ran curl and
## python3 hack/conformance/dashif.py, because the gate's `exit 0`
## "succeeded" and Make moved on. Folding the gate, the prerequisite
## check, and the real invocation into one backslash-continued script
## makes an early `exit 0` actually end the target.
dashif-check:
	@if [ "$(DASHIF_PUBLISH)" != "1" ]; then \
		echo "dashif-check: blocked-not-failed: public tunnel disabled (set DASHIF_PUBLISH=1 to opt in)"; \
		exit 0; \
	fi; \
	command -v python3 >/dev/null || { echo "make dashif-check needs python3"; exit 1; }; \
	echo "python3 hack/conformance/dashif.py --origin $(ORIGIN) --channel $(CHANNEL) --endpoint $(DASHIF_ENDPOINT) --out-dir $(DASHIF_OUT)"; \
	python3 hack/conformance/dashif.py --origin $(ORIGIN) --channel $(CHANNEL) \
		--endpoint $(DASHIF_ENDPOINT) --out-dir $(DASHIF_OUT)

clean:
	rm -f fluxpackr coverage.out
