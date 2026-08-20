# The only build path (NFR-7). CI runs `make check` and holds no build knowledge
# a developer does not have, so a release build is reproducible locally by
# definition and the ldflags stamping recipe exists in exactly one place.
#
# A clean clone needs the Go toolchain and nothing else: golangci-lint and cue
# are pinned as tool dependencies in go.mod and run through `go tool`.

VERSION ?= $(shell git describe --tags --always --dirty)
COMMIT  ?= $(shell git rev-parse HEAD)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  = -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: check build test golden lint api-deps api-freeze generate oracle oracle-check fixtures fixtures-check clean

## check: build, test, lint, and the two pkg/api gates — the one command CI runs
check: build test lint api-deps api-freeze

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
	go test ./... -update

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

## fixtures: rederive the golden unit stream from the committed TS capture.
##
## NEEDS FFMPEG. The capture is committed and the command that produced it is in
## docs/ffmpeg-references.md, so this is reproducible — but it is not hermetic,
## which is why it is a target rather than a test.
fixtures:
	cd internal/channel && go run gen.go

## fixtures-check: the committed unit stream is still what the capture derives.
## NEEDS FFMPEG.
fixtures-check:
	cd internal/channel && go run gen.go -check

clean:
	rm -f fluxpackr coverage.out
