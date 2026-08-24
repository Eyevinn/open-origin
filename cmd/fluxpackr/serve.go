package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	// The renderers register themselves from init(), because pkg/api cannot import
	// them: the registry is in the frozen package and the protocols are not. That
	// makes a blank import here the act that decides which protocols this build
	// answers for — visible at the composition root, which is where a decision
	// about a node's public surface belongs.
	_ "github.com/Eyevinn/fluxpackr/internal/dash"
	_ "github.com/Eyevinn/fluxpackr/internal/hls"

	"github.com/Eyevinn/fluxpackr/internal/channel"
	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// serve is the composition root. Every dependency the rest of the process uses
// is constructed here and passed down: the one SystemClock, the configuration
// store, the metrics registry, the two handlers. Nothing below cmd/ constructs a
// clock, and nothing reads one out of a context — which is what keeps a request
// from being able to move a channel's grid (NFR-5, OUT-6).
func serveCommand() command {
	return command{
		name:    "serve",
		summary: "Run the node: load config, bind both listeners, serve until SIGTERM",
		run:     runServe,
	}
}

// serveFlags are the flag layer of ADR-0011's precedence chain. Only the flags
// an operator actually passed become a config layer, because precedence is per
// leaf path: a flag left at its zero value must not overwrite the file.
type serveFlags struct {
	configPath  string
	controlAddr string
	publicAddr  string
	logLevel    string
}

func runServe(stdout, stderr io.Writer, args []string) int {
	flags := &serveFlags{}
	set := flag.NewFlagSet("serve", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&flags.configPath, "config", "",
		"path to a CUE configuration document (default: built-in defaults only)")
	set.StringVar(&flags.controlAddr, "control-addr", "",
		"override listeners.control — host:port, e.g. 127.0.0.1:8080")
	set.StringVar(&flags.publicAddr, "public-addr", "",
		"override listeners.public — host:port, e.g. :8081")
	set.StringVar(&flags.logLevel, "log-level", "",
		"override logging.level — debug, info, warn or error")

	if err := set.Parse(args); err != nil {
		return exitUsage
	}
	if set.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "fluxpackr serve: unexpected argument %q\n", set.Arg(0))
		return exitUsage
	}

	if err := serve(stdout, stderr, flags); err != nil {
		_, _ = fmt.Fprintf(stderr, "fluxpackr: %v\n", err)
		return exitFailure
	}
	return exitOK
}

