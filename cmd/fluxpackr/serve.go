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

	// The write chain's two sinks, constructed here for the same reason the
	// clock is: the composition root owns every dependency, so a package that
	// reached for its own store would be one a test could not substitute. At M0
	// they are the hot tier and an in-process log; Milestone HA swaps the second
	// for Postgres without this line growing a branch.
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	// The packager-health SLIs (MON-11) are held here and turned into series when
	// Prometheus scrapes, so a channel's series appear and disappear with the
	// channel rather than going stale.
	health := monitor.NewHealth(clock)
	metrics.RegisterHealth(health)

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
	touched := 0
	for _, step := range plan {
		if step.Action != hub.ReconcileUnchanged {
			touched++
		}
	}
	s.logger.Info("channels reconciled",
		"channels", len(plan), "changed", touched, "untouched", len(plan)-touched)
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
