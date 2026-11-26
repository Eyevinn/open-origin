package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	// The renderers register themselves from init(), because pkg/api cannot import
	// them: the registry is in the frozen package and the protocols are not. That
	// makes a blank import here the act that decides which protocols this build
	// answers for — visible at the composition root, which is where a decision
	// about a node's public surface belongs.
	_ "github.com/Eyevinn/open-origin/internal/dash"
	_ "github.com/Eyevinn/open-origin/internal/hls"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// serve is the composition root. Every dependency the rest of the process uses
// is constructed here and passed down: the one SystemClock, the configuration
// store, the metrics registry, the two handlers. Nothing below cmd/ constructs a
// clock, and nothing reads one out of a context — which is what keeps a request
// from being able to move a channel's grid (NFR-5, OUT-6).

// serveFlags are the flag layer of ADR-0011's precedence chain. Only the flags
// an operator actually passed become a config layer, because precedence is per
// leaf path: a flag left at its zero value must not overwrite the file.
type serveFlags struct {
	configPath  string
	controlAddr string
	publicAddr  string
	logLevel    string
	takeover    bool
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
	set.BoolVar(&flags.takeover, "takeover", false,
		"take the listening sockets and anchors of the node running on this config's segdir")

	if err := set.Parse(args); err != nil {
		return exitUsage
	}
	if set.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "open-origin serve: unexpected argument %q\n", set.Arg(0))
		return exitUsage
	}

	err := serve(stdout, stderr, flags)
	if err != nil && !errors.Is(err, errRestart) && !errors.Is(err, errTakeoverInterrupted) &&
		!errors.Is(err, errTakeoverEnded) && !errors.Is(err, store.ErrSegDirHeld) {
		_, _ = fmt.Fprintf(stderr, "open-origin: %v\n", err)
	}
	return exitFor(err)
}

// errRestart ends serve after a restart asked for on the control listener has
// drained the node: not a failure, and not a plain stop either.
var errRestart = errors.New("drained for a restart")

// exitFor is serve's exit status: exitRestart after a restart's drain, the
// failure status after any other error, and exitOK after a stop.
func exitFor(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errRestart):
		return exitRestart
	default:
		return exitFailure
	}
}

func serve(stdout, stderr io.Writer, flags *serveFlags) error {
	// The signals are taken first, before anything else this run does, and not
	// where the loop that reads them begins (#772). Go's default for SIGHUP,
	// SIGINT and SIGTERM ends the process, so a reload or a stop sent to a node
	// that was still starting killed it with no line, or exited it with no drain.
	// What arrives before the loop is held by startWatch and acted on once the
	// loop runs.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	readiness := &monitor.Readiness{}
	start := watchStart(signals, readiness)
	defer start.end()

	// The first reads of hls-pull channels, applied at every load from here on
	// (firstread.go). The startup's has none to apply yet, and is the
	// generation the node runs from here.
	reads := newFirstReads()
	cfg, sources, err := startLoad(flags, reads.load)
	if err != nil {
		return err
	}
	reads.applied(cfg)

	logger, level := newLogger(cfg.Logging, stderr)
	clock := timing.SystemClock{}
	started := clock.Now()

	logger.Info("open-origin starting",
		"version", version, "commit", commit, "built", date,
		"role", cfg.Node.Role, "started_at", started.UTC().Format(time.RFC3339))
	warnIfHAConfigured(logger, cfg)
	warnExposed(logger, unfilteredInputs(cfg), plaintextDoors(cfg), unboundedDoors(cfg))
	// Before the sweep, which a running node's packs must not meet (ADR-0017
	// rule (a)): a plain start on a segdir a running node holds is refused (user,
	// #2262), since only serve --takeover takes a running node's role. And
	// before the hand-off, which closes the running node's SRT door: a
	// takeover that cannot hold the segdir leaves that node whole.
	releaseSegDir, err := holdSegDir(cfg, flags.takeover, logger)
	if err != nil {
		return err
	}
	defer releaseSegDir()
	var taking *ingest.Taking
	if flags.takeover {
		if taking, err = start.takeOver(cfg, logger); err != nil {
			return err
		}
		// A taker that ends unanswered closes its connection, which is how the
		// running node learns it runs on.
		defer taking.Close()
	}

	// The restart-only secrets as this start reads them, before the control
	// token below is the first of them bound: a later generation that reads one
	// of their references to a different value names it as taking effect on
	// restart (#669, startedSecrets).
	restartOnly := startedSecrets(cfg)

	// MON-10, resolved before anything else is constructed. Two things happen
	// here and both belong this early: the control token is bound from its
	// env-or-file reference once, so no request ever reads one (startedSecrets
	// above, and every later generation's startupSecrets, read the reference
	// again only to judge it and to name a rotation, #669); and a control
	// listener that would open on a non-loopback address with no credential
	// ends the run rather than opening. A refusal is only useful before there
	// is a pipeline to unwind.
	controlAuth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		return err
	}

	configs := config.NewStore(cfg)
	metrics := monitor.NewMetrics()

	// The host's own clock discipline (#193), registered here because it needs
	// nothing else: every other collector below waits on a hub, a store or a
	// decoder, and this one reads the clock this function already holds. It is
	// what lets an operator watching open_origin_ingest_clock_skew_seconds walk
	// tell an encoder that is drifting from a chronyd on this node that is
	// slewing — both move that series and they call for opposite actions.
	metrics.RegisterNodeClock(clock)

	// The packager-health SLIs (MON-11) are held here and turned into series when
	// Prometheus scrapes. A channel's series appear when its stages first report
	// and leave two ways: a restart onto a Configuration that dropped a track or
	// an input cuts that one (monitor.Health.Open), and a reapply that removes
	// or rejects the channel drops them all through hub.Options.Forget below
	// (#572). Until then a channel's series stay, so a stopped track's freshness
	// climbs rather than vanishing. Built before the store below, which is new
	// with Phase 5's janitor: the store's own eviction series (ring fill,
	// evictions, time-shift depth) report through this same object rather than a
	// per-channel handle — see the doc comment on monitor.Health.
	health := monitor.NewHealth(clock)
	metrics.RegisterHealth(health)

	// The write chain's two sinks, constructed here for the same reason the
	// clock is: the composition root owns every dependency, so a package that
	// reached for its own store would be one a test could not substitute. At M0
	// they are the hot tier and the log, in memory and, with segdir, in the
	// timeline's database (openTimeline); Milestone HA swaps the second for
	// Postgres without this line growing a branch.
	//
	// Retention is a live lookup rather than a captured value (Decision 10),
	// exactly the shape channelWindow already takes for the same knob's other
	// half: a SIGHUP that only changes window must resize the ring on the next
	// partition roll without the channel restarting.
	//
	// The disk tier goes in as WriteThrough and nothing else: the store
	// recognizes a *store.Spill behind that one field, so read-back and pack
	// eviction come with it and there is no second field to forget (Decision 12).
	retention := channelRetention(configs)
	spill, err := openSpill(cfg, retention, health)
	if err != nil {
		return err
	}
	// Before the hot tier exists and long before a channel starts, which is the
	// ordering the sweep's whole safety argument rests on. It is also checked
	// inside the tier rather than trusted to these statements staying in this
	// order, because an invariant that is only true at one call site is one
	// refactor away from not being true at all.
	//
	// It is also where a signalled start ends (#772): the reclaim is the one step
	// of the start that grows with the volume, and the last before anything binds
	// or writes, so a start stopped here has nothing to drain.
	//
	// A taker sweeps only once the running node has sealed (takeOverWrites): its
	// packs are the running node's until then.
	if taking == nil && start.reclaim(logger, spill, cfg, clock) {
		return nil
	}
	// After the sweep, which leaves the database alone, and before anything
	// reads the log.
	events := openTimeline(cfg, logger)
	defer func() { _ = events.Close() }()
	// The writer term is held in the log's database, which every process on
	// the segdir reads (HA-3, #2262).
	fenced, _ := spill.(*store.Spill)
	if fenced != nil {
		fenced.FenceWith(events)
	}
	// A taker packages beside the running node from its start and writes
	// nothing until that node has sealed: its packs and log rows are held, each
	// pack it cuts is told to the running node for the same-cut gate, and its
	// channels read the running node's open packs as that node's (#2264).
	predecessor := &atomic.Bool{}
	if taking != nil {
		events.Hold()
		fenced.Hold()
		fenced.Observe(taking.Cut)
		predecessor.Store(true)
	}
	warnIfTheWindowDoesNotFit(logger, cfg.Node, cfg)
	segments := store.NewMemory(store.Options{
		WriteThrough: spill,
		Retention:    retention,
		Reporter:     health,
		Logger:       logger,
	})

	// The channels' lifetime, cancelled by the drain. It is separate from any
	// request context: a channel outlives every request it feeds.
	channelCtx, stopChannels := context.WithCancel(context.Background())
	defer stopChannels()

	// A channel a reapply removes writes nothing more, so nothing of its own
	// sweeps its namespaces; the node clock does, one window after it stopped
	// (hub.Options.Forget below, #568).
	go sweepRemovedChannels(channelCtx, clock, segments)

	// The one deadline a SIGTERM gives the whole shutdown, which every reconcile
	// below is cut at as well as the drain (#577).
	shutdown := newShutdownDeadline()

	// The node's slate generators, built here rather than inside the stages
	// because two things need the same one: a channel fills a live span with it,
	// and the origin below regenerates a past one with it (channel.Slates).
	slates := channel.NewSlates(logger)
	// Each hls-program-date-time channel's clock, which the origin reads its
	// derived presentation delay, 2·d + T, from when no presentationDelay is
	// written (channelPresentationDelay).
	frontiers := channel.NewFrontiers()
	// Each channel's planned schedule, built here because two things read one:
	// the Programme producer appends from it, and /api/streams and the age gauge
	// serve now/next and its last good read from it, on the clock above (#1294).
	schedules := schedule.NewSchedules(logger)

	// MON-4's preview: one table of IDR cells written by the channels and read by
	// the control listener, and one decoder over it. Both are node-scoped and both
	// are built here, because the decoder holds each channel's one decode permit —
	// two decoders would be two permits for a channel, which is the one thing
	// MON-4 says there must not be.
	previews := preview.NewCells()
	previewer := newPreviewer(previews, clock, cfg.Preview)
	metrics.RegisterPreview(previewer)

	forget, release := channelForgets(segments, slates, health, previews, previewer, frontiers, schedules)
	channels := hub.New(hub.Options{
		Config: cfg,
		Clock:  clock,
		Logger: logger,
		Stages: channel.Stages(channel.Options{
			Store:     segments,
			Timeline:  events,
			Health:    health,
			Logger:    logger,
			Slates:    slates,
			Frontiers: frontiers,
			Schedules: schedules,
			Preview:   previews,
			// The same decoder, and so the same permit: a channel's thumbnail tile
			// and its /preview.jpg never decode at once (MON-4, #481, #1604).
			Thumbnails: previewer,
			// A served node reads live sources: it binds the sockets an encoder
			// is sending to, in real time, on the one SystemClock above. Nothing
			// below here can derive that — a replay harness binds the same kind
			// of socket — so it is stated where the ingest is constructed, and it
			// is what keeps a channel's grid from running ahead of the wall clock
			// when a feed arrives faster than it plays (ADR-0002, TIME-8).
			Live: true,
			// Read as each Interval opens, so an edit applies from the next one.
			PeriodPolicy: channelPeriodPolicy(configs),
			// The origin's own lookup, so a thumbnail stage floors a jump at
			// the window the image playlists list across (#1142).
			LiveWindow: channelWindow(configs),
			// Read by the channel's schedule poll loop, so a schedule edit
			// applies with no restart (#1423).
			LiveSchedule: channelSchedule(configs),
			// True while the node this one takes over still writes (#2264).
			PredecessorRuns: predecessor.Load,
			// Read once, at start (#1678): the lanes and trials turn it on.
			TimingInvariants: cfg.Node.TimingInvariants,
		}),
		// Beside the stages and from the same package, so what /api/streams
		// says a channel is ingesting is what that channel's own sources say
		// they are (#166).
		Describe: channel.DescribeInputs,
		Forget:   forget,
		Release:  release,
		Trace: func(event hub.TraceEvent) {
			// A channel that has failed terminally is the one trace an operator
			// must not have to find between two heartbeats, so it is the one
			// that changes level (hub.TraceEvent.Fatal). Everything else is a
			// channel's ordinary history and reads as such.
			log := logger.Info
			if event.Fatal {
				log = logger.Error
			}
			log("channel trace",
				"at", event.At.UTC().Format(time.RFC3339),
				"channel", event.Channel, "kind", event.Kind, "detail", event.Detail)
		},
	})
	metrics.RegisterChannels(channels)
	// The node's own capacity facts (OPS-1), over the same snapshot and the
	// same configuration store the control handler reads — so what /metrics
	// says about how full this node is, is what admission used to refuse the
	// last channel it refused.
	metrics.RegisterNode(channels, configs)
	metrics.RegisterSchedules(channels, configs, schedules, clock)

	// ADR-0011's writable document, resolved here because the precedence chain is
	// this function's to know. A node with no writable source is an ordinary
	// shape and not a failure — a configuration that lives only in flags, a
	// ConfigMap symlink, several files with none marked — so the refusal is
	// carried to the control plane, which reports it on GET /api/config and
	// refuses every mutation with it, rather than ending the run. Either way it
	// is said once at startup, so the answer is in the log of a node nobody has
	// asked yet.
	document, documentRefusal := config.OpenDocument(sources...)
	if documentRefusal != nil {
		logger.Info("this node has no configuration document it may write, so the control API "+
			"will refuse every mutation; SIGHUP still applies whatever the sources hold",
			"reason", documentRefusal.Error())
	} else {
		logger.Info("the control API may write this node's configuration document (MON-9)",
			"path", document.Path())
	}

	// The byte budget's burst capacity, which the CMAF-Ingest door's sources
	// share: sized from the generation the node starts on, and moved by every
	// later generation (#455, ingestBurst, resolveGeneration). The streaming
	// doors keep the limiter's one second (#492, doorLimits).
	burst := ingest.NewBurst(ingestBurst(cfg))

	// The SRT door binds before the pair, so a node that cannot take its
	// contribution port fails the start before anything is serving on any other
	// one — the rule output.Bind is on, applied to the door output.Bind cannot
	// hold (see srtDoor). It binds before the control plane is built, too,
	// because the keyring the control plane's transactions reinstall the SRT
	// keys through is the one srtDoor returns: the door it carries exists before
	// anything can reinstall beside it (#450).
	srt, keyring, err := srtDoor(configs, clock, health, logger, taking != nil)
	if err != nil {
		return err
	}
	if srt != nil {
		// Closed at the end of the run and not in the drain, which is the same
		// answer internal/output gives its own doors for the same reason: a
		// contribution session has no end of its own, so a door that waited for
		// one would spend the node's single drain deadline and leave delivery
		// none of it (NFR-13). The drain stops it admitting (SRTDoor.Drain).
		defer func() { _ = srt.Close() }()
		go func() {
			if err := srt.Serve(); err != nil {
				// A door that dies is logged and left dead; delivery and the
				// control plane go on (NFR-4). The channels routed through it
				// go to filler, which is the behaviour a dead encoder already
				// produces.
				logger.Error("the srt contribution door stopped accepting", "error", err)
			}
		}()
	}

	// The RTMP door's engine, built before the bind because internal/output
	// binds the socket and this package supplies what answers on it: a
	// document whose stream key cannot be read fails the start here rather
	// than refusing every publish later (see ertmpAccept). It is built before
	// the control plane for srtDoor's reason: its keyring is half of what every
	// later generation resolves (#456).
	rtmp, rtmpKeys, err := ertmpAccept(configs, clock, health, logger)
	if err != nil {
		return err
	}
	resolve := resolveGeneration(keyring, rtmpKeys, burst, level, previewer, configs, restartOnly)

	// Built before the control plane, which serves it to the console's player
	// beside the public listener (#1511).
	origin, err := newOrigin(segments, events, clock, configs, slates, frontiers, schedules, channels, health, metrics, logger)
	if err != nil {
		return err
	}

	// The console's Restart arrives here and is drained on by the signal loop;
	// a second one asked for while the first is pending is the same restart.
	restarts := make(chan struct{}, 1)
	control := monitor.NewControlHandler(monitor.Options{
		Restart: func() {
			select {
			case restarts <- struct{}{}:
			default:
			}
		},
		Store:           configs,
		Document:        document,
		DocumentRefusal: documentRefusal,
		Sources:         sources, // the reload's chain, for the dry run (#778)
		Channels:        channels,
		Health:          health,
		Preview:         previewer,
		Events:          events,
		Schedules:       schedules,
		Readiness:       readiness,
		Metrics:         metrics,
		Clock:           clock,
		Logger:          logger,
		Auth:            controlAuth,
		Origin:          origin,
		// The converge the signal path runs, and literally the same function: a
		// transaction that built its own would be a second place deciding what a
		// reapply means, and the two would answer differently the first time
		// either changed.
		// A transaction's generation is the one the node runs once it is
		// reconciled, which commits what its load staged for the first reads
		// (firstread.go's applied).
		Reconcile: func(reconcile func(context.Context, *config.Config) []hub.ReconcileStep) func(
			context.Context, *config.Config) []hub.ReconcileStep {
			return func(ctx context.Context, next *config.Config) []hub.ReconcileStep {
				reads.applied(next)
				return reconcile(ctx, next)
			}
		}(controlReconcile(shutdown, channels, logger, cfg.Node, configs)),
		// The same function the reload runs, for Reconcile's reason (#450).
		Resolve: resolve,
		// The reload's load too, so a transaction's generation carries the
		// hls-pull first reads a SIGHUP's would (#1248).
		Load: reads.load,
		// The dry run's: the same reads applied, nothing staged, so a dry run
		// between a transaction's load and its commit voids nothing (#1635).
		DryRunLoad: reads.check,
		// The last failure of a held-out channel's first read, which
		// /api/streams' reason carries (#1639).
		FirstReadFailure: reads.failure,
		// Judged as reconcileGeneration judges it, and held with the generation
		// it judged (#775).
		WindowFit: windowFit(cfg.Node),
	})

	// The CMAF-Ingest door's handler, built here for the same reason and with
	// the same failure: a document whose credential cannot be read fails the
	// start rather than answering 401 to every POST for the life of the node
	// (see cmafIngestHandler).
	cmafIngest, err := cmafIngestHandler(cfg.Listeners, burst, clock, health, logger)
	if err != nil {
		return err
	}
	if cmafIngest != nil {
		// Uninstalled at the end of the run for srtDoor's reason: a node that
		// left the process's one door installed could not install another, and
		// a reload is exactly that.
		defer func() { _ = cmafIngest.Close() }()
	}

	listeners, err := output.Bind(output.BindOptions{
		Listeners: cfg.Listeners,
		Control:   control,
		Public:    origin,
		Ingest:    ingestDoors(cfg.Listeners, rtmp, cmafIngest, logger),
		Metrics:   metrics,
		Logger:    logger,
		Inherited: ingest.TakeInherited,
	})
	if err != nil {
		return err
	}
	// The start line names every port this node took, contribution doors
	// included (m3-contribution AD-4): an operator who declared a door and
	// cannot find it here declared it somewhere this process did not read. The
	// two lines are built in one loop because they answer the same question in
	// two places, and a node that declares no door prints exactly what it
	// always did.
	doors := listeners.IngestAddrs()
	if srt != nil {
		// The SRT door is not one of output.Bind's, so it is added here rather
		// than coming back from IngestAddrs — and it is added first, in the
		// order the document declares the three.
		doors = append([]output.IngestAddr{{Name: "srt", Addr: srt.Addr()}}, doors...)
	}
	bound := []any{"control", listeners.ControlAddr(), "public", listeners.PublicAddr()}
	line := fmt.Sprintf("open-origin serving: control %s, public %s",
		listeners.ControlAddr(), listeners.PublicAddr())
	for _, door := range doors {
		bound = append(bound, door.Name, door.Addr)
		line += fmt.Sprintf(", %s %s", door.Name, door.Addr)
	}
	logger.Info("listening", append(bound, "generation", configs.Generation())...)
	_, _ = fmt.Fprintln(stdout, line)
	// The timeline watcher is registered before the channels start, so the
	// events a channel opens with are logged rather than missed.
	if err := logTimeline(channelCtx, events, logger); err != nil {
		return err
	}

	// Channels start after the listeners are bound, so a port conflict fails the
	// run before any pipeline exists to unwind. A start a SIGTERM or SIGINT has
	// already ended starts none (#772): the loop drains what exists.
	running := false
	select {
	case <-start.stopped:
	default:
		channels.Start(channelCtx)
		running = true
	}
	// A taker accepts once the node it took over has sealed, been answered and
	// stopped accepting (#2264).
	if taking != nil {
		if err := takeOverWrites(start, taking, cfg, logger, fenced, events, predecessor, srt); err != nil {
			return err
		}
	}
	// After the bind, so a start that found the ports taken never replaces a
	// running node's hand-off socket, and after the node this one took over
	// has let go of its own.
	handovers := make(chan handing)
	defer serveHandoff(cfg, logger, listeners, events, configs, clock, health, fenced, handovers)()

	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	reloadOwed, interrupted := start.end()
	supervisor := supervision{
		logger:     logger,
		clock:      clock,
		flags:      flags,
		configs:    configs,
		control:    control,
		readiness:  readiness,
		channels:   channels,
		listeners:  listeners,
		spill:      spill,
		node:       cfg.Node,
		served:     served,
		cmafIngest: cmafIngest,
		srt:        srt,
		rtmpKeys:   rtmpKeys,
		resolve:    resolve,
		shutdown:   shutdown,
		firstReads: reads,

		reloadOwed:  reloadOwed,
		interrupted: interrupted,
		restarts:    restarts,
		handovers:   handovers,
	}
	if running {
		// A read that resolves a channel re-applies the generation the node
		// runs, read again from memory and never from disk, under the lock a
		// transaction holds (the user's B7 on #1248).
		reads.start(channelCtx, logger, health, func() { control.Reload(supervisor.reapplyHeld) })
	}
	return supervise(signals, supervisor)
}