func serve(stdout, stderr io.Writer, flags *serveFlags) error {
	sources, err := flags.sources()
	if err != nil {
		return err
	}
	cfg, err := config.Load(sources...)
	if err != nil {
		return err
	}

	logger := newLogger(cfg.Logging, stderr)
	clock := timing.SystemClock{}
	started := clock.Now()

	logger.Info("fluxpackr starting",
		"version", version, "commit", commit, "built", date,
		"role", cfg.Node.Role, "started_at", started.UTC().Format(time.RFC3339))
	warnIfHAConfigured(logger, cfg)

	configs := config.NewStore(cfg)
	readiness := &monitor.Readiness{}
	metrics := monitor.NewMetrics()

	// The packager-health SLIs (MON-11) are held here and turned into series when
	// Prometheus scrapes, so a channel's series appear and disappear with the
	// channel rather than going stale. Built before the store below, which is new
	// with Phase 5's janitor: the store's own eviction series (ring fill,
	// evictions, time-shift depth) report through this same object rather than a
	// per-channel handle — see the doc comment on monitor.Health.
	health := monitor.NewHealth(clock)
	metrics.RegisterHealth(health)

	// The write chain's two sinks, constructed here for the same reason the
	// clock is: the composition root owns every dependency, so a package that
	// reached for its own store would be one a test could not substitute. At M0
	// they are the hot tier and an in-process log; Milestone HA swaps the second
	// for Postgres without this line growing a branch.
	//
	// Retention is a live lookup rather than a captured value (Decision 10),
	// exactly the shape channelWindow already takes for the same knob's other
	// half: a SIGHUP that only changes window must resize the ring on the next
	// partition roll without the channel restarting.
	//
	// The disk tier goes in as WriteThrough and nothing else: *store.Spill also
	// satisfies store.Durable, so read-back and pack eviction come with it and
	// there is no second field to forget (Decision 12).
	// The event log is built before the store rather than after it, and the
	// order is load-bearing now: reclaimSegDir projects it to decide which
	// channels can still claim media on the volume, and a sweep that ran before
	// the log existed would have to assume the answer.
	events := timeline.New()
	defer func() { _ = events.Close() }()

	retention := channelRetention(configs)
	spill, err := openSpill(cfg, retention, health)
	if err != nil {
		return err
	}
	reclaimSegDir(logger, spill, events, cfg, clock.Now())
	warnIfTheWindowDoesNotFit(logger, cfg)
	segments := store.NewMemory(store.Options{
		WriteThrough: spill,
		Retention:    retention,
		Reporter:     health,
	})

	// The channels' lifetime, cancelled by the drain. It is separate from any
	// request context: a channel outlives every request it feeds.
	channelCtx, stopChannels := context.WithCancel(context.Background())
	defer stopChannels()

	channels := hub.New(hub.Options{
		Config:   cfg,
		Clock:    clock,
		Logger:   logger,
		Store:    segments,
		Timeline: events,
		Stages: channel.Stages(channel.Options{
			Store:    segments,
			Timeline: events,
			Health:   health,
			Logger:   logger,
		}),
		Trace: func(event hub.TraceEvent) {
			logger.Info("channel trace",
				"at", event.At.UTC().Format(time.RFC3339),
				"channel", event.Channel, "kind", event.Kind, "detail", event.Detail)
		},
	})
	metrics.RegisterChannels(channels)

	control := monitor.NewControlHandler(monitor.Options{
		Store:     configs,
		Channels:  channels,
		Readiness: readiness,
		Metrics:   metrics,
		Clock:     clock,
		Logger:    logger,
	})

	// The delivery origin is a projection over the store and the timeline, not a
	// handle on the running channels: it is handed the same two objects the hub
	// writes through and reaches into the hub for nothing (ARC-3). That is why it
	// is constructed here beside them and not inside the hub.
	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    segments,
		Inits:    segments,
		Timeline: events,
		Clock:    clock,
		Window:   channelWindow(configs),
		Metrics:  metrics,
	})
	if err != nil {
		return err
	}

	listeners, err := output.Bind(cfg.Listeners, control, origin)
	if err != nil {
		return err
	}
	logger.Info("listening",
		"control", listeners.ControlAddr(),
		"public", listeners.PublicAddr(),
		"generation", configs.Generation())
	_, _ = fmt.Fprintf(stdout, "fluxpackr serving: control %s, public %s\n",
		listeners.ControlAddr(), listeners.PublicAddr())

	// The timeline watcher is registered before the channels start, so the
	// events a channel opens with are logged rather than missed.
	if err := logTimeline(channelCtx, events, logger); err != nil {
		return err
	}

	// Channels start after the listeners are bound, so a port conflict fails the
	// run before any pipeline exists to unwind.
	channels.Start(channelCtx)

	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	return supervise(supervision{
		logger:    logger,
		clock:     clock,
		flags:     flags,
		configs:   configs,
		readiness: readiness,
		channels:  channels,
		listeners: listeners,
		served:    served,
	})
}

