package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// takeOver is serve --takeover's half of the hand-off (ADR-0017, #2263, #2264):
// the listening sockets and anchors of the node running on this segdir, taken
// over its hand-off socket before anything here binds, and installed for the
// binds to take, with the queues its readers read what that node forwards
// from, ahead of the sockets. The running node goes on reading, packaging and
// writing until it seals (takeOverWrites). A node with no hand-off socket to
// reach is refused.
func takeOver(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*handoff.Taking, error) {
	if !cfg.Node.Spills() {
		return nil, errors.New("--takeover needs node.segdir and node.segdirQuota: the running node's " +
			"hand-off socket is under the segdir")
	}
	received, err := handoff.Takeover(ctx, store.HandoffSocket(cfg.Node.SegDir))
	if errors.Is(err, handoff.ErrVersion) {
		// The running node reads this process's version and refuses too (#2348).
		logger.Error("the takeover is refused before the seal; the running node runs on and this process exits",
			"error", err)
		return nil, fmt.Errorf("%w: %w", errTakeoverEnded, err)
	}
	if err != nil {
		return nil, fmt.Errorf("--takeover: %w", err)
	}
	handoff.Inherit(received.Sockets)
	received.Queue()
	asked, granted := received.Buffer()
	logger.Info("took the running node's listening sockets and anchors over its hand-off socket",
		"sockets", len(received.Sockets), "anchors", len(received.Anchors),
		"receive_buffer_requested_bytes", asked, "receive_buffer_granted_bytes", granted)
	return received, nil
}

// logWithdrawn says, in one INFO line, which rows a taker's Release withdrew:
// under withdrawn each concealment row as channel/configID/track/position, and
// under missing_withdrawn each missing span as channel/configID/track/from-to,
// named once though both its rows go (#2501). The journal logged each at
// append, and no route or file holds it any longer (the user, on #2491). The
// two keys are apart so the trial's count of withdrawn concealment rows reads
// withdrawn alone (hack/fieldtrial/trial.py). A release that withdrew none
// logs nothing, as the running node's never do.
func logWithdrawn(logger *slog.Logger, rows []timeline.Record) {
	var concealed, missing []string
	for _, record := range rows {
		switch row := record.Event.(type) {
		case api.SegmentConcealed:
			concealed = append(concealed, fmt.Sprintf("%s/%d/%s/%d", record.Scope.Channel, row.ConfigID, row.Track,
				row.Position))
		case api.SegmentsMissing:
			if span := fmt.Sprintf("%s/%d/%s/%d-%d", record.Scope.Channel, row.ConfigID, row.Track, row.From,
				row.To); !slices.Contains(missing, span) {
				missing = append(missing, span)
			}
		}
	}
	var attrs []any
	if len(concealed) > 0 {
		attrs = append(attrs, "withdrawn", concealed)
	}
	if len(missing) > 0 {
		attrs = append(attrs, "missing_withdrawn", missing)
	}
	if len(attrs) > 0 {
		logger.Info("withdrew the segment.concealed and segments.missing events for positions this node "+
			"serves as the running node cut them", attrs...)
	}
}

// unwrittenNames names each run Release could not write as
// channel/configID/track/from-to, To exclusive, as logWithdrawn names a span.
func unwrittenNames(runs []store.Unwritten) []string {
	names := make([]string, len(runs))
	for i, run := range runs {
		names[i] = fmt.Sprintf("%s/%d/%s/%d-%d", run.Track.Channel, run.Track.ConfigID, run.Track.Track, run.From, run.To)
	}
	return names
}

// splitUnread parts Release's error into its failed reads of the volume's
// committed positions (store.ErrUnreadVolume) and everything else.
func splitUnread(err error) (unread, other error) {
	parts := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		parts = joined.Unwrap()
	}
	var reads, rest []error
	for _, part := range parts {
		if errors.Is(part, store.ErrUnreadVolume) {
			reads = append(reads, part)
		} else {
			rest = append(rest, part)
		}
	}
	return errors.Join(reads...), errors.Join(rest...)
}

// releaseHeld is Release on the running node's take-back, whose lines name no
// position: the ring marks each one missing as it lets it go (#2523).
func releaseHeld(tier takeoverTier) error {
	_, err := tier.Release()
	return err
}

// bookedReclaimer is the taker's tier saying what its Release made of the
// removals its held sweep booked (store.Spill.Reclaimed, #2683).
type bookedReclaimer interface {
	Reclaimed() (store.Reclamation, error)
}

// reclaimed hands Release's reclamation to reclaimSegDir, so the lines a sweep
// prints are printed when its removals happen: on a taker, at its release.
type reclaimed struct {
	done store.Reclamation
	err  error
}

func (reclaimed) Put(api.TrackRef, int64, []byte) error { return nil }

func (r reclaimed) ReclaimPreviousRunsKeeping(_, _ []api.ChannelID) (store.Reclamation, error) {
	return r.done, r.err
}

// errTakeoverEnded ends a serve --takeover the running node refused, or that
// ended before this process answered: it wrote nothing past what it committed,
// and the running node runs on. Its one ERROR line is logged where it happens, so runServe does
// not print it again.
var errTakeoverEnded = errors.New("serve --takeover ended before it answered the running node")

// errTakerUnanswered is a sealed takeover whose taker, alive or not, did not
// answer within the drain timeout: the running node ends it as a gone one's (#2331).
var errTakerUnanswered = errors.New("the taker did not answer")