// startWatch reads the signals while the node starts, so none of them reaches
// Go's default (#772). It acts on none of them but one: a SIGTERM or SIGINT fails
// readiness at once, so a start that was told to stop never answers ready. The
// rest waits for the loop, which acts on what arrived here once it runs: a SIGHUP
// is its first reapply, which re-reads the file the sender just wrote, and a
// SIGTERM or SIGINT is a drain of whatever the start got to.
type startWatch struct {
	stopped chan struct{} // closed at the first SIGTERM or SIGINT
	signal  os.Signal     // that signal, read once stopped is closed or done is
	reload  bool          // a SIGHUP arrived, read once done is closed
	quit    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func watchStart(signals <-chan os.Signal, readiness *monitor.Readiness) *startWatch {
	w := &startWatch{stopped: make(chan struct{}), quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		for {
			select {
			case <-w.quit:
				return
			case sig := <-signals:
				switch {
				case sig == syscall.SIGHUP:
					w.reload = true
				case w.signal == nil:
					w.signal = sig
					readiness.BeginDrain()
					close(w.stopped)
				}
			}
		}
	}()
	return w
}

// end stops the watch and says what arrived during it. Signals after it stay in
// the channel for the loop.
func (w *startWatch) end() (reload bool, stopped os.Signal) {
	w.once.Do(func() { close(w.quit) })
	<-w.done
	return w.reload, w.signal
}

// reclaim runs reclaimSegDir and reports whether the start ends there, because a
// SIGTERM or SIGINT arrived before the reclaim finished. The reclaim takes no
// context: it is one call into the tier, and a sweep cut between two unlinks is
// what a node killed at that moment leaves, which the next start's reclaim
// already settles. So it is waited out for at most drainTimeout on clock, the deadline a
// drain would have had, counted from when the wait sees the signal: the signal
// itself, if the reclaim was running, or the reclaim's start, if the signal came
// during the load before it. Past it the process exits without the reclaim, as
// an orchestrator's SIGKILL at that deadline would have made it.
func (w *startWatch) reclaim(logger *slog.Logger, tier store.WriteThrough, cfg *config.Config, clock timing.Scheduler) bool {
	reclaimed := make(chan struct{})
	go func() {
		defer close(reclaimed)
		reclaimSegDir(logger, tier, cfg)
	}()
	select {
	case <-reclaimed:
	case <-w.stopped:
		deadline := cfg.Listeners.DrainTimeout.Duration()
		expiry := clock.NewTicker(deadline) // one-shot, on the node's clock (#1433)
		defer expiry.Stop()
		select {
		case <-reclaimed:
		case <-expiry.Ticks():
			logger.Warn("the start was interrupted while it reclaimed the spill directory, which did not "+
				"finish inside the drain deadline; exiting without it, and the next start reclaims again",
				"signal", w.signal.String(), "deadline", deadline.String(), "segdir", cfg.Node.SegDir)
			return true
		}
	}
	select {
	case <-w.stopped:
		logger.Info("the start was interrupted before anything was serving; nothing to drain, exiting",
			"signal", w.signal.String())
		return true
	default:
		return false
	}
}

// logTimeline follows the event log and writes what a channel records to the
// operator's log: the Configurations, Intervals, filler spans and state changes
// a manifest would later be regenerated from (ARC-3).
//
// It goes through the package's own codec rather than through a formatter here,
// so what an operator reads and what an external timeline adapter stores are the
// same bytes. The watcher's lifetime is the channels' — when they stop, it does.
//
// The sink closes a watch that falls a burst behind (a resume rebuilding a long
// window, #1686), so the logger counts the records it has logged and watches
// again from that count: what the closed watch missed comes back first, in
// append order, and the log stays complete. Each watch has its own context,
// cancelled when the watch closes, so the sink's goroutine for a closed watch
// ends then rather than at the node's shutdown. The first watch starts past
// the rows the database brought back, which the previous run logged: it is
// registered before any channel starts and so before the only appender, a
// channel's output writer, has written a row.
func logTimeline(ctx context.Context, events *timeline.InProcess, logger *slog.Logger) error {
	from := events.Replayed()
	watchCtx, stop := context.WithCancel(ctx)
	missed, stream, err := events.WatchRecordsFrom(watchCtx, from)
	if err != nil {
		stop()
		return err
	}

	go func() {
		logged := from
		for {
			for _, record := range missed {
				logTimelineRecord(logger, record)
			}
			logged += len(missed)
			for record := range stream {
				logTimelineRecord(logger, record)
				logged++
			}
			// The context ended, the timeline closed, or this reader fell
			// behind. Only the last watches again; the other two refuse here.
			stop()
			watchCtx, stop = context.WithCancel(ctx)
			var watchErr error
			if missed, stream, watchErr = events.WatchRecordsFrom(watchCtx, logged); watchErr != nil {
				stop()
				return
			}
		}
	}()
	return nil
}

// openTimeline is the node's log: the timeline's database under segdir, read
// back so a restart projects the log the previous run left (HA-1, #2259), or
// one in memory on a node without segdir. A database that will not open — a
// corrupt file, a volume that refuses it — costs the history and never the
// start: the log is in memory for this run, and the channels resume through
// each one's .configuration as a node did before the database. The file is
// marked untrusted (user, 2026-11-21), since this run's rows will not be in it,
// so the next start that can open it sets it aside as timeline.db.broken-<time>
// rather than replay an older log over what this run served.
//
// A file a newer binary wrote is marked too (HA-10): a rollback serves rows it
// never writes there, and the re-upgrade that reads the file again would replay
// a log older than them. The marker is a sibling file, so the newer file's bytes
// are left as they are until a start sets them aside.
func openTimeline(cfg *config.Config, logger *slog.Logger) *timeline.InProcess {
	if !cfg.Node.Spills() {
		return timeline.New()
	}
	path := store.TimelineDatabase(cfg.Node.SegDir)
	events, err := timeline.Open(path, logger)
	if err == nil {
		return events
	}
	marked := timeline.MarkUntrusted(path)
	logger.Warn("the timeline database could not be opened, so this run keeps its timeline in memory and "+
		"resumes each channel from the record beside its media; the next start that can open the file sets "+
		"it aside", "path", path, "error", err, "markError", marked)
	return timeline.New()
}

func logTimelineRecord(logger *slog.Logger, record timeline.Record) {
	eventType, payload, err := api.MarshalEvent(record.Event)
	if err != nil {
		logger.Error("a timeline event could not be rendered", "error", err)
		return
	}
	logger.Info("timeline event",
		"channel", record.Scope.Channel,
		"at", record.Event.At().UTC().Format(time.RFC3339),
		"kind", api.KindOf(eventType),
		"type", eventType,
		"event", string(payload))
}

type supervision struct {
	logger  *slog.Logger
	clock   timing.Clock
	flags   *serveFlags
	configs *config.Store

	// control is the control listener's handler, held for its transaction
	// lock: the reload runs under it, so a reload and a control-API transaction
	// never interleave (#451), and hands it the document the reload re-opened
	// (#143); and the drain stops the channels under it, so a transaction in
	// flight finishes first (#573). Nil, as in most of the shutdown fixtures in
	// drain_test.go, is a node whose drain has no transaction to wait for.
	control   *monitor.ControlPlane
	readiness *monitor.Readiness
	channels  *hub.Hub
	listeners *output.Listeners
	// spill is the disk tier, or the interface's own nil on a RAM-only node. The
	// drain has one thing to ask of it and asks through the assertion below, the
	// same way reclaimSegDir does at the other end of the process's life.
	spill store.WriteThrough
	// node is the node settings this process started with, which the reload's
	// window-fit warning judges against: the spill tier above was opened from
	// them, and a reload does not reopen it (#614). Zero, as in the shutdown
	// fixtures, is a RAM-only node.
	node   config.NodeConfig
	served <-chan error

	// cmafIngest, srt and rtmpKeys are the three contribution doors' handles, or
	// nil on a node that declares none. The drain has one thing to ask of
	// each, refuse new sessions (NFR-13, SM3), and the shutdown fixtures in
	// drain_test.go leave them out for the reason they leave control out: a nil
	// door is a node without one.
	cmafIngest *ingest.CMAFIngestDoor
	srt        *ingest.SRTDoor
	rtmpKeys   *ertmpKeyring

	// resolve is resolveGeneration's: what a reload resolves before it swaps,
	// with the two installs that bracket its reconcile (#450, #456). The
	// control plane's transactions run the same function through
	// monitor.Options.Resolve. Nil, as in the shutdown fixtures, is a node with
	// nothing to resolve.
	resolve func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string, err error)

	// firstReads applies hls-pull channels' first reads at every reload's load
	// (firstread.go). Nil, as in the shutdown fixtures, is a plain config.Load.
	firstReads *firstReads

	// shutdown is the node's one shutdown deadline: the drain sets it at the
	// signal, and every reconcile is cut at it (#577). Nil, as in the shutdown
	// fixtures, is a drain bounded by its own deadline alone.
	shutdown *shutdownDeadline

	// reloadOwed and interrupted are what arrived while the node started
	// (startWatch, #772): a SIGHUP the loop answers with its first reapply, and
	// the SIGTERM or SIGINT that ends the start in a drain. Zero, as in the
	// fixtures, is a start nobody signalled.
	reloadOwed  bool
	interrupted os.Signal

	// restarts is where the control listener's restart (monitor.Options.Restart)
	// arrives: the loop drains on it as on SIGTERM and returns errRestart. Nil,
	// as in the fixtures, is a node nobody can restart that way.
	restarts <-chan struct{}

	// handovers is where a takeover this node sealed for, and was answered on,
	// asks it to stop and exit (serveHandoff, #2264). Nil, as in the fixtures,
	// is a node nobody takes over.
	handovers <-chan handing
}

// supervise is the signal loop: SIGHUP reapplies, SIGTERM and SIGINT drain.
//
// A file watcher was rejected for the reapply trigger — it applies half-written
// documents and has to be taught every editor's save behaviour. The file stays
// the single source of truth (ADR-0011), and since MON-9's transactions landed
// there are two ways to move it: an operator editing it and sending SIGHUP, and
// the control API's mutating routes, which write the same file atomically and
// then run the same converge this loop does. Neither is a watcher, and both end
// at the document on disk.
//
// signals is the channel serve took at its top (#772), and not one taken here.
func supervise(signals <-chan os.Signal, s supervision) error {
	return s.loop(signals)
}

// loop is supervise's body over a channel a test can send to.
//
// A SIGHUP's reapply runs beside the loop rather than in it, so a SIGTERM is
// read the moment it arrives — readiness fails then, and the shutdown deadline
// starts then — even while a reapply waits on the transaction lock or on a
// reconcile whose stop hangs (#577, NFR-13). Run inline, the reapply held the
// signal in the channel's one slot while the node answered ready for up to two
// reconciles' deadlines. A SIGHUP that arrives while a reapply runs is folded
// into one more after it, which is what that slot did: each reapply re-reads
// the file, so two queued behind one read the same thing.
func (s supervision) loop(signals <-chan os.Signal) error {
	var reapplying chan struct{} // closed when the reapply in flight returns; nil when none is
	var again bool
	reapply := func() chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.reapply()
		}()
		return done
	}

	if s.interrupted != nil {
		s.logger.Info("the start was interrupted; draining what it had started", "signal", s.interrupted.String())
		return s.drain(signals)
	}
	if s.reloadOwed {
		reapplying = reapply()
	}

	for {
		select {
		case err := <-s.served:
			return err

		case <-reapplying:
			reapplying = nil
			if again {
				again, reapplying = false, reapply()
			}

		case h := <-s.handovers:
			return s.handOver(h)

		case <-s.restarts:
			// The console's Restart: the drain a SIGTERM runs, then the status
			// that tells the supervisor to start the binary on disk again.
			s.logger.Info("restarting: draining, then exiting for the supervisor to start this binary again",
				"exit", exitRestart)
			if err := s.drain(signals); err != nil {
				return err
			}
			return errRestart

		case sig := <-signals:
			if sig == syscall.SIGHUP {
				if reapplying == nil {
					reapplying = reapply()
				} else {
					again = true
				}
				continue
			}
			s.logger.Info("shutting down", "signal", sig.String())
			// A reapply still running is not waited for: the drain already
			// waited for the lock it holds as long as the deadline allowed, and
			// the hub it would reconcile is closed (#577).
			return s.drain(signals)
		}
	}
}

// reapply re-reads the configuration and swaps the snapshot. Validation happens
// before the swap and the swap is a pointer store, so an invalid document leaves
// the running generation untouched — there is no half-applied state to roll
// back, which is what makes ADR-0011's guarantee an ordering property rather
// than machinery.
//
// All of it runs under the control plane's transaction lock (#451), because the
// control API's mutating routes move the same generation and converge the same
// hub. A reload that ran beside a transaction could swap one generation while
// the transaction swapped another, and the reconcile that finished last would
// leave the hub on a generation /api/config no longer reports.
func (s supervision) reapply() {
	s.control.Reload(s.reload)
}

// reload is reapply's body, run while the transaction lock is held. adopt is the
// control plane's own install, handed in by ControlPlane.Reload because it is
// only called with that lock held. It returns what an applied generation was
// applied with but has to say, which the control plane holds until a generation
// without any replaces them (#671), and the restart-only references whose value
// was rotated behind them since the start (#669), which it names with the fields
// only a restart applies.
func (s supervision) reload(adopt func(*config.Document, error)) (warnings []config.FieldError, restart []string) {
	sources, err := s.flags.sources()
	return s.apply(onRunningTier(sources, s.node), err, adopt)
}

// startLoad is the start's load: the generation the node runs from, and the
// chain it was loaded from, which the control plane's document and dry run read
// and every later load extends with the tier this load opened (onRunningTier).
// serve and the test rig (newReapplyNode) both load through it, so a test sees
// serve's own line (#1531).
func startLoad(flags *serveFlags, load func(...config.Source) (*config.Config, error)) (*config.Config, []config.Source, error) {
	sources, err := flags.sources()
	if err != nil {
		return nil, nil, err
	}
	cfg, err := load(sources...)
	if err != nil {
		return nil, nil, err
	}
	return cfg, onRunningTier(sources, cfg.Node), nil
}

// onRunningTier is a chain loaded for the disk tier this process opened at start
// from node, which a reload does not reopen: an unset window defaults from that
// tier and not from the node.segdir the chain's file names, so a reload that adds
// a segdir leaves a defaulted window at "60s" until the restart (#1523, the
// user's 2026-11-02 decision). Every load after the start's goes through it.
func onRunningTier(sources []config.Source, node config.NodeConfig) []config.Source {
	return append(sources, config.RunningTier(node.Spills()))
}

