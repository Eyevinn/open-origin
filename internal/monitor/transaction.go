package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
)

// This file is the mutating half of the control plane, and it is one function.
//
// MON-9 and OPS-5 ask for the same thing in two vocabularies: a configuration
// change is atomic, CUE-validated and transactional — the *whole* resulting
// document is validated, then committed, and a document that does not validate
// leaves the running node exactly as it was. ADR-0011 settles what "the
// document" is for a single node: the operator's file, which stays the single
// source of truth, so a mutation is a transaction against it.
//
// Apply is that transaction, in this order: check the precondition, re-read the
// file, stage the operator's partial into the document they wrote, validate the
// entire precedence chain the way SIGHUP would, resolve what it needs from
// outside the document (Options.Resolve), write the file atomically, swap the
// snapshot and install what was resolved, converge the running channels, settle
// what was resolved, answer with the plan. The routes in handler.go are body decoders in front of it, and
// the operator console (dev-1512) saves through those routes — one transaction
// implementation, one audit line, one lock.
//
// Two properties do not come for free from the machinery underneath, and both
// are why this type holds a mutex of its own.
//
// **Nothing below serialises a transaction.** config.Store's mutex guards the
// pointer swap and nothing else, and Swap neither validates nor can fail. Two
// concurrent PUTs carrying the same valid If-Match would both pass the
// precondition, both render, both write — and the second rename would win while
// both answered 200 with a plan, each describing a node that no longer exists.
// The mutex here spans stage → validate → write → swap → reconcile, so the
// second transaction reads the generation the first installed, finds its
// If-Match stale, and is refused with something an operator can act on. It is
// deliberately not config.Store's own mutex: that one is taken by every
// /readyz through Store.Current, and holding it across a reconcile — which
// stops channels, bounded only by the drain deadline — would block every
// readiness probe for the length of an edit, which a probe with a timeout reads
// as a node to take out of rotation.
//
// **The ETag is a fact about the loaded generation, not about the file.**
// Config.ETag hashes the generation and the effective JSON (render.go), so an
// operator who edits the file by hand and never reapplies moves neither member
// and leaves the tag exactly where it was. A transaction that trusted If-Match
// alone would render over that edit and report success. So the file is re-read
// inside the critical section and compared against the bytes this node believes
// it last put there, and a difference is refused with 409.
//
// That refusal names a reload as the remedy, and it is one because a reload
// re-opens the document: the composition root loads the sources, and hands the
// freshly opened *config.Document back through Reload, under this type's own
// mutex — which the whole reload holds, from load to reconcile, for the reason a
// transaction holds it (dev-451). Nothing else moves it. Without that hand-back,
// one edit made behind the node's back would leave every later transaction
// refused for the life of the process — refused by the very sentence that told
// the operator to reload — and a hand-back of the bytes alone would be worse
// still, because the syntax tree a transaction stages into is the one parsed
// when the document was opened: it would render that stale tree over the
// operator's edit (dev-143).

// maxChannelDocument bounds the body of a per-channel or per-template PUT. It is
// far below maxConfigDocument because a channel is not a document: the largest
// #ChannelConfig the schema can express is one channel's inputs and their tracks
// (schema/channel.cue), not a node's worth of channels, and the bound a route
// accepts should be the size of what it accepts rather than the size of the
// largest thing any route accepts.
const maxChannelDocument = 64 << 10 // 64 KiB

// TransactionAction is what a transaction does to the document. There are five,
// and they are the five mutating routes: one whole-document replacement, and a
// put and a delete for each of the two sections an operator edits a piece at a
// time.
type TransactionAction string

// The five edits a transaction can carry.
const (
	// ReplaceDocument is PUT /api/config: the operator's whole file, for the
	// case where they edit it as a file rather than a channel at a time.
	ReplaceDocument TransactionAction = "replace-document"

	// PutChannel sets one channel's declaration. The body replaces it rather
	// than merging into it, because a merge cannot express a removal — see
	// config.Document.StageChannel, which owns that decision.
	PutChannel TransactionAction = "put-channel"

	// DeleteChannel removes one channel's declaration.
	DeleteChannel TransactionAction = "delete-channel"

	// PutTemplate sets one template's declaration.
	PutTemplate TransactionAction = "put-template"

	// DeleteTemplate removes one template's declaration.
	DeleteTemplate TransactionAction = "delete-template"
)

// TransactionRequest is one mutating request with the transport taken off it.
// It carries no *http.Request on purpose: the transaction is about the edit and
// not the transport, and a request refused before it became a transaction
// (handler.go transact, an oversized body) is built the same way.
type TransactionRequest struct {
	Action TransactionAction

	// ID is the channel or template the edit names, and is empty for
	// ReplaceDocument.
	ID string

	// Document is the staged CUE text: a whole file for ReplaceDocument, one
	// channel's or template's body for the puts, and nothing for the deletes.
	Document []byte

	// IfMatch is the request's If-Match header verbatim, or the hidden field a
	// form carries it in. It is required on every route (see Apply).
	IfMatch string

	// Actor is the *name* of the credential the request arrived with —
	// Auth.TokenName, which is the reference an operator rotates and never the
	// token itself (MON-10, OPS-5).
	Actor string

	// Method and Route are for the audit line and nothing else. Route is the
	// registered pattern rather than the request path, so an id an operator
	// typed cannot choose how the log line is shaped.
	Method, Route string
}

// target names what this request edits, for the audit line.
func (r TransactionRequest) target() string {
	switch r.Action {
	case ReplaceDocument:
		return "the whole document"
	case PutChannel, DeleteChannel:
		return "channels." + r.ID
	case PutTemplate, DeleteTemplate:
		return "templates." + r.ID
	}
	return string(r.Action)
}

