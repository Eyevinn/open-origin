package ingest

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The transport registry: "declared, not built" as a lookup rather than a shared
// line.
//
// The schema ships the whole transport vocabulary — SRT, Enhanced RTMP and
// CMAF-Ingest are declarable the day the schema lands — and this build
// implements a subset of it. A document that asked for a transport with no
// reader behind it must be refused at load, in the operator's words, and never
// accepted into a channel that binds nothing and says nothing: that is the same
// rule SupportedAnchorSource states for anchors, and it is what keeps a
// half-landed feature from looking like a working one.
//
// What makes it a registry rather than a list is how a transport is added. Each
// one adds one file, that file's init() registers its constructor, and nothing
// shared is edited — so SRT, eRTMP and CMAF-Ingest could land in any order, in
// parallel, without three changes queueing on one `case` arm. A
// config.SupportedTransports slice beside SupportedAnchorSource was the
// alternative and is exactly the shared line this exists to avoid; it would also
// let a document declare a transport this build has no constructor for, which is
// the failure the registry makes impossible by construction.
//
// **It lives in this package and not in a leaf both internal/config and
// internal/ingest could import.** Registration by init() only happens in a
// binary that links the registering package, so a registry in, say,
// internal/ingest/transport would be *empty* in a test binary that imports
// internal/config alone — which internal/config's own tests are — and would
// refuse every transport that works — all five of them at the time of writing, and
// whatever the set is when you read this. internal/config therefore
// imports internal/ingest directly, and that import is what guarantees the
// inits have run. It is legal: this package imports internal/demux,
// internal/timing and pkg/api, and none of the three imports internal/config.
//
// It is a plain map with no lock because every write happens in an init() and
// every read happens after: package initialisation is single-goroutine and
// completes before main, so a mutex here would guard against nothing and
// suggest that a transport could be registered at runtime, which is the opposite
// of what "declared, not built" means.
var transports = map[string]constructor{}

// register adds one transport's constructor, and is called from that
// transport's own file's init().
//
// It panics on a duplicate. A second registration for one transport is two
// readers for one wire name, and which of them a channel got would depend on
// link order — a defect that must not survive to the first datagram, and one
// that can only be introduced by editing this package.
func register(transport string, c constructor) {
	if transport == "" {
		panic("ingest: a transport registered itself under the empty name")
	}
	if _, taken := transports[transport]; taken {
		panic("ingest: transport " + transport + " is registered twice")
	}
	transports[transport] = c
}

// Implemented reports whether this build has a reader for a transport.
//
// It is what internal/config's loader asks, which is why it is exported from a
// package the loader already imports for SourceTimescale.
func Implemented(transport string) bool {
	_, has := transports[transport]
	return has
}

// ImplementedTransports lists the transports this build implements, sorted.
//
// Sorted because it reaches an operator: it is the "use one of" half of the
// refusal below, and a message whose alternatives came out in map order would
// differ between two runs of the same build.
func ImplementedTransports() []string {
	return slices.Sorted(maps.Keys(transports))
}

// UnimplementedTransport is the refusal an unregistered transport earns, in the
// wording checkChannels uses for an unsupported anchor source.
//
// The message is minted here rather than in the loader so that the loader and
// CompositeOptions.validate say the same thing. They are two gates on one fact —
// one at load, one at the moment a source is built — and an operator who sees
// the second after fixing the first should not have to work out that it is the
// same refusal.
func UnimplementedTransport(transport string) string {
	return fmt.Sprintf("%q is a declared transport that this build does not implement; use one of: %s",
		transport, strings.Join(ImplementedTransports(), ", "))
}

// newSource builds one input's source from the transport it declares.
func newSource(o CompositeOptions, input InputSpec, log *slog.Logger) (api.IngestSource, error) {
	build, has := transports[input.Address.Transport]
	if !has {
		return nil, fmt.Errorf("ingest: input %s: %s",
			input.Name, UnimplementedTransport(input.Address.Transport))
	}
	return build(o, input, log), nil
}