// logTimeline follows the event log and writes what a channel records to the
// operator's log: the Configurations, Intervals, filler spans and state changes
// a manifest would later be regenerated from (ARC-3).
//
// It goes through the package's own codec rather than through a formatter here,
// so what an operator reads and what an external timeline adapter stores are the
// same bytes. The watcher's lifetime is the channels' — when they stop, it does.
func logTimeline(ctx context.Context, events *timeline.InProcess, logger *slog.Logger) error {
	stream, err := events.WatchRecords(ctx)
	if err != nil {
		return err
	}

	go func() {
		for record := range stream {
			eventType, payload, marshalErr := api.MarshalEvent(record.Event)
			if marshalErr != nil {
				logger.Error("a timeline event could not be rendered", "error", marshalErr)
				continue
			}
			logger.Info("timeline event",
				"channel", record.Scope.Channel,
				"at", record.Event.At().UTC().Format(time.RFC3339),
				"kind", api.KindOf(eventType),
				"type", eventType,
				"event", string(payload))
		}
	}()
	return nil
}

type supervision struct {
	logger    *slog.Logger
	clock     timing.Clock
	flags     *serveFlags
	configs   *config.Store
	readiness *monitor.Readiness
	channels  *hub.Hub
	listeners *output.Listeners
	served    <-chan error
}

// supervise is the signal loop: SIGHUP reapplies, SIGTERM and SIGINT drain.
//
// A file watcher was rejected for the reapply trigger — it applies half-written
// documents and has to be taught every editor's save behavior — and the control
// API deliberately has no mutating endpoint, so the file stays the single source
// of truth (ADR-0011).
func supervise(s supervision) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	for {
		select {
		case err := <-s.served:
			return err

		case sig := <-signals:
			if sig == syscall.SIGHUP {
				s.reapply()
				continue
			}
			s.logger.Info("shutting down", "signal", sig.String())
			return s.drain()
		}
	}
}

// reapply re-reads the configuration and swaps the snapshot. Validation happens
// before the swap and the swap is a pointer store, so an invalid document leaves
// the running generation untouched — there is no half-applied state to roll
// back, which is what makes ADR-0011's guarantee an ordering property rather
// than machinery.
func (s supervision) reapply() {
	sources, err := s.flags.sources()
	if err == nil {
		var next *config.Config
		if next, err = config.Load(sources...); err == nil {
			previous := s.configs.Generation()
			s.logger.Info("configuration applied",
				"generation", s.configs.Swap(next), "previous_generation", previous)
			s.reconcile(next)
			return
		}
	}

	var invalid *config.Error
	if errors.As(err, &invalid) {
		for _, field := range invalid.Fields {
			s.logger.Error("configuration rejected",
				"path", field.Path, "problem", field.Msg,
				"generation", s.configs.Generation())
		}
	} else {
		s.logger.Error("configuration rejected",
			"error", err, "generation", s.configs.Generation())
	}
	s.logger.Warn("keeping the current configuration", "generation", s.configs.Generation())
}

// reconcile converges the running channel set on the generation that was just
// swapped in. It runs after the swap, never before: what the hub converges on
// has to be what /api/config already reports, or an operator reading the two
// would see a node running a generation it says it is not.
//
// The drain deadline bounds it, because reconcile stops channels and a stop that
// hangs must not hold the signal loop — the next SIGTERM would have nowhere to
// be heard.
func (s supervision) reconcile(next *config.Config) {
	ctx, cancel := context.WithTimeout(context.Background(), next.Listeners.DrainTimeout.Duration())
	defer cancel()

	plan := s.channels.Reconcile(ctx, next)
	// Rebuilt and updated are counted apart, because Phase 5's whole claim is
	// that they are different events: an operator turning window wants to read
	// "0 rebuilt, 1 updated" and know the channel did not go off air. One
	// "changed" count over both would make the property invisible in the one
	// line most reapplies are read from.
	var rebuilt, updated, untouched int
	for _, step := range plan {
		switch step.Action {
		case hub.ReconcileUnchanged:
			untouched++
		case hub.ReconcileUpdate:
			updated++
		case hub.ReconcileStart, hub.ReconcileRestart, hub.ReconcileStop, hub.ReconcileReject:
			rebuilt++
		}
	}
	s.logger.Info("channels reconciled",
		"channels", len(plan), "rebuilt", rebuilt, "updated", updated, "untouched", untouched)
}