// PlanStep is one channel's line of the plan a transaction answers with: what
// the reapply decided about that channel and why. It is hub.ReconcileStep
// rendered for the wire rather than the type itself, because internal/hub's
// struct has no JSON spelling and giving it one would put the control API's
// field names inside the reconcile engine.
type PlanStep struct {
	Channel string `json:"channel"`

	// Action is one of hub's six: unchanged, start, restart, update, stop,
	// reject (internal/hub/reconcile.go).
	Action string `json:"action"`

	// From and To are the channel's config hash before and after. A start has no
	// From and a stop has no To.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`

	// Reason is the rejection reason, and is empty for every other action.
	Reason string `json:"reason,omitempty"`

	// Unfinished is hub.UnfinishedStop on a step whose stop the reapply's
	// deadline cut, and empty on every other: the channel's old pipeline is
	// still running, usually a stage stuck on the volume, and the node keeps
	// waiting for it (dev-771). A replacement runs beside it all the same.
	Unfinished string `json:"unfinished,omitempty"`
}

// TransactionResult is what a transaction answers, refusals included.
//
// There is one return value and not a (result, error) pair, because every
// outcome here is an answer to an operator rather than a failure to propagate:
// a stale If-Match, a document that does not validate and a file edited behind
// the node's back are all things the caller renders, none of them things it
// could handle differently. A second channel for failures would mean two ways
// to say "refused" and two chances to render only one of them.
type TransactionResult struct {
	// Status is the HTTP status, and a status rather than a bool because
	// 412, 409 and 422 are three different things to tell an operator.
	Status int `json:"-"`

	// ETag is the tag of the generation this answer describes — the new one
	// after a commit, the current one after a refusal — so an operator whose
	// If-Match was stale can retry against the tag in the response without a
	// second GET. It is a header, not a body field.
	ETag string `json:"-"`

	// Generation is the generation this answer describes, by the same rule.
	Generation uint64 `json:"generation"`

	Plan []PlanStep `json:"plan,omitempty"`

	// TakesEffectOnRestart names each listeners.* field this generation sets
	// differently from the one the node's listeners were bound from, by its
	// document path ("listeners.srt.passphraseRef"). A listener is configured
	// when it binds, so the plan above ran without them and only a restart
	// applies them (dev-494, config.RestartRequired). The logging.* and node.*
	// fields the node reads only at startup are named the same way (dev-532), and
	// so is a restart-only #SecretRef left as the node started with it whose
	// value was rotated behind it (dev-669, Options.Resolve). The node's WARN line
	// names the same list.
	TakesEffectOnRestart []string `json:"takes_effect_on_restart,omitempty"`

	// Errors is what config.Load said, in the shape validateResponse already
	// returns it in (handler.go): one entry per offending path, and never the
	// offending value — which for a #SecretRef field is by construction the
	// credential the operator has just pasted (OPS-5, internal/config/render.go).
	Errors []config.FieldError `json:"errors,omitempty"`

	// Warnings are what a committed transaction was applied with but has to
	// say, in Errors' shape and never with a value: something the edit left as
	// the running generation declared it that the next start will refuse — a
	// #SecretRef that cannot be read any more (dev-648), or two eRTMP inputs on one
	// app whose keys were rotated into one value (dev-733), as Options.Resolve
	// returns them — or an input whose session a rotated key ended (KeyRotated,
	// dev-781). The node logs each at WARN too. So are its windows that do not fit
	// the tier this node started with (Options.WindowFit, dev-775), which the
	// reconcile logs. A refused transaction has none.
	Warnings []config.FieldError `json:"warnings,omitempty"`

	// Refusal is the one-sentence reason for a refusal that has no field to
	// point at: a missing precondition, a stale one, a file edited out of band,
	// a node with nothing it may write.
	Refusal string `json:"refusal,omitempty"`
}

// Transactions is ADR-0011's transaction, and a node has exactly one.
//
// Its dependencies are injected rather than constructed, the way every other
// side effect this package has is: the document is opened by the composition
// root, which is the only place that knows the precedence chain, and the reapply
// hook is the same converge-and-log the signal path runs.
type Transactions struct {
	// mu spans the whole transaction — see the file comment — and the whole
	// reload too (Reload). It is bounded because reconcile is: the hook the
	// composition root wires in gives the converge the drain deadline, which is
	// the same bound the signal path's reapply runs under.
	mu sync.Mutex

	// writable is the one file this node may write, as one value (see
	// writableDocument). It is replaced and never edited in place: by a commit,
	// which moves the bytes, and by a reload, which replaces the document too
	// (Reload). Both replacements happen under mu, so a transaction in flight
	// either finishes before one or begins after it, and never reads half of it.
	//
	// The pointer is atomic because the two methods that only *report* this —
	// WritablePath and Refusal, which GET /api/config answers from — must not
	// take mu. mu is held across a reconcile, bounded only by the drain
	// deadline, and making "which file does this node write" wait behind another
	// operator's edit converging would be a read blocked on a write it has
	// nothing to do with.
	writable atomic.Pointer[writableDocument]

	// held is what the running generation could not apply or has to say: what
	// the transaction or the reload that applied it was applied with (dev-648), its
	// window-fit findings, and the fields only a restart applies (dev-775). It is
	// replaced whole by every generation applied after, under mu (dev-751), and so
	// cleared by one applied with none of them (dev-671). GET /api/config and the
	// operator page read it, without mu for writable's reason. Nil is a node on
	// the generation it started on with nothing to say about it.
	held atomic.Pointer[heldFindings]

	store     *config.Store
	reconcile func(context.Context, *config.Config) []hub.ReconcileStep
	resolve   func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string, err error)
	load      func(...config.Source) (*config.Config, error) // Options.Load, config.Load when nil
	windowFit func(*config.Config) []config.FieldError       // Options.WindowFit, nil-safe through fit
	sources   []config.Source                                // Options.Sources: the chain the dry run loads (dev-778)
	logger    *slog.Logger

	// readiness is the node's drain flag, read under mu by Apply (dev-573) and by
	// Reload (dev-606). Nil is a fixture with no drain.
	readiness *Readiness

	// takingOver is Options.TakingOver, read under mu by Apply (dev-2684). Nil is
	// a fixture nobody takes over.
	takingOver func() bool

	// bound is the generation this node's listeners were bound from: the one
	// the store holds when the control plane is built, which the composition
	// root does before it binds a listener and does once. Every later
	// generation's startup-only settings are compared against it (restartRequired).
	bound *config.Config

	// write is config.WriteDocument in a running node. It is a field because
	// the ordering property this transaction is built around — nothing is
	// swapped and nothing is reconciled until the bytes are on disk — is only
	// observable by making it fail at a chosen moment. A read-only directory is
	// not that: a node whose directory cannot be written has no document at
	// all, because config.OpenDocument probes the directory by creating a
	// temporary file in it before it hands one back (config.writeTarget), and a
	// directory made read-only after that fails every write from then on rather
	// than the one a test names.
	//
	// The read side needs no seam. The re-read below is os.ReadFile directly:
	// its failure is not an ordering question, and a test that wants it to fail
	// has the file.
	write func(path string, doc []byte) error
}