// errStoppedBeforeAnswer is a sealed takeover whose running node was stopped
// (SIGTERM, SIGINT) before the taker answered: it ends the takeover as a gone
// taker's, so what it held is written before it exits (#2662, the user 2026-12-10).
var errStoppedBeforeAnswer = errors.New("this node was stopped before the taker answered")

// takeoverTier is what a takeover asks of a node's spill tier (*store.Spill),
// on either side of it.
type takeoverTier interface {
	Hold()
	Observe(fn func(track api.TrackRef, seg int64, data []byte))
	Seal(ctx context.Context) error
	SealBound(floor time.Duration) (bound, perPack time.Duration, packs int)
	Release() ([]store.Unwritten, error)
	Drop()
	TakeTerm(channel api.ChannelID) error
	TakeTermFrom(channel api.ChannelID, from api.Term) error
}

// takeOverWrites is the taker's half of the seal (ADR-0017, #2264): it waits for
// the running node to seal, then sweeps the segdir, takes each channel's writer
// term and answers. Only once the running node has acknowledged the answer, by
// its 'E' or by a connection that ends with every writer term still this
// node's, does it write what its channels packaged meanwhile past what that
// node committed (#2516). A refusal, a running node gone before it sealed, a
// SIGTERM or SIGINT before the answer, or a take-back after it ends the run
// with errTakeoverEnded, having written nothing; so does a SIGTERM or SIGINT
// after the answer that the running node does not acknowledge within the drain
// timeout of the stop, with errTakeoverInterrupted. Once acknowledged it waits for
// the running node to stop reading, which binds the SRT door, and to package
// what it read and exit, so the two never accept at once.
func takeOverWrites(start *startWatch, taking *handoff.Taking, cfg *config.Config, logger *slog.Logger,
	tier takeoverTier, segments *store.Memory, events *timeline.InProcess, predecessor *atomic.Bool,
	srt *ingest.SRTDoor) error {
	var ended error
	select {
	case <-taking.Sealed():
		ended = taking.Outcome()
	case <-start.stopped:
		ended = fmt.Errorf("stopped by %s", start.signal)
	}
	if ended == nil {
		if swept, ok := tier.(store.WriteThrough); ok {
			reclaimSegDir(logger, swept, cfg)
		}
		// Each term only from the one the running node sealed under: one it
		// took back since ends the takeover here, with nothing written (#2331).
		for _, id := range cfg.ChannelIDs() {
			ended = errors.Join(ended, tier.TakeTermFrom(id, taking.SealedTerm(id)))
		}
		if ended != nil {
			// The running node's refusal, when it has arrived, says why.
			ended = errors.Join(ended, taking.Refused())
		}
	}
	// While the volume's top is the running node's, and before the answer: the
	// ring gives up each position of its own cut there whose bytes are not the
	// volume's, and the log its concealed rows for every position it then
	// serves as the volume holds it (#2489).
	var yielded store.Yielded
	if ended == nil {
		yielded, ended = segments.Yield()
	}
	// A signal after the seal still ends the takeover before the answer (R2-B1
	// of PR #2311): answering would hand the running node over to a taker that
	// then drains. This node has written nothing, so the running node takes its
	// terms back over its own packs (#2516).
	select {
	case <-start.stopped:
		if ended == nil {
			ended = fmt.Errorf("stopped by %s", start.signal)
		}
	default:
	}
	if ended != nil {
		logger.Error("the takeover ended before this node answered; it exits, and the running node runs on",
			"error", ended)
		return errTakeoverEnded
	}
	predecessor.Store(false)
	taking.Answer()

	// Not bounded by the drain timeout: until the running node's 'E', or its
	// connection's end, this node cannot tell a takeover from a take-back, so it
	// says once that the wait has passed the drain timeout of the answer. A SIGTERM
	// or SIGINT is waited out for the drain timeout from when this wait sees it,
	// then this node exits having written nothing; an 'E' that has arrived by then
	// is the takeover still (D-2516-3, D-2516-7, the user 2026-12-03).
	drain := cfg.Listeners.DrainTimeout.Duration()
	unconfirmed := time.NewTimer(drain)
	defer unconfirmed.Stop()
	stopped, stop := start.stopped, (<-chan time.Time)(nil)
	for acknowledged := false; !acknowledged; {
		select {
		case <-taking.Ended():
			acknowledged = true
		case <-unconfirmed.C:
			logger.Warn("the running node has not confirmed the takeover within the drain timeout of this node's "+
				"answer; this node writes and serves nothing until it does. Ending the running node's process "+
				"(SIGKILL if a SIGTERM does not end it) lets this node write what it holds and serve; stopping this "+
				"node loses the channels' media since the seal",
				"drain_timeout", drain.String())
		case <-stopped:
			stopped, stop = nil, time.After(drain)
		case <-stop:
			select {
			case <-taking.Ended():
				acknowledged = true
			default:
				logger.Error("serve --takeover was stopped, and the running node did not confirm the takeover "+
					"within the drain timeout of the stop; this node exits having written nothing, so if the running "+
					"node read its answer, every channel's media since the seal is on no volume and nothing serves "+
					"until a node is started", "signal", start.signal.String(), "drain_timeout", drain.String())
				return errTakeoverInterrupted
			}
		}
	}
	// A running node that gave up on the answer refuses, then takes its terms
	// back before it closes, and one that handed over does neither: a refusal,
	// or a term past the one this node took, is a takeover ended before the
	// answer reached it, so this node exits having written, read and accepted
	// nothing (#2347, #2516).
	moved := taking.Refused()
	for _, id := range cfg.ChannelIDs() {
		if term, _ := events.WriterTerm(id); term > taking.SealedTerm(id)+1 {
			moved = errors.Join(moved, fmt.Errorf("channel %s is at writer term %d, past the %d this node took",
				id, term, taking.SealedTerm(id)+1))
		}
	}
	if moved != nil {
		logger.Error("the running node took the takeover back before this node's answer reached it; it exits, "+
			"and the running node runs on", "error", moved)
		return errTakeoverEnded
	}
	// Only now, with the running node's writes dropped, does this node write
	// what it held since its start: a late answer leaves the volume and the log
	// the running node's alone (D-2516-1, the user 2026-12-03).
	unwritten, err := tier.Release()
	if booked, ok := tier.(bookedReclaimer); ok {
		done, reclaimErr := booked.Reclaimed()
		reclaimSegDir(logger, reclaimed{done, reclaimErr}, cfg)
	}
	unread, err := splitUnread(err)
	switch {
	case len(unwritten) > 0:
		attrs := []any{"unwritten", unwrittenNames(unwritten)}
		if err != nil {
			attrs = append(attrs, "error", err)
		}
		logger.Error("this node could not write every position it held since the seal; it serves on, and each "+
			"is marked missing once memory lets it go", attrs...)
	case err != nil:
		logger.Error("this node could not write every record it held since the seal; it serves on", "error", err)
	}
	if unread != nil {
		logger.Error("this node could not read which positions the volume holds for a track it held since the "+
			"seal, so it wrote each one it held for it; it serves on", "error", unread)
	}
	// The running node's marks it adopts leave out the positions its ring
	// serves, which it marks itself once it lets them go (#2576).
	var serves func(api.TrackRef, int64) bool
	if segments != nil {
		serves = func(ref api.TrackRef, seg int64) bool { _, _, err := segments.Read(ref, seg); return err == nil }
	}
	if err := events.ReleaseServing(yielded.FromVolume, serves); err != nil {
		logger.Error("this node could not write the events it held since the seal; it serves on", "error", err)
	} else {
		logWithdrawn(logger, events.Withdrawn())
	}
	// Said only once no take-back is found, so a fenced taker logs its ERROR alone (the user, on #2347).
	logger.Info("the running node sealed and this node answered: it writes from here on")
	taking.Hand()
	if srt != nil {
		if err := srt.Bind(); err != nil {
			// Not retried: a retry would race the running node's exit with no
			// bound (#2665).
			logger.Error("the srt door could not take the running node's port; this node serves on with no "+
				"srt door, and does not retry the bind", "error", err)
		}
	}
	// The running node drains within its drain timeout (takenOver), waited for
	// here from the end of this node's Release, however late its 'E' came
	// (D-2516-6, the user 2026-12-03). One whose connection ended with no 'E'
	// never said what it had and has gone: this node serves at once (D-2516-9).
	expiry := time.NewTimer(drain)
	defer expiry.Stop()
	expired := false
	wait := func(c <-chan struct{}) {
		if !expired {
			select {
			case <-c:
			case <-expiry.C:
				expired = true
			}
		}
	}
	if taking.SentEnd() {
		wait(taking.CaughtUp())
	}
	wait(taking.Gone())
	if expired {
		logger.Warn("the running node stopped reading, but had not been caught up with and exited within the "+
			"drain timeout after that; serving on", "drain_timeout", drain.String())
	}
	return nil
}