// reapplyHeld is reload on the chain the running generation was loaded from,
// held in memory (firstReads.held), when a first read resolves a channel: the
// config file is not read again and the writable document is not replaced, so
// an edit nobody has applied does not land with it (the user's B7 on #1248).
func (s supervision) reapplyHeld(func(*config.Document, error)) (warnings []config.FieldError, restart []string) {
	return s.apply(s.firstReads.held(), nil, nil)
}

// apply is reload's body on a chain already read: load, resolve, swap, adopt
// when adopt is not nil, and reconcile.
func (s supervision) apply(sources []config.Source, err error, adopt func(*config.Document, error)) (
	warnings []config.FieldError, restart []string) {

	var next *config.Config
	if err == nil {
		load := config.Load
		if s.firstReads != nil {
			load = s.firstReads.load
		}
		next, err = load(sources...)
	}
	// What the generation needs from outside the document, resolved before the
	// swap so a reference that does not resolve is refused like a document that
	// does not load (#450). Its two installs bracket the reconcile, as a
	// transaction's do (monitor.Options.Resolve).
	install, settle := func() {}, func() {}
	if err == nil && s.resolve != nil {
		install, settle, warnings, restart, err = s.resolve(next)
	}
	if err == nil {
		previous := s.configs.Generation()
		generation := s.configs.Swap(next)
		s.logger.Info("configuration applied",
			"generation", generation, "previous_generation", previous)
		logUnchangedButBroken(s.logger, warnings, generation)
		if s.firstReads != nil {
			s.firstReads.applied(next)
		}
		install()
		if adopt != nil {
			s.adoptDocument(sources, adopt)
		}
		// Background, because the signal loop has no request to inherit a
		// deadline from; reconcileGeneration supplies the drain bound
		// itself, so both callers get it.
		reconcileGeneration(context.Background(), s.shutdown, s.channels, s.logger, s.node, next, generation)
		settle()
		return warnings, restart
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
	return nil, nil
}

// logUnchangedButBroken logs, once each, what a generation was applied with
// although a start would refuse it: a reference left unchanged by the edit and
// gone bad on disk since (#648), or an eRTMP routing pair two unchanged
// references were rotated into (#733). Each names its field and never a value.
// An input whose session the generation ends for a rotated key is logged under
// its own line (monitor.KeyRotated, #781).
func logUnchangedButBroken(logger *slog.Logger, warnings []config.FieldError, generation uint64) {
	for _, warning := range warnings {
		if warning.Msg == monitor.KeyRotated {
			logger.Warn(monitor.KeyRotated, "path", warning.Path, "generation", generation)
			continue
		}
		logger.Warn(monitor.UnreadableUnchangedSecret,
			"path", warning.Path, "problem", warning.Msg, "generation", generation)
	}
}

// adoptDocument re-opens the writable document from the sources this reload just
// loaded, and hands it to the control plane.
//
// It is what makes the control API's own refusal true. A mutation compares the
// file against the bytes the node believes it holds and refuses 409 when they
// differ, telling the operator to send SIGHUP; the document it would stage into
// is the syntax tree parsed when that file was opened. Neither moves on a
// reload unless it is moved here — so before this existed, one edit made behind
// the node's back left every later transaction refused for the life of the
// process by a sentence naming a remedy that did nothing (#143).
//
// It runs only after config.Load has accepted the reload, and after the swap:
// what an operator may edit has to be the generation /api/config already
// reports, which is the ordering the reconcile below follows for the same
// reason.
//
// config.OpenDocument is called here and not inside internal/monitor because
// resolving which source of the precedence chain is writable is this function's
// knowledge — the same call, over the same chain, that the startup path makes
// (ADR-0011). Its refusal is passed through rather than dropped: a file that has
// become unwritable since startup leaves the node running and every mutation
// refused with that sentence, exactly as on a node that started with no
// writable source.
func (s supervision) adoptDocument(sources []config.Source, adopt func(*config.Document, error)) {
	document, refusal := config.OpenDocument(sources...)
	if refusal != nil {
		s.logger.Warn("this node has no configuration document it may write, so the control API "+
			"will refuse every mutation until a reload finds one again",
			"reason", refusal.Error())
	}
	adopt(document, refusal)
}

// controlReconcile is the control plane's Reconcile: reconcileGeneration on the
// generation a transaction just swapped in, judged against running, the node
// settings this process started with (#614). It is a function rather than a
// closure in serve so the test rig wires the control plane with the same code
// serve does, and a transaction's warning is tested through it.
func controlReconcile(
	shutdown *shutdownDeadline, channels *hub.Hub, logger *slog.Logger, running config.NodeConfig, configs *config.Store,
) func(context.Context, *config.Config) []hub.ReconcileStep {
	return func(ctx context.Context, next *config.Config) []hub.ReconcileStep {
		return reconcileGeneration(ctx, shutdown, channels, logger, running, next, configs.Generation())
	}
}

// reconcileGeneration converges the running channel set on the generation that
// was just swapped in, and returns what it decided. It runs after the swap,
// never before: what the hub converges on has to be what /api/config already
// reports, or an operator reading the two would see a node running a generation
// it says it is not.
//
// The drain deadline bounds it, because a reconcile stops channels and a stop
// that hangs must not hold its caller: for a control transaction or a reload it
// would mean a lock held on the control plane with no bound. And it never runs
// past the shutdown deadline, set at the signal or while it runs, because the
// drain waits on that lock before it stops the channels (#577, #573).
//
// It is a function rather than a method on supervision because it has two
// callers now: the SIGHUP path above, and the mutating control API, which is
// wired to it at the composition root (MON-9). One converge means one
// "channels reconciled" line however the generation arrived.
//
// It is also where a generation is checked against the window it has to hold,
// for the same reason: window is the one sizing field a running channel takes
// live (config.LiveFields), so a reapply that grows it, or adds a channel to a node
// whose quota is node-wide, is an update with no restart, and the startup check
// alone would never see it (#576). The warning carries generation, which is the
// one the caller just swapped in, so an operator can tell which edit caused it.
// It judges next's windows against running, the node settings this process
// started with: segdir and segdirQuota take effect only on restart, so a tier
// next declares differently is not the tier those windows land in (#614).
func reconcileGeneration(
	ctx context.Context, shutdown *shutdownDeadline, channels *hub.Hub, logger *slog.Logger, running config.NodeConfig,
	next *config.Config, generation uint64,
) []hub.ReconcileStep {
	warnIfTheWindowDoesNotFit(logger.With("generation", generation), running, next)
	warnExposed(logger.With("generation", generation), unfilteredInputs(next))

	ctx, cancel := shutdown.bound(ctx, next.Listeners.DrainTimeout.Duration())
	defer cancel()

	plan := channels.Reconcile(ctx, next)
	// Rebuilt and updated are counted apart, because Phase 5's whole claim is
	// that they are different events: an operator turning window wants to read
	// "0 rebuilt, 1 updated" and know the channel did not go off air. One
	// "changed" count over both would make the property invisible in the one
	// line most reapplies are read from.
	var rebuilt, updated, untouched int
	var unfinished []string
	for _, step := range plan {
		if step.Unfinished {
			unfinished = append(unfinished, string(step.Channel))
		}
		switch step.Action {
		case hub.ReconcileUnchanged:
			untouched++
		case hub.ReconcileUpdate:
			updated++
		case hub.ReconcileStart, hub.ReconcileRestart, hub.ReconcileStop, hub.ReconcileReject:
			rebuilt++
		}
	}
	attrs := []any{"channels", len(plan), "rebuilt", rebuilt, "updated", updated, "untouched", untouched}
	if len(unfinished) > 0 {
		// The channels whose old pipeline the deadline left running, which the
		// node keeps waiting for (hub.UnfinishedStop, #771). Only when there are
		// any: the line most reapplies are read from stays as it was.
		attrs = append(attrs, "did_not_finish_stopping", strings.Join(unfinished, ","))
	}
	logger.Info("channels reconciled", attrs...)
	return plan
}

// The three phases of NFR-13's drain that spend its deadline, named because the
// overrun line names the one that did. The fourth, CloseIngest, takes no context
// and spends none, so it has no name here. They are the log's vocabulary rather
// than the code's — nothing branches on them — so they are strings and not a type.
const (
	drainDelivery = "delivery"
	drainChannels = "channels"
	drainControl  = "control"
)

// drain is NFR-13, and it has four phases inside one deadline: delivery,
// channels, CloseIngest and control. Three of them spend it.
//
// Readiness fails first, so a load balancer stops sending work before the
// process stops taking it, and the contribution doors begin refusing new
// sessions. Then delivery drains, so the responses already going
// out finish. Then the channels stop — and their open spill packs are sealed,
// which is the one thing in this sequence that is about the *next* process
// rather than this one's clients (#57, sealOpenPacks). Then the control plane
// drains — last, so /readyz, /metrics and /api/streams are still answering while
// all of the above happens and a draining node can be watched rather than
// inferred (MON-14). The doors are closed between the last two, by CloseIngest.
//
// This is the only place the order is written down as an order. Everything it
// calls is deliberately ignorant of what comes before and after it, which is
// what keeps the sequencing a composition-root decision rather than something
// spread across three packages that each know a little of it.
//
// The deadline is one promise about the node rather than one per phase, and it
// starts at the signal: the supervise loop calls this the moment one arrives,
// and a reconcile still in flight then is cut at the same deadline (#577). So
// three phases can now spend it. Which one did is a field on the overrun line:
// "the drain ran out of time" without naming the phase sends an operator to
// lengthen a deadline that was not the problem, and with three phases able to
// spend it there are now three wrong answers to reach for.
//
// The two outcomes — finished, or ran out of time — are logged apart, because a
// process that exits the same way in both cases has told an operator nothing.
//
// signals is the loop's, read here for the drain's length so a SIGHUP that
// arrives during it is refused with a line rather than lost (#772). Nil, as in
// the shutdown fixtures, is a drain nobody signals.
func (s supervision) drain(signals <-chan os.Signal) error {
	cfg, _ := s.configs.Current()
	deadline := cfg.Listeners.DrainTimeout.Duration()
	begun := s.clock.Now()

	s.readiness.BeginDrain()
	s.logger.Info("readiness failing; draining", "deadline", deadline.String())

	ctx, cancel := s.shutdown.begin(deadline)
	defer cancel()
	defer s.refuseReloads(ctx, signals)()

	// Every phase runs, whatever the one before it did with the deadline. A phase
	// that overran leaves the next one nothing, and it then gives up immediately
	// rather than waiting — which is the point: what each of them does with no
	// time left is still the thing that has to happen.
	//
	// Channel.Stop cancels and then waits, so an expired context costs the wait
	// and not the cancellation: every stage still ends. Skipping the call
	// entirely was worse than either — the packs this run had open stayed
	// unsealed, and the next start reads a footerless pack as a run that was
	// killed or crashed (sealOpenPacks, reclaimSegDir), which is not what a slow
	// delivery drain is. A listener left accepting connections after a drain is
	// worse than a slow exit, for the neighbouring reason.
	//
	// The contribution doors are told first: each refuses a new session as
	// `draining` and keeps the live ones, so every channel finishes the
	// position it was writing on its own feed (NFR-13, SM3, #1724). They are
	// closed after the channel phase, by CloseIngest.
	if s.cmafIngest != nil {
		s.cmafIngest.Drain()
	}
	if s.srt != nil {
		s.srt.Drain()
	}
	if s.rtmpKeys != nil {
		s.rtmpKeys.draining.Store(true)
	}
	delivery := s.listeners.DrainDelivery(ctx)
	// Under the transaction lock (#573). A control transaction or a reload in
	// flight finishes its reconcile first, and this stop then stops what it
	// installed. One that takes the lock after readiness failed is refused: a
	// transaction with 503, a reload with a log line and no apply (#606), and
	// that includes a reload already queued on the lock when the drain began.
	// The wait is inside the deadline: every holder's reconcile is cut at it
	// (shutdownDeadline), and Quiesce stops waiting when it passes. Stop closes
	// the hub, so nothing installs after it.
	var stopped error
	stop := func() { stopped = s.channels.Stop(ctx) }
	if s.control != nil {
		s.control.Quiesce(ctx, stop)
	} else {
		stop()
	}
	if stopped == nil {
		s.sealOpenPacks(deadline)
	}
	// Carried as delivery's, which is where it was before the doors outlived
	// the channel phase: it spends none of the deadline either way.
	delivery = errors.Join(delivery, s.listeners.CloseIngest())
	control := s.listeners.DrainControl(ctx)
	served := <-s.served

	// Every failure is carried and the first one is named. The later ones are
	// usually consequences of it — a deadline the delivery phase spent is a
	// deadline the other two never had — so naming the first is what points an
	// operator at the setting to change, and joining the rest is what keeps a
	// control listener that would not shut down from vanishing behind it.
	err := errors.Join(delivery, stopped, control)
	var phase string
	switch {
	case delivery != nil:
		phase = drainDelivery
	case stopped != nil:
		phase = drainChannels
	case control != nil:
		phase = drainControl
	}

	switch {
	case errors.Is(err, output.ErrDrainDeadline), errors.Is(err, context.DeadlineExceeded):
		s.logger.Warn("drain deadline expired", "phase", phase, "error", err,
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

// refuseReloads reads signals while the drain runs (#772). A SIGHUP goes to the
// reapply, whose Transactions.Reload refuses it on a draining node with #606's
// line, so the refusal is the one sentence a queued reload already gets; a
// second SIGTERM or SIGINT is the drain already under way. The stop it returns
// waits for a refusal in flight, which takes the transaction lock: no longer than
// ctx, because a holder still stuck when the deadline passed keeps that lock.
func (s supervision) refuseReloads(ctx context.Context, signals <-chan os.Signal) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case sig := <-signals:
				if sig == syscall.SIGHUP && s.control != nil {
					s.reapply()
				}
			}
		}
	}()
	return func() {
		close(quit)
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

// shutdownDeadline is the one deadline a SIGTERM gives the whole shutdown
// (#577). drainTimeout starts at the signal, and everything still running then
// spends that one: the three of the drain's four phases that take it, its wait for the transaction lock,
// and the reconcile a reapply or a control transaction was in the middle of.
// Before it, a reconcile in flight at the signal kept a fresh drainTimeout of
// its own and the drain began after it, so a node answered ready for up to two
// reconciles past the signal and then drained for a third deadline.
type shutdownDeadline struct {
	// reached is cancelled when the deadline passes. It exists before the
	// deadline does, so a reconcile that began before the signal is cut too.
	reached context.Context
	reach   context.CancelFunc

	mu sync.Mutex
	at time.Time // zero until begin
}

func newShutdownDeadline() *shutdownDeadline {
	reached, reach := context.WithCancel(context.Background())
	return &shutdownDeadline{reached: reached, reach: reach}
}

// begin sets the deadline, timeout from now, and returns the drain's context.
// A nil receiver is a fixture's drain, bounded by timeout alone.
func (d *shutdownDeadline) begin(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if d != nil {
		at, _ := ctx.Deadline()
		d.mu.Lock()
		d.at = at
		d.mu.Unlock()
		context.AfterFunc(ctx, d.reach)
	}
	return ctx, cancel
}

// bound is a reconcile's context: timeout from now, and never past the shutdown
// deadline, whether that was set before the reconcile began or while it runs.
func (d *shutdownDeadline) bound(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	if d == nil {
		return ctx, cancel
	}
	d.mu.Lock()
	at := d.at
	d.mu.Unlock()
	if !at.IsZero() {
		var cut context.CancelFunc
		ctx, cut = context.WithDeadline(ctx, at)
		release := cancel
		cancel = func() { cut(); release() }
	}
	stop := context.AfterFunc(d.reached, cancel)
	return ctx, func() { stop(); cancel() }
}

// openPackSealer is the drain's half of the pair segDirReclaimer is the other
// half of: one narrow slice of the disk tier, discovered by assertion on the
// store.WriteThrough openSpill hands back, so a RAM-only node's nil says nothing
// and needs no field of its own.
type openPackSealer interface {
	CommitOpenPacks(ctx context.Context) (int, error)
	SealBound(floor time.Duration) (bound, perPack time.Duration, packs int)
}

// sealOpenPacks finishes the spill packs the channels left open, so the next
// start keeps their media instead of reclaiming it (#57).
//
// **It runs after the channels have stopped and only if they stopped**, which is
// both halves of one condition rather than an ordering preference. A sealed pack
// is closed and off the tier's open books, so a channel that is still writing
// opens a second pack beside it for the same partition (store.Spill's
// createLocked, #119) and leaves that one footerless; and a channels phase that
// overran its deadline has not established that nobody is writing. The sealed
// pack itself is not truncated: measured for #573, a write after the seal left
// it byte for byte as sealed. In that case the packs stay footerless
// and the next start recovers them, which is the behaviour this whole change is
// narrowing — narrowing it to the case where the process really did finish
// stopping is the point, not a gap in it.
//
// **It never fails the drain.** A volume that will not take a footer costs
// seekable depth on the next start and nothing else — Decision 14's trade, the
// same one the tier makes when it refuses a pack while running — so this logs
// and returns, and the phase and error the drain reports are the listeners' and
// the channels' alone. A drain that exited non-zero over a pack footer would
// make a full disk look like a crash to a supervisor.
//
// **Its bound is its own, not what the phases before it left** (#2359). The
// channels phase may spend up to one segment duration finishing each channel's
// position (NFR-13), so a seal on the drain's leftover had 77 ms of a 5 s
// deadline on a node whose d was 6 s, and sealed 5 of its 15 packs. The bound is
// the tier's SealBound: the slowest of each track's latest commit times the
// packs to commit, never below drainTimeout (the user, 2026-11-25, #2359,
// #2409), and both lines say what it was derived from.
func (s supervision) sealOpenPacks(drainTimeout time.Duration) {
	sealer, local := s.spill.(openPackSealer)
	if !local {
		return
	}

	bound, perPack, packs := sealer.SealBound(drainTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	derived := []any{"bound", bound.String(), "commit_cost", perPack.String(), "packs_to_seal", packs,
		"drain_timeout", drainTimeout.String()}
	sealed, err := sealer.CommitOpenPacks(ctx)
	switch {
	case err != nil:
		// The next start's sweep recovers a footerless pack to its whole segments
		// (store.recoverPack, #2261), and a seal runs only once the channels have
		// stopped, so no segment was still being written: what is left unsealed
		// costs the next start its recovery and its WARN, not media.
		s.logger.Warn("the drain could not finish sealing this run's open spill packs within its bound: "+
			"the next start recovers what is left unsealed, keeping every whole segment in it, and "+
			"warns that this run did not finish draining",
			append([]any{"packs_sealed", sealed, "error", err}, derived...)...)
	case sealed > 0:
		// Info and not Warn: this is the ordinary outcome of every clean stop.
		// It is logged at all because it is the sentence that explains the *other*
		// line an operator reads across a restart — the next start's kept-packs
		// count is this number higher than a reader of the old behaviour expects.
		s.logger.Info("sealed this run's open spill packs, so the next start keeps their media "+
			"instead of reclaiming it", append([]any{"packs", sealed}, derived...)...)
	}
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
//
// The level it returns is the logger's threshold, and every generation's install
// sets it (resolveGeneration), so a reload that changes logging.level applies it
// (#532). A LevelVar is an atomic, so the channels' goroutines read it while a
// reload sets it. The handler and utc are fixed here, once: an edit to either
// takes effect on restart (config.RestartRequired).
func newLogger(cfg config.LoggingConfig, w io.Writer) (*slog.Logger, *slog.LevelVar) {
	level := &slog.LevelVar{}
	level.Set(logLevel(cfg))
	options := &slog.HandlerOptions{Level: level}
	if cfg.UTC {
		options.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				a.Value = slog.TimeValue(a.Value.Time().UTC())
			}
			return a
		}
	}

	if cfg.Handler == "json" {
		return slog.New(slog.NewJSONHandler(w, options)), level
	}
	return slog.New(slog.NewTextHandler(w, options)), level
}

// logLevel is logging.level as a slog.Level. The schema admits exactly debug,
// info, warn and error, all of which slog.Level.UnmarshalText parses; anything
// else already failed validation, and the zero value UnmarshalText leaves behind
// on an error is info.
func logLevel(cfg config.LoggingConfig) slog.Level {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.Level))
	return level
}