// writableDocument is what a node may write, as one immutable value: the
// document opened from the writable source, the bytes this node believes that
// file currently holds, and — when there is no writable source — the reason
// there is none. A node with a document has no refusal, and a node with a
// refusal has no document.
//
// The three are one value because they move together and must never be seen
// apart. A document adopted from a reload while onDisk still held the previous
// file's bytes would refuse every transaction with 409; bytes adopted without
// the document would leave a transaction staging into the syntax tree parsed
// before the edit those bytes came from, and rendering it over that edit.
//
// onDisk is not Document.Original() consulted on demand, and the difference was
// measured rather than assumed. Original() is the file as OpenDocument read it
// and it never moves again — so comparing the file against it would be correct
// for exactly one transaction. The second PUT of a process's life would find the
// file holding what the first PUT wrote, conclude that somebody had edited it
// behind the node's back, and answer 409 for the rest of the run. So a commit
// records the bytes it wrote and a reload records the bytes it opened.
type writableDocument struct {
	document *config.Document
	onDisk   []byte
	refusal  string
}

// heldFindings is Transactions.held: the running generation's two lists, one
// value so a reader never sees one generation's warnings beside another's
// restart list.
type heldFindings struct {
	warnings []config.FieldError
	restart  []string
}

// newTransactions builds the node's transaction from the injected Options.
func newTransactions(o Options) *Transactions {
	t := &Transactions{
		store:     o.Store,
		reconcile: o.Reconcile,
		resolve:   o.Resolve,
		load:      o.Load,
		windowFit: o.WindowFit,
		sources:   o.Sources,
		logger:    o.Logger,
		readiness: o.Readiness,
		write:     config.WriteDocument,
	}
	t.takingOver = o.TakingOver
	if o.Store != nil {
		t.bound, _ = o.Store.Current()
		// The generation the node started on has no restart list and no
		// warning a start would refuse, but its windows can still not fit.
		if fit := t.fit(t.bound); len(fit) > 0 {
			t.held.Store(&heldFindings{warnings: fit})
		}
	}
	t.install(o.Document, o.DocumentRefusal)
	return t
}

// Reload runs a reload — the signal path's load, swap, adopt and reconcile —
// under the mutex a transaction holds, and hands it adopt: the one way the
// document this node edits is replaced by the one the reload has just opened, or
// by the reason there is no longer one to edit.
//
// The mutex is dev-451. Without it a reload and a transaction interleaved: a SIGHUP
// that swapped generation N+1 and was still converging on it let a PUT swap N+2
// and converge on that, and then the signal path's reconcile carried out its own
// plan for N+1 — /api/config reported N+2 while the hub ran N+1's channels, and
// both reconciles stopped and installed the same channel at once. Holding it for
// the whole reload also means there is no moment at which a transaction sees
// this node's new document beside the old document's bytes.
//
// adopt is dev-143. A *config.Document is the syntax tree parsed when it was opened
// and onDisk is the file as it was at that moment; neither moves on its own, and
// before a reload handed them back the only thing that moved onDisk was a
// commit. So one edit made behind the node's back put this node into 409 for the
// rest of the process — while the refusal told the operator to reload, which did
// nothing — and adopting only the bytes would have left the next transaction
// rendering the stale tree over the edit that was just adopted.
//
// What reload does inside the lock is the composition root's, and adopt takes
// that root's two values — config.OpenDocument's document and its refusal,
// passed straight through — because which source of the precedence chain is
// writable is its knowledge and not this package's (ADR-0011,
// cmd/open-origin/serve.go). A reload that config.Load refused does not call
// adopt, which is the validate-then-swap discipline the generation follows: an
// invalid file leaves the node running what it was running, document included.
// A document that can no longer be opened — the file replaced by a symlink, its
// directory made read-only — is neither a reason to stop the node nor a reason
// to keep the stale tree: the refusal takes over, and every mutation is refused
// with config.OpenDocument's own sentence exactly as on a node that started
// with no writable source.
//
// A reload that moved the generation ends with the restart warning a
// transaction logs (dev-494), which is why the store is read on either side of it.
//
// A draining node runs no reload, for Apply's reason and checked the way Apply
// checks it: first, and under the mutex (dev-606). A SIGHUP queued behind a
// transaction when SIGTERM landed takes this mutex before the drain's Quiesce
// does, and a reload that ran then rebuilt channels the drain was about to stop
// and spent the drain's deadline converging on them. The signal path has no
// caller to answer, so the refusal is a log line.
func (t *Transactions) Reload(
	reload func(adopt func(*config.Document, error)) (warnings []config.FieldError, restart []string),
) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, before := t.store.Current()
	if t.draining() {
		t.logger.Warn("reload refused: "+drainingRefusal, "generation", before)
		return
	}
	warnings, rotated := reload(t.install)
	if next, generation := t.store.Current(); generation != before {
		t.held.Store(&heldFindings{
			warnings: slices.Concat(warnings, t.fit(next)),
			restart:  t.restartRequired(context.Background(), next, generation, rotated),
		})
	}
}