// drain is NFR-13: fail readiness first so a load balancer stops sending work,
// then wind down the channels, then stop the listeners — all inside one
// deadline, because the deadline is a promise about the node and not about each
// thing in it. The two outcomes — finished, or ran out of time — are logged
// apart, because a process that exits the same way in both cases has told an
// operator nothing.
func (s supervision) drain() error {
	cfg, _ := s.configs.Current()
	deadline := cfg.Listeners.DrainTimeout.Duration()
	begun := s.clock.Now()

	s.readiness.BeginDrain()
	s.logger.Info("readiness failing; draining", "deadline", deadline.String())

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	if err := s.channels.Stop(ctx); err != nil {
		s.logger.Warn("channels did not finish draining", "error", err,
			"elapsed", s.clock.Since(begun).String())
	}

	err := s.listeners.Shutdown(ctx)
	served := <-s.served

	switch {
	case errors.Is(err, output.ErrDrainDeadline):
		s.logger.Warn("drain deadline expired with requests still in flight",
			"deadline", deadline.String(), "elapsed", s.clock.Since(begun).String())
		// The process did what it was asked: it stopped. The overrun is an
		// operational fact for the log and the deadline setting, not a failed
		// run — exiting non-zero here would make every busy shutdown look like a
		// crash to a supervisor.
		err = nil
	case err != nil:
		s.logger.Error("drain failed", "error", err,
			"elapsed", s.clock.Since(begun).String())
	default:
		s.logger.Info("drained", "elapsed", s.clock.Since(begun).String())
	}
	return errors.Join(err, served)
}

// sources assembles ADR-0011's precedence chain above the built-in layer, which
// config.Load supplies itself: the file, then the flags.
func (f *serveFlags) sources() ([]config.Source, error) {
	var sources []config.Source
	if f.configPath != "" {
		sources = append(sources, config.FromFile(f.configPath))
	}

	overrides := map[string]any{}
	listeners := map[string]any{}
	if f.controlAddr != "" {
		listener, err := listenerFields("-control-addr", f.controlAddr)
		if err != nil {
			return nil, err
		}
		listeners["control"] = listener
	}
	if f.publicAddr != "" {
		listener, err := listenerFields("-public-addr", f.publicAddr)
		if err != nil {
			return nil, err
		}
		listeners["public"] = listener
	}
	if len(listeners) > 0 {
		overrides["listeners"] = listeners
	}
	if f.logLevel != "" {
		overrides["logging"] = map[string]any{"level": f.logLevel}
	}
	if len(overrides) > 0 {
		sources = append(sources, config.FromFields("flags", overrides))
	}
	return sources, nil
}

// listenerFields splits a host:port flag into the two schema fields. The flag is
// host:port because that is what an operator types and what every deployment
// manifest already carries; the schema keeps them apart because a port is a
// number with a range, and "70000" has to fail as a port rather than as a
// string.
func listenerFields(flagName, addr string) (map[string]any, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%s: %q is not host:port: %w", flagName, addr, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, fmt.Errorf("%s: %q is not a port number", flagName, portText)
	}
	return map[string]any{"host": host, "port": port}, nil
}

// newLogger builds the one logger (MON-1). It writes to stderr so that stdout
// stays available for anything a command genuinely produces, and it is passed
// down rather than reached for: nothing under internal/ calls slog.Default.
func newLogger(cfg config.LoggingConfig, w io.Writer) *slog.Logger {
	options := &slog.HandlerOptions{Level: logLevel(cfg.Level)}
	if cfg.UTC {
		options.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				a.Value = slog.TimeValue(a.Value.Time().UTC())
			}
			return a
		}
	}

	if cfg.Handler == "json" {
		return slog.New(slog.NewJSONHandler(w, options))
	}
	return slog.New(slog.NewTextHandler(w, options))
}

