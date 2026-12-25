# The only build path (NFR-7). CI runs `make check` and holds no build knowledge
# a developer does not have, so a release build is reproducible locally by
# definition.
#
# A clean clone needs the Go toolchain and Python 3 stdlib: golangci-lint, cue
# and govulncheck are pinned as tool dependencies in hack/tools/go.mod and run
# through `go tool`, while the conformance verdict unit tests deliberately have no
# Python package dependencies.
#
# The reasons behind the less obvious defaults below live in
# docs/internal/archive/m1-verification.md, "Makefile defaults, and why".

FUZZTIME ?= 1m

# Where `make conformance` points Apple's validator. The origin is a running
# one — this target never starts a channel (see its comment) — so both are
# variables with the defaults examples/single-track.cue produces.
ORIGIN  ?= http://127.0.0.1:8081
CHANNEL ?= demo
# mediastreamvalidator's own --timeout, in seconds: how long it follows a live
# playlist before reporting. The default is its own; a soak sets it to the soak.
MSV_TIMEOUT ?= 300
MSV_OUT     ?= /tmp/open-origin-conformance

# DASH-IF v2.4.1's public CLI is source-built because upstream's GHCR package
# is private. The tag includes the immutable source commit prefix and is always
# rebuilt by dashif-check; it is a local build coordinate, never a moving
# external image. The Dockerfile pins the base digest and source checksum.
DASHIF_IMAGE ?= open-origin-dashif:v2.4.1-4f818a06
DASHIF_OUT   ?= /tmp/open-origin-dashif

LIVE_REPEAT ?= 12
LIVE_REPORT_DIR ?= /tmp/open-origin-live
LIVE_DIAG_DURATION ?= 5m
LIVE_CORRUPTION_SECONDS ?= 52
# `make live`'s own Go deadline, and the reason it is here at all is that the
# suite outgrew the one it had by default.
#
# go test's default -timeout is ten minutes. Every long lane in this file
# already names its own because it is obviously longer than that
# (live-corruption-soak, the scale lanes); `make live` did not,
# because for two milestones it was not. It is now: m3-contribution added the
# three contribution doors' scenarios, the redundancy pair, the two anchors and
# the adoption carriages, and the suite crosses ten minutes on this machine at
# LIVE_PARALLEL=4.
#
# What makes that worth a knob rather than a shrug is *how* go test ends a run
# at its deadline: it panics the test binary, and a panicked binary runs no
# t.Cleanup. The harness sweeps every ffmpeg, tsfeed, legrelay and cmafposter
# the scenarios started just before that panic (armSweeps in
# internal/live/harness_live_test.go, #1940), but every lane still running is
# lost. The deadline is therefore not a convenience; a `make live` that hits it
# loses the evidence.
#
# Derived the way live-corruption-soak derives its own: one knob the recipe hands
# `go test`, validated as a positive integer, plus a margin over what the suite
# measures. **The measurement, 2026-09-16 at LIVE_PARALLEL=4 on an 11-core
# machine: 762 s** — a quarter past the default deadline, which is the whole
# reason this knob exists. 2700 was three and a half times that, a margin for a
# slower box and a longer suite: the suite had grown by four scenarios twice in
# one milestone, and the cost of a number that is too large is nothing at all
# while the cost of one that is too small is the evidence.
# **The suite outgrew 2700 too, 2026-11-19 at e1a9cd0e, same machine and
# LIVE_PARALLEL=4:** the default run hit the deadline at 581 pass, 0 fail with
# four lanes still running, and the same commit with 3600 passed 607 with
# go test's own time at 2748 s (#2236). 3600 is the user's number (2026-11-19),
# about 1.3 times that measurement, a smaller margin than 2700's was.
# Raise it rather than lowering LIVE_PARALLEL if a slow box overruns.
# docs/developer-guide.md section 4 is the gate table and says which end of a
# run still leaves the machine dirty.
LIVE_TIMEOUT_SECONDS ?= 3600
# One calibration arm's deadline (make calibrate-weights): the settle cap
# (scaleSettleCap, 720s) plus the cost window (scaleCostWindow, 120s) plus the
# arm's own start-up bound (calibrationStartupWait, 180s), plus a margin for the
# node's boot, twenty connections dialling in and the report. An arm that
# settles early exits early; this is the cap, and a run that hits it loses the
# arm for the reason LIVE_TIMEOUT_SECONDS gives above.
CALIBRATE_TIMEOUT_SECONDS ?= 1500
# The dedicated malformed-stream soak scales the committed phase proportions to
# this full window. Keep ordinary `make live` short; the soak target derives
# both the scenario duration and go test's deadline from this one knob.
LIVE_CORRUPTION_SOAK_SECONDS ?= 7200

# The always-on channel's own soak window (GEN-7). 7200 is the milestone's own
# criterion; the scenario derives its cycle count from it and refuses a window
# too short to hold two, so a shortened run says so rather than passing on one
# outage.
FILLER_SOAK_SECONDS ?= 7200
# The two-node CMAF-Ingest byte-identity window (ING-14, HA-4's precursor,
# PKG-15's gate). Thirty minutes is the criterion's own number, and the lane
# compares continuously rather than at the end because the scenario's window is
# twenty seconds: a position not compared while it is listed has rolled out of
# both nodes' playlists by the time the run finishes.
CONTRIBUTION_SOAK_SECONDS ?= 1800
# The hostile-connect lanes (ING-12, m3-contribution AD-9). 10000 connects is
# AD-9's own number; the window is what makes the RSS half of the criterion a
# measurement rather than decoration. growthSeries compares a settled quarter's
# mean RSS against the last quarter's, and the sampler produces one row a
# second, so a blast that finishes in seconds gates on warm-up against warm-up
# — the scenario refuses a window too short to hold four quarters by name.
# Four minutes is the smallest window that gives each quarter sixty rows.
HOSTILE_CONNECTS ?= 10000
HOSTILE_WINDOW_SECONDS ?= 240
# The twenty-channel soak's window (OPS-3, FR-10). 10800 -- three hours -- is a
# decision the user made on 2026-09-12 and not a reading of the requirement:
# OPS-3 says "multi-day" and the PRD's FR-10 spells it 72 h, so the default does
# not meet either and `make scale-soak SCALE_SOAK_SECONDS=259200` is what does.
# A verification record written over a three-hour run must say so and mark OPS-3
# partial. The scenario derives its cycle count from this knob and refuses a
# window too short to hold two whole live->filler->live transits and one format
# adoption, so a shortened run says so rather than passing on one cycle.
SCALE_SOAK_SECONDS ?= 10800
# What each scale recipe hands `go test -timeout` beyond the window it was
# asked for. They are not round numbers picked to be generous: a scale lane
# spends a fixed set of phases outside its window -- the harness coming up,
# every channel reaching LIVE, the RAM ring filling to its cap, a cost
# measurement either side, the churn loop overrunning its own reservation, the
# closing wait, and the report -- and those phases have named durations in
# internal/live/scale_test.go. TestEachScaleRecipeBudgetsEveryPhaseItRuns sums
# them and fails `make check` when either number here falls below the sum, which
# is the only way to catch it: go test kills the run at its -timeout, so an
# under-budget recipe loses the evidence along with the lane, and only on the
# long runs where a phase actually reaches its cap.
SCALE_SOAK_OVERHEAD_SECONDS ?= 2040
SCALE_LOAD_TIMEOUT_SECONDS  ?= 3480
# How many live harnesses may run at once: every live scenario calls
# t.Parallel(), and each harness owns three <=360p encodes. 4 keeps a small CI
# box's encoder contention from pushing product facts past WaitFor deadlines;
# LIVE_PARALLEL=1 is the sequential lane.
#
# The 4 is sized for the software encoder, which is the contended case: on a Mac
# the legs run on VideoToolbox's media engine (LIVE_VIDEO_ENCODER, below) and
# leave the cores to the node under test, so the ceiling this defends is not the
# one being hit. Lower it, never raise it, on a box falling back to libx264.
LIVE_PARALLEL ?= 4

# The sender axis (#273): which senders `make live-senders` runs, how many times
# its occasional-finding scenarios repeat each cell, where tsduck's generated
# feeds live, and the seven matrix scenarios it runs.
LIVE_SENDERS ?= ffmpeg,gstreamer,tsduck,ffmpeg-bframes
LIVE_SENDER_REPEATS ?= 10
LIVE_SENDER_FEEDS ?= $(LIVE_REPORT_DIR)/sender-feeds
LIVE_SENDERS_TIMEOUT_SECONDS ?= 14400
LIVE_MATRIX_RUN = ^(TestAnInputThatGoesAwayFillsAndComesBackOnEveryTransport|TestAWedgedSourceIsEndedByWhicheverClockIsShortest|TestAnEncoderThatRestartsIsAbsorbedWithoutRestartingTheChannel|TestANodeRestartRepublishesTheSameGridOnEveryTransport|TestAFlappingSourceDoesNotFlapTheChannelAndIsRefusedByABoundDoor|TestAColdStartedChannelServesSlateAndAdoptsItsEncoder|TestTheSameProgrammesOnEveryTransport)$$

# Which H.264 encoder the live lane's generated feed uses. `auto` prefers
# VideoToolbox where this ffmpeg has it — the hardware encoder on the Macs the
# lane is normally run on — and falls back to libx264. Naming one pins it, and a
# pin this ffmpeg cannot honour fails the run rather than silently using the
# other: internal/live/encoder_test.go carries the choice, the two flag sets, and
# why they are not interchangeable flag-for-flag.
#
# This is the live lane's own feed only. The committed captures under
# internal/channel/testdata are byte-exact fixtures and stay libx264 — see
# `make fixtures`.
#
# Exported rather than threaded per recipe like LIVE_REPEAT and friends: those
# are each meaningful to one or two targets, and this one is meaningful to every
# target that starts a feed. Exporting it is also what keeps a live target added
# later from silently missing it.
LIVE_VIDEO_ENCODER ?= auto
export LIVE_VIDEO_ENCODER

# The player lane defaults to sequential and carries its own `go test -timeout`:
# every player harness also owns a Chrome, and the committed evidence was
# measured on the sequential lane (see the runbook for the 2026-08-27
# measurements both defaults come from). Both are knobs, not constants.
LIVE_PLAYER_PARALLEL ?= 1
LIVE_PLAYER_TIMEOUT ?= 45m

# macos-check/macos-soak's one report root and one soak-window knob (see
# hack/macos/README.md). MACOS_SOAK_SECONDS maps onto MSV_TIMEOUT —
# mediastreamvalidator's --timeout IS the soak duration — so the Go test's own
# internal deadlines derive from that one number rather than a second
# hardcoded one. 7200 is the plan's own soak criterion.
MACOS_REPORT_DIR   ?= $(HOME)/Library/Logs/open-origin-verification
MACOS_SOAK_SECONDS ?= 7200

# hack/player's standalone driver targets (player-check, player-diagnose,
# safari-check) run against an origin the operator already started by hand —
# see hack/player/README.md, "Running it" — and never start a channel
# themselves. PLAYER_CONTROL is empty by default: absent a --control endpoint
# the control scenarios can only ever report blocked-not-failed, never a false
# pass; the only committed --control server lives inside `make live-player`'s
# composed harness.
PLAYER_PAGE     ?= http://127.0.0.1:8000
PLAYER_ORIGIN   ?= http://127.0.0.1:8081
PLAYER_CONTROL  ?=
PLAYER_SCENARIO ?= abr-settle
PLAYER_REPEAT   ?= 3