// Held is what the running generation could not apply or has to say, which
// stays until a generation applied with none of it replaces it (dev-671, dev-775):
// warnings are what it was applied with (dev-648) and its window-fit findings
// (Options.WindowFit), restart the fields only a restart applies, by the rule
// TransactionResult.TakesEffectOnRestart states. One read, for Writable's
// reason: the two lists are one generation's.
func (t *Transactions) Held() (warnings []config.FieldError, restart []string) {
	if held := t.held.Load(); held != nil {
		return held.warnings, held.restart
	}
	return nil, nil
}

// fit is Options.WindowFit, or nothing on a node without one.
func (t *Transactions) fit(next *config.Config) []config.FieldError {
	if t.windowFit == nil || next == nil {
		return nil
	}
	return t.windowFit(next)
}

// UnreadableUnchangedSecret is the WARN line a warning from Options.Resolve is
// logged under, by a committed transaction here and by the composition root's
// reload, so the two paths say it in one sentence (dev-648). A warning is what the
// edit left as the applied generation had it and a start would refuse: a
// reference gone bad on disk since (dev-648), or two eRTMP inputs whose keys were
// rotated into one value (dev-733). The line says that much, and its `problem`
// attribute says which.
const UnreadableUnchangedSecret = "the edit left unchanged something the next start will refuse"

// KeyRotated is the one warning from Options.Resolve that is not one the next
// start will refuse: an input whose live session the generation's install ends,
// because the key it was admitted with was rotated (dev-781). Its text is its kind,
// because config.FieldError, the warnings' JSON shape, has no other field to
// carry one, and this one constant is what the resolver writes and both
// readers compare with. A committed transaction and the composition root's
// reload log it under its own line rather than UnreadableUnchangedSecret's,
// and the dry run, which cuts nothing, answers it as KeyRotatedWouldClose.
const KeyRotated = "key rotated, session closed"

// KeyRotatedWouldClose is KeyRotated as the dry run answers it: what applying
// the document would do.
const KeyRotatedWouldClose = "key rotated: applying this would close the session"

// drainingRefusal is what a draining node says to a configuration change: in a
// transaction's 503 and in a refused reload's log line, one sentence so the two
// cannot drift into two vocabularies (dev-573, dev-606).
const drainingRefusal = "this node is draining and takes no configuration change on its way out"

// TakeoverRefusal is what a node a takeover is under way on says to a
// configuration change (dev-2684): in a transaction's 503 here, and in the WARN the
// composition root logs for a SIGHUP it refuses then, one sentence for drainingRefusal's
// reason. The restart route's 409 says it too.
const TakeoverRefusal = "a takeover of this node is under way"

// draining is the check Apply and Reload begin with, one expression so the two
// cannot disagree about what a drain is. The caller holds mu: read under it, the
// flag and the drain's Quiesce leave no gap (dev-573). A nil readiness is a fixture
// with no drain.
func (t *Transactions) draining() bool {
	return t.readiness != nil && !t.readiness.Ready()
}

// Quiesce runs stop under the mutex a transaction holds, so a transaction or a
// reload already in flight finishes its reconcile first and stop then acts on
// what it installed (dev-573). The drain calls it around Hub.Stop.
//
// The wait comes out of the drain's deadline, which is ctx (dev-577). A holder's
// reconcile is cut at that deadline by the composition root, but a holder can
// also be stuck before it — a reload still reading its sources — and a drain
// that waited for it would never end. So once ctx is done, stop runs without
// the mutex. That costs nothing dev-573 needs: Hub.Stop closes the hub, so what
// such a holder reconciles afterwards installs nothing.
//
// It does not keep the mutex: a transaction or a reload that takes it after it
// is refused by the drain check Apply and Reload begin with, and one held
// waiting here would hold the control listener's drain open with it.
func (t *Transactions) Quiesce(ctx context.Context, stop func()) {
	locked := make(chan struct{})
	go func() {
		t.mu.Lock()
		close(locked)
	}()
	select {
	case <-locked:
		defer t.mu.Unlock()
	case <-ctx.Done():
		// Released by whoever ends up holding it last, so the next caller is
		// not left behind a mutex nobody owns.
		go func() {
			<-locked
			t.mu.Unlock()
		}()
	}
	stop()
}

// restartRequired names the startup-only settings next holds — the listener,
// logging and node fields only a restart applies — and says so in one WARN
// line, for a reload and a transaction alike (dev-494, dev-532). rotated are the
// restart-only secret references next declares as the node started with them,
// whose values Resolve read differently (dev-669); they are named the same way.
// The rest of the generation is applied; these are not.
func (t *Transactions) restartRequired(ctx context.Context, next *config.Config, generation uint64,
	rotated []string) []string {
	fields := t.restartFields(next, rotated)
	if len(fields) > 0 {
		t.logger.WarnContext(ctx, "takes effect on restart: these settings, or the secrets they reference, "+
			"differ from the ones this node started with, and the rest of the generation is applied without them",
			"fields", strings.Join(fields, ", "), "generation", generation)
	}
	return fields
}

// restartFields is restartRequired's list without its line, which the dry run
// answers for a candidate it applies nothing of (dev-775).
func (t *Transactions) restartFields(next *config.Config, rotated []string) []string {
	return append(config.RestartRequired(t.bound, next), rotated...)
}

// install is the one place the writable value is built, so that a node which has
// just started and a node which has just reloaded describe an absent document in
// the same sentence. The caller either holds mu or has not published t yet.
func (t *Transactions) install(document *config.Document, refusal error) {
	switch {
	case document != nil:
		t.writable.Store(&writableDocument{document: document, onDisk: document.Original()})
	case refusal != nil:
		t.writable.Store(&writableDocument{refusal: refusal.Error()})
	default:
		// Both nil is a caller that resolved no document and gave no reason.
		// Saying so is better than reporting an empty refusal, which would read
		// on the wire as "writable, with no path".
		t.writable.Store(&writableDocument{
			refusal: "this node has no writable configuration document, and no reason for it was given"})
	}
}