// newPreviewer is MON-4's decoder over cells, bounded by the document's preview
// block. It is a function rather than a literal inside serve so that a test can
// build the node's own decoder from a loaded document (#287). Every later
// generation's install moves the bounds (#534, resolveGeneration, previewLimits).
func newPreviewer(cells *preview.Cells, clock timing.Scheduler, budget config.PreviewConfig) *preview.Decoder {
	cadence, limits := previewLimits(budget)
	return preview.New(preview.Options{
		Cells:   cells,
		Clock:   clock,
		Cadence: cadence,
		Budget: preview.Budget{
			Deadline:  limits.Deadline,
			MaxPixels: limits.MaxPixels,
		},
	})
}

// previewLimits is the document's preview block as the decoder's cadence and
// budget, the one reading of it that newPreviewer and every generation's install
// share.
func previewLimits(cfg config.PreviewConfig) (time.Duration, preview.Budget) {
	return cfg.Cadence.Duration(), preview.Budget{Deadline: cfg.Deadline.Duration(), MaxPixels: cfg.MaxPixels}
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

// exposure is one socket a document leaves open off loopback, as the startup
// WARN line that says so: what anyone who reaches address can do, and the
// field that closes it. Each rule that finds one returns a list of these, and
// warnExposed prints them all in one shape, so an operator greps one form for
// every way a node is reachable (#826, #732). Off loopback is
// ListenerConfig.Loopback's reading, the one #509 and #364 refuse by.
//
// These are warnings and not refusals: a contribution network the operator
// controls is a deployment the document cannot see.
type exposure struct {
	field, address, says string
}

func warnExposed(logger *slog.Logger, exposures ...[]exposure) {
	for _, list := range exposures {
		for _, e := range list {
			logger.Warn(e.says, "field", e.field, "address", e.address)
		}
	}
}

// unfilteredInputs is every unicast udp or rtp input bound off loopback with no
// allowSources (#826 (c)). A unicast port takes a datagram from anyone who can
// reach it, and a second sender puts the channel on slate or puts its own
// picture on it (#732 item 4, #737). A multicast group is left out: it is
// reached by joining.
//
// It runs at startup and again on every reapply, beside the window warning and
// for its reason (#576): a reload or a transaction can add an input, and a
// startup check alone would never see it.
func unfilteredInputs(cfg *config.Config) []exposure {
	var out []exposure
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			if address.Transport != ingest.TransportUDP && address.Transport != ingest.TransportRTP {
				continue
			}
			ip := net.ParseIP(address.Host)
			if (ip != nil && ip.IsMulticast()) || len(address.AllowSources) > 0 ||
				(config.ListenerConfig{Host: address.Host}).Loopback() {
				continue
			}
			out = append(out, exposure{
				field:   fmt.Sprintf("channels.%s.inputs.%s.address.allowSources", id, name),
				address: net.JoinHostPort(address.Host, strconv.Itoa(address.Port)),
				says:    "anyone who can reach this unicast input's port can feed its channel: no allowSources names its senders",
			})
		}
	}
	return out
}

// plaintextDoors is the eRTMP door, and the CMAF-Ingest door in bearer or basic
// mode, bound off loopback with no tls (#826 (e)): the stream key or the
// credential crosses the network readable, to anyone on the path. SRT is not
// here: its passphrase keys the handshake and never crosses the wire.
func plaintextDoors(cfg *config.Config) []exposure {
	var out []exposure
	if door := cfg.Listeners.RTMP; door != nil && door.TLS == nil && !door.Loopback() {
		out = append(out, exposure{
			field:   "listeners.rtmp.tls",
			address: door.Address(),
			says:    "this door's stream keys cross the network readable: it has no tls",
		})
	}
	if door := cfg.Listeners.CMAFIngest; door != nil && door.TLS == nil && !door.Loopback() &&
		door.Auth.Mode != config.IngestAuthNone {
		out = append(out, exposure{
			field:   "listeners.cmafIngest.tls",
			address: door.Address(),
			says:    "this door's credential crosses the network readable: it has no tls",
		})
	}
	return out
}

// unboundedDoors is every contribution door bound off loopback with no
// attemptsPerMinute (#774, decided on #732 (c)): one address may present keys
// as fast as the door answers them, so nothing but the key's own randomness
// stands between a guesser and the channel. Door limits are read at bind, so it
// runs at startup only, beside plaintextDoors.
func unboundedDoors(cfg *config.Config) []exposure {
	var out []exposure
	unbounded := func(name string, door config.IngestDoorConfig, tries string) {
		if door.Loopback() || door.Limits.AttemptsPerMinute != 0 {
			return
		}
		out = append(out, exposure{
			field:   "listeners." + name + ".limits.attemptsPerMinute",
			address: door.Address(),
			says: "nothing bounds credential guessing on this door: attemptsPerMinute is 0, so one address " +
				"may try " + tries,
		})
	}
	if door := cfg.Listeners.SRT; door != nil {
		unbounded("srt", door.IngestDoorConfig, "passphrases as fast as the door answers")
	}
	if door := cfg.Listeners.RTMP; door != nil {
		unbounded("rtmp", door.IngestDoorConfig, "stream keys as fast as the door answers")
	}
	if door := cfg.Listeners.CMAFIngest; door != nil {
		unbounded("cmafIngest", door.IngestDoorConfig, "credentials as fast as the door answers; "+
			"a bound must be at least 2, since each track of a source is one attempt")
	}
	return out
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
// discovery store.NewMemory makes for its durable tier (Decision 12). The tier
// arrives here as a store.WriteThrough because that is what openSpill hands
// back, and only a tier with a directory of its own has anything to sweep; a
// RAM-only node's nil WriteThrough fails the assertion and this whole path says
// nothing.
type segDirReclaimer interface {
	ReclaimPreviousRunsKeeping(configured, pending []api.ChannelID) (store.Reclamation, error)
}

// reclaimSegDir settles this node's account with whatever a previous run left
// on the spill volume, before anything writes to it: the previous run's
// committed packs go on this tier's books and go on serving, and its
// footer-less packs and the trees of channels that have left the configuration
// are unlinked. It is Decision 14's parked second half, and it lives here rather
// than in the tier for exactly the reason that decision gives: startup's posture
// toward segdir is a statement about the *node's* volume, next to the two
// warnings above that are the same kind of statement, while the tier serves one
// channel's configuration and has no business deciding what a process start
// means.
//
// What it is fixing is not wasted disk. Every pack a previous run wrote is
// counted by nothing — Spill.total starts at zero and the janitor's cursors
// start empty — so segdirQuota, which is the node's promise about the volume,
// silently understates by however much media is down there. A node restarted a
// few times can fill a volume while reporting itself well inside its ceiling,
// with every series green. That is the same shape as the defect 6b845d7
// measured, and it is why "warn and continue" is not an option: a warning would
// leave the promise false and merely say so.
//
// **The first version of this fixed it by deleting everything, and that cost
// media**, which is worth stating here as well as in reclaim.go because this is
// where the wrong list came from. It swept every channel whose event log could
// not still project a Configuration, and internal/timeline's log is in-process,
// so the list was empty on every start and the node deleted every pack it had.
// TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks measured what
// that costs: a SIGKILL mid-roll, a restart, and a 404 on a segment URI the
// manifest had already advertised and a committed pack still held — under this
// function's own log line, `reclaimed a previous run's packs ... packs=4
// bytes=8326677 channels_kept_for_resume=0`. The packs were not unreachable.
// Every channel starts again at ConfigID 1 and segment numbers come from wall
// clock, so they sat at the exact paths the new run addresses, and Spill.Get
// parses a footer off the volume with no cross-run index to lose. So the list
// this function computes is now simply the configured channels: whose media may
// stay. The resumability projection it used to run had nothing left to decide —
// keeping a configured channel's committed packs is right whether it resumes an
// old ConfigID or starts again at 1 — and it is gone rather than left as a
// condition the next reader has to disprove.
//
// Failure never stops the node. A disk problem costs seekable depth and never
// liveness (Decision 14), so a sweep that could not finish is logged and the
// process goes on to bind its listeners — but it is logged at Error, because
// the thing it failed to prevent is precisely the invisible one.
//
// It gets log lines and one series, the segments recovered from footerless
// packs (open_origin_spill_segments_recovered_total, the user's, #2261), which the
// tier reports itself through store.RecoveryReporter rather than through this
// function. store.Reporter is per-track by construction — every method takes an
// api.TrackRef — whereas a sweep is about a directory, across channels, before
// any track exists, so that series is the node's and the interface is a
// separate one.
func reclaimSegDir(logger *slog.Logger, tier store.WriteThrough, cfg *config.Config) {
	sweeper, local := tier.(segDirReclaimer)
	if !local {
		return
	}

	// A channel awaiting its first read has no d yet; the sweep keeps its media
	// on its window alone, so naming it pending changes nothing for a config
	// that loads (store.Spill.ReclaimPreviousRunsKeeping).
	var pending []api.ChannelID
	for _, id := range cfg.ChannelIDs() {
		if cfg.Channels[id].AwaitingFirstRead() {
			pending = append(pending, id)
		}
	}
	done, err := sweeper.ReclaimPreviousRunsKeeping(cfg.ChannelIDs(), pending)
	if err != nil {
		logger.Error("the spill directory could not be fully reclaimed: this node's quota now "+
			"understates what is on the volume, and the shortfall grows with every restart",
			"segdir", cfg.Node.SegDir,
			"error", err,
			"packs_reclaimed", done.Packs,
			"bytes_reclaimed", done.Bytes,
			"packs_kept", done.Kept,
			"quota", cfg.Node.SegDirQuota.String())
		return
	}
	if done.Adopted {
		if done.Foreign > 0 {
			logger.Warn("this spill directory holds files open-origin did not mark as its own: nothing was "+
				"reclaimed and nothing was counted, and the marker is written now so the next start can",
				"segdir", cfg.Node.SegDir,
				"entries_left_alone", done.Foreign)
		}
		return
	}

	// Three independent lines rather than one with attributes, and a live run is
	// why: each of these facts arrives on its own schedule. A stray file in
	// segdir is a permanent condition, so folding it into the reclamation line
	// would print "reclaimed a previous run's packs ... packs=0" on every start
	// for the life of that file — and after a clean restart the usual outcome is
	// packs kept and none reclaimed, which under one line would read as a
	// reclamation that did nothing. Each message is true on its own or is not
	// printed.
	if done.Packs > 0 {
		logger.Info("reclaimed a previous run's unusable packs from the spill directory",
			"segdir", cfg.Node.SegDir,
			"packs", done.Packs,
			"bytes", done.Bytes,
			"mib", mebibytes(done.Bytes))
	}
	if done.Unfinished > 0 {
		// Warn, and not Error, and this is the crash-parity half of #57. A
		// draining process seals its open packs, so a footerless one under a
		// channel this node still runs is now evidence rather than routine: the
		// previous run did not reach the end of its drain. That is worth a
		// louder line than the reclamation above — but it must not be an error
		// and must not stop anything, because a node whose predecessor was
		// killed is the node that most needs to start. Since #2261 the sweep
		// keeps their whole segments, so the line says what was kept and what
		// was dropped (user, 2026-11-21).
		logger.Warn("a previous run left spill packs with no commit footer, so it did not finish "+
			"draining: it was killed, it crashed, or the volume refused a footer. Every whole "+
			"segment in them was kept and its pack committed; the bytes after the last whole "+
			"segment, and any pack holding none, were dropped",
			"segdir", cfg.Node.SegDir,
			"packs", done.Unfinished,
			"segments_recovered", done.Recovered,
			"bytes_dropped", done.Dropped)
	}
	if done.Kept > 0 {
		// The bytes are the point of this line. They are on the volume and they
		// are now against the quota, so an operator reading a spill gauge that
		// starts at a number rather than at zero has the sentence that explains
		// it — and the DVR depth a restart used to throw away is the same
		// number, from the other side.
		logger.Info("kept a previous run's committed packs: their media still serves, and their bytes "+
			"count against this node's quota",
			"segdir", cfg.Node.SegDir,
			"packs", done.Kept,
			"bytes", done.KeptBytes,
			"mib", mebibytes(done.KeptBytes),
			"quota", cfg.Node.SegDirQuota.String())
	}
	if done.Foreign > 0 {
		logger.Info("the spill directory holds entries open-origin did not write, and they were left alone",
			"segdir", cfg.Node.SegDir,
			"entries_left_alone", done.Foreign)
	}
}

// warnIfTheWindowDoesNotFit is OPS-7's "not a mystery OOM", and after a live run
// it is two warnings rather than one, because a window can fail to fit in either
// tier and only one of the two failures was obvious.
//
// Both are warnings and not validation errors, because the arithmetic is a
// projection from *declared* bandwidth rather than a measurement (see
// ChannelConfig.ProjectedWindowBytes): refusing to start on an estimate would
// make a wrong declaration a wrong deployment.
//
// The tier is node's and the windows are cfg's. They are the same generation at
// startup, and not after a reapply: segdir and segdirQuota are read only when
// the spill tier opens (openSpill), so a reapply's windows land in the tier this
// process started with. Judged against the next document's tier instead, a
// RAM-only node that reloaded a segdir lost its RAM warning, and a raised quota
// silenced the refusal warning the old quota still earned (#614).
//
// It returns what it logged as well, one finding per line in the shape a
// transaction's warnings take, naming the field and never a value: the window
// of a RAM-only channel, or the node's quota. The control plane holds them for
// the running generation and the dry run answers them for a candidate (#775,
// windowFit); the startup call only logs.
func warnIfTheWindowDoesNotFit(logger *slog.Logger, node config.NodeConfig, cfg *config.Config) []config.FieldError {
	if node.Spills() {
		return warnIfTheQuotaCannotHoldTheWindow(logger, node, cfg)
	}
	var findings []config.FieldError
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		projected := channel.ProjectedWindowBytes()
		if projected < ramOnlyWindowWarning {
			continue
		}
		findings = append(findings, config.FieldError{Path: "channels." + string(id) + ".window", Msg: ramOnlyWindow})
		logger.Warn(ramOnlyWindow,
			"channel", string(id),
			"window", channel.Window.String(),
			"projected_bytes", projected,
			"projected_mib", mebibytes(projected))
	}
	return findings
}

// ramOnlyWindow and quotaShortOfTheWindow are the two window-fit sentences, said
// once for the WARN line and the held finding alike.
const (
	ramOnlyWindow = "this channel's window has to fit in RAM: no spill tier is open (node.segdir takes effect " +
		"on restart), so the ring holds the whole window"
	quotaShortOfTheWindow = "the spill quota is smaller than the window it has to hold: " +
		"packs will be refused and advertised positions will 404 inside the window"
)

// windowFit is the control plane's WindowFit: warnIfTheWindowDoesNotFit's
// findings for a generation, judged against running, the node settings this
// process started with, for reconcileGeneration's reason (#614). It logs nothing:
// an applied generation's lines are reconcileGeneration's, and a dry run applies
// nothing (#775).
func windowFit(running config.NodeConfig) func(*config.Config) []config.FieldError {
	silent := slog.New(slog.DiscardHandler)
	return func(next *config.Config) []config.FieldError {
		return warnIfTheWindowDoesNotFit(silent, running, next)
	}
}