PKG ?= ./...
## RUN is read with $(value RUN), unexpanded, so a regex's `$` reaches go test as
## written: RUN='^A$|^B$' runs A and B (a `$$` still works, as an anchor twice).
# The pinned tools are in a module of their own (hack/tools/go.mod), and run on
# this one.
GO_TOOL = go tool -modfile=hack/tools/go.mod

RUN ?=
GO_TEST_RUN = $(if $(value RUN),-run '$(value RUN)',)

.PHONY: check build test golden race cover vet-tags conventions doc-refs prbody-check conformance-verdict-check tsfeed-check slowdisk-check fieldtrial-check promql-check alerts-test handover-facts lint vulncheck api-deps api-freeze silence silence-check dolby-silence dolby-silence-check generate oracle oracle-check fixtures fixtures-check timecode-check takeover-model fuzz-targets fuzz conformance dashif-image dashif dashif-check live live-senders tls-acme-live live-corruption-soak filler-soak contribution-soak scale-soak scale-load calibrate-weights live-diagnose console-check viewer-check player-driver-check player-check player-diagnose safari-check live-player live-player-diagnose macos-check macos-soak hostile-srt hostile-rtmp hostile-cmaf-ingest clean

## check: build, test, lint, the tagged-file type check, the two pkg/api gates,
## the convention greps, the doc-reference check, the PR-body and
## conformance-verdict tests, the console's and viewer's JS tests, the console's
## PromQL and the alert-rule tests — the one command CI runs
check: build test lint vet-tags api-deps api-freeze silence-check conventions doc-refs prbody-check conformance-verdict-check tsfeed-check slowdisk-check fieldtrial-check console-check viewer-check promql-check alerts-test

## build: the single static pure-Go binary. Version identity comes from
## runtime/debug.ReadBuildInfo inside the binary, so nothing is stamped here.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' ./cmd/open-origin

## test: the whole test suite. ORACLE_SHAPES is the timing oracle's switch
## (epic #1254, decisions 10 and 23; #1256): unset, each law draws 1,000 shapes;
## `make test ORACLE_SHAPES=100000` draws 100,000 per law and enumerates the cut
## rule's bound, 122,353 shapes, with no test timeout. ORACLE_SEED replays a
## draw (the seed is fixed and logged). Both reach go test as the environment.
ORACLE_SHAPES ?=
ORACLE_SEED   ?=
test:
	ORACLE_SHAPES=$(ORACLE_SHAPES) ORACLE_SEED=$(ORACLE_SEED) go test $(if $(ORACLE_SHAPES),-timeout 0) ./...

## golden: rewrite every golden fixture from the current output.
## This target always fails: -update rewrites expectations, so the run that
## rewrote them proves nothing. Review the diff, then run `make test`.
golden:
	@git rev-parse --git-dir >/dev/null 2>&1 || { \
		echo "make golden diffs the goldens with git, and this tree is not a repository (a git archive copy?)."; \
		echo "Run: git init -q && git add -A && git commit -qm base"; exit 2; }
	@git diff --quiet -- ':(glob)**/testdata/**' || { \
		echo "golden fixtures are already dirty; review them before updating again"; exit 2; }
	@if go test $(PKG) $(GO_TEST_RUN) -update; then \
		echo "-update unexpectedly passed; the golden guard is not active"; exit 1; fi
	@git diff --stat -- ':(glob)**/testdata/**'
	@go test $(PKG) $(GO_TEST_RUN)
	@git diff --quiet -- ':(glob)**/*.mpd.golden' || python3 -m unittest discover -s hack/conformance -p 'test_*.py' >/dev/null 2>&1 || \
		echo "an MPD golden changed, so its recorded DASH-IF verdict is stale: run make dashif, or make conformance-verdict-check to see which"
	@git diff --quiet -- ':(glob)**/testdata/**' || { \
		echo "goldens updated and verified; review the diff, then run make test, make check"; exit 1; }

## race: the whole suite twice under the race detector. PART=timing, channel or
## rest runs one of the three parts the nightly gives a runner each: the two
## packages that take longest, and every other one, a new one included.
##
## The oracle's laws draw 100 shapes here where `make test` draws 1,000 from the
## same seed. A further shape is more arithmetic on the same goroutines, which the
## detector learns nothing from, and at 1,000 internal/timing ran past the timeout
## on a CI runner. -timeout 25m sits below the nightly job's limit, so a hang
## still dumps its goroutines.
race:
	ORACLE_SHAPES=$(or $(ORACLE_SHAPES),100) ORACLE_SEED=$(ORACLE_SEED) go test -race -count=2 -timeout 25m $(RACE_PACKAGES_$(PART))

RACE_PACKAGES_        = ./...
RACE_PACKAGES_timing  = ./internal/timing
RACE_PACKAGES_channel = ./internal/channel
RACE_PACKAGES_rest    = $$(go list ./... | grep -vE '/internal/(timing|channel)$$')

## cover: write whole-tree coverage and print the per-function report.
cover:
	go test -coverpkg=./... -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

## conventions: the tree-shape rules — every internal package's doc.go is a
## charter (owns / does not own / Governed by / Vocabulary), the config plane
## never says Configuration/Profile/Settings outside comments (ADR-0011: those
## words belong to the media plane), the standards' own spelling of "program" is
## never anglicised — MPEG's `program_number` and single-program transport
## stream, and HLS's EXT-X-PROGRAM-DATE-TIME tag, which is a wire literal in
## internal/hls and three goldens (CONTEXT.md: since the timeline says
## `programme`, the spelling is the only thing separating the schedule entry from
## the multiplex), pkg/api's two requirement-ID allowlist copies agree,
## github.com/abema/go-mp4 is never imported, five third-party libraries are
## imported only by the packages that wrap them, and the two credential comparisons
## — the control plane's in internal/monitor/auth.go and the contribution
## stream key's in internal/ingest/ertmp.go — stay constant-time (MON-10, SEC-1),
## and docs/architecture.md's build-unit table has a row for every package under
## internal/ and no row for one that is gone (#399: the doc restated a list and
## the list moved; PR #402 made it point at the source, and this holds the one
## list it still has to keep). Each is a grep; the property is the contract.
##
## The go-mp4 rule is here and not in api-deps because api-deps cannot see it.
## api-deps reads `go list -deps ./pkg/api` and nothing else, and go-mp4 is not
## reachable from pkg/api at all: it arrives as a *direct require of gortmplib*
## (gortmplib@v1.0.7/go.mod) and therefore lands in our go.mod as an indirect,
## where no gate this repository had would notice an import of it appearing in a
## file. This tree already has one MP4 library — Eyevinn/mp4ff — and it is the
## one every init segment, every fragment and every golden is written by
## (m3-contribution's dependency row). A second one reached transitively is a
## graph fact we accept; a second one *imported* is two box vocabularies, two
## sets of allocation bounds and two answers to "what does this init say", which
## is the question #100's four allocation fixes were about. So the rule refuses
## the import and not the module: the require stays and the `import` never
## appears. It greps *.go under NOT_REPOSITORY_CONTENT and excludes go.mod and
## go.sum by reading only Go files, which is what lets the require it names in
## go.mod coexist with the refusal.
##
## The confinement rule is the same shape one step wider, and it is here for the
## same reason: api-deps sees only what pkg/api reaches, so nothing noticed a
## library leaving the package that wraps it. The three M3 PRDs each state one
## boundary as their NFR-10, and this rule is those three sentences as a grep:
## certmagic is imported only by internal/output (m3-node-at-scale), gosrt,
## gortmplib and mediacommon only by internal/ingest (m3-contribution), and hi265
## only by internal/slate and internal/preview (m3-codecs-hdr). "Only by" means
## the package's own directory: a sub-package is another package and is refused.
## Test files are exempt, because a door's tests dial it with the library's own
## client and the slate's tests decode what it wrote with hi265's own decoder, so
## the rule reads non-test Go files only. A file it lists is either a call that
## belongs behind the wrapping package's API, or a boundary that has moved on
## purpose, in which case the list below and the PRD's sentence move with it
## (#368; the M3 close-out audit, gap 11).
##
## The colour-box rule is that rule one file narrower, because mp4ff is not in
## it: m3-codecs-hdr FR-7 says the colr, mdcv and clli boxes are written only in
## internal/packager/init.go. It refuses a non-test file anywhere else naming
## mp4.ColrBox, mp4.MdcvBox, mp4.ClliBox, CreateMdcvBox or CreateClliBox, read
## with comments stripped so a comment citing the rule is not a use. Tests are
## exempt for the reason above: they read the boxes back to assert them, and the
## clause is about where the product writes them (#428).
##
## The credential rules are here because their property is the one kind a test
## cannot see. Swapping subtle.ConstantTimeCompare for bytes.Equal over the same
## two digests leaves every test in this repository green — constant time is a
## timing property, and Go's testing cannot observe a nanosecond on a loaded
## machine (#65; the mutation register in
## docs/internal/archive/m2-operability-verification.md has the round it survived). So
## the guard is a gate instead of a test. It reads named files rather than the
## tree, so NOT_REPOSITORY_CONTENT does not apply to it; the cost is that the
## guard travels with each file's name, which is why the last check per file is
## fail-closed — a comparison function this grep cannot find is a comparison
## that fails the rule.
##
## internal/ingest/ertmp.go is the second file, and it is the reason this rule's
## own residual paragraph asked to be extended. An Enhanced RTMP stream key is a
## bearer credential exactly as a control-plane token is — whoever has it can
## publish to the channel — and the door compares it once, in routeForKey, over
## every key on the door, whatever its app, with no early exit on the match. A
## `==` or a bytes.Equal there leaks the key a byte at a time to a peer on a
## low-latency path, and no test can time it. It compares through
## credentialMatches, the CMAF-Ingest door's SHA-256 digest comparison in
## internal/ingest/cmafingest.go, of the presented key's digest with the one the
## keyring computed at install (ERTMPKey.Digest), so the rule requires that call
## in routeForKey, a read of .Digest and none of .Key there, no continue or break
## in it (a skip by app is the declared-app oracle, #777), and
## subtle.ConstantTimeCompare and no hashing inside credentialMatches (#612,
## #777). TestTheStreamKeyIsComparedOverItsDigest and
## TestTheCMAFIngestCredentialIsComparedOverDigests read the same shape exactly,
## from the syntax tree, so each of those mutants is red in make test as well as
## here.
##
## Every check reads the comment-stripped text, and the fail-closed ones have to:
## reading the raw file let a comment naming subtle.ConstantTimeCompare satisfy
## the check while the code beside it compared two arrays with ==, which is the
## most likely artefact of exactly the refactor this rule exists to stop (found
## in review of PR #118, 2026-09-11, and the reason this line is here).
##
## Three residuals it does not close, stated rather than implied. A comparison
## moved out of Verify (or out of routeForKey and credentialMatches) into a
## helper this file does not name is caught only by the per-function fail-closed
## checks, so keep each call inside the named function. A length test before the
## constant-time call — `if len(presented) != n` — reintroduces a timing oracle
## that no grep here refuses; both comparisons are over fixed-length digests, so
## there is nothing legitimate to length-test, and a reviewer who sees one should
## refuse it. And the eRTMP door's total key count: every key on it is compared
## per publish, so a refusal's time grows with the number of inputs the node
## declares, which a peer cannot vary and which says nothing about any app.
## Before #612 routeForKey compared the raw keys and subtle.ConstantTimeCompare's
## own length check told a peer the key's length to the byte; comparing digests
## narrowed it to 64-byte SHA-256 blocks, since every configured key was hashed
## per call; and since #777 each configured digest is computed once (at install
## for a stream key, when the door is built for the CMAF-Ingest credential), so
## the one hashing a refusal does is of what the peer presented.
##
## The requirement-ID rule is #260's, and it runs from the document outward
## rather than from the code back. 43 of the 171 IDs REQUIREMENTS.md declares
## appear in no .go or .cue file, and nearly all of them are legitimate: SUB,
## DRM, MOQ and the back half of HA are milestones nobody has started. A gate
## that demanded an anchor per ID would refuse the roadmap, and a gate that
## demanded a requirement per citation is green today and guards drift that has
## never happened — one ID is cited in code and absent from the document
## (MPEG-4, a standard's name matching the ID shape), and the 120 IDs the 26
## `Governed by:` charters cite are all declared.
##
## What a reader cannot do is tell the two cases apart from a citation, and
## `Governed by:` is a scope statement rather than a delivery claim —
## internal/ingest owns ING-1..14 including the MoQT and RTSP readers nobody has
## written. So REQUIREMENTS.md carries the list of IDs with no anchor, and this
## rule keeps it exact in both directions: an ID named in Go or CUE has to leave
## the block, and a newly declared requirement with no anchor has to enter it.
## A marked-up document is the cheap answer and goes stale; gating the markup is
## what stops it.
##
## The declaration grep reads the requirement-table row shape (`| ID | Pn |`)
## and the NFR bullets, and not every line starting with an ID: the Reuse Matrix
## opens a row with `| SCTE-35 binary decode |`, which is a standard and not a
## requirement. The anchor grep reads the whole .go/.cue corpus, so a range
## citation like `ING-1..14` anchors ING-1 and nothing between — which is why
## OUT-5 and ING-9 are on the list while OUT-1 is not, and is the behaviour the
## rule wants.
##
## NOT_REPOSITORY_CONTENT is what the recursive spelling grep below must not
## read. Every entry is gitignored, and `grep -r .` walks a gitignored tree just
## the same — so a local directory that is not part of the repository can fail a
## rule about the repository. The agent scratch directories are the ones that
## actually do it: a progress note that quotes the forbidden tag while explaining
## the rule forbidding it is a correct note and a false positive (observed
## 2026-09-07, twice under .claude/epics). Excluded by name rather than by
## `git grep --cached` because `make check` stays runnable from a `git archive`
## copy, which has no .git at all; the cost is that a new local tree has to be
## added here.
NOT_REPOSITORY_CONTENT = --exclude-dir=.git --exclude-dir=.claude \
	--exclude-dir=.superpowers --exclude-dir=.humanlayer \
	--exclude-dir=learnings --exclude-dir=node_modules \
	--exclude-dir=__pycache__ --exclude-dir=.lintcache