// holdSegDir holds the segdir for the run (store.HoldSegDir), and returns what
// lets it go. A plain start on a segdir a running node holds is refused with one
// ERROR and a failed exit (user, #2262): starting would take the running node's
// writer term and stop its channels. The ERROR is logged here, so runServe does
// not print the error again.
func holdSegDir(cfg *config.Config, takeover bool, logger *slog.Logger) (release func(), err error) {
	if !cfg.Node.Spills() {
		return func() {}, nil
	}
	release, err = store.HoldSegDir(cfg.Node.SegDir, takeover)
	switch {
	case !errors.Is(err, store.ErrSegDirHeld):
	case takeover:
		logger.Error("another start is taking this segdir, so this takeover is refused; retry once that start "+
			"has finished", "segdir", cfg.Node.SegDir)
	default:
		logger.Error("a running node holds this segdir, so this start is refused; serve --takeover takes "+
			"a running node over", "segdir", cfg.Node.SegDir)
	}
	return release, err
}

// errTakeoverInterrupted ends a serve --takeover that a SIGTERM or SIGINT
// stopped while it waited for the running node. Its one ERROR line is logged
// where it happens, so runServe does not print it again.
var errTakeoverInterrupted = errors.New("serve --takeover was stopped before the running node handed over")

// takeOver runs serve --takeover's half of the hand-off until the running node
// has handed over or the first SIGTERM or SIGINT arrives, which ends the wait with one ERROR and a failed exit
// (user, #2263): the start's watch holds those signals, so without this only a
// SIGKILL ended a takeover whose running node never answered. How long it may
// wait with no signal is #2264's.
func (w *startWatch) takeOver(cfg *config.Config, logger *slog.Logger) (*handoff.Taking, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	go func() {
		select {
		case <-w.stopped:
			cancel(errTakeoverInterrupted)
		case <-ctx.Done():
		}
	}()
	taking, err := takeOver(ctx, cfg, logger)
	if errors.Is(err, errTakeoverInterrupted) {
		logger.Error("serve --takeover was stopped before the running node handed its sockets over; "+
			"nothing was taken, exiting", "signal", w.signal.String(), "path", store.HandoffSocket(cfg.Node.SegDir))
	}
	return taking, err
}