// warnIfTheQuotaCannotHoldTheWindow is the half a live run found, and it is the
// more valuable of the two.
//
// A quota below what the window needs does not fail, does not error, and does
// not stop the channel — Decision 14 makes sure of that. What it does is refuse
// packs, so the positions in them stop being reachable once the hot tail passes
// them *while the manifest still advertises them*: bare 404s inside the window,
// which is exactly the defect the packaged-through watermark exists to prevent,
// arriving by a different road. Measured on a live channel with a quota at 20%
// of the projected window: 30 of 59 advertised positions 404, in steady state,
// with every signal green and open_origin_spill_packs_refused_total the only
// evidence.
//
// So this warning is the whole mitigation M1 ships, and it is worth being clear
// about what it is not: the real fix is the advertised depth following the tier's
// actual depth rather than window, which is Phase 6. Until then the PRD's
// one-knob promise has a seam — quota and window are two numbers that have to be
// mutually consistent — and a line naming both, at startup and after every
// reapply that swaps a generation in (reconcileGeneration), is the cheapest
// place to see it, because the alternative is discovering it as 404s two
// minutes in.
//
// The projection is summed across channels, because the quota is node-wide: two
// channels each comfortably inside it can still be over it together, which is
// the case a per-channel check would miss entirely.
func warnIfTheQuotaCannotHoldTheWindow(
	logger *slog.Logger, node config.NodeConfig, cfg *config.Config,
) []config.FieldError {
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

	quota := node.SegDirQuota.Int64()
	if projected <= quota {
		return nil
	}
	logger.Warn(quotaShortOfTheWindow,
		"segdir", node.SegDir,
		"quota", node.SegDirQuota.String(),
		"projected_bytes", projected,
		"projected_mib", mebibytes(projected),
		"covers_percent", 100*quota/projected,
		"channels", len(cfg.Channels),
		"channels_with_no_declared_tracks", unknown,
		"series_to_watch", "open_origin_spill_packs_refused_total")
	return []config.FieldError{{Path: "node.segdirQuota", Msg: quotaShortOfTheWindow}}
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

// newOrigin builds the delivery origin: a projection over the store and the
// timeline, not a handle on the running channels — it is handed the same two
// objects the hub writes through and reaches into the hub for nothing (ARC-3).
//
// It is a function rather than a struct literal inside serve because the wiring
// is the part that has to be tested. Every piece of the filler read path was
// correct and covered while this one call supplied none of it, so a node 404'd
// a filler span it had itself just served and no test could see it (#15). A
// delivery edge a test can build is one where that gap fails by name.
// ingestDoors is the composition root's half of m3-contribution AD-4: which
// declared listener becomes a contribution door, and what answers on it.
//
// internal/output binds a door, terminates its TLS and places it in the drain;
// the protocol behind listeners.rtmp and listeners.cmafIngest is
// internal/ingest's. Connecting the two is this function's whole job, and today
// it connects nothing: no transport has registered anything to serve a door, so
// each declared one is handed over with no engine — bound, holding its port,
// answering nothing.
//
// listeners.srt is the third door the document can declare and it is
// deliberately not here. SRT is its own UDP socket with its own encryption
// (AD-4), and internal/output binds TCP: there is no listener for this function
// to hand over, so task #156 binds it inside internal/ingest instead. A door
// this function does not name is one nothing in this process binds, which is
// why the absence is stated rather than left to be noticed.
func ingestDoors(
	cfg config.ListenersConfig, rtmp output.AcceptLoop, cmafIngest *ingest.CMAFIngestDoor,
	logger *slog.Logger,
) []output.IngestDoor {
	var doors []output.IngestDoor
	if cfg.RTMP != nil {
		door := output.IngestDoor{Name: "rtmp", Listener: cfg.RTMP.ListenerConfig}
		door.Accept = rtmp
		doors = append(doors, announceUnserved(door, "ertmp", logger))
	}
	if cfg.CMAFIngest != nil {
		door := output.IngestDoor{Name: "cmafIngest", Listener: cfg.CMAFIngest.ListenerConfig}
		if cmafIngest != nil {
			// The nil check is not defensive: a typed nil in an interface field
			// is not nil, so assigning unconditionally would hand
			// internal/output a Handler that is non-nil and panics — and
			// announceUnserved would then stop saying the door is unserved.
			door.Handler = cmafIngest
		}
		doors = append(doors, announceUnserved(door, "cmaf-ingest", logger))
	}
	return doors
}

// cmafIngestHandler builds the CMAF-Ingest door's one http.Handler, or returns
// nil on a document that declares no such door (ING-14, m3-contribution AD-4).
//
// internal/output binds the socket and terminates its TLS; what answers on it is
// internal/ingest's, and connecting the two is this function's whole job. The
// split is the reason the credential is resolved **here**: internal/ingest must
// not import internal/config (its limits.go says why), so the composition root
// resolves the #SecretRef once at bind and hands the bytes down — which is also
// what keeps a request from ever reading an environment variable or touching the
// filesystem (OPS-5).
//
// A credential that cannot be read fails the start. The alternative is a door
// that binds and answers 401 to every POST for the life of the node, which looks
// to an operator exactly like an encoder with the wrong key.
//
// The door's declared bounds go through doorLimits like the other two, and it is
// the one door handed the node's burst (#455, #492). The clock is the node's one
// clock: it stamps the instant a POST arrived, which becomes
// api.MediaUnit.ArrivalTS and is what the timing stage snaps an anchor from
// (NFR-5, TIME-8).
//
// sourceIdleTimeout is handed over here and *not* to internal/output, which is
// the whole difference between it and readTimeout beside it: the four listener
// timeouts are http.Server's and are set on the socket, and this one is the
// door's own bound on how long an input may deliver nothing (#235, #237).
func cmafIngestHandler(
	listeners config.ListenersConfig, burst *ingest.Burst, clock timing.Clock, health *monitor.Health,
	logger *slog.Logger,
) (*ingest.CMAFIngestDoor, error) {
	door := listeners.CMAFIngest
	if door == nil {
		return nil, nil
	}

	credential, err := cmafIngestCredential(listeners)
	if err != nil {
		return nil, err
	}
	return ingest.NewCMAFIngestDoor(cmafIngestOptions(door, credential, burst, clock, health, logger))
}

// cmafIngestOptions is what cmafIngestHandler builds its door with: the
// document's half of it copied off door, beside the node's. It does nothing but
// copy, so a test can read what a document reaches the door as, which the door
// itself does not say (#1166).
func cmafIngestOptions(
	door *config.CMAFIngestListenerConfig, credential []byte, burst *ingest.Burst, clock timing.Clock,
	health *monitor.Health, logger *slog.Logger,
) ingest.CMAFIngestOptions {
	return ingest.CMAFIngestOptions{
		Auth:              ingest.CMAFIngestAuth{Mode: door.Auth.Mode, Credential: credential},
		Limits:            doorLimits(door.Limits, burst),
		Clock:             clock,
		Report:            health,
		Logger:            logger,
		SourceIdleTimeout: door.SourceIdleTimeout.Duration(),
	}
}

// cmafIngestCredential resolves the CMAF-Ingest door's credential, or returns
// nil on a document whose door declares none, or that has no door. Its consumer
// is cmafIngestHandler, at bind: the door applies the credential once, so a
// changed one takes effect on restart. secretUses reads it with this same
// function for every generation after, and startupSecrets refuses one the edit
// adds or changes that would stop the next start, and warns about one it leaves
// as it was (#641, #648). The error names the field and the reference, never the
// value (OPS-5).
func cmafIngestCredential(listeners config.ListenersConfig) ([]byte, error) {
	door := listeners.CMAFIngest
	if door == nil || door.Auth.CredentialRef == nil {
		return nil, nil
	}
	credential, err := resolveDoorSecret(*door.Auth.CredentialRef, "credential")
	if err != nil {
		return nil, fmt.Errorf("listeners.cmafIngest.auth.credentialRef: %w", err)
	}
	return credential, nil
}

// srtDoor binds the node's SRT listener and makes it reachable by the inputs
// routed through it, or returns nil on a document that declares none. Either
// way it installs the starting generation's per-input keys and returns the
// keyring that installed them, which is how every later generation reinstalls
// them beside this door (#450).
//
// It is here and not in internal/output because SRT terminates no TLS and binds
// no net.Listener: its encryption is AES with a pre-shared key negotiated in a
// UDP handshake (m3-contribution AD-4), so there is nothing for that package's
// bind-and-TLS-wrap path to do. What this function is, is the rest of what a
// composition root owes a contribution door — the resolved credentials, the
// declared bounds, and the view of the document a node-level listener needs to
// tell four kinds of wrong streamid apart.
//
// Every #SecretRef is resolved in this package: the door's own here, once, at
// bind, and each SRT input's here for the generation the node starts on. For
// every generation after it, startupSecrets reads both: the door's to judge it
// as a start would, refusing one the edit adds or changes and warning about one
// it leaves as it was (#608, #648), and the inputs' to hand to
// srtKeyring.bracket, which installs them (#450).
// internal/ingest must not import internal/config (its limits.go says why), and
// the direction is the right one anyway — the one component allowed to read the
// environment and the filesystem resolves the reference and hands the value
// down, so a passphrase exists inside internal/ingest as bytes with no idea
// where it came from and no log line there can name a reference it does not
// hold (OPS-5).
func srtDoor(
	configs *config.Store, clock timing.Clock, health *monitor.Health, logger *slog.Logger, later bool,
) (*ingest.SRTDoor, *srtKeyring, error) {
	cfg, _ := configs.Current()
	passphrases, err := srtPassphrases(cfg)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Listeners.SRT == nil {
		// No door, and possibly still per-input keys: a caller-mode input
		// dials out and needs its passphrase without any listener existing.
		keyring := &srtKeyring{}
		keyring.install(passphrases)
		return nil, keyring, nil
	}

	declared := cfg.Listeners.SRT
	passphrase, err := srtDoorPassphrase(cfg)
	if err != nil {
		return nil, nil, err
	}

	// serve --takeover's door binds once the running node's has closed (#2264).
	options := srtDoorOptions(configs, declared, passphrase, clock, health, logger)
	options.BindLater = later
	door, err := ingest.NewSRTDoor(options)
	if err != nil {
		return nil, nil, err
	}
	keyring := &srtKeyring{door: door, bound: &declared.ListenerConfig}
	keyring.install(passphrases)
	return door, keyring, nil
}

// srtDoorOptions is what srtDoor binds its door with: the document's half of
// it copied off declared, beside the node's. It does nothing but copy, so a test
// can read what a document reaches the door as, which the door itself says only
// for Latency (#1166).
func srtDoorOptions(
	configs *config.Store, declared *config.SRTListenerConfig, passphrase []byte, clock timing.Clock,
	health *monitor.Health, logger *slog.Logger,
) ingest.SRTDoorOptions {
	return ingest.SRTDoorOptions{
		Host:       declared.Host,
		Port:       declared.Port,
		Limits:     doorLimits(declared.Limits, nil),
		Passphrase: passphrase,
		// The door's TSBPD delay (#201). Zero here would be gosrt's own
		// default, which is the same 120 ms the schema defaults this field to —
		// so a document that says nothing changes nothing, and one that says a
		// number is the only way this knob moves.
		Latency: declared.Latency.Duration(),
		// The door's connection deadlines (#285). writeTimeout is not here:
		// this door writes nothing to a peer, so the loader refuses one.
		ReadHeaderTimeout: declared.ReadHeaderTimeout.Duration(),
		ReadTimeout:       declared.ReadTimeout.Duration(),
		IdleTimeout:       declared.IdleTimeout.Duration(),
		Clock:             clock,
		// *monitor.Health satisfies ingest.DoorReporter directly, which is the
		// same satisfaction store.Reporter gets from it and is asserted the same
		// way at the foot of this file.
		Report: health,
		Logger: logger,
		// Read from the live configuration rather than from the document this
		// start was given, so a SIGHUP that adds a channel stops this door
		// refusing its encoder as an unknown channel.
		Declares: srtRouteDeclaration(configs),
	}
}

// srtPassphrases resolves every SRT input's own pre-shared key, keyed by the
// route it is reached at, and fails on the first it cannot read: the start's
// rule (srtDoor). A running node reads the same references through
// startupSecrets, which can keep a key it already holds.
//
// Per input and not per door, because #Address.passphraseRef is what a
// multi-tenant node uses: one door, one key per channel, and no tenant holding
// another's. A caller-mode input's key is resolved by the same loop, because it
// is the same field and the same resolution — only the direction differs.
func srtPassphrases(cfg *config.Config) (map[ingest.SRTRoute][]byte, error) {
	resolved := map[ingest.SRTRoute][]byte{}
	for _, use := range secretUses(cfg) {
		if use.srt == nil {
			continue
		}
		value, err := use.resolve()
		if err != nil {
			return nil, use.refusal(err)
		}
		resolved[*use.srt] = value
	}
	return resolved, nil
}

// srtDoorPassphrase resolves the SRT door's own pre-shared key, or returns nil
// on a document whose door declares none, or that has no door. srtDoor reads it
// at bind, and secretUses with this same function for every generation after:
// startupSecrets refuses one the edit adds or changes that would stop the next
// start, and warns about one it leaves as it was (#608, #648).
func srtDoorPassphrase(cfg *config.Config) ([]byte, error) {
	if cfg.Listeners.SRT == nil || cfg.Listeners.SRT.PassphraseRef == nil {
		return nil, nil
	}
	passphrase, err := resolveSRTPassphrase(*cfg.Listeners.SRT.PassphraseRef)
	if err != nil {
		return nil, fmt.Errorf("listeners.srt.passphraseRef: %w", err)
	}
	return passphrase, nil
}

// secretUse is one #SecretRef a start reads, as one generation declares it:
// where it is, what it is, how it is read, and, for the two kinds a running node
// installs, where its value goes. secretUses lists every one a document has, so
// a start (srtPassphrases, ertmpKeys) and a running node (startupSecrets) read
// the same references the same way.
type secretUse struct {
	// field is what a refusal names, and the key two generations' uses are
	// matched on. For an eRTMP input that falls back to the door's key it is
	// that, in prose naming the input, so an input moving between its own key
	// and the door's is a change (#648).
	field string
	// path is the document path a warning names: field, except for a door
	// fallback, whose warning is the door's key's, once, naming every input
	// that falls back to it (fallback). Empty is field.
	path     string
	fallback string
	// identity is the reference as this generation declares it: two
	// generations' uses at one field with equal identities are the same
	// reference, unchanged (#648).
	identity string
	// named is whether resolve's error already names the field (a TLS pair's
	// names .cert, .keyRef or the block itself).
	named   bool
	resolve func() ([]byte, error)

	srt  *ingest.SRTRoute // an SRT input's key, installed in the srt keyring
	rtmp *ingest.ERTMPKey // an eRTMP route; Key is filled from resolve
}

// declared is how this generation declares an eRTMP route: the input and where
// its key comes from (field names both), the reference, and the app. Two
// generations that declare one route the same read its key from the same place
// onto the same app (#733).
func (u secretUse) declared() string {
	return u.field + "\x00" + u.identity + "\x00" + u.rtmp.App
}

// restartOnly is whether the value is read once, at start, and held until a
// restart: the SRT door's passphrase, the CMAF-Ingest credential, the control
// token and each static TLS pair. Only the SRT input keys and the eRTMP stream
// keys are installed by every generation (#669).
func (u secretUse) restartOnly() bool { return u.srt == nil && u.rtmp == nil }

// refusal is err as a refusal of this use: naming the field, never the value.
func (u secretUse) refusal(err error) error {
	if u.named {
		return err
	}
	return fmt.Errorf("%s: %w", u.field, err)
}

// secretUses is every #SecretRef a start on cfg reads, in a stable order.
//
// The positions are held against the schema's own list by
// TestEverySecretAStartReadsIsReadByALiveGeneration.
func secretUses(cfg *config.Config) []secretUse {
	var uses []secretUse
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			switch address.Transport {
			case ingest.TransportSRT:
				ref := address.PassphraseRef
				if ref == nil {
					continue
				}
				route := ingest.SRTRoute{Channel: string(id), Input: name}
				uses = append(uses, secretUse{
					field:    fmt.Sprintf("channels.%s.inputs.%s.address.passphraseRef", id, name),
					identity: ref.String(), srt: &route,
					resolve: func() ([]byte, error) { return resolveSRTPassphrase(*ref) },
				})
			case ingest.TransportERTMP:
				ref, field := address.StreamKeyRef, fmt.Sprintf("channels.%s.inputs.%s.address.streamKeyRef", id, name)
				path, input := field, ""
				if ref == nil && cfg.Listeners.RTMP != nil {
					input = fmt.Sprintf("channels.%s.inputs.%s", id, name)
					ref, field = cfg.Listeners.RTMP.StreamKeyRef,
						"listeners.rtmp.streamKeyRef, which "+input+" falls back to"
					path = "listeners.rtmp.streamKeyRef"
				}
				route := ingest.ERTMPKey{Channel: id, Input: name, App: address.App}
				use := secretUse{field: field, path: path, fallback: input,
					rtmp: &route}
				if ref == nil {
					use.resolve = func() ([]byte, error) {
						return nil, fmt.Errorf("channel %s input %s declares no streamKeyRef and listeners.rtmp "+
							"declares none either", id, name)
					}
				} else {
					// An empty key is reported with the unreadable ones (#490): it
					// can never match, since the door refuses an empty presented key.
					// A short one is too: it can be guessed (#774).
					use.identity = ref.String()
					use.resolve = func() ([]byte, error) { return resolveDoorSecret(*ref, "stream key") }
				}
				uses = append(uses, use)
			}
		}
	}

	l := cfg.Listeners
	if l.SRT != nil && l.SRT.PassphraseRef != nil {
		uses = append(uses, secretUse{field: "listeners.srt.passphraseRef", identity: l.SRT.PassphraseRef.String(),
			named: true, resolve: func() ([]byte, error) { return srtDoorPassphrase(cfg) }})
	}
	if l.CMAFIngest != nil && l.CMAFIngest.Auth.CredentialRef != nil {
		uses = append(uses, secretUse{field: "listeners.cmafIngest.auth.credentialRef",
			identity: l.CMAFIngest.Auth.CredentialRef.String(), named: true,
			resolve: func() ([]byte, error) { return cmafIngestCredential(l) }})
	}
	// The control token, as monitor.NewAuth reads it in bearer mode.
	if auth := l.Control.Auth; auth != nil && auth.Mode == config.AuthModeBearer && auth.TokenRef != nil {
		ref := auth.TokenRef
		uses = append(uses, secretUse{field: "listeners.control.auth.tokenRef", identity: ref.String(),
			resolve: func() ([]byte, error) { return config.ResolveNonEmptySecret(*ref) }})
	}
	// Every static TLS pair, loaded by the function terminationConfig binds
	// with (output.StaticKeyPair): the certificate read, the key resolved, the
	// two matched. Its value is the certificate chain, which the key must match,
	// so a rotated pair reads as a different value (#669). Load refuses a tls
	// block on the SRT door, and an acme keyRef.
	type terminating struct {
		name string
		tls  *config.TLSConfig
	}
	tls := []terminating{{"public", l.Public.TLS}, {"control", l.Control.TLS}}
	if l.RTMP != nil {
		tls = append(tls, terminating{"rtmp", l.RTMP.TLS})
	}
	if l.CMAFIngest != nil {
		tls = append(tls, terminating{"cmafIngest", l.CMAFIngest.TLS})
	}
	for _, each := range tls {
		if each.tls == nil || each.tls.Mode != config.TLSModeStatic {
			continue
		}
		at, block := "listeners."+each.name+".tls", each.tls
		identity := "cert " + block.Cert
		if block.KeyRef != nil {
			identity += ", keyRef " + block.KeyRef.String()
		}
		uses = append(uses, secretUse{field: at, identity: identity, named: true,
			resolve: func() ([]byte, error) {
				pair, err := output.StaticKeyPair(at, block)
				return bytes.Join(pair.Certificate, nil), err
			}})
	}
	return uses
}