conventions:
	@fail=0; \
	for d in $$(find internal -name doc.go | sed 's|/doc.go$$||' | sort); do \
		for m in 'owns' 'does not own' 'Governed by:' 'Vocabulary (CONTEXT.md):'; do \
			grep -q "$$m" "$$d/doc.go" || { echo "$$d: charter missing '$$m'"; fail=1; }; \
		done; \
	done; \
	if grep -lE '\#(Configuration|Profile|Settings)' internal/config/schema/*.cue; then \
		echo "the schema never defines a #Configuration/#Profile/#Settings"; fail=1; \
	fi; \
	if grep -q '^//go:build' internal/live/macos_gate_test.go; then \
		echo "internal/live/macos_gate_test.go must stay untagged: make check compiles and tests the macOS gate's graders only because it is (OUT-10, #95, #1174)"; fail=1; \
	fi; \
	for f in internal/config/*.go; do \
		hits=$$(sed 's|//.*||' "$$f" | grep -nwE '(Configuration|Profile|Settings)' || true); \
		[ -z "$$hits" ] || { echo "$$f uses a media-plane word as an identifier:"; echo "$$hits"; fail=1; }; \
	done; \
	machine=$$(grep -rIlF -e "$$HOME/" -e "$$(hostname -s)" -e '/private/tmp/claude-' -e '.claude/worktrees/' \
		$(NOT_REPOSITORY_CONTENT) --exclude=.git --exclude=Makefile . || true); \
	[ -z "$$machine" ] || { \
		echo "these files name this machine (its home directory, host name, a session scratchpad or worktree path);"; \
		echo "nothing machine-local enters the tree:"; echo "$$machine"; fail=1; }; \
	defined=" $$(grep -oE '^[0-9]+(, [0-9]+)*\.' AGENTS.md | grep -oE '[0-9]+' | tr '\n' ' ')"; \
	for n in $$(grep -rIhoE 'AGENTS\.md,? rules? [0-9]+((, | and )[0-9]+)*' $(NOT_REPOSITORY_CONTENT) --exclude=.git . \
		| grep -oE '[0-9]+' | sort -un); do \
		case "$$defined " in *" $$n "*) ;; *) echo "AGENTS.md has no rule $$n, and the tree cites it"; fail=1;; esac; \
	done; \
	anglicised=$$(grep -rIn -e 'programme_number' -e 'single-programme' -e 'EXT-X-PROGRAMME-DATE-TIME' $(NOT_REPOSITORY_CONTENT) --exclude=Makefile . || true); \
	[ -z "$$anglicised" ] || { \
		echo "the standards' own terms keep the American spelling (CONTEXT.md, Programme):"; \
		echo "$$anglicised"; fail=1; }; \
	[ "$$(grep -h 'notRequirements = \[\]string' pkg/api/freeze_test.go pkg/api/gen.go | sort -u | wc -l | tr -d ' ')" = 1 ] || { \
		echo "pkg/api's two notRequirements copies disagree"; fail=1; }; \
	[ "$$(grep -hoE 'cuelang\.org/go v[^ ]+' go.mod hack/tools/go.mod | sort | uniq -c | awk '{print $$1}')" = 2 ] || { \
		echo "go.mod and hack/tools/go.mod pin different versions of cuelang.org/go:"; \
		echo "the trial specs would be read by another CUE than the node's"; fail=1; }; \
	gomp4=$$(grep -rIn 'github.com/abema/go-mp4' --include='*.go' $(NOT_REPOSITORY_CONTENT) . || true); \
	[ -z "$$gomp4" ] || { \
		echo "github.com/abema/go-mp4 is a forbidden import; this tree's MP4 library is Eyevinn/mp4ff."; \
		echo "It is a transitive require of gortmplib and api-deps cannot see it, which is why this is a rule:"; \
		echo "$$gomp4"; fail=1; }; \
	for rule in 'caddyserver/certmagic=internal/output' 'datarhei/gosrt=internal/ingest' \
		'bluenviron/gortmplib=internal/ingest' 'bluenviron/mediacommon=internal/ingest' \
		'Eyevinn/hi265=internal/slate internal/preview'; do \
		module=github.com/$${rule%%=*}; allowed=$${rule#*=}; \
		stray=$$(grep -rlF --include='*.go' --exclude='*_test.go' $(NOT_REPOSITORY_CONTENT) "\"$$module" . \
			| sed 's|^\./||' | grep -vxE "($$(printf '%s' "$$allowed" | tr ' ' '|'))/[^/]+" || true); \
		[ -z "$$stray" ] || { \
			echo "$$module may be imported only by $$allowed (the M3 PRDs' NFR-10), and these non-test files import it."; \
			echo "Reach it through that package instead; if the boundary moved on purpose, move it in this rule, in the same commit:"; \
			echo "$$stray"; fail=1; }; \
	done; \
	colourboxes='mp4\.(ColrBox|MdcvBox|ClliBox)|Create(Mdcv|Clli)Box'; \
	colourstray=$$(grep -rlE --include='*.go' --exclude='*_test.go' $(NOT_REPOSITORY_CONTENT) "$$colourboxes" . \
		| sed 's|^\./||' | grep -vx 'internal/packager/init.go' \
		| while read -r f; do sed 's|//.*||' "$$f" | grep -nE "$$colourboxes" | sed "s|^|$$f:|"; done || true); \
	[ -z "$$colourstray" ] || { \
		echo "mp4ff's colour boxes are written only in internal/packager/init.go (m3-codecs-hdr FR-7, NFR-10's mux boundary)."; \
		echo "Build them there from the integers internal/paramsets reads; these non-test lines name them elsewhere:"; \
		echo "$$colourstray"; fail=1; }; \
	keyguard=internal/ingest/ertmp.go; \
	keycode=$$(sed 's|//.*||' $$keyguard); \
	keyfn=$$(printf '%s\n' "$$keycode" | awk '/^func \(d \*ertmpDoor\) routeForKey\(/,/^}/'); \
	printf '%s\n' "$$keyfn" | grep -q 'credentialMatches(' || { \
		echo "$$keyguard: ertmpDoor.routeForKey does not compare the key's digest through credentialMatches (#65, #612)"; fail=1; }; \
	! printf '%s\n' "$$keyfn" | grep -q 'subtle\.ConstantTimeCompare' || { \
		echo "$$keyguard: ertmpDoor.routeForKey compares the raw key with subtle.ConstantTimeCompare, whose length check leaks the key's length; use credentialMatches (#612)"; fail=1; }; \
	{ printf '%s\n' "$$keyfn" | grep -q '\.Digest' && ! printf '%s\n' "$$keyfn" | grep -qE '\.Key([^[:alnum:]_]|$$)'; } || { \
		echo "$$keyguard: ertmpDoor.routeForKey does not compare each key's installed Digest, or reads the raw Key; a configured key is hashed once, at install (#777)"; fail=1; }; \
	! printf '%s\n' "$$keyfn" | grep -qwE 'continue|break' || { \
		echo "$$keyguard: ertmpDoor.routeForKey leaves an iteration early; every key on the door is compared, whatever its app, or a refusal's timing says which apps are declared (#777)"; fail=1; }; \
	credfn=$$(sed 's|//.*||' internal/ingest/cmafingest.go | awk '/^func credentialMatches\(/,/^}/'); \
	printf '%s\n' "$$credfn" | grep -q 'subtle\.ConstantTimeCompare' || { \
		echo "internal/ingest/cmafingest.go: credentialMatches does not call subtle.ConstantTimeCompare (#65, #612)"; fail=1; }; \
	! printf '%s\n' "$$credfn" | grep -qE 'sha256\.Sum256|CredentialDigest\(' || { \
		echo "internal/ingest/cmafingest.go: credentialMatches hashes; the configured digest is computed once, before any comparison (#777)"; fail=1; }; \
	keyloose=$$(printf '%s\n' "$$keyfn" | grep -nE 'bytes\.(Equal|Compare)|reflect\.DeepEqual|slices\.Equal|strings\.Compare' || true); \
	[ -z "$$keyloose" ] || { \
		echo "$$keyguard: routeForKey compares with a variable-time helper; a stream key is a bearer credential (#65, OPS-5):"; \
		echo "$$keyloose"; fail=1; }; \
	keyeq=$$(printf '%s\n' "$$keycode" | grep -inE '(streamkey|presented|candidate\.key)' \
		| grep -E '[!=]=|bytes\.(Equal|Compare)|reflect\.DeepEqual|slices\.Equal|strings\.Compare' \
		| grep -vE '[!=]=[[:space:]]*(""|nil|0|1)' || true); \
	[ -z "$$keyeq" ] || { \
		echo "$$keyguard compares a stream key with == or a variable-time helper; use credentialMatches (#65, #612):"; \
		echo "$$keyeq"; fail=1; }; \
	authguard=internal/monitor/auth.go; \
	authcode=$$(sed 's|//.*||' $$authguard); \
	looseeq=$$(printf '%s\n' "$$authcode" | grep -nE 'bytes\.(Equal|Compare)|reflect\.DeepEqual|slices\.Equal|strings\.Compare' || true); \
	[ -z "$$looseeq" ] || { \
		echo "$$authguard compares with a variable-time helper; the control-plane guard is subtle.ConstantTimeCompare (#65):"; \
		echo "$$looseeq"; fail=1; }; \
	digesteq=$$(printf '%s\n' "$$authcode" | grep -inE '(digest|expected|presented|credential)' \
		| grep -E '[!=]=' | grep -v 'subtle\.ConstantTimeCompare' | grep -vE '[!=]=[[:space:]]*(""|nil)' || true); \
	[ -z "$$digesteq" ] || { \
		echo "$$authguard compares a credential or its digest with ==; use subtle.ConstantTimeCompare (#65):"; \
		echo "$$digesteq"; fail=1; }; \
	printf '%s\n' "$$authcode" | awk '/^func \(a \*Auth\) Verify\(/,/^}/' | grep -q 'subtle\.ConstantTimeCompare' || { \
		echo "$$authguard: Auth.Verify does not call subtle.ConstantTimeCompare (#65)"; fail=1; }; \
	clockcode=$$(sed 's|//.*||' internal/timing/clock.go); \
	for want in 'func (SystemClock) Now() time.Time { return time.Now() }' \
		'func (SystemClock) Since(t time.Time) time.Duration { return time.Since(t) }'; do \
		printf '%s\n' "$$clockcode" | grep -qxF "$$want" || { \
			echo "internal/timing/clock.go no longer reads '$$want'."; \
			echo "TIME-10: durations and timeouts are measured on the monotonic reading time.Now carries and time.Since uses;"; \
			echo "a test cannot step the wall clock under a reading, so this rule is what holds it (#980)"; fail=1; }; \
	done; \
	wallcmp=$$(grep -rInE --include='*_test.go' $(NOT_REPOSITORY_CONTENT) \
		-e 'time\.After\([0-9]|context\.WithTimeout\([^)]*, *[0-9]+ *\* *time\.|time\.NewTimer\([0-9]' \
		-e 'context\.WithTimeout\(context\.[A-Za-z]+\(\), *[0-9]+ *\* *time\.|context\.WithTimeout\(t\.Context\(\), *[0-9]+ *\* *time\.' \
		-e 'time\.Now\(\)\.Add\([0-9]' -e 'SettleTicks\([0-9]' . \
		| grep -vE '^\./internal/(live|timing)/' \
		| sed -E 's|^\./||; s|^([^:]*):[0-9]+:[[:space:]]*|\1: |' \
		| awk 'FNR==NR { if ($$0 !~ /^#/ && $$0 != "") keep[$$0]++; next } \
			{ if (keep[$$0] > 0) keep[$$0]--; else print "NEW " $$0 } \
			END { for (l in keep) for (i = 0; i < keep[l]; i++) print "GONE " l }' hack/wallclock-allowlist.txt - | LC_ALL=C sort); \
	wallnew=$$(printf '%s\n' "$$wallcmp" | sed -n 's/^NEW //p'); \
	[ -z "$$wallnew" ] || { \
		echo "a unit test waits on a literal wall-clock duration (#1902, #1433); these lines are in no entry of hack/wallclock-allowlist.txt."; \
		echo "A wait for something that should come takes testsupport.WaitCap(t); a deadline the test needs to run out is added to the list, and graded in the PR that adds it:"; \
		echo "$$wallnew"; fail=1; }; \
	wallgone=$$(printf '%s\n' "$$wallcmp" | sed -n 's/^GONE //p'); \
	[ -z "$$wallgone" ] || { \
		echo "hack/wallclock-allowlist.txt pins lines no *_test.go holds any more (#1902): a line was edited or removed. Update or strike the entry:"; \
		echo "$$wallgone"; fail=1; }; \
	declared=$$(grep -ohE '^(\| *[A-Z][A-Z0-9]{1,7}-[0-9]{1,4} *\| *P[0-9]|- \*\*[A-Z][A-Z0-9]{1,7}-[0-9]{1,4})' REQUIREMENTS.md \
		| grep -oE '[A-Z][A-Z0-9]{1,7}-[0-9]{1,4}' | sort -u); \
	anchored=$$(grep -rhoE '\b[A-Z][A-Z0-9]{1,7}-[0-9]{1,4}\b' --include='*.go' --include='*.cue' \
		$(NOT_REPOSITORY_CONTENT) . | sort -u); \
	unbuilt=$$(printf '%s\n' "$$declared" | grep -vxF "$$anchored" | grep -v '^$$' || true); \
	listed=$$(sed -n '/BEGIN UNBUILT/,/END UNBUILT/p' REQUIREMENTS.md \
		| grep -oE '[A-Z][A-Z0-9]{1,7}-[0-9]{1,4}' | sort -u); \
	anchoredNow=$$(printf '%s\n' "$$listed" | grep -vxF "$$unbuilt" | grep -v '^$$' || true); \
	[ -z "$$anchoredNow" ] || { \
		echo "REQUIREMENTS.md says these IDs appear in no .go or .cue file, and the tree now names them (#260)."; \
		echo "Strike them from its 'Requirement IDs with no code anchor' block:"; \
		echo "$$anchoredNow"; fail=1; }; \
	unlisted=$$(printf '%s\n' "$$unbuilt" | grep -vxF "$$listed" | grep -v '^$$' || true); \
	[ -z "$$unlisted" ] || { \
		echo "these IDs are declared in REQUIREMENTS.md and appear in no .go or .cue file (#260)."; \
		echo "Add them to its 'Requirement IDs with no code anchor' block, one line per family:"; \
		echo "$$unlisted"; fail=1; }; \
	pkgs=$$(for d in internal/*/; do ls "$$d"*.go >/dev/null 2>&1 && basename "$$d"; done | sort); \
	units=$$(grep -E '^\| `internal/' docs/architecture.md | cut -d'|' -f2 | grep -oE '`[^`]+`' \
		| tr -d '`' | sed 's|^internal/||' | sort -u); \
	unrowed=$$(printf '%s\n' "$$pkgs" | grep -vxF "$$units" | grep -v '^$$' || true); \
	[ -z "$$unrowed" ] || { \
		echo "docs/architecture.md's build-unit table (Code organisation) has no row for these packages under internal/."; \
		echo "Add one saying what each implements and depends on:"; \
		echo "$$unrowed"; fail=1; }; \
	gone=$$(printf '%s\n' "$$units" | grep -vxF "$$pkgs" | grep -v '^$$' || true); \
	[ -z "$$gone" ] || { \
		echo "docs/architecture.md's build-unit table names packages internal/ no longer has; strike their rows:"; \
		echo "$$gone"; fail=1; }; \
	exit $$fail