// serveHandoff opens the hand-off socket a later serve --takeover takes this
// node's listening sockets and anchors from (ADR-0017, #2263), and returns what
// closes it. A node that cannot open it starts without it, says so once, and
// cannot be taken over (user, 2026-11-22).
//
// Once a taker has the sockets this node runs on as before, reading,
// packaging and writing, and forwards what it reads (rule b, user 2026-11-24).
// Each pack it cuts is the same-cut gate's: once both processes cut a position
// alike on every track it forwards (forwardedTracks), it seals; a position cut differently, or no
// agreement within sameCutBound, refuses the takeover before the seal. The seal holds its log and spill writes and
// commits every pack it has open; a pack it cannot commit refuses the takeover
// and the node writes again (user, 2026-11-24). Once the taker answers,
// the held writes are dropped and the loop stops the node (takenOver). A taker
// gone before it answers, or silent for the drain timeout after the seal
// (#2331), leaves the node to take its writer terms back and write what it
// held: it never stopped serving. Forwarding never waits on the
// taker: one that stops reading before it is told the seal has the takeover
// taken back; once it was told, this node stops reading its sockets until the
// taker answers or goes, so what arrives waits in the sockets' buffers; and
// after it answered, an end it cannot take at once closes the connection
// (#2314, the user 2026-11-24). The send buffer a kernel grants short of the
// ask is said once (as #2266's udp line). channels is what the hub runs, which
// the gate is limited to (runningChannels); nil counts every configured one.
func serveHandoff(cfg *config.Config, logger *slog.Logger, listeners *output.Listeners,
	events *timeline.InProcess, configs *config.Store, clock timing.Clock, health *monitor.Health,
	channels func() []hub.State, tier takeoverTier, answers chan<- answeredTakeover,
	restart *restarter) (stop func()) {
	if !cfg.Node.Spills() {
		return func() {}
	}
	path := store.HandoffSocket(cfg.Node.SegDir)
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	var listener *net.UnixListener
	if err == nil {
		listener, err = handoff.Listen(path)
	}
	if err != nil {
		const msg = "this node starts without its hand-off socket, so serve --takeover cannot take it over"
		logger.Warn(msg, "path", path, "error", err)
		restart.opened(fmt.Sprintf("%s: %v", msg, err))
		return func() {}
	}
	restart.opened("")
	// ranOn logs a line that ends the takeover with this node running on, and
	// is the outcome of the press that started the taker, if one did.
	ranOn := func(level slog.Level, msg string, err error, args ...any) {
		logger.Log(context.Background(), level, msg, append([]any{"error", err}, args...)...)
		restart.ranOn(fmt.Sprintf("%s: %v", msg, err))
	}
	offer := func() handoff.Offer {
		sockets := handoff.DatagramSockets()
		maps.Copy(sockets, listeners.Sockets())
		return handoff.Offer{Sockets: sockets, Anchors: anchors(events, configs, clock)}
	}
	quit := make(chan struct{})
	quitHandoff := sync.OnceFunc(func() {
		close(quit)
		_ = listener.Close()
	})
	var shortBuffer sync.Once
	hand := func(h *handoff.Handoff) {
		h.LogTo(logger)
		restart.began()
		asked, granted := h.Buffer()
		logger.Info("passed this node's listening sockets and anchors to the process taking it over; "+
			"forwarding what it reads until both have cut a position alike on every track",
			"send_buffer_requested_bytes", asked, "send_buffer_granted_bytes", granted)
		if h.ShortBuffer() {
			shortBuffer.Do(func() {
				logger.Warn("hand-off send buffer smaller than requested", "requested_bytes", asked,
					"granted_bytes", granted, "sysctl", "net.core.wmem_max")
			})
		}
		current, _ := configs.Current()
		forwarded := forwardedTracks(current, health, runningChannels(channels))
		h.GateOn(forwarded)
		tier.Observe(h.Record)
		defer tier.Observe(nil)
		// The gate, the taker's cuts and its hand-off protocol version (#2348),
		// is waited for at most its own bound (sameCutBound, #2469), counted
		// from its start; undecided then, the takeover is refused and this node
		// runs on (#2313, the user 2026-11-24).
		bound, within := sameCutBound(current, forwarded)
		expiry := time.NewTimer(bound)
		defer expiry.Stop()
		select {
		case <-h.Agreed():
		case <-expiry.C:
			h.GiveUp(within)
		case <-quit:
			h.StopForwarding()
			return
		}
		err := h.GateErr()
		if err != nil {
			events.TakeBack() // no Release before the seal, so the taker's marker is read here (#2686)
		}
		if errors.Is(err, handoff.ErrTakerGone) {
			h.StopForwarding()
			ranOn(slog.LevelWarn, "the process taking this node over went away before it sealed; this node runs on",
				err)
			return
		} else if errors.Is(err, handoff.ErrTakerStalled) {
			// The connection closes as hand returns: the taker reads its end
			// before a seal and exits (#2314).
			ranOn(slog.LevelWarn, "the process taking this node over stopped reading what this node forwards "+
				"before it sealed; this node takes the takeover back and runs on", err)
			return
		} else if err != nil {
			ranOn(slog.LevelError, "the takeover is refused before the seal; this node runs on", err)
			h.Refuse(err)
			return
		}
		// What the passed gate rests on, one line per track it judged: the
		// position both cut alike and each one's sha256 (#2402).
		for _, alike := range h.Alike() {
			logger.Info("the same-cut gate passed on this track: the taker cut a position as this node did",
				"channel", alike.Track.Channel, "track", alike.Track.Track, "position", alike.Seg,
				"sha256", alike.Ours, "taker_sha256", alike.Theirs)
		}

		events.Hold()
		// The drain's seal bound (sealOpenPacks, #2359): derived from each
		// track's latest commit (#2409), never below the drain timeout.
		drainTimeout := current.Listeners.DrainTimeout.Duration()
		bound, perPack, packs := tier.SealBound(drainTimeout)
		derived := []any{"bound", bound.String(), "commit_cost", perPack.String(), "packs_to_seal", packs,
			"drain_timeout", drainTimeout.String()}
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		err = tier.Seal(ctx)
		cancel()
		if err != nil {
			ranOn(slog.LevelError, "the takeover is refused: this node could not commit every pack it had open, "+
				"so it runs on and writes again; a pack it was committing may not be recovered, the next "+
				"start's reclaim sweeps it", errors.Join(err, releaseHeld(tier), events.Release(nil)), derived...)
			h.Refuse(err)
			return
		}
		// Logged before 'S' is sent, so the line is on the log before the taker
		// can act on the seal.
		logger.Info("sealed for the process taking this node over; running on until it answers", derived...)
		// A taker that cannot be told is gone, which Answered says; one that
		// stopped reading was never told, so this node takes the takeover back
		// and writes what it held (#2314).
		// The seal carries each channel's writer term as it stands, so the taker
		// takes a term only while it is still that one: once this node takes its
		// terms back, a taker that resumes takes nothing (#2331, the user
		// 2026-11-24). WriterTerm never fails: a database that does falls back to
		// the term this process holds.
		terms := map[api.ChannelID]api.Term{}
		for _, id := range current.ChannelIDs() {
			terms[id], _ = events.WriterTerm(id)
		}
		// A node stopped while it sealed does not tell the taker: the answer
		// wait's quit arm ends the takeover at once (#2662).
		tell := func() error {
			select {
			case <-quit:
				return nil
			default:
				return h.Seal(terms)
			}
		}
		if err := tell(); errors.Is(err, handoff.ErrTakerStalled) {
			if released := errors.Join(releaseHeld(tier), events.Release(nil)); released != nil {
				ranOn(slog.LevelError, "the process taking this node over stopped reading what this node forwards "+
					"before it was told the seal, and this node could not write what it held; it runs on",
					errors.Join(err, released))
				return
			}
			ranOn(slog.LevelWarn, "the process taking this node over stopped reading what this node forwards "+
				"before it was told the seal; this node takes the takeover back, writes what it held and runs on",
				err)
			return
		}
		// The answer is waited for at most the drain timeout from the seal: a
		// taker alive but wedged is ended as a gone one is, with an ERROR (#2331,
		// the user 2026-11-24).
		wait := current.Listeners.DrainTimeout.Duration()
		answer := time.NewTimer(wait)
		defer answer.Stop()
		select {
		case <-h.Answered():
			err = h.Err()
		case <-answer.C:
			err = fmt.Errorf("%w within the drain timeout of %v after the seal", errTakerUnanswered, wait)
			h.Refuse(err) // for a taker that resumes to log; the terms are the guard
		case <-quit:
			err = errStoppedBeforeAnswer
			h.Refuse(err) // so the taker's line names the stop
		}
		if err != nil {
			h.StopForwarding()
			var taken error
			for _, id := range current.ChannelIDs() {
				taken = errors.Join(taken, tier.TakeTerm(id))
			}
			// A failed take-back has a line of its own, so it never reads as
			// the one that succeeded.
			// A node stopped exits rather than running on, so its lines are not
			// ranOn's: no press outcome is left to show (#2662).
			stopped := errors.Is(err, errStoppedBeforeAnswer)
			if taken = errors.Join(taken, releaseHeld(tier), events.Release(nil)); taken != nil && stopped {
				logger.Error("this node was stopped before the process taking it over answered, and could not "+
					"take its writer terms back or write what it held; it exits", "error", errors.Join(err, taken))
				return
			} else if taken != nil {
				ranOn(slog.LevelError, "the process taking this node over went away or did not answer, and this "+
					"node could not take its writer terms back; it runs on", errors.Join(err, taken))
				return
			}
			if stopped {
				logger.Warn("this node was stopped before the process taking it over answered; it ends the "+
					"takeover, takes its writer terms back, writes what it held and exits", "error", err)
				return
			}
			if errors.Is(err, errTakerUnanswered) {
				ranOn(slog.LevelError, "the process taking this node over did not answer within the drain timeout "+
					"after the seal; this node ends the takeover, takes its writer terms back and runs on", err)
				return
			}
			ranOn(slog.LevelWarn, "the process taking this node over went away before it answered; this node "+
				"takes its writer terms back and runs on", err)
			return
		}
		// The taker answered, so the positions the tier holds unwritten, the
		// ring's hot tail included, will not be let go: they are marked now, and
		// written through the held log with each one the ring let go since the
		// seal, before the drop and the 'E' the taker waits for to read them
		// (D-2576-1, D-2576-3). A takeover refused or taken back marks nothing
		// here, so this node lists no gap over media its ring still serves.
		markUnwritten(events, tier, clock, logger)
		if err := events.WriteUnkept(); err != nil {
			logger.Warn(unmarkedSpans, "error", err)
		}
		tier.Drop()
		events.Drop()
		done := make(chan struct{})
		select {
		case answers <- answeredTakeover{Handoff: h, done: done, stopHandoff: quitHandoff}:
			<-done
		case <-quit:
		}
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := handoff.Serve(listener, offer, hand); err != nil {
			logger.Error("the hand-off socket stopped accepting", "path", path, "error", err)
		}
	}()
	// runServe's stop returns once a takeover under way has ended, so what it
	// held is written before the timeline closes (#2662). takenOver's is
	// quitHandoff alone: the takeover it ends waits on it.
	return func() { quitHandoff(); <-served }
}