func logLevel(name string) slog.Level {
	switch name {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// warnIfHAConfigured makes HA-1's degradation loud. The configuration is
// accepted so that a file written for the eventual cluster deployment works
// unchanged from day one; the warning is what keeps "accepted" from being
// mistaken for "in effect".
func warnIfHAConfigured(logger *slog.Logger, cfg *config.Config) {
	if cfg.Node.HAProfile() != config.HAProfileConfiguredInert {
		return
	}
	logger.Warn("HA profile configured; HA mechanisms land in Milestone HA — running standalone",
		"ha_profile", config.HAProfileConfiguredInert,
		"postgres_dsn", cfg.Node.Postgres.DSN.String(),
		"lease_ttl", cfg.Node.Postgres.LeaseTTL.String())
}

// openSpill builds the disk tier when the node is configured for one, and
// returns a nil store.WriteThrough when it is not.
//
// The nil is returned as the interface's own zero rather than as a *Spill that
// happens to be nil, which is the distinction that matters: store.Options treats
// a nil WriteThrough as "RAM-only", and a typed nil in an interface is non-nil
// and would give the hot tier a tier to call Put on.
//
// A segdir that cannot be created fails startup rather than degrading to
// RAM-only. That is the opposite posture from a volume that fills while running
// — which must never stop a channel packaging — and deliberately so: an
// operator who configured a directory and got a silently RAM-only node has been
// given a window they cannot serve, at the one moment the mistake is cheap to
// see.
func openSpill(cfg *config.Config, retention func(api.ChannelID) store.Retention,
	health *monitor.Health) (store.WriteThrough, error) {
	if !cfg.Node.Spills() {
		return nil, nil
	}
	spill, err := store.NewSpill(store.SpillOptions{
		Dir:       cfg.Node.SegDir,
		Quota:     cfg.Node.SegDirQuota.Int64(),
		Retention: retention,
		Reporter:  health,
	})
	if err != nil {
		return nil, fmt.Errorf("opening the spill tier at %s: %w", cfg.Node.SegDir, err)
	}
	return spill, nil
}

// segDirReclaimer is the narrow slice of the disk tier this composition root
// needs at startup — Decision 6's convention applied one level up, and the same
// discovery store.NewMemory makes for the Durable half (Decision 12). The tier
// arrives here as a store.WriteThrough because that is what openSpill hands
// back, and only a tier with a directory of its own has anything to sweep; a
// RAM-only node's nil WriteThrough fails the assertion and this whole path says
// nothing.
type segDirReclaimer interface {
	ReclaimPreviousRuns(resumable []api.ChannelID) (store.Reclamation, error)
}

// channelHistory is the one question channelsThatMayResume asks of the event
// log, declared here rather than taking *timeline.InProcess so the projection
// can be driven by a hand-written double — the whole point of the function is
// what it does with a log that is *not* empty, which is a state this build
// cannot otherwise reach.
type channelHistory interface {
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)
}

// reclaimSegDir unlinks the packs a previous run of this node left on the spill
// volume, before anything writes to it. It is Decision 14's parked second half,
// and it lives here rather than in the tier for exactly the reason that decision
// gives: startup's posture toward segdir is a statement about the *node's*
// volume, next to the two warnings above that are the same kind of statement,
// while the tier serves one channel's configuration and has no business
// deciding what a process start means.
//
// What it is fixing is not wasted disk. Every pack a previous run wrote is
// counted by nothing — Spill.total starts at zero and the janitor's cursors
// start empty — so segdirQuota, which is the node's promise about the volume,
// silently understates by however much dead media is down there. A node
// restarted a few times can fill a volume while reporting itself well inside
// its ceiling, with every series green. That is the same shape as the defect
// 6b845d7 measured, and it is why this is a delete rather than a warning: a
// warning would leave the promise false and merely say so.
//
// Failure never stops the node. A disk problem costs seekable depth and never
// liveness (Decision 14), so a sweep that could not finish is logged and the
// process goes on to bind its listeners — but it is logged at Error, because
// the thing it failed to prevent is precisely the invisible one.
//
// It gets a log line and no series, which is a deliberate answer to the
// handover's rule that spill_packs_refused_total is the series to alert on
// because a gauge that stops growing looks like a quiet channel. Two reasons,
// and the second is the stronger. Reclamation happens once, before serving, so
// a counter would tick before the first scrape and then hold forever: it would
// carry no more than process_start_time_seconds already does, while looking
// like something that could move. And store.Reporter is per-track by
// construction — every method takes an api.TrackRef — whereas a sweep is about
// a directory, across channels, before any track exists. Widening a per-track
// interface for one node-scoped call at startup would make the interface stop
// describing what it describes.
func reclaimSegDir(logger *slog.Logger, tier store.WriteThrough, history channelHistory,
	cfg *config.Config, now time.Time) {
	sweeper, local := tier.(segDirReclaimer)
	if !local {
		return
	}

	resumable := channelsThatMayResume(logger, history, cfg, now)
	done, err := sweeper.ReclaimPreviousRuns(resumable)
	switch {
	case err != nil:
		logger.Error("the spill directory could not be fully reclaimed: this node's quota now "+
			"understates what is on the volume, and the shortfall grows with every restart",
			"segdir", cfg.Node.SegDir,
			"error", err,
			"packs_reclaimed", done.Packs,
			"bytes_reclaimed", done.Bytes,
			"quota", cfg.Node.SegDirQuota.String())
	case done.Adopted && done.Foreign > 0:
		logger.Warn("this spill directory holds files fluxpackr did not mark as its own: nothing was "+
			"reclaimed, and the marker is written now so the next start can",
			"segdir", cfg.Node.SegDir,
			"entries_left_alone", done.Foreign)
	case done.Packs > 0:
		logger.Info("reclaimed a previous run's packs from the spill directory",
			"segdir", cfg.Node.SegDir,
			"packs", done.Packs,
			"bytes", done.Bytes,
			"mib", mebibytes(done.Bytes),
			"channels_kept_for_resume", done.Kept,
			"entries_left_alone", done.Foreign)
	case done.Foreign > 0:
		// Said apart from the line above rather than folded into it as an
		// attribute, and a live run is why: a stray file in segdir is a
		// permanent condition, so one message covering both facts would print
		// "reclaimed a previous run's packs ... packs=0" on every single start
		// for the life of that file. Two messages, each true on its own.
		logger.Info("the spill directory holds entries fluxpackr did not write, and they were left alone",
			"segdir", cfg.Node.SegDir,
			"entries_left_alone", done.Foreign,
			"channels_kept_for_resume", done.Kept)
	}
}

// channelsThatMayResume lists the channels whose media on the volume might
// still be addressable after this restart, and it is the check that keeps
// reclaimSegDir from being a guess.
//
// The outline's premise for this item was that "every channel mints a new
// ConfigID, so no old pack is addressable again". That is not true of this
// codebase, and it is untrue in the direction that costs media: nextConfigID
// (internal/channel/generation.go) *projects* the ConfigID from the channel's
// own event log and reuses the prior one when the stream matches it, because
// ADR-0004 says two runs of content separated by an outage are one
// Configuration. What is true today is narrower and is a property of the node
// rather than of the channel: the event log is internal/timeline's in-process
// one, so it does not outlive the process, the projection finds nothing, and
// every channel starts again at ConfigID 1.
//
// So the fact is computed from the log rather than assumed from the milestone.
// A channel the projection can still answer for is left alone, and today it
// answers for none — but on the day the log gains a durable backend, a resumed
// channel's packs stop being reclaimed without anyone having to remember that
// this function exists.
//
// Two directions are deliberate. A channel that is *not* configured has no tree
// kept, because nothing will run to claim it: an operator who deleted a channel
// from the file has said its media is finished. And a history that cannot be
// read counts as resumable, because the only safe answer to "can this channel
// claim these bytes" is yes when nobody knows.
func channelsThatMayResume(logger *slog.Logger, history channelHistory,
	cfg *config.Config, now time.Time) []api.ChannelID {
	var resumable []api.ChannelID
	for _, id := range cfg.ChannelIDs() {
		events, err := history.QueryChannel(id, time.Time{}, time.Time{})
		if err != nil {
			logger.Warn("this channel's history could not be projected, so its spilled media is left alone",
				"channel", string(id), "error", err)
			resumable = append(resumable, id)
			continue
		}
		if _, err = api.TimingLockAt(events, now); errors.Is(err, api.ErrNoTimingLock) {
			continue
		}
		// Either a Configuration this channel can resume, or a log this
		// projection cannot make sense of. Both leave the media where it is.
		resumable = append(resumable, id)
	}
	return resumable
}

// warnIfTheWindowDoesNotFit is OPS-7's "not a mystery OOM", and after a live run
// it is two warnings rather than one, because a window can fail to fit in either
// tier and only one of the two failures was obvious.
//
// Both are warnings and not validation errors, because the arithmetic is a
// projection from *declared* bandwidth rather than a measurement (see
// ChannelConfig.ProjectedWindowBytes): refusing to start on an estimate would
// make a wrong declaration a wrong deployment.
func warnIfTheWindowDoesNotFit(logger *slog.Logger, cfg *config.Config) {
	if cfg.Node.Spills() {
		warnIfTheQuotaCannotHoldTheWindow(logger, cfg)
		return
	}
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		projected := channel.ProjectedWindowBytes()
		if projected < ramOnlyWindowWarning {
			continue
		}
		logger.Warn("this channel's window has to fit in RAM: no segdir is configured, so the ring holds the whole window",
			"channel", string(id),
			"window", channel.Window.String(),
			"projected_bytes", projected,
			"projected_mib", mebibytes(projected))
	}
}