// candidateSources is the precedence chain a reload would load the candidate
// through: this node's own chain, flag layer included, with the file named by
// source holding the candidate, or with no source the file a transaction writes
// (config.CandidateChain, dev-497). It is the same chain whatever the node may
// write, so a ConfigMap node or a node of several read-only files is judged as
// its SIGHUP will judge it, and not on the candidate alone (dev-778). It returns the
// file the candidate replaced.
//
// It takes no mutex: sources are fixed at construction, and CandidateChain reads
// nothing a transaction stages into.
func (t *Transactions) candidateSources(candidate []byte, source string) ([]config.Source, string, error) {
	return config.CandidateChain(t.sources, source, candidate)
}

// Writable reports the file a transaction renames onto and, when there is none,
// why. GET /api/config states both, so an operator learns whether this node can
// be edited before they try to edit it.
//
// One method rather than two, and one Load rather than two, because the pair is
// the invariant: a node with a document has no refusal and a node with a refusal
// has no document. Two accessors read two independent snapshots, and a reload
// landing between them would answer with a path and a refusal together, or with
// neither — and neither is exactly the shape ("writable, with no path") that
// install's default case exists to keep off the wire. Holding the invariant in
// the type and then handing callers two ways to break it is not holding it.
//
// It takes no mutex. The pointer is swapped whole, so a reader sees the value
// before a reload or the value after it, never a mix — and a report of the
// generation a transaction is about to replace is a report of a generation that
// was true when it was read, which is all this endpoint promises.
func (t *Transactions) Writable() (path, refusal string) {
	writable := t.writable.Load()
	if writable.document == nil {
		return "", writable.refusal
	}
	return writable.document.Path(), writable.refusal
}

// Declared is the text of one channel's or template's declaration as the
// operator wrote it, with the tag a save of it is pinned against: what
// GET /api/config/channels/{id} and /templates/{id} answer, for the console's
// editor (dev-1512), and the body PUT takes back unchanged.
//
// It answers the document and never the snapshot: /api/streams reports
// lifecycle, heartbeat age and a config *hash*, none of which is a field an
// operator edits, and the effective rendering has already merged every template
// into the channels that named it — so an editor built from either would offer
// a template-shaped channel with no template and sever the link on save
// (config.Document's opening comment).
//
// It takes the action rather than a section name so that what the editor reads
// back and what it saves are the same value: a route that could read a channel
// and save a template would be a second spelling of the same pair.
//
// It takes mu, unlike Writable, because it reads the syntax tree rather than the
// pointer to it — and that tree is a transaction's scratch space, staged into
// and unstaged again inside Apply. A read outside the lock could answer a
// rejected edit that the transaction was about to take back. The tag is read
// under the same lock, so the text and its tag are one reading. The cost is that
// the read waits behind a transaction in flight, which is the same bound Apply
// is under and is not a cost /readyz pays.
//
// A result whose Status is not 200 is a refusal in Apply's shape: 503 for a
// node with no document it may write, 404 for a member the document does not
// declare, 422 for one it declares in more than one top-level field, which the
// editor has no single place to read.
func (t *Transactions) Declared(action TransactionAction, id string) (body []byte, result TransactionResult) {
	t.mu.Lock()
	defer t.mu.Unlock()

	cfg, generation := t.store.Current()
	result = TransactionResult{Status: http.StatusOK, Generation: generation, ETag: cfg.ETag(generation)}
	refuse := func(status int, refusal string) ([]byte, TransactionResult) {
		result.Status, result.Refusal = status, refusal
		return nil, result
	}

	writable := t.writable.Load()
	if writable.document == nil {
		return refuse(http.StatusServiceUnavailable,
			"this node has no configuration document it may write: "+writable.refusal)
	}

	var declared bool
	var err error
	switch action {
	case PutChannel, DeleteChannel:
		body, declared, err = writable.document.DeclaredChannel(id)
	case PutTemplate, DeleteTemplate:
		body, declared, err = writable.document.DeclaredTemplate(id)
	default:
		return refuse(http.StatusInternalServerError,
			fmt.Sprintf("monitor: %q names nothing this node edits a piece at a time", action))
	}
	var invalid *config.Error
	switch {
	case errors.As(err, &invalid) && len(invalid.Fields) > 0:
		// A member declared in more than one top-level field, which PUT and
		// DELETE answer at 422 as well.
		return refuse(http.StatusUnprocessableEntity, invalid.Fields[0].Msg)
	case err != nil:
		return refuse(http.StatusInternalServerError,
			"the writable configuration document could not be read: "+err.Error())
	case !declared:
		// Not the node's failure. A node can run a channel that arrived from
		// another layer of the precedence chain, and editing it here would write
		// a second declaration of it into a file that never had one.
		return refuse(http.StatusNotFound, fmt.Sprintf("%s does not declare %s, so there is nothing here to edit; "+
			"it reaches this node from another layer of the precedence chain",
			writable.document.Path(), strings.TrimSpace(TransactionRequest{Action: action, ID: id}.target())))
	}
	return body, result
}