// restarter is the console's Restart (monitor.Restarter, user 2026-11-25,
// #2397): a press starts serve --takeover with this node's own arguments, in a
// session of its own and on its stdout and stderr, and does not wait on it; the
// hand-off then runs as ADR-0017 states and this node exits 0 once the
// successor answers (takenOver). A node that cannot be taken over refuses, with
// one ERROR naming why, and runs on: one with no segdir or no hand-off socket,
// one that is PID 1, whose exit would end the successor with it, and one a
// takeover is under way on, from the press until the successor exits or the
// hand-off it began ends with this node running on.
//
// node.restart is "taking-over" from the press and "refused" once the press
// ends with this node running on (user's O1, #2397), with the reason it logged:
// the refusal, the start's error, the line serveHandoff logs as it ends the
// takeover, or the exit of a successor that never reached the socket.
type restarter struct {
	logger *slog.Logger
	clock  timing.Clock
	pid    int
	// start starts the successor with args and returns what waits on it.
	start func(args []string) (wait func() error, pid int, err error)

	mu sync.Mutex
	// unable is why serve --takeover cannot take this node over; empty once
	// its hand-off socket is open.
	unable  string
	child   bool // a successor a press started has not exited
	handing bool // a taker is on the hand-off socket
	pressed bool // the last press's outcome is still "taking-over"
	last    *monitor.RestartOutcome
}

