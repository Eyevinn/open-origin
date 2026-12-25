// NFR-8: Go 1.26 is the language floor, and the toolchain directive is a second
// floor rather than a pin. Under GOTOOLCHAIN=auto — the default — Go uses the
// locally installed toolchain whenever it is at least as new as this line, and
// fetches the named one only when the local one is older. So a machine holding
// go1.26.7 builds this module with go1.26.7, and the toolchain a run used is an
// ambient property of that machine unless GOTOOLCHAIN names one.
//
// This comment said the opposite until the #100 dependency bump measured it:
// `make check` and both oracle lanes ran under go1.26.7 against this line, then
// go1.26.6, and every lane was green. Recorded rather than fixed, because pinning
// the environment (GOTOOLCHAIN=go1.26.6 in the Makefile, or a checked-in
// go env -w) changes what every developer and every CI job downloads, and that
// is a decision of its own rather than a side effect of a dependency bump. What
// remains true is the part that matters for review: bumps to either line are
// deliberate changes to a floor, and a clean clone can never build with
// anything *older* than the toolchain named here.
//
// The line moved from go1.26.6 to go1.26.9 on 2026-10-16 because `make vulncheck`
// under go1.26.6 reached eleven standard-library CVEs — net/http, net/textproto,
// crypto/tls, html/template — all fixed in go1.26.9: CI builds with GOTOOLCHAIN=local
// at exactly this line, so the floor is what the scanner sees and what a release
// built there carries. It moved to go1.26.10 on 2026-10-26 for the same reason:
// GO-2026-6809 in crypto/x509, reached through the eRTMP door's TLS. It moved to
// go1.26.11 on 2026-11-19 for GO-2026-6859 in net/http, which govulncheck
// reaches through the doors' and the control listener's request bodies.
//
// The tools the gates run, golangci-lint, cue and govulncheck, are pinned in
// hack/tools/go.mod and not in a tool block here, and the one test that reads
// PromQL with Prometheus's parser is there too: with them this file named 257
// modules, and without them 54.
module github.com/Eyevinn/open-origin

go 1.26.0

toolchain go1.26.12

require (
	cuelang.org/go v0.18.1
	github.com/Comcast/gots/v3 v3.0.1
	github.com/Eyevinn/dash-mpd v0.20.0
	github.com/Eyevinn/hi264 v0.12.3
	github.com/Eyevinn/hi265 v0.6.2
	github.com/Eyevinn/hls-m3u8 v0.7.0
	github.com/Eyevinn/mp4ff v0.65.0
	github.com/bluenviron/gortmplib v1.0.7
	github.com/bluenviron/mediacommon/v2 v2.11.0
	github.com/caddyserver/certmagic v0.25.6
	github.com/datarhei/gosrt v0.15.0
	github.com/go-chi/chi/v5 v5.5.0
	github.com/prometheus/client_golang v1.25.0
	github.com/prometheus/client_model v0.6.3
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/abema/go-mp4 v1.8.0 // indirect
	github.com/barkimedes/go-deepcopy v0.0.0-20220514131651-17c30cfc62df // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/caddyserver/zerossl v0.1.6 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cockroachdb/apd/v3 v3.2.4-0.20261022180432-e9c7a71a8579 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/emicklei/proto v1.14.3 // indirect
	github.com/goccy/go-yaml v1.19.3-0.20260407131736-edee2f91616c // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/libdns/libdns v1.1.1 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mholt/acmez/v3 v3.1.7 // indirect
	github.com/miekg/dns v1.1.73 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	github.com/protocolbuffers/txtpbfmt v0.0.0-20261013103202-7c8a61a7a736 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/zeebo/blake3 v0.2.4 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.28.0 // indirect
	go.uber.org/zap/exp v0.3.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.org/x/tools v0.54.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)