// warnIfTheQuotaCannotHoldTheWindow is the half a live run found, and it is the
// more valuable of the two.
//
// A quota below what the window needs does not fail, does not error, and does
// not stop the channel — Decision 14 makes sure of that. What it does is refuse
// packs, so the positions in them stop being reachable once the hot tail passes
// them *while the manifest still advertises them*: bare 404s inside the window,
// which is exactly the defect the produced-through watermark exists to prevent,
// arriving by a different road. Measured on a live channel with a quota at 20%
// of the projected window: 30 of 59 advertised positions 404, in steady state,
// with every signal green and fluxpackr_spill_packs_refused_total the only
// evidence.
//
// So this warning is the whole mitigation M1 ships, and it is worth being clear
// about what it is not: the real fix is the advertised depth following the tier's
// actual depth rather than window, which is Phase 6. Until then the PRD's
// one-knob promise has a seam — quota and window are two numbers that have to be
// mutually consistent — and a startup line naming both is the cheapest place to
// see it, because the alternative is discovering it as 404s two minutes in.
//
// The projection is summed across channels, because the quota is node-wide: two
// channels each comfortably inside it can still be over it together, which is
// the case a per-channel check would miss entirely.
func warnIfTheQuotaCannotHoldTheWindow(logger *slog.Logger, cfg *config.Config) {
	var projected int64
	unknown := 0
	for _, id := range cfg.ChannelIDs() {
		channelProjection := cfg.Channels[id].ProjectedWindowBytes()
		if channelProjection == 0 {
			// No declared tracks: nothing can be said about this channel, and
			// treating that as zero would quietly shrink the total.
			unknown++
			continue
		}
		projected += channelProjection
	}

	quota := cfg.Node.SegDirQuota.Int64()
	if projected <= quota {
		return
	}
	logger.Warn("the spill quota is smaller than the window it has to hold: "+
		"packs will be refused and advertised positions will 404 inside the window",
		"segdir", cfg.Node.SegDir,
		"quota", cfg.Node.SegDirQuota.String(),
		"projected_bytes", projected,
		"projected_mib", mebibytes(projected),
		"covers_percent", 100*quota/projected,
		"channels", len(cfg.Channels),
		"channels_with_no_declared_tracks", unknown,
		"series_to_watch", "fluxpackr_spill_packs_refused_total")
}