// Apply runs one transaction and answers with the plan or the refusal.
//
// The order below is the contract, not an arrangement, and the first two steps
// are in front of the staging for two separate reasons.
//
// The precondition is first because auth_test.go's route walk issues a *real*
// request against every registered route — testroutes.Route.Target fills {id}
// with the literal "x" and the walk presents a valid token — so a
// DELETE /api/config/channels/{id} that staged before it checked would attempt
// a real delete of a channel called "x" on every `go test ./internal/monitor`.
// Refusing a request with no If-Match before anything is touched is what makes
// the walk harmless, and 428 is not 401, so the walk still passes.
//
// The re-read is second because If-Match cannot see the disk: the tag moves
// with the loaded generation, and an out-of-band edit moves neither member of
// it (render.go). Both checks happen under the lock, because a precondition
// evaluated outside it is the concurrent-PUT hole this type exists to close.
func (t *Transactions) Apply(ctx context.Context, req TransactionRequest) TransactionResult {
	t.mu.Lock()
	defer t.mu.Unlock()

	cfg, generation := t.store.Current()
	result := TransactionResult{Generation: generation, ETag: cfg.ETag(generation)}

	// One line per transaction, applied or refused, written from one place so
	// the two cannot drift into two vocabularies (MON-9).
	defer func() { t.audit(ctx, req, result) }()

	// First, and under the mutex. A draining node is stopping its channels, and
	// a transaction that reconciled after that stop started the whole channel
	// set again — stopped is terminal, so every channel planned as a restart
	// (dev-573). Read under the mutex, the flag and the drain's Quiesce leave no
	// gap: a transaction holding it when the drain begins finishes before the
	// channels stop, and one that takes it after the drain began is refused here.
	if t.draining() {
		result.Status = http.StatusServiceUnavailable
		result.Refusal = drainingRefusal + "; send the change to a node that is not shutting down"
		return result
	}
	// A takeover is checked here for the drain's reason: under the mutex, so a
	// transaction holding it when the takeover begins finishes first, and one
	// that takes it after is refused rather than undone at the hand-over or
	// answered and never applied (dev-2684).
	if t.takingOver != nil && t.takingOver() {
		result.Status = http.StatusServiceUnavailable
		result.Refusal = TakeoverRefusal + "; send the change again once it has ended"
		return result
	}
	if status, refusal := checkIfMatch(req.IfMatch, result.ETag, generation); status != 0 {
		result.Status, result.Refusal = status, refusal
		return result
	}
	// One reading of the writable value for the whole transaction. It cannot
	// move underneath this: a commit below and a reload's adopt both replace it
	// under the mutex this function holds.
	writable := t.writable.Load()
	if writable.document == nil {
		result.Status = http.StatusServiceUnavailable
		result.Refusal = "this node has no configuration document it may write: " + writable.refusal
		return result
	}
	document := writable.document

	current, err := os.ReadFile(document.Path())
	if err != nil {
		result.Status = http.StatusInternalServerError
		result.Refusal = "the writable configuration document could not be read: " + err.Error()
		return result
	}
	if !bytes.Equal(current, writable.onDisk) {
		result.Status = http.StatusConflict
		result.Refusal = fmt.Sprintf(
			"%s has changed since this node last read it, and this transaction would render over that edit; "+
				"send this node SIGHUP to adopt the file as it stands — the reload re-opens it, and one that "+
				"cannot load it leaves this node on the generation it is running — then GET /api/config for a "+
				"fresh ETag and retry",
			document.Path())
		return result
	}

	// The document as it stands, so every refusal after this point can put it
	// back. A rejected transaction touches neither disk nor memory, and the
	// in-memory syntax tree is memory: leaving a rejected edit staged in it
	// would make the *next* transaction write a document nobody submitted.
	before, err := document.Render()
	if err != nil {
		result.Status = http.StatusInternalServerError
		result.Refusal = "the writable configuration document could not be rendered: " + err.Error()
		return result
	}
	committed := false
	defer func() {
		if !committed {
			// Replace re-parses text this document rendered a moment ago, so
			// the only way it can fail is a bug in the formatter — and there is
			// nothing useful to do about that here except say so, since the
			// refusal the caller is about to read is the more important half.
			if err := document.Replace(before); err != nil {
				t.logger.Error("a refused transaction could not be unstaged", "error", err)
			}
		}
	}()

	if status, errs := stage(document, req); status != 0 {
		result.Status, result.Errors = status, errs
		if len(errs) == 0 {
			result.Refusal = "the edit could not be staged"
		}
		return result
	}

	rendered, err := document.Render()
	if err != nil {
		result.Status = http.StatusInternalServerError
		result.Refusal = "the staged document could not be rendered: " + err.Error()
		return result
	}

	// The whole precedence chain, not the staged bytes: Document.Sources hands
	// back the caller's chain with the writable slot replaced, so a flags layer
	// that contradicts the edit fails here exactly as it would on SIGHUP, and at
	// the same field (config.Document.Sources).
	load := config.Load
	if t.load != nil {
		load = t.load
	}
	next, err := load(document.Sources()...)
	if err != nil {
		var invalid *config.Error
		if errors.As(err, &invalid) {
			result.Status, result.Errors = http.StatusUnprocessableEntity, invalid.Fields
			return result
		}
		result.Status = http.StatusInternalServerError
		result.Refusal = err.Error()
		return result
	}
	// What the generation needs from outside the document, resolved while a
	// refusal can still leave the node as it was (Options.Resolve, dev-450). The
	// error names a reference and never its value (config.ResolveSecret).
	install, settle := func() {}, func() {}
	var warnings []config.FieldError
	var rotated []string
	if t.resolve != nil {
		if install, settle, warnings, rotated, err = t.resolve(next); err != nil {
			result.Status = http.StatusUnprocessableEntity
			// A refusal that points at fields says so in the fields, as Load's
			// does (dev-615); any other is one sentence.
			if invalid := (*config.Error)(nil); errors.As(err, &invalid) {
				result.Errors = invalid.Fields
			} else {
				result.Refusal = err.Error()
			}
			return result
		}
	}

	// Nothing above this line has touched the disk or the running node, which is
	// what makes the ordering the guarantee rather than rollback machinery
	// (OPS-5, ADR-0011). Below it, the write is atomic — temp file, rename — so
	// a reader of the file sees one document or the other and never a mixture.
	if err := t.write(document.Path(), rendered); err != nil {
		result.Status = http.StatusInternalServerError
		result.Refusal = err.Error()
		return result
	}
	// The same document, with the bytes this transaction just put on disk. A
	// commit moves what this node believes the file holds and nothing else;
	// replacing the document is a reload's job (Reload).
	t.writable.Store(&writableDocument{document: document, onDisk: rendered})
	committed = true

	// Swap then reconcile, in that order and never the other, for the reason
	// the signal path states: what the hub converges on has to be what
	// /api/config already reports, or an operator reading the two sees a node
	// running a generation it says it is not.
	//
	// The snapshot handed to both is the one this transaction validated, so the
	// document is loaded exactly once per transaction and the plan in the
	// response is the plan that ran. Calling the signal path's reapply instead
	// would re-read the sources and load the file a second time.
	//
	// What Resolve returned brackets the reconcile: install before it, so a
	// channel it starts finds what it needs, and settle after it, once the
	// channels this generation removed have stopped (Options.Resolve).
	//
	// The reconcile does not inherit the request's cancellation. A client that
	// goes away — curl closed, a tab shut, a proxy timing out — has already had
	// its generation swapped in, and cutting the drains short would install
	// replacements and settle while the old pipelines are still finishing
	// (dev-491). The drain deadline still bounds it: the reconcile supplies that
	// itself (cmd/open-origin's reconcileGeneration), so the answer may outlive
	// the client, which is harmless.
	result.Generation = t.store.Swap(next)
	for _, warning := range warnings {
		if warning.Msg == KeyRotated {
			t.logger.WarnContext(ctx, KeyRotated, "path", warning.Path, "generation", result.Generation)
			continue
		}
		t.logger.WarnContext(ctx, UnreadableUnchangedSecret,
			"path", warning.Path, "problem", warning.Msg, "generation", result.Generation)
	}
	result.TakesEffectOnRestart = t.restartRequired(ctx, next, result.Generation, rotated)
	// The window fit is said beside them and logged by the reconcile (dev-775).
	result.Warnings = slices.Concat(warnings, t.fit(next))
	t.held.Store(&heldFindings{warnings: result.Warnings, restart: result.TakesEffectOnRestart})
	install()
	result.ETag = next.ETag(result.Generation)
	t.extendWriteDeadline(ctx, next)
	result.Plan = renderPlan(t.reconcile(context.WithoutCancel(ctx), next))
	settle()
	result.Status = http.StatusOK
	return result
}