## doc-refs: every commit, branch and tag a tracked Markdown file cites is
## reachable from a ref on origin or upstream, and a record's dead one is named in
## docs/internal/README.md's dead-reference table (hack/docrefs/docrefs.py says
## why each half). The one target here that needs the network: it fetches both
## remotes' branch, tag and pull-request heads into a namespace of its own and
## deletes it after. Skipped, saying so, from a `git archive` copy and under
## GitHub Actions, whose shallow checkout resolves nothing and which cannot read
## the private upstream.
doc-refs:
	python3 -m unittest discover -s hack/docrefs -p 'test_*.py'
	python3 hack/docrefs/docrefs.py

## prbody-check: the PR-body script's tests, against PR #211's body as it merged
## and two current ones. The script itself runs on a body before `gh pr create`
## (hack/prbody/prbody.py says how); a PR does not exist when `check` runs.
prbody-check:
	python3 -m unittest discover -s hack/prbody -p 'test_*.py'

## conformance-verdict-check: the fail-closed Apple and DASH-IF report parsers'
## stdlib tests, plus the gate that every committed MPD golden has a recorded
## DASH-IF verdict for its current bytes (#181; `make dashif-check` itself needs
## Docker and stays out of `check`).
conformance-verdict-check:
	python3 -m unittest discover -s hack/conformance -p 'test_*.py'

## tsfeed-check: duration scaling and RTP framing/loss/reorder state, stdlib only.
tsfeed-check:
	python3 -m unittest discover -s hack/tsfeed -p 'test_*.py'

## slowdisk-check: the #2267 slow-disk rig's own logic (refusals, the scope, the device's teardown
## with fake tools, the parsing and the analysis), stdlib only. The rig itself runs on Linux.
slowdisk-check:
	python3 -m unittest discover -s hack/slowdisk -p 'test_*.py'

## fieldtrial-check: the #475 field-trial rig (relay loop, sampler, portal server and freeze), stdlib
## Python, and the trial specs (#2554), which trialspec.py reads through the cue hack/tools pins;
## the first `cue version` compiles it once, before the classes run at once.
## Its tests wait on real subprocesses and timers, so each TestCase class runs in
## its own process, all at once. A discovery that names no test class of its own
## (an import error) fails here rather than running nothing.
fieldtrial-check:
	$(GO_TOOL) cue version >/dev/null
	cd hack/fieldtrial && classes=$$(python3 -c 'import unittest as u; \
		f = lambda s: [n for t in s for n in f(t)] if isinstance(s, u.TestSuite) else [type(s).__module__ + "." + type(s).__name__]; \
		n = sorted(set(f(u.defaultTestLoader.discover(".", "test_*.py")))); \
		assert n and not any(x.startswith("unittest.") for x in n), n; print("\n".join(n))') && \
	echo "$$classes" | xargs -P 0 -n 1 python3 -m unittest

## viewer-check: hack/viewer's proxy (#1504), stdlib only, and its page logic,
## viewer.test.mjs, under Node with no npm (#1813); player-driver-check runs it too.
## No lane plays the viewer page in a browser: viewer.test.mjs, against stubs, is
## its logic's only coverage (#1630). hack/player's four Node tests, the verdicts
## drive.mjs judges a player by, its --page viewer helpers and the probe both pages
## load (#2420), need no npm either and run here too (#1630).
viewer-check:
	@command -v node >/dev/null || { echo "make viewer-check needs Node 18 or later (node --test)"; exit 1; }
	@test -n "$(VIEWER_TESTS)" || { echo "make viewer-check found no hack/viewer/*.test.mjs; a bare node --test would test the whole tree"; exit 1; }
	node --test $(VIEWER_TESTS) hack/player/assertions.test.mjs hack/player/drive.test.mjs hack/player/index.test.mjs hack/player/probe.test.mjs
	python3 -m unittest discover -s hack/viewer -p 'test_*.py'