// mebibytes rounds a projection up to whole MiB for a log line. config.Bytes's
// own String is the wrong tool here and the live run showed why: it renders the
// largest unit that divides *exactly*, which is the right contract for a value
// that round-trips back into a configuration file and the wrong one for a
// projection — 61,920,000 bytes is not a whole KiB, so it printed as
// "61920000B". A projection is approximate by construction; rounding it is
// honest, and "59 MiB" is the form an operator compares against a quota.
func mebibytes(bytes int64) int64 {
	const mib = 1 << 20
	return (bytes + mib - 1) / mib
}

// ramOnlyWindowWarning is where the RAM projection starts being worth saying out
// loud. One GiB per channel is not a limit and is not derived from anything this
// process can see about the machine — it is the point past which "the ring holds
// the whole window" stops being a detail, and a node running several channels
// each near it is a node an operator should have looked at.
//
// The quota warning above needs no such threshold: there the projection is
// compared against a number the operator actually wrote down, so "over it at
// all" is the honest trigger.
const ramOnlyWindowWarning = 1 << 30

// channelWindow resolves a channel's advertised live window from the live
// configuration snapshot, read per request.
//
// Reading it per request rather than capturing it is what makes window an
// operator knob rather than a restart: a SIGHUP that changed only the window
// swaps the snapshot, and the next manifest advertises the new depth without a
// pipeline being torn down.
func channelWindow(configs *config.Store) func(api.ChannelID) time.Duration {
	return func(id api.ChannelID) time.Duration {
		cfg, _ := configs.Current()
		return cfg.Channels[id].Window.Duration()
	}
}