func newRestarter(cfg *config.Config, logger *slog.Logger, clock timing.Clock, stdout, stderr io.Writer) *restarter {
	r := &restarter{logger: logger, clock: clock, pid: os.Getpid(),
		unable: "this node has not opened its hand-off socket, so serve --takeover cannot take it over"}
	if !cfg.Node.Spills() {
		r.unable = "this node has no node.segdir and node.segdirQuota, so serve --takeover cannot take it " +
			"over: the hand-off socket is under the segdir"
	}
	r.start = func(args []string) (func() error, int, error) {
		binary, err := os.Executable()
		if err != nil {
			return nil, 0, err
		}
		cmd := exec.Command(binary, args...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return nil, 0, err
		}
		return cmd.Wait, cmd.Process.Pid, nil
	}
	return r
}

// takeoverArgs is a successor's arguments: this node's, with --takeover added
// unless they hold it already, as a successor's own do.
func takeoverArgs(args []string) []string {
	if slices.Contains(args, "--takeover") || slices.Contains(args, "-takeover") {
		return slices.Clone(args)
	}
	return append(slices.Clone(args), "--takeover")
}

// Restart is a press (monitor.Restarter).
func (r *restarter) Restart() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	const refused = "a restart was asked for on the control listener and is refused; this node runs on"
	underWay := r.child || r.handing
	reason := r.unable
	switch {
	case r.pid == 1:
		reason = "this node is PID 1, so its exit would end the successor serve --takeover starts"
	case underWay:
		reason = monitor.TakeoverRefusal + "; retry once it has ended"
	}
	if reason != "" {
		r.logger.Error(refused, "reason", reason)
		// One under way keeps its own outcome, which its end sets.
		if !underWay {
			r.last = &monitor.RestartOutcome{State: monitor.RestartRefused, At: r.clock.Now(), Reason: reason}
		}
		return fmt.Errorf("%w: %s", monitor.ErrRestartRefused, reason)
	}
	wait, pid, err := r.start(takeoverArgs(os.Args[1:]))
	if err != nil {
		err = fmt.Errorf("serve --takeover could not be started: %w", err)
		r.logger.Error(refused, "error", err)
		r.last = &monitor.RestartOutcome{State: monitor.RestartRefused, At: r.clock.Now(), Reason: err.Error()}
		return err
	}
	r.logger.Info("a restart was asked for on the control listener; serve --takeover is started and takes "+
		"this node over", "successor_pid", pid)
	r.child, r.pressed = true, true
	r.last = &monitor.RestartOutcome{State: monitor.RestartTakingOver, At: r.clock.Now()}
	go r.exited(wait)
	return nil
}

// Last is the last press's outcome (monitor.Restarter).
func (r *restarter) Last() *monitor.RestartOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil {
		return nil
	}
	last := *r.last
	return &last
}