// generationSecrets is what a generation installs from outside the document,
// read once: the SRT input keys and the eRTMP routing pairs the keyrings
// install.
type generationSecrets struct {
	srt  map[ingest.SRTRoute][]byte
	rtmp []ingest.ERTMPKey

	// restart is each restart-only reference the generation declares as the
	// node started with it, whose value it now reads differently: rotated
	// behind it, which only a restart applies (#669).
	restart []string
}

// startedSecret is a restart-only secret as a start read it: its reference,
// and a digest of its value, which never leaves the process (#669).
type startedSecret struct {
	identity string
	digest   [sha256.Size]byte
}

// startedSecrets reads every restart-only secret cfg declares, as the start
// about to bind them on cfg will. serve calls it before the first of them is
// bound, so a value rotated between this read and a bind can only be named as
// waiting for a restart when it does not, never the other way. A reference it
// cannot read is left out: the bind refuses it and the start ends.
func startedSecrets(cfg *config.Config) map[string]startedSecret {
	started := map[string]startedSecret{}
	for _, use := range secretUses(cfg) {
		if !use.restartOnly() {
			continue
		}
		if value, err := use.resolve(); err == nil {
			started[use.field] = startedSecret{identity: use.identity, digest: secretDigest(value)}
		}
	}
	return started
}

// startupSecrets reads every reference next declares once, and judges each one
// a start would refuse against applied, the generation the node runs (#648,
// decided 2026-10-03, revising #608 and #641).
//
//   - A reference this edit adds or changes — absent from applied at its field,
//     or declared differently there — is refused as a start would refuse it: the
//     generation is refused, naming the field and never the value. A start on
//     the document would fail, and the edit is the operator's to fix.
//   - A reference left as applied declared it, that has gone bad on disk since,
//     does not refuse the generation: refusing an edit that did not touch it
//     fixes nothing, and blocked every unrelated edit until the file came back
//     (a certificate rotated one file at a time, a key file being replaced). It
//     is returned as a warning that the next start will refuse it. An SRT input
//     key and an eRTMP stream key keep the value the node holds (held), the one
//     it last read successfully; an SRT key the node does not hold is refused,
//     because an input without its own key would fall back to the door's.
//
// A start is unchanged: srtPassphrases, ertmpKeys and the doors refuse every
// reference they cannot read. applied nil is a node with no generation to
// compare with, and every reference is judged as added.
//
// What it read is what the keyrings install. A second read would leave a gap
// between the check and the install: a key file deleted in it would pass the
// check and then be skipped as unreadable.
//
// The same read names, in restart, each restart-only reference next declares
// as started (startedSecrets) did, whose value no longer digests the same: a
// key or certificate rotated behind an unchanged reference, which the door, the
// control plane or the listener holding it applies only on restart (#669).
func startupSecrets(next, applied *config.Config, started map[string]startedSecret,
	srtHeld map[ingest.SRTRoute][]byte, rtmpHeld []ingest.ERTMPKey) (generationSecrets, []config.FieldError, error) {
	was := map[string]string{}
	wasRoute := map[string]bool{} // each eRTMP route as applied declared it
	if applied != nil {
		for _, use := range secretUses(applied) {
			was[use.field] = use.identity
			if use.rtmp != nil {
				wasRoute[use.declared()] = true
			}
		}
	}
	secrets := generationSecrets{srt: map[ingest.SRTRoute][]byte{}}
	var warnings []config.FieldError
	fallbacks := map[string][]string{} // a warning's path, to the inputs falling back to it
	var unchanged []bool               // per secrets.rtmp entry, whether applied declared it so
	for _, use := range secretUses(next) {
		value, err := use.resolve()
		if err != nil {
			identity, declared := was[use.field]
			if !declared || identity != use.identity || use.identity == "" {
				return generationSecrets{}, nil, use.refusal(err)
			}
			held, holds := heldValue(use, srtHeld, rtmpHeld)
			if use.srt != nil && !holds {
				return generationSecrets{}, nil, use.refusal(err)
			}
			path := cmp.Or(use.path, use.field)
			if _, said := fallbacks[path]; !said {
				message := strings.TrimPrefix(use.refusal(err).Error(), use.field+": ")
				message += "; this reference is unchanged since the applied generation, so the edit is " +
					"accepted, but the next start will refuse it"
				if holds {
					message += "; the node keeps the value it last read from it"
				}
				warnings = append(warnings, config.FieldError{Path: path, Msg: message})
				fallbacks[path] = nil
			}
			if use.fallback != "" {
				fallbacks[path] = append(fallbacks[path], use.fallback)
			}
			if !holds {
				continue
			}
			value = held
		}
		if at, ok := started[use.field]; ok && at.identity == use.identity && at.digest != secretDigest(value) {
			secrets.restart = append(secrets.restart, use.field)
		}
		switch {
		case use.srt != nil:
			secrets.srt[*use.srt] = value
		case use.rtmp != nil:
			key := *use.rtmp
			key.Key = value
			secrets.rtmp = append(secrets.rtmp, key)
			unchanged = append(unchanged, wasRoute[use.declared()])
		}
	}
	// Two inputs one publish matches (#733): refused when the edit made the
	// pair, by adding either input, moving its app or changing the reference
	// its key is read from; a warning when both are as applied declared them,
	// so the pair is applied's own or a value rotated behind them.
	var refused []config.FieldError
	for _, pair := range ertmpCollisions(secrets.rtmp) {
		if unchanged[pair.first] && unchanged[pair.second] {
			warning := pair.refusal(secrets.rtmp)
			warning.Msg += "; neither input's app nor the reference its key is read from changed since the " +
				"applied generation, so the edit is accepted, but the next start will refuse it"
			warnings = append(warnings, warning)
			continue
		}
		refused = append(refused, pair.refusal(secrets.rtmp))
	}
	if len(refused) > 0 {
		return generationSecrets{}, nil, &config.Error{Fields: refused}
	}
	for i, warning := range warnings {
		if inputs := fallbacks[warning.Path]; len(inputs) > 0 {
			warnings[i].Msg += "; the inputs that fall back to it: " + strings.Join(inputs, ", ")
		}
	}
	return secrets, warnings, nil
}

// heldValue is the value the running node installed for use's route, when use
// is an SRT input key or an eRTMP stream key and the node holds one.
func heldValue(use secretUse, srtHeld map[ingest.SRTRoute][]byte, rtmpHeld []ingest.ERTMPKey) ([]byte, bool) {
	switch {
	case use.srt != nil:
		value, ok := srtHeld[*use.srt]
		return value, ok
	case use.rtmp != nil:
		for _, key := range rtmpHeld {
			if key.Channel == use.rtmp.Channel && key.Input == use.rtmp.Input {
				return key.Key, true
			}
		}
	}
	return nil, false
}

// resolveSRTPassphrase reads a declared SRT passphrase, the door's or an
// input's, and refuses one no SRT peer could present (#490).
//
// Empty is refused because it is not a key: stored for an input, ingest's
// keyFor reads it as absent and serves the door's key instead, or none, and a
// door with none admits an unencrypted peer to an input whose document asked
// for a key. A door that should be unencrypted declares no reference.
//
// The length is the SRT spec's 10 to 79 bytes. gosrt checks a length only on
// Dial, and accepts 80; the door and every listener input apply their key with
// SetPassphrase, which checks nothing, so an out-of-range key used to load and
// then admit no spec-conforming encoder ever. The refusal names the reference
// and the range, never the value or its length (OPS-5).
func resolveSRTPassphrase(ref config.SecretRef) ([]byte, error) {
	value, err := config.ResolveNonEmptySecret(ref)
	if err != nil {
		return nil, err
	}
	if len(value) < doorSecretFloor || len(value) > 79 {
		return nil, fmt.Errorf("the reference %s resolves to a passphrase outside SRT's 10 to 79 bytes", ref)
	}
	return value, nil
}

// doorSecretFloor is the fewest bytes a contribution door's secret may have:
// SRT's own floor, so the three doors share one number (#774, decided on #732).
const doorSecretFloor = 10

// resolveDoorSecret reads an eRTMP stream key, an input's or the door's, or the
// CMAF-Ingest credential (in basic mode the whole "user:password", which is what
// the door compares), and refuses one shorter than doorSecretFloor: the door
// answers a wrong guess as fast as it can be sent, and with no
// attemptsPerMinute nothing bounds how many are (#774). what names the kind of
// secret. The refusal names the reference and the floor, never the value or its
// length (OPS-5), in resolveSRTPassphrase's shape.
func resolveDoorSecret(ref config.SecretRef, what string) ([]byte, error) {
	value, err := config.ResolveNonEmptySecret(ref)
	if err != nil {
		return nil, err
	}
	if len(value) < doorSecretFloor {
		return nil, fmt.Errorf("the reference %s resolves to a %s shorter than %d bytes", ref, what, doorSecretFloor)
	}
	return value, nil
}

// srtKeyring is the SRT settings this node installed last: the door srtDoor
// bound, or nil on a node without one, and the per-input keys beside it (#450).
//
// srtDoor resolves the keys for the generation the node starts on. Before this,
// nothing refreshed them: an SRT input added by SIGHUP or by the control API was
// served the door's key instead of its own, and on a door with no key an
// unencrypted peer that knew the streamid was admitted to a channel whose
// document required one. So both ways a generation arrives install through it —
// the reload directly, a transaction through monitor.Options.Resolve — the keys
// startupSecrets resolved before the swap, and a reference that does not resolve
// has refused the generation there, the way srtPassphrases' error refuses a
// startup: the running generation, and the keys it was installed with, stay.
//
// The door is set once, by srtDoor, and never again, so no generation can
// install a nil door beside a bound one and switch the door's keys off. The keys
// it remembers are written at startup and then only by bracket's two installs,
// which both callers run under the control plane's transaction lock (#451). They
// are read without it, though: the dry run resolves outside that lock, and since
// #648 resolving reads the keys the node holds. So the map is swapped whole
// behind an atomic pointer, as ertmpKeyring's table is, and never edited once
// installed.
type srtKeyring struct {
	door *ingest.SRTDoor
	keys atomic.Pointer[map[ingest.SRTRoute][]byte]

	// bound is the address the door was bound on, or nil on a node without
	// one. listeners.srt.host and .port are restart-only, so every later
	// generation's udp and rtp inputs are checked against it as well as
	// against the door they declare (config.InputsOnTheBoundSRTPort, #615).
	bound *config.ListenerConfig
}

// install makes keys the node's, beside the keyring's door, and ends each live
// session the door admitted with a key the route no longer takes (#781). keys
// is not written again by anyone once it is passed here.
func (k *srtKeyring) install(keys map[ingest.SRTRoute][]byte) {
	k.keys.Store(&keys)
	ingest.InstallSRT(&ingest.SRTSettings{Door: k.door, Passphrases: keys})
	if k.door != nil {
		k.door.CloseRotated()
	}
}

// held is the keys last installed, or nil before the first install. The map is
// read-only.
func (k *srtKeyring) held() map[ingest.SRTRoute][]byte {
	if keys := k.keys.Load(); keys != nil {
		return *keys
	}
	return nil
}

// bracket takes the next generation's per-input keys, as startupSecrets read
// them, and returns the two installs that bracket its reconcile.
//
// install runs before the reconcile and installs the running keys and next's
// together, next's winning on a route both declare. A channel the reconcile
// starts finds its own key, and one it is about to stop keeps its key until it
// has: a route whose key left the map while its branch was still registered
// would fall back to the door's key, and on a door with none the door skips the
// encryption check (ingest's SRTDoor.lookup) and admits an unencrypted peer to
// a channel whose document required a key, for as long as the stop takes.
// settle runs after the reconcile and installs next's keys alone.
func (k *srtKeyring) bracket(keys map[ingest.SRTRoute][]byte) (install, settle func()) {
	install = func() {
		held := k.held()
		both := make(map[ingest.SRTRoute][]byte, len(held)+len(keys))
		maps.Copy(both, held)
		maps.Copy(both, keys)
		k.install(both)
	}
	return install, func() { k.install(keys) }
}

// srtRouteDeclaration is the door's view of the document: what the node
// declares about a route it has no running input for.
//
// It answers from the *live* configuration on every call, which is the whole
// reason it is a function. A table built at bind would leave a SIGHUP-added
// channel's encoder refused as an unknown channel until the process restarted,
// and the operator's own fix — edit the document, send SIGHUP — would look like
// it had not worked.
//
// It reads the document and nothing else. Whether a channel is *running* is
// what the door's own registrations already say, so asking the hub here would be
// two sources for one fact.
func srtRouteDeclaration(configs *config.Store) func(string, string) ingest.RouteDeclaration {
	return func(channel, input string) ingest.RouteDeclaration {
		cfg, _ := configs.Current()
		if cfg == nil {
			return ingest.RouteUnknownChannel
		}
		declared, known := cfg.Channels[api.ChannelID(channel)]
		if !known {
			return ingest.RouteUnknownChannel
		}
		address, declares := declared.Inputs[input]
		if !declares {
			return ingest.RouteUnknownInput
		}
		if address.Address.Transport != ingest.TransportSRT || address.Address.Mode != ingest.SRTModeListener {
			// A UDP or RTP input, or an SRT caller: this door is never how any
			// of them is reached, and an operator's fix for each is a different
			// edit.
			return ingest.RouteNotSRT
		}
		return ingest.RouteDeclaredSRT
	}
}

// doorLimits translates one door's declared bounds into the shared limiter's
// (ING-12, m3-contribution AD-9).
//
// Four lines, and they earn a named function for the reason the limiter's own
// bounds are a struct of internal/ingest's rather than config.DoorLimits: that
// package must not import internal/config — internal/config imports it for the
// transport registry — so the translation has to happen somewhere on this side
// of the edge, and doing it inline in each of three doors' blocks is where two
// of the three eventually disagree about which field is which.
//
// It is total: every field of config.DoorLimits has a counterpart, and a bound
// this forgot would be a bound an operator set and the node ignored. Zero stays
// zero on every one of them, which is "no limit" and not "refuse everything" —
// the direction the schema chose, because a bound whose unset value refused
// every connection would make declaring a door a way to break it.
//
// burst is not one of them. It is the node's, sized from the whole document by
// ingestBurst, so that each applied generation re-sizes every budget already
// open (#455, resolveGeneration), and only CMAF-Ingest is handed it (#492). That
// door is the one whose source POSTs a whole segment at line rate. SRT and
// Enhanced RTMP stream: no read delivers a segment at once, so a segment's burst
// there would only loosen the bound, and they pass nil, the limiter's one
// second. A source those doors cut reconnects with a full bucket, so that second
// is coupled to the branch's redialDelay, which must not be shorter (#793,
// ingest.Limits.Burst).
func doorLimits(limits config.DoorLimits, burst *ingest.Burst) ingest.Limits {
	return ingest.Limits{
		Connections:       limits.Connections,
		AttemptsPerMinute: limits.AttemptsPerMinute,
		BytesPerSecond:    limits.BytesPerSecond,
		Burst:             burst,
	}
}

// ingestBurst is a CMAF-Ingest source's byte-budget burst for the generation
// cfg: the longest segmentDuration any channel in it declares, and never less
// than one second (#455, decided 2026-09-29; CMAF-Ingest only, #492). There is
// no field for it.
//
// A segment because a contribution feed is paced in segments: a CMAF-Ingest
// encoder POSTs one whole, at line rate, and a bucket of one second refused a
// 2 s segment that was well inside its average rate. The longest in the
// document because one Burst serves the whole door. Since #492 the door picks
// a source's budget after routing, so it could key a burst per route; it keeps
// one because one per door is simple, and because a longer burst lets a
// compliant encoder ride out a network pause: replaying a 2 s channel's encoder
// through a 3 s pause (#731 item 2), the smallest bytesPerSecond that never cut
// it over the replay was 0.81x its stream rate on a 6 s burst and 1.70x on its
// own 2 s. That is a short window's margin, not a setting: the average is the
// rate either way. The
// edge is a reload that removes the longest channel: settle's Set shrinks the
// burst, and every open budget is clamped to it at once (ingest.Limits.Burst),
// so an encoder catching up after a pause just then is held to the smaller
// bucket. The floor keeps the capacity every budget had before this, for a
// document of sub-second grids or of none.
func ingestBurst(cfg *config.Config) time.Duration {
	longest := time.Second
	if cfg == nil {
		return longest
	}
	for _, channel := range cfg.Channels {
		longest = max(longest, channel.SegmentDuration.Duration())
	}
	return longest
}

// ertmpAccept builds the accept loop that serves the node's RTMP door, or
// returns nil on a document that declares none.
//
// It is here and not in internal/ingest for the reason srtDoor's credentials
// are: internal/ingest must not import internal/config (its limits.go says
// why), so the one component allowed to read the environment and the filesystem
// resolves every #SecretRef and hands the value down. A stream key exists
// inside internal/ingest as bytes with no idea where it came from, and no log
// line there can name a reference it does not hold (OPS-5).
//
// The keys are resolved once per applied generation (#456): here, at bind, for
// the generation the node starts on, so a document naming a reference this node
// cannot read fails the start rather than refusing every publish with an error
// nobody is watching for; and by the keyring this returns, for every generation
// applied after it, so a channel added by SIGHUP or the control API is
// publishable without a restart. The door reads the keyring's last table on
// every publish and reads no reference itself: before #456 every publish,
// unauthenticated ones included, read every eRTMP input's #SecretRef, and a
// broken one logged at Error once per connection. A key file rewritten behind
// an unchanged document therefore takes effect at the next applied generation
// and not at the next publish — "read once, at bind" for every generation, as
// every other secret in this node is.
func ertmpAccept(
	configs *config.Store, clock timing.Clock, health *monitor.Health, logger *slog.Logger,
) (output.AcceptLoop, *ertmpKeyring, error) {
	cfg, _ := configs.Current()
	if cfg == nil || cfg.Listeners.RTMP == nil {
		return nil, nil, nil
	}
	keys, err := ertmpKeys(cfg)
	if err != nil {
		return nil, nil, err
	}
	keyring := &ertmpKeyring{}
	keyring.install(keys)

	accept, err := ingest.NewERTMPDoor(ertmpDoorOptions(cfg.Listeners.RTMP, keyring, clock, health, logger))
	if err != nil {
		return nil, nil, err
	}
	return accept, keyring, nil
}

