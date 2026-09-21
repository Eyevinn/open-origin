package monitor

import (
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/testsupport"
)

// This file is #212 over internal/monitor, the last of the four packages the
// issue named.
//
// It reaches nothing through the `Options` suffix: this package declares
// `monitor.Options` and never builds one — the composition root does, and #188
// guards it there. Everything below is `AlsoWired`, and the reason it is worth
// having is the three collectors. A collector's fields are its dependencies
// *and* its `prometheus.NewDesc` handles, and a dropped Desc is a metric that is
// simply absent from /metrics: the only thing in `make check` that would notice
// is `TestEveryAlertExpressionNamesAMetricTheRegistryExports`, and only if an
// alert rule happens to name that series. A series with no rule over it — which
// is most of them, by design — goes missing in silence. That is #188's class
// exactly, in the one package where the symptom is an empty dashboard rather
// than a broken pipeline.
//
// **No dropped wire was found.** `nodeCollector`, `healthCollector`,
// `serviceBlock` and `programmeBlock` set every field; `nodeClockCollector`
// leaves two, and both are the sample window it fills at scrape time.
//
// `writableDocument` is in alsoWired under #215's per-literal keys, for
// internal/output's `boundServer` reason: this package builds it at four sites,
// a document at two of them and a refusal at the other two, and the type's own
// invariant is that a node with a document has no refusal and a node with a
// refusal has no document. `install` builds three of the four, one per arm of
// its switch, so those are keyed by ordinal — `writableDocument@install#1` is
// the document arm, `#2` and `#3` the two refusals — and `Apply`'s commit is the
// fourth. Each entry below is the invariant said for one literal, which is the
// claim a struct-level key could not make (testsupport.Wiring's header).
// `validateResponse`,
// `TransactionRequest`, `channelState` and the other response and state types
// are not wiring at all: they are what this package computes and renders, and a
// completeness rule over a rendering asserts that every branch fills in every
// field, which is what the tests that read the JSON are for.

// alsoWired names the wiring-shaped literals this package builds. None of them
// carries the Options suffix, so this list is the whole of the guard's reach.
var alsoWired = map[string]bool{
	"nodeCollector":      true,
	"nodeClockCollector": true,
	"healthCollector":    true,
	"serviceBlock":       true,
	"programmeBlock":     true,
	"writableDocument":   true,
}

// mustBeWired is the vacuity guard. It is the same six: this package builds no
// option struct at all, so discovery finding none of these means the walk
// stopped working and the test is asserting nothing.
var mustBeWired = []string{
	"nodeCollector",
	"nodeClockCollector",
	"healthCollector",
	"serviceBlock",
	"programmeBlock",
	"writableDocument",
}

// deliberatelyZero are the fields these literals are not required to set, each
// with the reason.
var deliberatelyZero = map[string]string{
	"nodeClockCollector.mu": "a sync.Mutex's zero value is an unlocked mutex. It guards samples, " +
		"which a scrape appends to from whichever goroutine net/http gave it.",
	"nodeClockCollector.samples": "a nil slice is \"no scrape has been taken\", which is what a " +
		"collector built at process start has. The fit needs sixty seconds of them before it " +
		"publishes anything, so a collector constructed with samples would publish a slew fitted " +
		"over readings this host never took.",

	// --- writableDocument (transaction.go): the invariant, one literal at a time
	//
	// A node with a document has no refusal and a node with a refusal has no
	// document (the type's doc); onDisk travels with the document, because it is
	// the bytes this node believes the file it may write currently holds, and a
	// refused node has no such file.

	"writableDocument@install#1.refusal": "the document arm: the composition root resolved a " +
		"writable document, so there is nothing to refuse for.",
	"writableDocument@install#2.document": "the refusal arm: config.OpenDocument gave the reason " +
		"there is no writable source, so there is no document.",
	"writableDocument@install#2.onDisk": "the refusal arm: no writable file, so no bytes this node " +
		"believes it holds.",
	"writableDocument@install#3.document": "the both-nil arm, a caller that resolved no document " +
		"and gave no reason: the refusal is this package's own sentence and there is no document.",
	"writableDocument@install#3.onDisk": "the both-nil arm: no writable file, so no bytes.",
	"writableDocument@Apply.refusal": "a commit: the same document with the bytes this transaction " +
		"just renamed onto the file. A node that has just written its document has no refusal, " +
		"and replacing the document is a reload's job (Adopt).",
}

// TestTheCollectorsWireEveryFieldOfEveryOptionStructTheyBuild is #212 over
// internal/monitor.
func TestTheCollectorsWireEveryFieldOfEveryOptionStructTheyBuild(t *testing.T) {
	testsupport.Wiring{
		Dir:              ".",
		Root:             "../..",
		Module:           "github.com/Eyevinn/fluxpackr/",
		AlsoWired:        alsoWired,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