// exited waits on the successor a press started. One that exits while no
// hand-off is under way never took this node over; an exit during one is said
// by the line serveHandoff logs as it ends it (ranOn).
func (r *restarter) exited(wait func() error) {
	err := wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.child = false
	if !r.pressed || r.handing {
		return
	}
	if err == nil {
		err = errors.New("exit status 0")
	}
	reason := fmt.Sprintf("the serve --takeover this node started exited before it took this node over: %v", err)
	r.logger.Error(reason + "; this node runs on")
	r.pressed = false
	r.last = &monitor.RestartOutcome{State: monitor.RestartRefused, At: r.clock.Now(), Reason: reason}
}

// opened is serveHandoff's: unable is the line it logged, or empty once the
// hand-off socket is open.
func (r *restarter) opened(unable string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unable = unable
}

// began is a taker on the hand-off socket.
func (r *restarter) began() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handing = true
}

// takingOver is whether a taker is on the hand-off socket: from began until
// ranOn, or to the exit once it has answered. A configuration change is refused
// for its length (monitor.Options.TakingOver, #2684).
func (r *restarter) takingOver() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handing
}

// ranOn is a hand-off that ended with this node running on, with the line it
// logged as reason.
func (r *restarter) ranOn(reason string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handing = false
	if r.pressed {
		r.pressed = false
		r.last = &monitor.RestartOutcome{State: monitor.RestartRefused, At: r.clock.Now(), Reason: reason}
	}
}

// forwardedTracks is each channel's tracks fed by a udp or rtp input that
// carries it now, the ones the running node forwards to a taker, and by an
// hls-pull one, which the taker pulls from the origin itself: the only ones
// both cut before the seal (the same-cut gate, #2264). An hls-pull track is
// forwarded nothing; gating it is what keeps a taker that cuts it differently,
// so would leave a hole, from sealing (#2402, the user 2026-11-27). One of a
// channel still awaiting its first read has nothing cut yet, so is not gated.
// Of a redundant group only the input health reports carrying counts: a udp
// active failed over to an srt standby forwards the taker nothing of the tracks
// it declares (#2313, the user 2026-11-24). Only a channel the hub runs is
// gated, when runs says which (runningChannels): one it refused or that failed
// packages nothing on either process, so gating it would refuse every press
// (review r4 of #2482, B5).
func forwardedTracks(cfg *config.Config, health *monitor.Health,
	runs map[api.ChannelID]bool) map[api.ChannelID][]api.TrackID {
	out := map[api.ChannelID][]api.TrackID{}
	for id, channel := range cfg.Channels {
		if runs != nil && !runs[id] {
			continue
		}
		carrying := health.Carrying(id)
		for name, input := range channel.Inputs {
			switch input.Address.Transport {
			case ingest.TransportUDP, ingest.TransportRTP:
			case ingest.TransportHLSPull:
				if channel.AwaitingFirstRead() {
					continue
				}
			default:
				continue
			}
			if active, grouped := carrying[name]; grouped && !active {
				continue
			}
			for _, track := range input.Tracks {
				out[id] = append(out[id], api.TrackID(track.Name))
			}
		}
	}
	return out
}

// runningChannels is the channels the hub runs when the gate starts, by its
// snapshot: every one it admitted and has not stopped or given up on. A
// channel refused admission (at_capacity, over_budget, another node's) or
// failed terminally packages nothing, here or on the taker, so it is not
// gated; one admitted, running, restarting or stopping is, and a track of it the taker
// never cuts alike refuses the press at the same-cut bound (#2402). nil
// channels says nothing, so every configured channel counts.
func runningChannels(channels func() []hub.State) map[api.ChannelID]bool {
	if channels == nil {
		return nil
	}
	runs := map[api.ChannelID]bool{}
	for _, state := range channels() {
		switch state.Lifecycle {
		case hub.LifecycleRejected, hub.LifecycleStopped, hub.LifecycleFailed:
		default:
			runs[state.ID] = true
		}
	}
	return runs
}

// sameCutPositions is how many positions of d the same-cut gate waits
// (sameCutBound, #2469): three the gate itself needs, since the taker opens its
// first position at the first boundary it reads after the hand-off (up to one
// d) and does not tell that one (handoff.Taking.Cut), so the one it tells closes
// a d later again; one for a feed paced to the clock while it leads it, which
// moves the first boundary the taker reads up to a position further; and one
// for closing the told position and the taker's start-up, each measured well
// under a position (the derivation and its runs are #2469's).
const sameCutPositions = 5