// Refuse records a mutating request that never became a transaction, and answers
// in the shape one would have.
//
// A route reads its bounded body before it calls Apply (handler.go), so a
// document larger than the route accepts is refused at the door. It is still a
// mutating attempt, and a mutating attempt that left no audit line would be the
// one hole in MON-9's record — so it is written here, by the same function every
// other outcome is written by, rather than by a second log call in the handler
// that could drift into a second vocabulary.
//
// It takes no lock: it reads the store, which has its own, and changes nothing.
func (t *Transactions) Refuse(ctx context.Context, req TransactionRequest, status int, refusal string) TransactionResult {
	cfg, generation := t.store.Current()
	result := TransactionResult{
		Status:     status,
		Generation: generation,
		ETag:       cfg.ETag(generation),
		Refusal:    refusal,
	}
	t.audit(ctx, req, result)
	return result
}

// stage applies the request's edit to the document the transaction read, and
// returns the status a failure answers with. A zero status is success.
//
// The document is a parameter rather than read from the receiver: a transaction
// reads the writable value once and every step of it — this one included — works
// on that reading, so a reload landing between two steps cannot make one step
// stage into a document another step is not writing (Reload).
//
// The two failure shapes are different answers and not one: a body that is not
// CUE is the operator's text and comes back as field errors at 422, while a
// delete of something the document does not declare is 404 — the difference
// between "this is wrong" and "this was never here", which is the difference
// between an edit to retry and an edit to stop making.
func stage(document *config.Document, req TransactionRequest) (int, []config.FieldError) {
	var err error
	switch req.Action {
	case ReplaceDocument:
		err = document.Replace(req.Document)
	case PutChannel:
		err = document.StageChannel(req.ID, req.Document)
	case DeleteChannel:
		err = document.DeleteChannel(req.ID)
	case PutTemplate:
		err = document.StageTemplate(req.ID, req.Document)
	case DeleteTemplate:
		err = document.DeleteTemplate(req.ID)
	default:
		return http.StatusInternalServerError, []config.FieldError{
			{Msg: fmt.Sprintf("monitor: %q is not a transaction this node has", req.Action)}}
	}
	if err == nil {
		return 0, nil
	}

	var invalid *config.Error
	if errors.As(err, &invalid) {
		return http.StatusUnprocessableEntity, invalid.Fields
	}
	if req.Action == DeleteChannel || req.Action == DeleteTemplate {
		return http.StatusNotFound, []config.FieldError{{Path: req.target(), Msg: err.Error()}}
	}
	return http.StatusUnprocessableEntity, []config.FieldError{{Path: req.target(), Msg: err.Error()}}
}

// checkIfMatch is the precondition every mutating route requires, and it
// requires it — there is no unconditional write on this API.
//
// Absent is 428 rather than a silent overwrite: two operators editing the same
// node through the same API is the ordinary case, and a PUT with no
// precondition is one of them losing an edit without either of them finding
// out. 428 is the status written for exactly this (RFC 6585 §3): the origin
// refuses, and names the condition the request has to carry.
//
// "Absent is 428" is what *this* function answers, and it is the whole answer
// only for a request that reaches Apply. A body larger than its route accepts
// is refused 413 by the route before Apply is called (handler.go's transact,
// through Refuse), so an oversized document with no If-Match is answered 413 and
// never 428. That ordering follows from where the precondition lives, which is
// here: one implementation of it, inside the transaction, reached by a route
// only after the route has read the body it was handed — so a body too large to
// read never gets this far. Both outcomes refuse, both leave the same audit line
// (Refuse), and neither stages anything; the difference is which sentence the
// operator reads first.
//
// "*" is refused rather than honoured. RFC 9110 §13.1.1 gives it the meaning
// "any current representation", which in an API whose whole point is
// commit-or-refuse is a way of spelling "overwrite whatever is there" — the one
// request this route must not accept, and one a client sends by having a
// precondition-shaped field it never filled in.
//
// A weak tag never matches: If-Match is defined to use the strong comparison
// function, and Config.ETag is a strong tag (render.go).
//
// A status of 0 is the tag matching, and the only outcome with nothing to say.
func checkIfMatch(header, tag string, generation uint64) (status int, message string) {
	header = strings.TrimSpace(header)
	if header == "" {
		return http.StatusPreconditionRequired,
			"If-Match is required on every mutating control route: " +
				"GET /api/config, take its ETag, and send it back — an unconditional write would " +
				"silently overwrite an edit made between the two requests"
	}
	if header == "*" {
		return http.StatusPreconditionFailed, fmt.Sprintf(
			"If-Match: * means \"any current representation\", which is a way of writing "+
				"\"overwrite whatever is there\"; this node is at generation %d, "+
				"send that generation's ETag instead", generation)
	}
	for _, candidate := range strings.Split(header, ",") {
		if strings.TrimSpace(candidate) == tag {
			return 0, ""
		}
	}
	return http.StatusPreconditionFailed, fmt.Sprintf(
		"the If-Match this request carried is not this node's current entity tag; "+
			"it is at generation %d, whose tag is on this response — GET /api/config and retry", generation)
}