// ertmpDoorOptions is what ertmpAccept binds its door with: the document's half
// of it copied off declared, beside the node's. It does nothing but copy, so a
// test can read what a document reaches the door as, which a bare
// output.AcceptLoop cannot say (#1166).
func ertmpDoorOptions(
	declared *config.RTMPListenerConfig, keyring *ertmpKeyring, clock timing.Clock, health *monitor.Health,
	logger *slog.Logger,
) ingest.ERTMPDoorOptions {
	return ingest.ERTMPDoorOptions{
		Keys:   keyring.current,
		Limits: doorLimits(declared.Limits, nil),
		// The door's patience with an admitted publisher that has stopped
		// sending (#236). It is read at bind and not per publish, like the
		// bounds beside it: a deadline already armed on a live connection is
		// not something a SIGHUP can move, so re-reading it would leave the
		// document and the connections disagreeing.
		IdleTimeout: declared.IdleTimeout.Duration(),
		// The door's other two connection deadlines, read at bind for the same
		// reason (#285). readTimeout is not here: idleTimeout is this door's read
		// deadline, so the loader refuses a second one.
		ReadHeaderTimeout: declared.ReadHeaderTimeout.Duration(),
		WriteTimeout:      declared.WriteTimeout.Duration(),
		Clock:             clock,
		// *monitor.Health satisfies ingest.DoorReporter directly, which is the
		// same satisfaction srtDoor takes and is asserted the same way at the
		// foot of this file.
		Report:   health,
		Logger:   logger,
		Draining: keyring.draining.Load,
	}
}

// ertmpKeyring is the eRTMP door's routing pairs for the generation this node
// applied last (#456).
//
// The table is swapped whole through an atomic pointer, because the door reads
// it from its own connection goroutines while a generation installs the next one
// under the control plane's transaction lock.
//
// It needs no union-then-settle bracket the way srtKeyring does. A route
// missing from this table fails closed — the publish is refused as matching no
// stream key — where an SRT route missing its key falls back to the door's and,
// on a door with none, admits an unencrypted peer. And the table is consulted
// only when a publish arrives, so a publisher already on air is not affected by
// its route leaving; the reconcile ends it with its channel. One whose key is
// replaced is ended by install (#781). Keeping a removed or replaced key through
// the reconcile would only let a rotated-out key publish for as long as the
// reconcile takes.
type ertmpKeyring struct {
	keys atomic.Pointer[[]ingest.ERTMPKey]

	// draining is the door's Draining, set by the drain: the keyring is the
	// composition root's one handle on a door internal/output serves.
	draining atomic.Bool
}

// current is the door's Keys: the last table installed, with no reference read.
func (k *ertmpKeyring) current() []ingest.ERTMPKey { return *k.keys.Load() }

// install makes keys the door's table, in one swap, and ends each live publish
// routed by a key its route no longer takes (#781).
func (k *ertmpKeyring) install(keys []ingest.ERTMPKey) {
	table := digested(keys)
	k.keys.Store(&table)
	ingest.CloseRotatedERTMP(table)
}

// digested is keys with each key's digest computed here, once per installed
// generation, so the door digests only the key a publish presents
// (ERTMPKey.Digest, #777). It fills a copy, so a table the door may be reading
// is never written, whoever else holds the slice.
func digested(keys []ingest.ERTMPKey) []ingest.ERTMPKey {
	table := make([]ingest.ERTMPKey, len(keys))
	for i, key := range keys {
		key.Digest = secretDigest(key.Key)
		table[i] = key
	}
	return table
}

// rotatedSessions is a monitor.KeyRotated warning for each input whose live session
// installing secrets will end (srtKeyring.install, ertmpKeyring.install). It is
// read before the install, so a session that arrives or ends in between is
// cut or spared by the install's own reading, and only this list can be off.
// Either keyring may be nil.
func rotatedSessions(srt *srtKeyring, rtmp *ertmpKeyring, secrets generationSecrets) []config.FieldError {
	var cut []config.FieldError
	say := func(channel api.ChannelID, input string) {
		cut = append(cut, config.FieldError{Path: fmt.Sprintf("channels.%s.inputs.%s", channel, input), Msg: monitor.KeyRotated})
	}
	if srt != nil && srt.door != nil {
		for _, route := range srt.door.Rotated(secrets.srt) {
			say(api.ChannelID(route.Channel), route.Input)
		}
	}
	if rtmp != nil {
		for _, key := range ingest.RotatedERTMP(digested(secrets.rtmp)) {
			say(key.Channel, key.Input)
		}
	}
	return cut
}

// installer takes the next generation's routing pairs, as startupSecrets read
// them, and returns the install that makes them the door's, which the
// generation runs after its swap.
//
// A key that does not resolve has either refused the generation (the edit
// added or changed it, #608), been replaced in keys by the key this keyring
// holds for that route (#648), or, unchanged and held by no value here, been
// warned about by startupSecrets and dropped: keys holds every route but that
// one, and its publishes are refused as matching no key.
func (k *ertmpKeyring) installer(keys []ingest.ERTMPKey) (install func()) {
	return func() {
		k.install(keys)
	}
}

// resolveGeneration is what a generation needs from outside the document: first
// every reference a start on it would refuse to boot over, refused when the
// edit adds or changes it and a warning when it leaves it as configs' applied
// generation declares it (startupSecrets, #608, #648), then the SRT input keys (#450), then the eRTMP stream keys (#456), then the CMAF-Ingest door's
// byte-budget burst, which cannot fail (#455, #492). The SIGHUP reload and the control plane's
// transactions, and its dry run, all call it, so there is one answer to what a
// generation resolves however it arrives. Either keyring may be nil, as it is
// on a node without that door, and so may burst.
//
// The burst grows in install and shrinks in settle, srtKeyring's bracket. A
// generation that shortens or removes the longest channel is installed while
// that channel is still being stopped, and its encoder may be mid-POST: a
// shrink at install would refuse a segment the running generation allowed.
// Every open connection reads the burst at its next read, so the settle
// re-sizes them all once the reconcile is done.
//
// Last, the logger's level (#532, newLogger) and the preview decoder's cadence
// and budget (#534, newPreviewer), which install sets. They are set with the rest
// of what the generation installs — after the swap, before the reconcile — so a
// refused generation, which installs nothing, leaves them as they were. level and
// previewer may be nil, as they are in a fixture whose logger or decoder is its
// own.
func resolveGeneration(
	srt *srtKeyring, rtmp *ertmpKeyring, burst *ingest.Burst, level *slog.LevelVar, previewer *preview.Decoder,
	configs *config.Store, started map[string]startedSecret,
) func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string, err error) {
	// The generation the node started on and bound its doors from: serve builds
	// this before anything can swap the store, as monitor's transaction takes
	// its bound generation (#776).
	var bound *config.Config
	if configs != nil {
		bound, _ = configs.Current()
	}
	return func(next *config.Config) (install, settle func(), warnings []config.FieldError, restart []string,
		err error) {
		// The generation the node runs: resolve runs before the swap, so the
		// store still holds it (#648).
		var applied *config.Config
		if configs != nil {
			applied, _ = configs.Current()
		}
		var srtHeld map[ingest.SRTRoute][]byte
		if srt != nil {
			srtHeld = srt.held()
		}
		var rtmpHeld []ingest.ERTMPKey
		if rtmp != nil {
			rtmpHeld = rtmp.current()
		}
		secrets, warnings, err := startupSecrets(next, applied, started, srtHeld, rtmpHeld)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		warnings = append(warnings, rotatedSessions(srt, rtmp, secrets)...)
		// The door this node bound, which a reload does not move (#615).
		if srt != nil && srt.bound != nil {
			if fields := config.InputsOnTheBoundSRTPort(*srt.bound, next); len(fields) > 0 {
				return nil, nil, nil, nil, &config.Error{Fields: fields}
			}
		}
		// And an input behind a door it did not bind, which a reload does not
		// open (#776).
		if bound != nil {
			if fields := config.InputsBehindAnUnboundDoor(bound.Listeners, next); len(fields) > 0 {
				return nil, nil, nil, nil, &config.Error{Fields: fields}
			}
		}
		install, settle = func() {}, func() {}
		if srt != nil {
			install, settle = srt.bracket(secrets.srt)
		}
		if rtmp != nil {
			// before is the SRT install, or the no-op on a node without one.
			before, installRTMP := install, rtmp.installer(secrets.rtmp)
			install = func() {
				before()
				installRTMP()
			}
		}
		if burst != nil {
			installBefore, settleBefore, size := install, settle, ingestBurst(next)
			install = func() {
				installBefore()
				burst.Grow(size)
			}
			settle = func() {
				settleBefore()
				burst.Set(size)
			}
		}
		if level != nil {
			installBefore, threshold := install, logLevel(next.Logging)
			install = func() {
				installBefore()
				level.Set(threshold)
			}
		}
		if previewer != nil {
			installBefore := install
			cadence, budget := previewLimits(next.Preview)
			install = func() {
				installBefore()
				previewer.SetLimits(cadence, budget)
			}
		}
		return install, settle, warnings, secrets.restart, nil
	}
}

// ertmpKeys resolves every Enhanced RTMP input's routing pair.
//
// Per input and not per door, because #Address.streamKeyRef is what a
// multi-tenant node uses: one door, one key per channel, and no tenant holding
// another's. listeners.rtmp.streamKeyRef is the fallback for the deployment
// that would rather rotate one secret than one per input, which is what the
// schema says it is for.
//
// It returns what it could resolve alongside the failures, rather than the
// first failure and nothing. The caller at bind treats any error as fatal. A
// running node reads the same references through startupSecrets (#648).
//
// The walk is secretUses', over the config's own sorted accessors, so two runs
// of one document produce the same list in the same order. Two inputs that
// declare the same app and resolve to the same key, which the door could route
// only to the first, are refused (ertmpCollisions, #733): the loader refuses the
// pair written as one reference, and this the pair written as two references
// that hold one value.
func ertmpKeys(cfg *config.Config) ([]ingest.ERTMPKey, error) {
	if cfg == nil {
		return nil, nil
	}
	var (
		keys     []ingest.ERTMPKey
		problems []error
	)
	for _, use := range secretUses(cfg) {
		if use.rtmp == nil {
			continue
		}
		value, err := use.resolve()
		if err != nil {
			problems = append(problems, use.refusal(err))
			continue
		}
		key := *use.rtmp
		key.Key = value
		keys = append(keys, key)
	}
	for _, pair := range ertmpCollisions(keys) {
		problems = append(problems, &config.Error{Fields: []config.FieldError{pair.refusal(keys)}})
	}
	return keys, errors.Join(problems...)
}

// secretDigest is a secret's value as this node compares it with another, or
// with itself as it read it before: SHA-256, which never leaves the process and
// is never logged, so neither the value nor its length is ever said (#669,
// #733). It is internal/ingest's CredentialDigest, the one the doors compare a
// presented credential's with, because the eRTMP door hashes the presented key
// inside internal/ingest, which cannot import this package: the digest
// ertmpKeyring.install stores for each key is then the door's by construction
// (#777).
func secretDigest(value []byte) [sha256.Size]byte { return ingest.CredentialDigest(value) }

// ertmpCollision is two eRTMP routes, by their positions in a door's table,
// that one publish matches: one app, and keys whose digests are equal. The door
// routes such a publish to first alone (internal/ingest's routeForKey), so
// second is reached by nothing (#733). The loader refuses two inputs whose keys
// are read from one reference; this is two references that hold one value.
type ertmpCollision struct{ first, second int }

// ertmpCollisions is every pair of keys one publish matches, each later route
// paired with the first that holds its app and key.
func ertmpCollisions(keys []ingest.ERTMPKey) []ertmpCollision {
	type pair struct {
		app    string
		digest [sha256.Size]byte
	}
	firsts := map[pair]int{}
	var out []ertmpCollision
	for i, key := range keys {
		at := pair{app: key.App, digest: secretDigest(key.Key)}
		if first, ok := firsts[at]; ok {
			out = append(out, ertmpCollision{first: first, second: i})
			continue
		}
		firsts[at] = i
	}
	return out
}

// refusal is c as a refusal of the later input's app: naming both inputs and
// the app, never the key.
func (c ertmpCollision) refusal(keys []ingest.ERTMPKey) config.FieldError {
	first, second := keys[c.first], keys[c.second]
	winner := fmt.Sprintf("channels.%s.inputs.%s", first.Channel, first.Input)
	loser := fmt.Sprintf("channels.%s.inputs.%s", second.Channel, second.Input)
	return config.FieldError{
		Path: loser + ".address.app",
		Msg: fmt.Sprintf("%q is also the app of %s, and the two inputs' stream key references resolve to one "+
			"value, so every publish to either reaches %s alone: give each its own app or its own streamKeyRef",
			second.App, winner, winner),
	}
}

// announceUnserved says, once, that nothing answers on a door that has no
// engine, and returns the door unchanged.
//
// Once per door per start is the cadence a line like this wants: per connection
// would be a line an encoder could flood, and once per process would not say
// which door. It is the only observable the state has — from outside, a bound
// port nothing serves and a node that is broken look the same — so it names the
// door the operator wrote, the transport it is for, and the address it took.
//
// ingest.Implemented answers for the transport's *reader*, which is what a
// channel input needs rather than what a door needs; a reader and a door engine
// are two registrations. It goes in the line rather than being the condition
// because it is the fact an operator can act on: false means this build has no
// such transport at all, so the door is a feature that has not shipped rather
// than a document to correct.
func announceUnserved(door output.IngestDoor, transport string, logger *slog.Logger) output.IngestDoor {
	if door.Handler != nil || door.Accept != nil {
		return door
	}
	logger.Warn("this node binds a contribution door that nothing has registered to serve; "+
		"the port is held and no transport answers on it",
		"door", door.Name,
		"transport", transport,
		"address", door.Listener.Address(),
		"readerImplemented", ingest.Implemented(transport))
	return door
}

func newOrigin(segments api.SegmentStore, events output.ChannelTimeline, clock timing.Scheduler,
	configs *config.Store, slates *channel.Slates, frontiers *channel.Frontiers, schedules *schedule.Schedules,
	channels monitor.ChannelStates, health *monitor.Health,
	metrics *monitor.Metrics, logger *slog.Logger) (*output.Origin, error) {

	return output.NewOrigin(output.OriginOptions{
		Store:             segments,
		Timeline:          events,
		Clock:             clock,
		Window:            channelWindow(configs),
		HLSWindow:         channelHLSWindow(configs),
		PresentationDelay: channelPresentationDelay(configs, frontiers),
		Next:              channelNext(configs, schedules),
		Channels:          channelList(configs, schedules, channels, health),
		Slate:             channelSlate(configs, slates),
		Metrics:           metrics,
		Logger:            logger,
	})
}

// channelNext resolves the programme a channel's schedule starts next, from
// the schedule its live snapshot declares, as /api/streams reads it
// (internal/monitor's observedSchedule). A channel this node does not declare
// has none.
func channelNext(configs *config.Store, schedules *schedule.Schedules) func(api.ChannelID, time.Time) *api.ProgrammeEntry {
	return func(id api.ChannelID, at time.Time) *api.ProgrammeEntry {
		cfg, _ := configs.Current()
		declared, ok := cfg.Channels[id]
		if !ok {
			return nil
		}
		_, next := schedules.Lookup(id, declared.Schedule).NowNext(at)
		return next
	}
}

// channelList is the public listener's channel list (OUT-13): every channel
// the hub holds, in its order, rejected ones too, with the state and now/next
// /api/streams gives it at the same instant, and nothing else (#2393). A
// channel no stage has reported on is STOPPED, as internal/monitor's contentOf
// says.
func channelList(configs *config.Store, schedules *schedule.Schedules, channels monitor.ChannelStates,
	health *monitor.Health) func(time.Time) []output.ChannelListing {
	return func(at time.Time) []output.ChannelListing {
		cfg, _ := configs.Current()
		content := health.ContentAsOf(at)
		states := channels.Snapshot()
		list := make([]output.ChannelListing, 0, len(states))
		for _, s := range states {
			list = append(list, output.ChannelListing{
				ID:        string(s.ID),
				State:     string(monitor.ContentStateOf(content, s.ID)),
				Programme: monitor.ProgrammeNowNext(schedules, cfg, s.ID, at),
			})
		}
		return list
	}
}