VIEWER_TESTS = $(wildcard hack/viewer/*.test.mjs)

## promql-check: every query the console's trend routes send, parsed by
## Prometheus's own parser, and its labels against the ones the registry exports
## (#1645). It is a module of its own, hack/tools, which `go test ./...` does not
## enter; what it reads is a golden internal/monitor's tests keep in step. That
## file is outside its module, where Go's test cache does not look for a change,
## so -count=1: without it a stale pass answers for a query that no longer parses.
promql-check:
	cd hack/tools && go vet ./... && go test -count=1 ./...

## alerts-test: evaluate deploy/alerts.yaml against the cases in
## deploy/alerts_test.yaml with promtool (#394). internal/monitor/alerts_test.go
## checks that every rule names a real series and a real runbook section, and
## evaluates nothing, so a rule whose arithmetic is wrong — `> 1` where
## increase() extrapolates one step to 1.03, a dropped `offset`, a missing
## `for:` — passes every other target here. This is the one that reads the
## numbers. It is last in `check` so that it hides nothing, and its failure is
## promtool's own list of the cases that broke.
##
## promtool is built from the pinned Prometheus module and reused, and nothing
## enters this repository's go.mod. Not `go run .../cmd/promtool@version`: every
## Prometheus 3.x go.mod up to v0.315.0 carried `exclude` directives or a `replace`,
## which the Go command refuses for pkg@version, and a later one may again. So the downloaded module is
## built as its own main module, its dependencies verified against its own
## go.sum and the checksum database. GOWORK=off because it ships a go.work
## naming nested modules its zip does not carry; -mod=readonly so that a
## GOFLAGS=-mod=mod cannot try to write the read-only module cache. Not Docker
## and not a downloaded release binary: either would put a second tool beside
## the Go toolchain between a clean clone and a green `check`.
##
## The binary lives once per user, outside the repository, in GOPATH's first
## entry beside the module cache and named by its version, because agent
## worktrees come and go and each would otherwise pay the build again: 394 s on
## 2026-09-28 with nothing cached, most of it fetching about 250 modules. There
## rather than beside GOCACHE, which is often pointed at a throwaway directory;
## and neither `go clean -cache` nor `go clean -modcache` removes it. Delete it
## to force a rebuild. It is built under a temporary name and renamed into
## place, so two worktrees running `check` at once never execute half a binary.
## Moving PROMTOOL_VERSION moves the path, so a bump builds afresh.
PROMTOOL_VERSION = v0.317.0
PROMTOOL = $(firstword $(subst :, ,$(shell go env GOPATH)))/pkg/open-origin-tools/promtool-$(PROMTOOL_VERSION)

alerts-test:
	@test -x $(PROMTOOL) || { \
		echo "alerts-test: building promtool $(PROMTOOL_VERSION) into $(PROMTOOL), once per user"; \
		go mod download github.com/prometheus/prometheus@$(PROMTOOL_VERSION) && \
		dir=$$(go list -m -f '{{.Dir}}' github.com/prometheus/prometheus@$(PROMTOOL_VERSION)) && \
		mkdir -p $(dir $(PROMTOOL)) && \
		GOWORK=off go -C "$$dir" build -mod=readonly -o $(PROMTOOL).$$$$ ./cmd/promtool && \
		mv -f $(PROMTOOL).$$$$ $(PROMTOOL); }
	$(PROMTOOL) test rules deploy/alerts_test.yaml

## handover-facts: print the reproducible state after both verification gates.
handover-facts: check oracle-check
	@printf 'sha: '; git rev-parse HEAD
	@printf 'tree: '; test -z "$$(git status --short)" && echo clean || git status --short
	@printf 'freeze: '; grep -m1 -E '[0-9]+ frozen' docs/internal/interface-freeze.md
	@echo 'check: green'
	@echo 'oracle-check: green and current'

# LIVE_WITH_SKIP_SUMMARY runs the go test command line $(1) for `live` and
# `live-player` (#1621): it echoes and streams the run as before, then lists
# every `--- SKIP` with the last line its test logged (t.Skip's reason; the
# teardown sweep's lines, logged by a cleanup after a lane that ran then
# skipped, are passed over), and exits with go test's own status. No pipefail
# is set, so that status crosses the pipe through a file. No listed line starts
# with `--- SKIP`, so a count of those lines over the output still counts each
# skip once. The trap removes the log on any exit, an interrupt included, and
# the echo is printf's, so dash's echo does not read backslashes in $(1).
LIVE_SKIP_SUMMARY_AWK = \
	/^=== (RUN|CONT|NAME) / { cur = $$3; if ($$2 == "RUN") why[cur] = ""; keep = 0; next }; \
	/^ *--- SKIP: / { n++; who[n] = $$3; said[n] = why[$$3]; keep = 0; next }; \
	/^ *--- / { keep = 0; next }; \
	/^    [^ ]/ && /\.go:[0-9]+: / { keep = !($$2 == "teardown" && $$3 ~ /^sweep/); if (keep) why[cur] = substr($$0, 5); next }; \
	/^        [^ ]/ && keep { sub(/^ +/, ""); why[cur] = why[cur] " " $$0; next }; \
	{ keep = 0 }; \
	END { if (n) { printf "make %s: %d skipped\n", target, n; \
		for (i = 1; i <= n; i++) printf "  %s: %s\n", who[i], (said[i] == "" ? "(no reason logged)" : said[i]) } }
define LIVE_WITH_SKIP_SUMMARY
@printf '%s\n' '$(subst ','\'',$(1))'
@log=$$(mktemp "$${TMPDIR:-/tmp}/open-origin-$@.XXXXXX") || exit 1; \
	trap 'rm -f "$$log" "$$log.status"' EXIT; trap 'exit 130' INT; trap 'exit 143' TERM; \
	{ $(1) 2>&1; echo $$? >"$$log.status"; } | tee "$$log"; \
	awk -v target='$@' '$(LIVE_SKIP_SUMMARY_AWK)' "$$log"; \
	exit "$$(cat "$$log.status")"
endef

## live: run the evidence-driven live scenarios with repository-built code.
## NEEDS FFMPEG. It is intentionally outside check.
live: build
	@command -v ffmpeg >/dev/null || { echo "make live needs ffmpeg"; exit 1; }
	@ffmpeg -hide_banner -protocols 2>/dev/null | grep -qw srt || echo "WARNING: this ffmpeg has no srt protocol, so every SRT row will fail; that red is the rig, not the node"
	@command -v python3 >/dev/null || { echo "make live needs python3"; exit 1; }
	@case "$(LIVE_TIMEOUT_SECONDS)" in ''|*[!0-9]*|0) echo "LIVE_TIMEOUT_SECONDS must be a positive integer"; exit 2;; esac
	$(call LIVE_WITH_SKIP_SUMMARY,OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPEAT=$(LIVE_REPEAT) \
		LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_CORRUPTION_SECONDS=$(LIVE_CORRUPTION_SECONDS) \
		go test -tags live -count=1 -v -timeout $(LIVE_TIMEOUT_SECONDS)s -parallel $(LIVE_PARALLEL) ./internal/live $(GO_TEST_RUN))

## live-senders: the transport matrix over every sender that can carry each
## transport (#273) — ffmpeg, GStreamer, tsduck, and ffmpeg with the B-frame
## encode tsduck's feed is generated with (#297) — with the loss and the
## encoder-restart scenarios repeated LIVE_SENDER_REPEATS times, because #271's
## seam overlap showed about one run in ten. Plain `live` runs the same matrix
## with ffmpeg and ffmpeg-bframes, once. A sender whose tool or a plugin it
## needs is absent is skipped by name; a cell no sender can carry is skipped with the reason
## (internal/live/senders_test.go). Every run appends each sender's version to
## $(LIVE_REPORT_DIR)/sender-versions.txt, and every report names its sender.
##
## tsduck encodes nothing: it paces a ten-minute transport stream per coded
## size, generated here once by ffmpeg at a constant mux rate so that tsduck's
## regulate plugin paces it evenly. Generated, not committed, and not a looped
## capture, which rewinds its timestamps every lap.
live-senders: build $(LIVE_SENDER_FEEDS)/feed-640x360.ts $(LIVE_SENDER_FEEDS)/feed-1280x720.ts
	@command -v ffmpeg >/dev/null || { echo "make live-senders needs ffmpeg"; exit 1; }
	@ffmpeg -hide_banner -protocols 2>/dev/null | grep -qw srt || echo "WARNING: this ffmpeg has no srt protocol, so every SRT row will fail; that red is the rig, not the node"
	@mkdir -p $(LIVE_REPORT_DIR) && rm -f $(LIVE_REPORT_DIR)/sender-versions.txt
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		LIVE_SENDERS=$(LIVE_SENDERS) LIVE_SENDER_REPEATS=$(LIVE_SENDER_REPEATS) \
		LIVE_SENDER_FEEDS=$(LIVE_SENDER_FEEDS) \
		go test -tags live -count=1 -v -timeout $(LIVE_SENDERS_TIMEOUT_SECONDS)s -parallel $(LIVE_PARALLEL) \
		./internal/live -run '$(if $(value RUN),$(value RUN),$(LIVE_MATRIX_RUN))'
	@cat $(LIVE_REPORT_DIR)/sender-versions.txt 2>/dev/null || true

$(LIVE_SENDER_FEEDS)/feed-%.ts:
	@mkdir -p $(@D)
	ffmpeg -hide_banner -loglevel error -y \
		-f lavfi -i testsrc2=size=$*:rate=25 -f lavfi -i sine=frequency=1000:sample_rate=48000 \
		-t 600 -map 0:v -map 1:a -pix_fmt yuv420p \
		-c:v libx264 -preset veryfast -b:v 1400k -maxrate 1400k -bufsize 1400k -g 50 -keyint_min 50 -sc_threshold 0 \
		-c:a aac -b:a 128k -ac 1 -f mpegts -muxrate 2000k $@.tmp && mv $@.tmp $@

## tls-acme-live: MON-8 (c) end to end — a node with `mode: "acme"` obtains a
## certificate from a letsencrypt/pebble instance this lane starts, serves the
## ladder's multivariant playlist over it, exports its expiry, and is restarted
## to prove the CA hears nothing the second time.
##
## NEEDS PEBBLE. Deliberately not a `tool` directive in go.mod: pebble's graph
## would then land in every `go list` a reviewer runs against NFR-9, which is
## the review this dependency exists to survive. It is outside `check` for the
## reason `live` is, and outside `live` too — it talks to a CA, even a local
## one, and a lane that runs itself whenever a binary happens to be installed is
## a lane whose absence from a run is invisible.
tls-acme-live: build
	@command -v pebble >/dev/null || { echo "make tls-acme-live needs pebble:"; 		echo "  go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest"; 		echo "  and put $$(go env GOPATH)/bin on PATH"; exit 1; }
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin TLS_ACME=1 \
		go test -tags live -count=1 -v -timeout 300s ./internal/live \
		-run '^TestAnAcmeListenerObtainsACertificateOnceAndServesTheLadderOverTLS$$'

## live-corruption-soak: scale every committed malformed-stream phase across a
## real soak window (7200s by default), preserving clean recovery phases at
## both ends. The Go deadline follows the same knob plus a five-minute margin,
## so a requested multi-hour run is not killed by go test's 10-minute default.
live-corruption-soak: build
	@command -v ffmpeg >/dev/null || { echo "make live-corruption-soak needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-corruption-soak needs python3"; exit 1; }
	@case "$(LIVE_CORRUPTION_SOAK_SECONDS)" in ''|*[!0-9]*|0) echo "LIVE_CORRUPTION_SOAK_SECONDS must be a positive integer"; exit 2;; esac
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		LIVE_CORRUPTION_SECONDS=$(LIVE_CORRUPTION_SOAK_SECONDS) \
		go test -tags live -count=1 -v -timeout $$(( $(LIVE_CORRUPTION_SOAK_SECONDS) + 300 ))s ./internal/live \
		-run '^TestACommittedCorruptionPlanNeverRestartsTheChannel$$'

## filler-soak: the always-on channel under periodic input loss for
## FILLER_SOAK_SECONDS (default 7200s, the milestone's own criterion), with RSS
## and goroutine count sampled once a second by hack/tsfeed/sample.py and both
## asserted flat at the end. The channel loses and regains its input on a cycle
## that crosses the loss timeout on the way down and the hysteresis on the way
## up, so every cycle is a whole live -> filler -> live transit; a run that
## produced fewer spans than cycles, or more, fails.
##
## NEEDS FFMPEG and Python 3. Outside `make check` and outside default
## `make live` for the reason every long lane here is: a two-hour default is a
## lane nobody runs. go test's deadline follows the knob plus five minutes.
filler-soak: build
	@command -v ffmpeg >/dev/null || { echo "make filler-soak needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make filler-soak needs python3"; exit 1; }
	@case "$(FILLER_SOAK_SECONDS)" in ''|*[!0-9]*|0) echo "FILLER_SOAK_SECONDS must be a positive integer"; exit 2;; esac
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		FILLER_SOAK=1 FILLER_SOAK_SECONDS=$(FILLER_SOAK_SECONDS) \
		go test -tags live -count=1 -v -timeout $$(( $(FILLER_SOAK_SECONDS) + 300 ))s ./internal/live \
		-run '^TestAFillerChannelSoaksThroughPeriodicLoss$$'

## contribution-soak: two whole nodes behind one CMAF-Ingest encoder for
## CONTRIBUTION_SOAK_SECONDS (default 1800s -- the criterion's thirty minutes),
## with every {configID, track, number} both of them list compared by digest as
## it passes through the window. It is the measurement HA-4's "byte-identical by
## construction" is owed and the precursor to PKG-15's frozen-time box diff.
## It is HA-7's clear-text precursor, not its gate: listed segments compared by
## SHA-256 on cmaf-ingest-tfdt. The gate (a frozen-time media-box diff, PKG-15, in
## CI plus soak) is Milestone HA's and stays unbuilt.
##
## Needs neither ffmpeg nor Python: the encoder is hack/cmafposter over the
## committed fixture, which is what makes the two nodes' input the same bytes by
## construction rather than two captures that agree. Outside `make check` and
## outside default `make live` for the reason every long lane here is -- the
## in-suite lane beside it (TestTwoNodesFedByOneEncoderServeByteIdenticalSegments)
## proves the mechanism in a minute, and this one holds it for half an hour.
## go test's deadline follows the knob plus ten minutes, which is the two nodes'
## own startup and teardown with room.
contribution-soak: build
	@case "$(CONTRIBUTION_SOAK_SECONDS)" in ''|*[!0-9]*|0) echo "CONTRIBUTION_SOAK_SECONDS must be a positive integer"; exit 2;; esac
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		CONTRIBUTION_SOAK=1 CONTRIBUTION_SOAK_SECONDS=$(CONTRIBUTION_SOAK_SECONDS) \
		go test -tags live -count=1 -v -parallel 1 \
		-timeout $$(( $(CONTRIBUTION_SOAK_SECONDS) + 600 ))s ./internal/live \
		-run '^TestTwoNodesStayByteIdenticalForTheWholeWindow$$'

## scale-soak: twenty channels from a configuration generated in Go, fed by one
## ffmpeg fanned out with hack/tsfeed/legrelay.py, for SCALE_SOAK_SECONDS
## (default 10800s -- three hours; see the knob for why that does not meet OPS-3
## and what does). Three of the twenty lose and regain their input on the
## filler lane's own cycle and one adopts a new format mid-run, while RSS,
## goroutines and open file descriptors are sampled once a second and all three
## asserted flat. The node-wide refusal gate comes from the harness's teardown
## sweep, which scrapes /metrics with no channel filter.
##
## NEEDS FFMPEG and Python 3. Outside `make check` and outside default
## `make live`: its default window is a lane nobody runs by accident, and it
## appears in no CI configuration. go test's deadline follows the knob plus
## SCALE_SOAK_OVERHEAD_SECONDS, which is every phase the lane runs outside the
## window and is held against those phases' own durations by `make check`.
scale-soak: build
	@command -v ffmpeg >/dev/null || { echo "make scale-soak needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make scale-soak needs python3"; exit 1; }
	@case "$(SCALE_SOAK_SECONDS)" in ''|*[!0-9]*|0) echo "SCALE_SOAK_SECONDS must be a positive integer"; exit 2;; esac
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		SCALE_SOAK=1 SCALE_SOAK_SECONDS=$(SCALE_SOAK_SECONDS) \
		go test -tags live -count=1 -v -timeout $$(( $(SCALE_SOAK_SECONDS) + $(SCALE_SOAK_OVERHEAD_SECONDS) ))s ./internal/live \
		-run '^TestTwentyChannelsSoakThroughChurnAndAFormatAdoption$$'

## scale-load: fifty channels -- the shipped maxChannels default -- started at
## once and asserted LIVE with every declared track producing inside the bound
## the scenario states, then a fifty-first offered by SIGHUP and asserted
## refused `over_budget` with its {weight, used, budget}, with the fifty already
## running untouched in the reapply's plan. Per-channel CPU and RSS are recorded
## into LIVE_REPORT_DIR beside node.log, feed.log and the sampler's series;
## task #147 calibrates internal/hub/cost.go's weights from them, so run it on
## the machine whose numbers you mean to keep.
##
## NEEDS FFMPEG and Python 3. Outside `make check` and outside default
## `make live`.
scale-load: build
	@command -v ffmpeg >/dev/null || { echo "make scale-load needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make scale-load needs python3"; exit 1; }
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		SCALE_LOAD=1 \
		go test -tags live -count=1 -v -timeout $(SCALE_LOAD_TIMEOUT_SECONDS)s ./internal/live \
		-run '^TestFiftyChannelsAreAdmittedAndTheFiftyFirstIsRefusedOverBudget$$'

## calibrate-weights: one arm of the per-input calibration sitting (OPS-1,
## FR-12) — CALIBRATE_TRANSPORT (udp, srt, ertmp, cmaf-ingest, hls-pull) at
## CALIBRATE_CHANNELS channels, settled and then measured over a window from
## outside the node. Per-channel CPU and RSS land in LIVE_REPORT_DIR beside
## node.log and feed.log; internal/hub/cost.go's per-input terms are the slopes
## between an arm's two channel counts, as ratios against the udp arm's.
##
## One arm per invocation on purpose: two arms in one process would share an
## RSS, and the arms of a sitting have to be comparable. Run them one at a
## time on the machine whose numbers you mean to keep, and run nothing else on
## it while they run.
##
## CALIBRATE_THUMBNAILS=1 declares `thumbnails: true` on every channel, and
## writes the image playlist's least window, 94s (#1162). CALIBRATE_WINDOW sets
## every channel's window instead. The image track's term (#485) is
## (thumbnails slope − udp slope, both arms at CALIBRATE_WINDOW=94s) ÷ the slope
## of the udp arm with no CALIBRATE_WINDOW (20s), the unit every term is a
## ratio of (internal/hub/cost.go, weightThumbnails).
##
## NEEDS FFMPEG. Outside `make check` and outside `make live`.
calibrate-weights: build
	@command -v ffmpeg >/dev/null || { echo "make calibrate-weights needs ffmpeg"; exit 1; }
	@case "$(CALIBRATE_CHANNELS)" in ''|*[!0-9]*|0) echo "CALIBRATE_CHANNELS must be a positive integer"; exit 2;; esac
	@case "$(CALIBRATE_TRANSPORT)" in udp|srt|ertmp|cmaf-ingest|hls-pull) ;; *) echo "CALIBRATE_TRANSPORT must be one of udp srt ertmp cmaf-ingest hls-pull"; exit 2;; esac
	@case "$(CALIBRATE_THUMBNAILS)" in ''|0|1) ;; *) echo "CALIBRATE_THUMBNAILS must be 0 or 1"; exit 2;; esac
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		CALIBRATE=1 CALIBRATE_TRANSPORT=$(CALIBRATE_TRANSPORT) CALIBRATE_CHANNELS=$(CALIBRATE_CHANNELS) \
		CALIBRATE_THUMBNAILS=$(CALIBRATE_THUMBNAILS) \
		go test -tags live -count=1 -v -timeout $(CALIBRATE_TIMEOUT_SECONDS)s ./internal/live \
		-run '^TestThePerChannelCostOfOneTransport$$'

## live-diagnose: cut the `hi` leg of a `ladder` channel for twelve seconds and
## check every position the channel could not fill was advertised EXT-X-GAP —
## and none it could fill was. A regression guard (its history as a
## characterization target is in the runbook). NEEDS FFMPEG.
## LIVE_DIAG_DURATION shortens it; the recovery phase has to outlast the
## channel's window or the test says so and stops.
live-diagnose: build
	@command -v ffmpeg >/dev/null || { echo "make live-diagnose needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-diagnose needs python3"; exit 1; }
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_DIAGNOSE=1 \
		LIVE_DIAG_DURATION=$(LIVE_DIAG_DURATION) \
		go test -tags live -count=1 -v ./internal/live \
		-run '^TestReproducesOpenEveryPositionMarkedFinding$$'

## console-check: the operator console's JS tests under Node, with no npm and
## no browser. make expands the file list, so Node gets names rather than a
## glob (which needs Node 21) and Node 18 runs them; a new *.test.mjs is in.
## app/package.json says the .js files are ES modules, which a Node without
## module detection (before 20.19 and 22.12) would otherwise load as CommonJS;
## it is not embedded and names no dependency.
console-check:
	@command -v node >/dev/null || { echo "make console-check needs Node 18 or later (node --test)"; exit 1; }
	@test -n "$(CONSOLE_TESTS)" || { echo "make console-check found no internal/monitor/ui/app/*.test.mjs; a bare node --test would test the whole tree"; exit 1; }
	node --test $(CONSOLE_TESTS)

CONSOLE_TESTS = $(wildcard internal/monitor/ui/app/*.test.mjs)

## player-driver-check: hack/player's assertion state machine and Safari
## WebDriver client, and hack/viewer's page logic, without a browser. NEEDS Node/npm/hack/player/node_modules
## (npm ci --prefix hack/player); it never launches Chrome or Safari.
## Two discovery forms on purpose: unittest discovers the directory (-s),
## node --test takes a quoted glob — the reasons are in the runbook.
player-driver-check:
	@command -v node >/dev/null || { echo "make player-driver-check needs Node; see hack/player/README.md"; exit 1; }
	@command -v npm >/dev/null || { echo "make player-driver-check needs npm; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node --test 'hack/player/*.test.mjs' 'hack/viewer/*.test.mjs'
	python3 -m unittest discover -s hack/player -p 'test_*.py'

## player-check: drive real Chrome through one scenario against an origin the
## operator already started (hack/player/README.md, "Running it"). NEEDS
## Node/hack/player/node_modules and a system-installed Google Chrome;
## drive.mjs refuses loudly, by name, if Chrome is not there (never Playwright's
## bundled Chromium — see .npmrc). Absent PLAYER_CONTROL the control scenarios
## report blocked-not-failed, never a false pass.
player-check:
	@command -v node >/dev/null || { echo "make player-check needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node hack/player/drive.mjs --base-url $(PLAYER_PAGE) --origin $(PLAYER_ORIGIN) --channel $(CHANNEL) \
		--scenario $(PLAYER_SCENARIO) --repeat $(PLAYER_REPEAT) \
		$(if $(PLAYER_CONTROL),--control $(PLAYER_CONTROL),)

## player-diagnose: the same driver invocation as player-check, but
## --expect-verdict makes the *expected* ledger verdict the success condition,
## so a known-failing scenario that unexpectedly starts passing fails this
## target loudly instead of silently reading as green. Run it with
## PLAYER_CONTROL pointed at a running --control endpoint and read what it
## measures. (The kill-rendition ledger contradiction this resolved is in the
## runbook.)
player-diagnose:
	@command -v node >/dev/null || { echo "make player-diagnose needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	node hack/player/drive.mjs --base-url $(PLAYER_PAGE) --origin $(PLAYER_ORIGIN) --channel $(CHANNEL) \
		--scenario $(PLAYER_SCENARIO) --repeat $(PLAYER_REPEAT) \
		$(if $(PLAYER_CONTROL),--control $(PLAYER_CONTROL),) \
		--expect-verdict measured-not-passed

## safari-check: Safari's native HLS engine, via Apple's own WebDriver, over an
## origin the operator already started. NEEDS python3 only — drive-safari.py
## resolves safaridriver itself and fails loudly, by name, with
## `safaridriver --enable` when Safari Automation has not been granted.
safari-check:
	@command -v python3 >/dev/null || { echo "make safari-check needs python3"; exit 1; }
	python3 hack/player/drive-safari.py --base-url $(PLAYER_PAGE) --origin $(PLAYER_ORIGIN) --channel $(CHANNEL)

LIVE_PLAYER_RUN = $(if $(value RUN),$(value RUN),^TestPlayers)

## live-player: the composed live+player lane — internal/live/player_live_test.go
## starts a real "ladder" channel, hack/player/serve.py, and this test
## package's own --control server, then drives real Chrome through drive.mjs.
## NEEDS FFMPEG, Python 3, and Node/hack/player/node_modules; the Go tests
## themselves also skip, never silently, if Node or node_modules is missing.
## Not part of default `make live` — LIVE_PLAYER=1 turns TestPlayers* on. Runs
## sequentially with its own -timeout for Chrome's sake, not the product's
## (measurements in the runbook).
live-player: build
	@command -v ffmpeg >/dev/null || { echo "make live-player needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-player needs python3"; exit 1; }
	@command -v node >/dev/null || { echo "make live-player needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	$(call LIVE_WITH_SKIP_SUMMARY,OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_PLAYER=1 \
		go test -tags live -count=1 -v -parallel $(LIVE_PLAYER_PARALLEL) -timeout $(LIVE_PLAYER_TIMEOUT) ./internal/live \
		-run '$(LIVE_PLAYER_RUN)')

## live-player-diagnose: measure the pinned dead-rendition scenario through the
## one committed --control server, and retain the evidence. Same prerequisites
## as live-player. --expect-verdict measured-not-passed is baked in, so this
## target goes red if the scenario ever starts passing.
live-player-diagnose: build
	@command -v ffmpeg >/dev/null || { echo "make live-player-diagnose needs ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "make live-player-diagnose needs python3"; exit 1; }
	@command -v node >/dev/null || { echo "make live-player-diagnose needs Node; see hack/player/README.md"; exit 1; }
	@test -d hack/player/node_modules || { echo "hack/player/node_modules is missing; run: npm ci --prefix hack/player"; exit 1; }
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) LIVE_PLAYER=1 LIVE_PLAYER_DIAGNOSE=1 \
		go test -tags live -count=1 -v -timeout $(LIVE_PLAYER_TIMEOUT) ./internal/live \
		-run '^TestPlayersKillRenditionAgainstTheKnownFinding$$'

## macos-check: one composed macOS-only report — Darwin multicast, the live
## harness, Apple's mediastreamvalidator + hlsreport, Chrome and Safari player
## drivers, and an RSS/goroutine sample, written to a dated Markdown report
## plus raw evidence under MACOS_REPORT_DIR. See hack/macos/README.md.
##
## hack/macos/run-verification.sh is a prerequisite checker ONLY — the Go test
## owns the long-lived harness and invokes every child against it.
##
## NEVER run a target with a `build` prerequisite (build, live, live-player,
## check, ...) while the harness is up: a rebuild underneath a running node
## corrupts the run. conformance, hlsreport, the drivers and
## player-driver-check have no build prerequisite, which is what makes them
## safe children; this target depends on build exactly once, up front.
##
## NEEDS macOS, mediastreamvalidator, hlsreport, safaridriver, ffmpeg,
## Node/npm/hack/player/node_modules, and Google Chrome — run-verification.sh
## checks every one by name. MANUAL: expect a long run.
macos-check: build
	./hack/macos/run-verification.sh
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin MACOS_REPORT_DIR=$(MACOS_REPORT_DIR) MACOS_CHECK=1 \
		MSV_TIMEOUT=$(MSV_TIMEOUT) \
		go test -tags 'live darwin' -count=1 -v -timeout 30m ./internal/live \
		-run '^TestMacOSVerification$$'

## macos-soak: the same composed report, held open for MACOS_SOAK_SECONDS
## (default 7200s, the plan's own soak criterion). Real Chrome+hls.js runs
## concurrently with the validator. go test's own -timeout derives from the
## knob plus a 30-minute margin. The recipe sets MSV_TIMEOUT itself, so a
## command-line MSV_TIMEOUT would be silently discarded — it is refused by
## name instead (the full story is in the runbook):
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
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin MACOS_REPORT_DIR=$(MACOS_REPORT_DIR) MACOS_SOAK=1 \
		MSV_TIMEOUT=$(MACOS_SOAK_SECONDS) \
		go test -tags 'live darwin' -count=1 -v -timeout $$(( $(MACOS_SOAK_SECONDS) + 1800 ))s ./internal/live \
		-run '^TestTheMacOSSoakRunsTheComposedVerificationForTheRequestedWindow$$'

## lint: vet plus the pinned golangci-lint. golangci-lint's own cache is one per
## user, shared by every checkout on the machine, and it replays findings cached
## under another checkout's paths as this one's: a clean tree went red with four
## issues, every one in another tree. So the cache lives in the checkout unless
## GOLANGCI_LINT_CACHE says otherwise.
lint:
	go vet ./...
	GOLANGCI_LINT_CACHE=$${GOLANGCI_LINT_CACHE:-$(CURDIR)/.lintcache} $(GO_TOOL) golangci-lint run --allow-serial-runners

## vulncheck: govulncheck over the module, from the x/vuln hack/tools/go.mod pins
## as a tool. Reachability-based: it fails only on a vulnerability this module's
## own code calls, in a dependency or in the Go standard library, and reports
## the rest. It reads the vulnerability database at run time, so unchanged code
## goes red on a CVE disclosed overnight — which is why it is not in `check`
## and runs in its own workflow, on every push and pull request and on weekday
## mornings (.github/workflows/govulncheck.yml). The govulncheck half of OPS-4.
vulncheck:
	$(GO_TOOL) govulncheck ./...

## vet-tags: type-check the files `check` would otherwise never compile.
##
## The files in internal/live behind `//go:build live` (one of them behind
## `live && darwin`) are what this checks. (Count them with an anchored pattern —
## `grep -lE '^//go:build live' internal/live/*.go`. An unanchored grep for the
## string matches prose in the comments too, and has produced a wrong number
## here twice.) `go build`, `go test` and `go vet ./...`
## all skip them, so an edit to a live lane that does not compile passes every
## gate a contributor runs and surfaces only in `make live` or
## `make macos-check` — lanes that take minutes, need a node and ffmpeg, and
## serialise on one machine. That is a slow way to learn about a typo (#126).
##
## vet does the whole job here: it type-checks without running anything, needs
## no node and binds no port. The second line is the darwin-only file, which a
## Linux runner cannot build for its own GOOS but can cross-check, because the
## toolchain ships every platform's standard library. Measured on an M-series
## Mac: 2.8 s and 0.9 s.
##
## This is a type check, not a lint. golangci-lint is deliberately not run over
## the tag: its analysers want the build cache for a configuration CI does not
## otherwise produce, and the failure this target exists to catch is a compile
## error, not a style one.
vet-tags:
	go vet -tags live ./...
	GOOS=darwin go vet -tags live ./...

## api-deps: pkg/api compiles against the standard library and nothing else
## (NFR-10's boundary discipline as one command, over the transitive graph).
api-deps:
	@offenders=$$(go list -deps ./pkg/api \
		| grep -v '^github.com/Eyevinn/open-origin' \
		| grep '^[^/]*\.' || true); \
	if [ -n "$$offenders" ]; then \
		echo "pkg/api must import the standard library only (NFR-10, NFR-11)."; \
		echo "These are not stdlib:"; \
		echo "$$offenders" | sed 's/^/  /'; \
		exit 1; \
	fi

## api-freeze: docs/internal/interface-freeze.md still says what pkg/api's doc comments
## say. Generated files rot unless something fails when they are stale
## (NFR-11); this is that something. Regenerate with `make generate`.
api-freeze:
	cd pkg/api && go run gen.go -check

## silence: rewrite internal/slate's committed AAC silence frames from the
## raw_data_block syntax that defines them.
silence:
	cd internal/slate && go run gen.go

## silence-check: the committed silence frames are still what that syntax says.
## In `check` and not beside `fixtures-check`, because unlike the capture
## derivations this one is hermetic — stdlib and four bytes — and a committed
## asset nothing re-derives is a blob again within a release.
silence-check:
	cd internal/slate && go run gen.go -check

## dolby-silence: rewrite internal/slate's committed AC-3 and E-AC-3 silence
## syncframes from the local ffmpeg's ac3 and eac3 encoders.
## NEEDS FFMPEG.
dolby-silence:
	cd internal/slate && go run gen_dolby.go

## dolby-silence-check: the committed Dolby frames are still what those encoders
## produce, and still the shape prepareDolby's matrix claims. Beside
## `fixtures-check` and not in `check`, which is the opposite call from
## `silence-check` one target up and for the stated reason: AAC silence is four
## bytes of syntax and needs nothing installed, and a Dolby syncframe has no
## empty state to write down, so this one runs an encoder.
dolby-silence-check:
	cd internal/slate && go run gen_dolby.go -check

## generate: rewrite the committed generated files.
generate:
	go generate ./pkg/api

## oracle: regenerate PKG-15's conformance oracles by reading this package's
## committed boxes with independent tools: GPAC reads every init/media
## artifact, Shaka independently parses every init's decoder configuration.
## NEEDS DOCKER — which is the whole reason it is not in `check`: the fixtures
## are committed, ordinary `go test` diffs them, and this target is the
## cadence that keeps them honest.
oracle:
	cd internal/packager && go run oracle.go

## oracle-check: the committed oracles still match what this packager produces.
## NEEDS DOCKER. Drift fails the job; regenerate with `make oracle`.
oracle-check:
	cd internal/packager && go run oracle.go -check

## fixtures: rederive the golden unit streams from the committed TS captures.
## NEEDS FFMPEG — reproducible but not hermetic, which is why it is a target
## rather than a test. The three captures and the encoder flags each one
## exists to exercise are documented in docs/internal/ffmpeg-references.md.
fixtures:
	cd internal/channel && go run gen.go

## fixtures-check: the committed unit streams are still what the captures derive,
## and the committed Dolby silence is still what the encoders produce.
## NEEDS FFMPEG.
fixtures-check: dolby-silence-check
	cd internal/channel && go run gen.go -check

## takeover-model: the takeover's TLA+ model (hack/models/takeover, #2264) checks clean at the
## recorded bounds, and each rule taken out is a fault TLC finds. NEEDS JAVA and tla2tools.jar
## v1.7.4 in TLA2TOOLS_JAR (download URL in check.sh's header), which is why it is not in `check`.
takeover-model:
	bash hack/models/takeover/check.sh

## timecode-check: an independent probe reads the Time Code SEI off a generated
## HEVC span, at the four rates GEN-6 names. NEEDS FFPROBE — which is why it is
## here and not in `check`, and why it is only half the claim: the hermetic half
## runs in `go test` and parses the same SEI with mp4ff. This half proves a tool
## nobody here wrote reads the same clock, which is what a monitoring wall is.
timecode-check:
	@command -v ffprobe >/dev/null || { echo "make timecode-check needs ffprobe"; exit 1; }
	go test -tags ffmpeg -count=1 -v ./internal/slate \
		-run '^TestFFprobeReadsTheTimeCodeOffAGeneratedSpan$$'

## fuzz-targets: print every native Go fuzz target as "<directory> <name>".
## Enumerated by the toolchain (`go test -list`), so the list cannot go stale;
## the nightly job builds its matrix from this and knows nothing else about
## fuzzing.
fuzz-targets:
	@go test -list '^Fuzz' ./... 2>/dev/null \
		| awk '/^Fuzz/ { names[n++] = $$0 } /^ok / { dir = $$2; sub("github.com/Eyevinn/open-origin/", "", dir); for (i = 0; i < n; i++) print dir, names[i]; n = 0 }'

## fuzz: run one native Go fuzz target for FUZZTIME (ING-12's continuous lane).
##
##	make fuzz FUZZ=FuzzParsePAT FUZZTIME=10m
##
## One target, not one package: `go test -fuzz` fuzzes a single target at a
## time and several targets share a package. The package is looked up in the
## enumeration so a caller cannot pair a name with the wrong directory, and
## -run='^$$' keeps the run to the target and its committed seeds. Not in
## `check`: seconds of fuzzing prove nothing; the committed corpus under
## testdata/fuzz/ is what `check` runs, and crasher hand-off policy lives in
## the nightly workflow.
fuzz:
	@test -n "$(FUZZ)" || { \
		echo "usage: make fuzz FUZZ=<target> [FUZZTIME=$(FUZZTIME)]; names come from \`make fuzz-targets\`"; \
		exit 2; \
	}
	@pkg=$$($(MAKE) --no-print-directory fuzz-targets | awk '$$2 == "$(FUZZ)" { print $$1 }'); \
	if [ -z "$$pkg" ]; then \
		echo "$(FUZZ) is not a fuzz target; run \`make fuzz-targets\` for the list"; \
		exit 2; \
	fi; \
	echo "go test -run='^$$' -fuzz='^$(FUZZ)$$' -fuzztime=$(FUZZTIME) ./$$pkg"; \
	go test -run='^$$' -fuzz='^$(FUZZ)$$' -fuzztime=$(FUZZTIME) "./$$pkg"

## conformance: Apple's mediastreamvalidator over a channel that is already
## serving — the HLS half of the milestone gate. Status and open findings live
## in docs/internal/archive/m1-verification.md; tool versions in docs/developer-guide.md.
##
##	make conformance ORIGIN=http://127.0.0.1:8091 CHANNEL=ladder MSV_TIMEOUT=7200
##
## MANUAL AND macOS-ONLY (the tools have no Linux build, so no runner can hold
## this lane). It needs a running origin and deliberately does not start one —
## the feed-first startup order is a live trap the runbook documents. Only the
## multivariant playlist is named: the validator follows every rendition
## itself. The verdict is read out of the report by
## hack/conformance/msvverdict.py because mediastreamvalidator exits 0 while
## printing "MUST fix issues" (observed on 1.24.5, twice — the runbook has the
## measurement). hlsreport is a separate manual run, deliberately not
## conditional here; the offline DASH-IF pass is `make dashif-check`.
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
	@echo "conformance: \`make dashif-check\` for the offline DASH-IF MPD pass"

## dashif-image: reproducibly source-build DASH-IF Conformance v2.4.1's CLI.
## NEEDS DOCKER. The public source commit, archive checksum and base image
## digest are all pinned in dashif.Dockerfile; the upstream GHCR image is not
## publicly readable.
dashif-image:
	@command -v docker >/dev/null || { echo "make dashif-image needs docker"; exit 1; }
	@docker info >/dev/null 2>&1 || { echo "make dashif-image needs a running docker daemon"; exit 1; }
	docker build --file hack/conformance/dashif.Dockerfile \
		--tag $(DASHIF_IMAGE) .

## dashif: regenerate the committed, normalized DASH-IF evidence. The command
## fails before writing if any manifest does not pass. Review the resulting
## diff, then run `make dashif-check`.
dashif: dashif-image
	@command -v python3 >/dev/null || { echo "make dashif needs python3"; exit 1; }
	python3 hack/conformance/dashif.py --image $(DASHIF_IMAGE) \
		--out-dir $(DASHIF_OUT) --write

## dashif-check: validate every committed MPD golden under internal/ with
## DASH-IF v2.4.1, entirely offline. NEEDS DOCKER and Python 3, deliberately
## outside `make check`. The repository is mounted read-only and the validator
## container gets --network=none. DASH-IF exits zero for Schematron failures,
## so dashif.py parses every explicit JSON verdict/state and fails closed.
##
## Because this lane is outside `make check`, a DASH golden could be committed
## having never crossed it -- four were, by #161. What closes that is in `check`:
## CommittedGoldenCoverageTest (conformance-verdict-check) fails when a golden in
## the tree has no verdict in the committed evidence for the bytes it holds now,
## and `make dashif` will not write that evidence unless this lane passed (#181).
dashif-check: dashif-image
	@command -v python3 >/dev/null || { echo "make dashif-check needs python3"; exit 1; }
	python3 hack/conformance/dashif.py --image $(DASHIF_IMAGE) --out-dir $(DASHIF_OUT)

## hostile-srt / hostile-rtmp / hostile-cmaf-ingest: one contribution door under
## HOSTILE_CONNECTS (default 10000) hostile connects paced across
## HOSTILE_WINDOW_SECONDS (default 240), while the channel is fed legitimately
## through that same door throughout. Each lane gates, in order, on: zero panics
## measured from outside the node process, a flat restart counter, zero admitted
## read off counters rather than log lines, the refusal counter advancing by
## exactly the connect count under a closed label set, and RSS, goroutines and
## open file descriptors flat against the three bounds every growth-gating lane
## here shares.
##
## One door at a time, and outside `make check` and outside default `make live`
## for the reason every long lane here is: four minutes each is a lane nobody
## runs by accident. NEEDS FFMPEG and Python 3. go test's deadline follows the
## window plus five minutes, plus a second per twenty connects: the driving is
## not free — a connect is a handshake — so a lane whose dials cost more than
## its pacing interval runs longer than its window, and a deadline that counted
## only the window would kill a run for arriving late rather than for being
## wrong.
hostile-srt: build
	@$(MAKE) --no-print-directory hostile-lane \
		HOSTILE_LANE_TEST=TestTenThousandMalformedStreamIDsNeverReachTheSRTChannel

hostile-rtmp: build
	@$(MAKE) --no-print-directory hostile-lane \
		HOSTILE_LANE_TEST=TestTenThousandWrongKeyPublishesNeverReachTheRTMPChannel

hostile-cmaf-ingest: build
	@$(MAKE) --no-print-directory hostile-lane \
		HOSTILE_LANE_TEST=TestTenThousandOversizePostsNeverReachTheCMAFIngestChannel

# hostile-lane is the one recipe the three above share. It is not in .PHONY and
# is not documented with a `##` line because it is not a target an operator
# runs: it needs HOSTILE_LANE_TEST set, and the three named lanes are the
# interface.
hostile-lane:
	@command -v ffmpeg >/dev/null || { echo "the hostile lanes need ffmpeg"; exit 1; }
	@command -v python3 >/dev/null || { echo "the hostile lanes need python3"; exit 1; }
	@case "$(HOSTILE_CONNECTS)" in ''|*[!0-9]*|0) echo "HOSTILE_CONNECTS must be a positive integer"; exit 2;; esac
	@case "$(HOSTILE_WINDOW_SECONDS)" in ''|*[!0-9]*|0) echo "HOSTILE_WINDOW_SECONDS must be a positive integer"; exit 2;; esac
	@test -n "$(HOSTILE_LANE_TEST)" || { echo "run make hostile-srt, hostile-rtmp or hostile-cmaf-ingest"; exit 2; }
	OPEN_ORIGIN_BIN=$(CURDIR)/open-origin LIVE_REPORT_DIR=$(LIVE_REPORT_DIR) \
		HOSTILE_LANE=1 HOSTILE_CONNECTS=$(HOSTILE_CONNECTS) \
		HOSTILE_WINDOW_SECONDS=$(HOSTILE_WINDOW_SECONDS) \
		go test -tags live -count=1 -v \
		-timeout $$(( $(HOSTILE_WINDOW_SECONDS) + $(HOSTILE_CONNECTS) / 20 + 300 ))s ./internal/live \
		-run '^$(HOSTILE_LANE_TEST)$$'

## images/social-preview.png: the repository's link-preview image — the logo on
## its own background colour at the 1280x640 GitHub asks for. GitHub has no API
## for it, so a rebuild is uploaded by hand under the repository's settings
## ("Social preview"). Needs rsvg-convert and ImageMagick; not in `check`,
## because it is a file target that rebuilds only when the logo changes.
images/social-preview.png: images/open-origin-logo.svg
	rsvg-convert -w 1200 $< | magick - -background '#0f172a' -gravity center -extent 1280x640 -strip $@

clean:
	rm -f open-origin coverage.out