// renderPlan turns the reapply's decision into the body's plan. Every channel
// the generation knows about is a line, unchanged ones included: the plan is
// what an operator reads to find out that editing one channel's window did not
// touch the other forty-nine, and a plan that only listed what moved would leave
// them to infer it (NFR-4's isolation, made observable).
func renderPlan(steps []hub.ReconcileStep) []PlanStep {
	out := make([]PlanStep, 0, len(steps))
	for _, step := range steps {
		out = append(out, PlanStep{
			Channel: string(step.Channel),
			Action:  string(step.Action),
			From:    step.From,
			To:      step.To,
			Reason:  step.Reason,
		})
		if step.Unfinished {
			out[len(out)-1].Unfinished = hub.UnfinishedStop
		}
	}
	return out
}

// writeDeadlineKey is the request context's key for the extender a mutating
// route installs (handler.go's extendsWriteDeadline).
type writeDeadlineKey struct{}

// extendWriteDeadline moves the answer's write deadline past the reconcile
// about to run, which may take next's whole drainTimeout. The control listener's
// writeTimeout runs from when the request was read, and at the defaults the two
// are equal, so a reconcile that spent its deadline left the server closing the
// connection before the answer to an applied edit was written (dev-771). It runs
// here, under the lock, so the wait for the lock is behind it too; the listener's
// own writeTimeout is then the answer's budget after the reconcile. A listener
// with no writeTimeout has no deadline to move, and a request that did not come
// through a mutating route has no extender.
func (t *Transactions) extendWriteDeadline(ctx context.Context, next *config.Config) {
	extend, _ := ctx.Value(writeDeadlineKey{}).(func(time.Duration))
	if extend == nil {
		return
	}
	if by, moves := t.afterWait(next.Listeners.DrainTimeout.Duration()); moves {
		extend(by)
	}
}

// afterWait is how far from now an answer's write deadline is moved when the
// answer may wait up to wait before it has anything to write: the wait, then
// the control listener's own writeTimeout, which otherwise runs from when the
// request was read. moves is false for a listener with no writeTimeout, which
// has no deadline to move. The mutating routes (dev-771) and the series routes
// both move theirs by it.
func (t *Transactions) afterWait(wait time.Duration) (by time.Duration, moves bool) {
	if t.bound == nil {
		return 0, false
	}
	write := t.bound.Listeners.Control.WriteTimeout.Duration()
	return wait + write, write > 0
}

// audit is MON-9's record of a transaction and MON-10's record of who made it,
// and it is one line whether the transaction applied or was refused.
//
// The actor is the credential's *name* — the env:NAME or file:/path reference it
// was resolved from — because that is what an operator rotates and what a
// reviewer of this log is allowed to learn. The token itself never reaches
// Auth's fields (auth.go keeps a digest), so there is nothing here to leak even
// by accident, and a test asserts the token string appears in neither outcome's
// line.
//
// The route is the registered pattern and the target is the section and id the
// request named, kept apart on purpose: the pattern is bounded by the router's
// tree, the id is operator free text, and only the latter is the caller's to
// choose (MON-12's argument, one surface over).
func (t *Transactions) audit(ctx context.Context, req TransactionRequest, result TransactionResult) {
	level, outcome := slog.LevelInfo, "applied"
	if result.Status != http.StatusOK {
		level, outcome = slog.LevelWarn, "refused"
	}
	t.logger.Log(ctx, level, "control transaction",
		"actor", req.Actor,
		"method", req.Method,
		"route", req.Route,
		"target", req.target(),
		"outcome", outcome,
		"status", result.Status,
		"generation", result.Generation,
		"plan", planSummary(result.Plan),
		"detail", auditDetail(result))
}

// planSummary renders the plan as the one field a log line can carry it in:
// "news=restart sports=unchanged". The full plan is in the response body, which
// is where a machine reads it; this is for the operator reading the log after
// the connection that made the change has gone.
func planSummary(plan []PlanStep) string {
	if len(plan) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(plan))
	for _, step := range plan {
		part := step.Channel + "=" + step.Action
		if step.Unfinished != "" {
			part += "(" + step.Unfinished + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// auditDetail is why a refused transaction was refused, in the same field for
// every shape of refusal: the sentence for the ones with no field to point at,
// and the offending paths for the ones config.Load reported.
//
// It carries the paths and not the messages, and never a value. A #SecretRef
// field's message names the field; the *value* an operator pasted into it is the
// credential itself, and the log is where a leaked credential lives longest
// (OPS-5, DRM-8).
func auditDetail(result TransactionResult) string {
	if result.Status == http.StatusOK {
		return ""
	}
	if len(result.Errors) > 0 {
		paths := make([]string, 0, len(result.Errors))
		for _, field := range result.Errors {
			if field.Path != "" {
				paths = append(paths, field.Path)
			}
		}
		if len(paths) > 0 {
			return "invalid at " + strings.Join(paths, ", ")
		}
		return fmt.Sprintf("%d validation errors", len(result.Errors))
	}
	return result.Refusal
}