// channelSlate resolves what a past filler span is regenerated from: the
// generator the channel fills with, and the chunk cadence its segments were
// packaged at (output.SlateSource).
//
// The generator comes out of the node's table rather than being built here, so
// the origin answers with the very instance internal/channel filled with. Both
// halves are read from the live snapshot per request, the shape channelWindow
// takes for the same reason. The cadence is only the fallback: a chunkDuration
// change resumes the same Configuration, so the live one can be newer than the
// one a past position was cut at, and each run states its own on its
// ConfigurationOpened row, which the origin reads first (#499).
//
// A channel this node holds no configuration for gets the zero source, which is
// the 404 a node with no generator gives: nothing here invents an appearance for
// a channel nobody declared, and a request naming one puts no entry in the table.
func channelSlate(configs *config.Store, slates *channel.Slates) func(api.ChannelID) output.SlateSource {
	return func(id api.ChannelID) output.SlateSource {
		cfg, _ := configs.Current()
		declared, configured := cfg.Channels[id]
		if !configured {
			return output.SlateSource{}
		}
		return output.SlateSource{
			Generator: slates.For(id, declared),
			Chunk:     declared.ChunkDuration.Duration(),
		}
	}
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

// channelHLSWindow resolves how much of a channel's window its HLS media
// playlists list (#1018), from the live snapshot per request for
// channelWindow's reason: hlsWindow is a live field too (config.LiveFields).
func channelHLSWindow(configs *config.Store) func(api.ChannelID) time.Duration {
	return func(id api.ChannelID) time.Duration {
		cfg, _ := configs.Current()
		return cfg.Channels[id].EffectiveHLSWindow()
	}
}

// channelPresentationDelay resolves what a channel's DASH documents add to their
// 2·d @suggestedPresentationDelay: a written presentationDelay less 2·d, from the
// live snapshot per request for channelWindow's reason (presentationDelay is a
// live field too), and otherwise an hls-program-date-time channel's T from its
// Frontier, zero on every other channel.
func channelPresentationDelay(configs *config.Store, frontiers *channel.Frontiers) func(api.ChannelID) time.Duration {
	return func(id api.ChannelID) time.Duration {
		cfg, _ := configs.Current()
		declared := cfg.Channels[id]
		if declared.PresentationDelay > 0 {
			return declared.PresentationDelay.Duration() - 2*declared.SegmentDuration.Duration()
		}
		return frontiers.PresentationDelay(id)
	}
}

// channelPeriodPolicy resolves a channel's periodPolicy from the live snapshot,
// read by its writer as each Interval opens and recorded on that Interval
// (output.WriterOptions.PeriodPolicy): periodPolicy is a live field too
// (config.LiveFields), and the renderer reads the recorded value, not this one.
func channelPeriodPolicy(configs *config.Store) func(api.ChannelID) string {
	return func(id api.ChannelID) string {
		cfg, _ := configs.Current()
		return cfg.Channels[id].PeriodPolicy
	}
}

// channelSchedule resolves a channel's schedule from the live snapshot, read by
// its poll loop once per poll: schedule is a live field too (config.LiveFields).
// A channel the snapshot no longer declares is not found, rather than on the
// hourly default, since a reapply removing it is stopping it.
func channelSchedule(configs *config.Store) func(api.ChannelID) (*config.Schedule, bool) {
	return func(id api.ChannelID) (*config.Schedule, bool) {
		cfg, _ := configs.Current()
		channel, ok := cfg.Channels[id]
		return channel.Schedule, ok
	}
}

// removedSweepCadence is how often the node clock sweeps a removed channel's
// namespaces. It is the store's 10 s partition floor, so a release lands at most
// one partition after the window has passed the channel's last segment.
const removedSweepCadence = 10 * time.Second

// channelForgets is the hub's two hooks for what other packages hold under a
// channel's id.
//
// forget is for a channel a reapply removes or no longer admits: it leaves the
// health store and the preview table with its pipeline, so readiness, the
// scrape and /api/streams stop reading a channel that is not there (#572); the
// store marks it for release one window later (#568); and its slate generator
// goes (#785). views are the health store, the preview cells, the decoder, the
// hls-program-date-time frontiers (#1357) and the channel schedules (#1294).
//
// release is for a channel that failed or stopped and stays configured: it
// keeps its health series, preview and slate, which say why and are rebuilt by
// the next miss anyway, and gives back its window, packs and quota share one
// window later (#785).
func channelForgets(
	segments *store.Memory, slates *channel.Slates, views ...interface{ Forget(api.ChannelID) },
) (forget, release func(api.ChannelID)) {
	forget = func(id api.ChannelID) {
		for _, view := range views {
			view.Forget(id)
		}
		segments.Forget(id)
		slates.Forget(id)
	}
	return forget, segments.Forget
}

// sweepRemovedChannels drives store.Memory.SweepRemoved until ctx ends (#568).
func sweepRemovedChannels(ctx context.Context, clock timing.Scheduler, segments *store.Memory) {
	ticker := clock.NewTicker(removedSweepCadence)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.Ticks():
			segments.SweepRemoved(now)
		}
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

// And the sweep's one series, asked of the same Reporter (#2261).
var _ store.RecoveryReporter = (*monitor.Health)(nil)

// And the same statement for the contribution doors' one narrow interface.
// internal/ingest declares DoorReporter because it must not import
// internal/monitor (the cycle its reporter.go's header describes), and
// internal/monitor declares DoorRefused on *Health because the fact is
// node-level rather than a channel's — so this is the one package that can say
// the two fit, and the srtDoor call above is what would otherwise fail
// obscurely.
var _ ingest.DoorReporter = (*monitor.Health)(nil)

// var _ segDirReclaimer = (*store.Spill)(nil) states the other satisfaction this
// file's wiring depends on, and it is the one whose absence would be silent:
// reclaimSegDir discovers the sweep by a type assertion on a store.WriteThrough,
// so a signature that drifted would leave a node quietly reclaiming nothing —
// the exact failure the sweep exists to remove, arriving through the assertion
// meant to trigger it. A failed compile is cheaper than a full volume.
var _ segDirReclaimer = (*store.Spill)(nil)

// takeOver is serve --takeover's half of the hand-off (ADR-0017, #2263, #2264):
// the listening sockets and anchors of the node running on this segdir, taken
// over its hand-off socket before anything here binds, and installed for the
// binds to take, with the queues its readers read what that node forwards
// from, ahead of the sockets. The running node goes on reading, packaging and
// writing until it seals (takeOverWrites). A node with no hand-off socket to
// reach is refused.
func takeOver(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*ingest.Taking, error) {
	if !cfg.Node.Spills() {
		return nil, errors.New("--takeover needs node.segdir and node.segdir_quota: the running node's " +
			"hand-off socket is under the segdir")
	}
	received, err := ingest.Takeover(ctx, store.HandoffSocket(cfg.Node.SegDir))
	if errors.Is(err, ingest.ErrHandoffVersion) {
		// The running node reads this process's version and refuses too (#2348).
		logger.Error("the takeover is refused before the seal; the running node runs on and this process exits",
			"error", err)
		return nil, fmt.Errorf("%w: %w", errTakeoverEnded, err)
	}
	if err != nil {
		return nil, fmt.Errorf("--takeover: %w", err)
	}
	ingest.Inherit(received.Sockets)
	received.Queue()
	asked, granted := received.Buffer()
	logger.Info("took the running node's listening sockets and anchors over its hand-off socket",
		"sockets", len(received.Sockets), "anchors", len(received.Anchors),
		"receive_buffer_requested_bytes", asked, "receive_buffer_granted_bytes", granted)
	return received, nil
}

// errTakeoverEnded ends a serve --takeover the running node refused, or that
// ended before this process answered: it wrote nothing past what it committed,
// and the running node runs on. Its one ERROR line is logged where it happens, so runServe does
// not print it again.
var errTakeoverEnded = errors.New("serve --takeover ended before it answered the running node")

// errTakerUnanswered is a sealed takeover whose taker, alive or not, did not
// answer within the drain timeout: the running node ends it as a gone one's (#2331).
var errTakerUnanswered = errors.New("the taker did not answer")

// takeoverTier is what a takeover asks of a node's spill tier (*store.Spill),
// on either side of it.
type takeoverTier interface {
	Hold()
	Observe(fn func(track api.TrackRef, seg int64, data []byte))
	Seal(ctx context.Context) error
	SealBound(floor time.Duration) (bound, perPack time.Duration, packs int)
	Release() error
	Drop()
	TakeTerm(channel api.ChannelID) error
	TakeTermFrom(channel api.ChannelID, from api.Term) error
}

// takeOverWrites is the taker's half of the seal (ADR-0017, #2264): it waits for
// the running node to seal, then sweeps the segdir, takes each channel's writer
// term, writes what its channels packaged meanwhile past what that node
// committed, and answers. A refusal, a running node gone before it sealed, or a
// SIGTERM or SIGINT first ends the run with errTakeoverEnded, having written
// nothing; one after the seal and before the answer ends it the same way, with
// what it wrote committed. Once answered it waits for the running node to stop reading, which
// binds the SRT door, and to package what it read and exit, so the two never
// accept at once.
func takeOverWrites(start *startWatch, taking *ingest.Taking, cfg *config.Config, logger *slog.Logger,
	tier takeoverTier, events *timeline.InProcess, predecessor *atomic.Bool, srt *ingest.SRTDoor) error {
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
	if ended == nil {
		ended = tier.Release()
	}
	// A signal after the seal still ends the takeover before the answer (R2-B1
	// of PR #2311): answering would hand the running node over to a taker that
	// then drains. What Release wrote is committed first, so the running node
	// takes its terms back over committed packs only, and the log's held rows
	// are never written.
	select {
	case <-start.stopped:
		if ended == nil {
			ctx, cancel := context.WithTimeout(context.Background(), cfg.Listeners.DrainTimeout.Duration())
			ended = errors.Join(fmt.Errorf("stopped by %s", start.signal), tier.Seal(ctx))
			cancel()
		}
	default:
		if ended == nil {
			ended = events.Release()
		}
	}
	if ended != nil {
		logger.Error("the takeover ended before this node answered; it exits, and the running node runs on",
			"error", ended)
		return errTakeoverEnded
	}
	predecessor.Store(false)
	taking.Answer()

	// The running node drains within its drain timeout of the answer (handOver).
	expiry := time.NewTimer(cfg.Listeners.DrainTimeout.Duration())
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
	wait(taking.Ended())
	// A running node that gave up on the answer refuses, then takes its terms
	// back before it closes, and one that handed over does neither: a refusal,
	// or a term past the one this node took, is a takeover ended before the
	// answer reached it, so this node exits having read and accepted nothing
	// more (#2347).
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
	// Said only once no take-back is found, so a fenced taker logs its ERROR alone (the user, on #2347).
	logger.Info("the running node sealed and this node answered: it writes from here on")
	taking.Hand()
	if srt != nil {
		if err := srt.Bind(); err != nil {
			logger.Error("the srt door could not take the running node's port", "error", err)
		}
	}
	wait(taking.CaughtUp())
	wait(taking.Gone())
	if expired {
		logger.Warn("the running node had not stopped reading, been caught up with and exited within the "+
			"drain timeout of the answer; serving on", "drain_timeout", cfg.Listeners.DrainTimeout.Duration().String())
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
func (w *startWatch) takeOver(cfg *config.Config, logger *slog.Logger) (*ingest.Taking, error) {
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
// agreement within the drain timeout, refuses the takeover before the seal. The seal holds its log and spill writes and
// commits every pack it has open; a pack it cannot commit refuses the takeover
// and the node writes again (user, 2026-11-24). Once the taker answers,
// the held writes are dropped and the loop stops the node (handOver). A taker
// gone before it answers, or silent for the drain timeout after the seal
// (#2331), leaves the node to take its writer terms back and write what it
// held: it never stopped serving. Forwarding never waits on the
// taker: one that stops reading before it is told the seal has the takeover
// taken back; once it was told, this node stops reading its sockets until the
// taker answers or goes, so what arrives waits in the sockets' buffers; and
// after it answered, an end it cannot take at once closes the connection
// (#2314, the user 2026-11-24). The send buffer a kernel grants short of the
// ask is said once (as #2266's udp line).
func serveHandoff(cfg *config.Config, logger *slog.Logger, listeners *output.Listeners,
	events *timeline.InProcess, configs *config.Store, clock timing.Clock, health *monitor.Health,
	tier takeoverTier, handovers chan<- handing) (stop func()) {
	if !cfg.Node.Spills() {
		return func() {}
	}
	path := store.HandoffSocket(cfg.Node.SegDir)
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	var listener *net.UnixListener
	if err == nil {
		listener, err = ingest.ListenHandoff(path)
	}
	if err != nil {
		logger.Warn("this node starts without its hand-off socket, so serve --takeover cannot take it over",
			"path", path, "error", err)
		return func() {}
	}
	offer := func() ingest.Offer {
		sockets := ingest.DatagramSockets()
		maps.Copy(sockets, listeners.Sockets())
		return ingest.Offer{Sockets: sockets, Anchors: anchors(events, configs, clock)}
	}
	quit := make(chan struct{})
	stop = sync.OnceFunc(func() {
		close(quit)
		_ = listener.Close()
	})
	var shortBuffer sync.Once
	hand := func(h *ingest.Handover) {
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
		h.GateOn(forwardedTracks(current, health))
		tier.Observe(h.Record)
		defer tier.Observe(nil)
		// The gate, the taker's cuts and its hand-off protocol version (#2348),
		// is waited for at most the drain timeout, the seal's bound, counted
		// from its start; undecided then, the takeover is refused and this node
		// runs on (#2313, the user 2026-11-24).
		wait := current.Listeners.DrainTimeout.Duration()
		expiry := time.NewTimer(wait)
		defer expiry.Stop()
		select {
		case <-h.Agreed():
		case <-expiry.C:
			h.GiveUp(wait)
		case <-quit:
			h.StopForwarding()
			return
		}
		if err := h.GateErr(); errors.Is(err, ingest.ErrTakerGone) {
			h.StopForwarding()
			logger.Warn("the process taking this node over went away before it sealed; this node runs on",
				"error", err)
			return
		} else if errors.Is(err, ingest.ErrTakerStalled) {
			// The connection closes as hand returns: the taker reads its end
			// before a seal and exits (#2314).
			logger.Warn("the process taking this node over stopped reading what this node forwards before it "+
				"sealed; this node takes the takeover back and runs on", "error", err)
			return
		} else if err != nil {
			logger.Error("the takeover is refused before the seal; this node runs on", "error", err)
			h.Refuse(err)
			return
		}

		events.Hold()
		// The drain's seal bound (sealOpenPacks, #2359): derived from each
		// track's latest commit (#2409), never below the drain timeout.
		drainTimeout := current.Listeners.DrainTimeout.Duration()
		bound, perPack, packs := tier.SealBound(drainTimeout)
		derived := []any{"bound", bound.String(), "commit_cost", perPack.String(), "packs_to_seal", packs,
			"drain_timeout", drainTimeout.String()}
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		err := tier.Seal(ctx)
		cancel()
		if err != nil {
			logger.Error("the takeover is refused: this node could not commit every pack it had open, so it "+
				"runs on and writes again; a pack it was committing may not be recovered, the next "+
				"start's reclaim sweeps it",
				append([]any{"error", errors.Join(err, tier.Release(), events.Release())}, derived...)...)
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
		if err := h.Seal(terms); errors.Is(err, ingest.ErrTakerStalled) {
			if released := errors.Join(tier.Release(), events.Release()); released != nil {
				logger.Error("the process taking this node over stopped reading what this node forwards before "+
					"it was told the seal, and this node could not write what it held; it runs on",
					"error", errors.Join(err, released))
				return
			}
			logger.Warn("the process taking this node over stopped reading what this node forwards before it "+
				"was told the seal; this node takes the takeover back, writes what it held and runs on",
				"error", err)
			return
		}
		// The answer is waited for at most the drain timeout from the seal: a
		// taker alive but wedged is ended as a gone one is, with an ERROR (#2331,
		// the user 2026-11-24).
		answer := time.NewTimer(wait)
		defer answer.Stop()
		select {
		case <-h.Answered():
			err = h.Err()
		case <-answer.C:
			err = fmt.Errorf("%w within the drain timeout of %v after the seal", errTakerUnanswered, wait)
			h.Refuse(err) // for a taker that resumes to log; the terms are the guard
		case <-quit:
			return
		}
		if err != nil {
			h.StopForwarding()
			var taken error
			for _, id := range current.ChannelIDs() {
				taken = errors.Join(taken, tier.TakeTerm(id))
			}
			// A failed take-back has a line of its own, so it never reads as
			// the one that succeeded.
			if taken = errors.Join(taken, tier.Release(), events.Release()); taken != nil {
				logger.Error("the process taking this node over went away or did not answer, and this node "+
					"could not take its writer terms back; it runs on", "error", errors.Join(err, taken))
				return
			}
			if errors.Is(err, errTakerUnanswered) {
				logger.Error("the process taking this node over did not answer within the drain timeout after "+
					"the seal; this node ends the takeover, takes its writer terms back and runs on", "error", err)
				return
			}
			logger.Warn("the process taking this node over went away before it answered; this node takes "+
				"its writer terms back and runs on", "error", err)
			return
		}
		tier.Drop()
		events.Drop()
		done := make(chan struct{})
		select {
		case handovers <- handing{Handover: h, done: done, stopHandoff: stop}:
			<-done
		case <-quit:
		}
	}
	go func() {
		if err := ingest.ServeHandoff(listener, offer, hand); err != nil {
			logger.Error("the hand-off socket stopped accepting", "path", path, "error", err)
		}
	}()
	return stop
}

// forwardedTracks is each channel's tracks fed by a udp or rtp input that
// carries it now: the ones the running node forwards to a taker, so the only
// ones both cut before the seal (the same-cut gate, #2264). Of a redundant
// group only the input health reports carrying counts: a udp active failed over
// to an srt standby forwards the taker nothing of the tracks it declares
// (#2313, the user 2026-11-24).
func forwardedTracks(cfg *config.Config, health *monitor.Health) map[api.ChannelID][]api.TrackID {
	out := map[api.ChannelID][]api.TrackID{}
	for id, channel := range cfg.Channels {
		carrying := health.Carrying(id)
		for name, input := range channel.Inputs {
			if input.Address.Transport != ingest.TransportUDP && input.Address.Transport != ingest.TransportRTP {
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

// handing is a takeover the taker answered: its Handover, what the loop closes
// once it is done with it, and what closes this node's hand-off socket.
type handing struct {
	*ingest.Handover
	done        chan struct{}
	stopHandoff func()
}

// handOver is the running node's end of a takeover the taker answered (ADR-0017,
// #2264): the taker writes, and this node's writes are dropped. The doors stop
// admitting and close, the node stops reading its sockets and tells the taker
// the newest position it packaged per track it forwards (Newest), so the taker
// reads them from there on; then its channels stop at once, finishing no
// position, since the taker's doors bind only once this node has exited, and
// delivery and control drain, all within the drain timeout counted from the
// answer, and the node exits.
func (s supervision) handOver(h handing) error {
	defer close(h.done)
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
	}
	ended := h.End(h.Newest())
	if errors.Is(ended, ingest.ErrTakerStalled) {
		// End stopped the reads before it closed the connection, so the taker,
		// reading its end after the seal, reads the sockets from there (#2314).
		s.logger.Error("the process taking this node over answered but had not read what this node "+
			"forwarded; this node stopped reading its sockets and closed the hand-off connection, so what it "+
			"read and could not send, and the newest position it packaged, never reached that process; it "+
			"exits", "error", ended)
	}
	stop := func() { _ = s.channels.StopAtOnce(ctx) }
	if s.control != nil {
		s.control.Quiesce(ctx, stop)
	} else {
		stop()
	}
	err := errors.Join(s.listeners.DrainDelivery(ctx), s.listeners.DrainControl(ctx), <-s.served)
	s.logger.Info("handed over to the process taking this node over; exiting",
		"elapsed", s.clock.Since(begun).String(), "error", errors.Join(closed, ended))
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