// channelRetention resolves a channel's eviction arithmetic from the live
// configuration snapshot, read per sweep rather than captured — the store's
// half of the same live-lookup shape channelWindow takes for the manifest's
// half, and for the identical reason: window is one operator knob, and a
// SIGHUP that changes it must reach the ring on the next partition roll
// without the channel restarting to pick it up.
//
// It is a sibling function beside channelWindow rather than a rework of it,
// even though both read cfg.Channels[id]: the two callers ask different
// questions of the same snapshot — a manifest's advertised depth and the
// store's own arithmetic for what to keep resident — and folding them into
// one signature would make one of the two callers carry a field it never
// reads.
func channelRetention(configs *config.Store) func(api.ChannelID) store.Retention {
	return func(id api.ChannelID) store.Retention {
		cfg, _ := configs.Current()
		channel := cfg.Channels[id]
		return store.Retention{
			Window:          channel.Window.Duration(),
			SegmentDuration: channel.SegmentDuration.Duration(),
		}
	}
}

// var _ store.Reporter = (*monitor.Health)(nil) states the satisfaction
// Decision 6 requires be stated explicitly, so a drift between the two
// interfaces fails by name here rather than as a silent mismatch discovered at
// the store.NewMemory(store.Options{Reporter: health}) call site above. It
// lives in this package rather than in internal/monitor because Decision 6
// asks for the assertion in whichever package already imports both sides, and
// today that is nobody but this one: internal/store must never import
// internal/monitor (the stage declares its own narrow Reporter and the store
// is no exception), and internal/monitor has no reason to import
// internal/store just to state a fact only this composition root's wiring
// depends on.
var _ store.Reporter = (*monitor.Health)(nil)

// var _ segDirReclaimer = (*store.Spill)(nil) states the other satisfaction this
// file's wiring depends on, and it is the one whose absence would be silent:
// reclaimSegDir discovers the sweep by a type assertion on a store.WriteThrough,
// so a signature that drifted would leave a node quietly reclaiming nothing —
// the exact failure the sweep exists to remove, arriving through the assertion
// meant to trigger it. A failed compile is cheaper than a full volume.
var _ segDirReclaimer = (*store.Spill)(nil)