// sameCutBound is how long the running node waits for the same-cut gate, and
// the words its refusal names it with: sameCutPositions of the largest d among
// the channels whose tracks it forwards, or among all its channels when it
// forwards none (the gate then waits for the taker's version alone). It is not
// the drain timeout, which bounds a graceful shutdown (NFR-13; the user, on
// #2469). Below about d = 1 s its last position is thin: the close latency it
// covers, measured up to 0.84 s, does not shrink with d (a known limit, the
// user on PR #2472). With no d to count in, no channel, so no cut to share
// (the user on PR #2472), or none whose d is read yet (an hls-pull channel
// before its first read), the taker's version alone is waited for, up to the
// drain timeout, as before #2469. A node whose forwarded channels all have no
// d yet (an arrival-time channel with an hls-pull and a udp input, #2475)
// waits up to the drain timeout too, for the taker's cuts on them and its
// version.
func sameCutBound(cfg *config.Config, forwarded map[api.ChannelID][]api.TrackID) (bound time.Duration, within string) {
	var d time.Duration
	for id, channel := range cfg.Channels {
		if _, gated := forwarded[id]; gated || len(forwarded) == 0 {
			d = max(d, channel.SegmentDuration.Duration())
		}
	}
	among := "the channels it forwards"
	if len(forwarded) == 0 {
		among = "all its channels, as it forwards none: only the taker's version is waited for"
	}
	switch drain := cfg.Listeners.DrainTimeout.Duration(); {
	case len(cfg.Channels) == 0:
		return drain, fmt.Sprintf("the drain timeout of %v (this node has no channel, so no cut to share: "+
			"only the taker's version is waited for)", drain)
	case d == 0 && len(forwarded) == 0:
		return drain, fmt.Sprintf("the drain timeout of %v (no channel has a segment duration yet, as an hls-pull "+
			"channel has none before its first read: only the taker's version is waited for)", drain)
	case d == 0:
		return drain, fmt.Sprintf("the drain timeout of %v (no channel it forwards has a segment duration yet, as an "+
			"hls-pull channel has none before its first read: the taker's cuts on them and its version are waited for)",
			drain)
	}
	return sameCutPositions * d, fmt.Sprintf("the same-cut bound of %v (%d positions of d %v, the largest "+
		"segment duration among %s)", sameCutPositions*d, sameCutPositions, d, among)
}

// answeredTakeover is a takeover the taker answered: its Handoff, what the loop
// closes once it is done with it, and what closes this node's hand-off socket.
type answeredTakeover struct {
	*handoff.Handoff
	done        chan struct{}
	stopHandoff func()
}

// takenOverStep, when set, is told each of takenOver's steps just before it is
// taken: "srt closed" after the SRT door's close, then "end", "stop",
// "delivery" and "control" before End, the channels' stop and the two drains.
// It is a variable only so a test can see their order (#2789); nil in
// production, and a test that sets it does not run in parallel.
var takenOverStep func(step string)

// takenOver is the running node's end of a takeover the taker answered (ADR-0017,
// #2264): the taker writes, and this node's writes are dropped. The doors stop
// admitting and close, the node stops reading its sockets and tells the taker
// the newest position it packaged per track it forwards (Newest), so the taker
// reads them from there on; then its channels stop at once, finishing no
// position, since the taker's doors bind only once this node has exited, and
// delivery and control drain, all within the drain timeout counted from the
// answer, and the node exits.
func (s supervision) takenOver(h answeredTakeover) error {
	defer close(h.done)
	step := func(name string) {
		if takenOverStep != nil {
			takenOverStep(name)
		}
	}
	h.stopHandoff()
	cfg, _ := s.configs.Current()
	begun := s.clock.Now()
	ctx, cancel := s.shutdown.begin(cfg.Listeners.DrainTimeout.Duration())
	defer cancel()

	if s.cmafIngest != nil {
		s.cmafIngest.Drain()
	}
	if s.srt != nil {
		s.srt.Drain()
	}
	if s.rtmpKeys != nil {
		s.rtmpKeys.draining.Store(true)
	}
	closed := s.listeners.CloseIngest()
	if s.srt != nil {
		closed = errors.Join(closed, s.srt.Close())
		step("srt closed")
	}
	step("end")
	ended := h.End(h.Newest())
	if errors.Is(ended, handoff.ErrTakerStalled) {
		// End stopped the reads before it closed the connection, so the taker,
		// reading its end after the seal, reads the sockets from there (#2314).
		// What it could not send is sized here, and counted nowhere: the
		// process exits within the drain timeout (the user, #2689).
		datagrams, bytes := h.Discarded()
		s.logger.Error("the process taking this node over answered but had not read what this node "+
			"forwarded; this node stopped reading its sockets and closed the hand-off connection, so what it "+
			"read and could not send, and the newest position it packaged, never reached that process; it "+
			"exits", "datagrams", datagrams, "bytes", bytes, "error", ended)
	}
	var stopped error
	step("stop")
	stop := func() { stopped = s.channels.StopAtOnce(ctx) }
	if s.control != nil {
		s.control.Quiesce(ctx, stop)
	} else {
		stop()
	}
	step("delivery")
	delivery := s.listeners.DrainDelivery(ctx)
	step("control")
	control := s.listeners.DrainControl(ctx)
	err := errors.Join(delivery, control, <-s.served)
	// The drain's error and the phase that failed first, as drain's line names
	// them, so the same overrun reads the same on both exits (#2665).
	args := []any{"elapsed", s.clock.Since(begun).String()}
	if phase := drainPhase(delivery, stopped, control); phase != "" {
		args = append(args, "phase", phase)
	}
	s.logger.Info("handed over to the process taking this node over; exiting",
		append(args, "error", errors.Join(closed, ended, delivery, stopped, control))...)
	if errors.Is(err, output.ErrDrainDeadline) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// anchors is each configured channel's anchor now: that of its open Interval,
// projected from the timeline, and none for a channel with no Interval open.
func anchors(events *timeline.InProcess, configs *config.Store, clock timing.Clock) map[api.ChannelID]api.TimingAnchor {
	cfg, _ := configs.Current()
	now := clock.Now()
	out := map[api.ChannelID]api.TimingAnchor{}
	for id := range cfg.Channels {
		recorded, err := events.QueryChannel(id, time.Time{}, time.Time{})
		if err != nil {
			continue
		}
		if lock, err := api.TimingLockAt(recorded, now); err == nil && lock.HasInterval() {
			out[id] = lock.Anchor
		}
	}
	return out
}
