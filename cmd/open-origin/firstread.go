package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The first read of a channel's hls-pull inputs (ADR-0015, #1248, the lead's
// decisions 1 and 2 and O2 on that issue).
//
// A channel with an hls-pull input is admitted only once the first read of its
// origin has been applied: the source's segment duration where the document
// left it to the source, and the declared tracks maxBandwidth and the AUDIO
// groups select. Until then the hub holds it out as awaiting_first_read
// (config.ChannelConfig.AwaitingFirstRead).
//
// firstReads makes the read for each such channel, keeps what it found, and
// applies it at every load that builds a generation, the startup's, a SIGHUP's
// and a control transaction's alike, so a later reload does not load the
// channel unresolved again (review-1274 Q1 item 2). Applying is a second
// config.Load with one more layer, channels.<id>.segmentDuration, so every
// load-time check that reads d runs on the read value, and then the unselected
// tracks are dropped from the decoded channel, so its digest covers what it
// packages. A read is kept against the channel's pulled half as the document
// declares it, so an edit of that half reads the origin again.
//
// What a load finds is staged and committed only once its generation is the one
// the node runs (applied), so a transaction or a SIGHUP refused after its load
// neither ends a waiting channel's read nor changes the chain a read is checked
// against (B3 of #1284's review).
//
// A read that succeeds re-applies the generation the node runs, from the chain
// its load read, held in memory, under the control plane's lock (reapply, the
// user's B7): the config file is not read again, so an edit nobody applied does
// not land with it. A re-apply that is refused leaves the channel waiting, and
// its read is made and re-applied again until one is applied.
type firstReads struct {
	mu      sync.Mutex
	facts   map[api.ChannelID]firstRead
	running map[api.ChannelID]string  // the key each read in flight reads for
	wanted  map[api.ChannelID]pending // the channels the running generation holds out
	sources []config.Source           // the running generation's chain, held (config.Source.Held)
	staged  *staged                   // the last load's, until its generation is applied
	failed  map[api.ChannelID]failure // each read's last failure, until a read is kept (#1639)

	// Set by start; nil before it, when load applies facts and starts no read.
	ctx      context.Context
	logger   *slog.Logger
	refusals ingest.DoorReporter
	reapply  func()
}

// staged is what one load found, which applied commits once the node runs it.
type staged struct {
	cfg     *config.Config
	sources []config.Source
	wanted  map[api.ChannelID]pending
}

// pending is a channel the last load held out for its read, and its key.
type pending struct {
	key string
	ch  config.ChannelConfig
}

// firstRead is one channel's applied read and the key it was read for.
type firstRead struct {
	key  string
	read ingest.FirstRead
}

// failure is a read's last failure and the key it was read for.
type failure struct {
	key, sentence string
}

func newFirstReads() *firstReads {
	return &firstReads{
		facts: map[api.ChannelID]firstRead{}, running: map[api.ChannelID]string{}, wanted: map[api.ChannelID]pending{},
		failed: map[api.ChannelID]failure{},
	}
}

// failure is the last failure of the read the running generation holds id out
// for, its error without the refusal's "ingest: hls-pull refused" prefix, or ""
// while none is held: /api/streams' reason carries it (#1639).
func (f *firstReads) failure(id api.ChannelID) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if failed, held := f.failed[id]; held && f.wanted[id].key == failed.key {
		return failed.sentence
	}
	return ""
}

// start lets applied begin reads, for the life of ctx. reapply re-applies the
// running generation through load under the control plane's lock, and returns
// once it is applied or refused.
func (f *firstReads) start(ctx context.Context, logger *slog.Logger, refusals ingest.DoorReporter, reapply func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctx, f.logger, f.refusals, f.reapply = ctx, logger, refusals, reapply
	f.kick()
}

// applied commits what the load of cfg staged, now that cfg is the generation
// the node runs: the channels it holds out, whose reads begin, and its chain. A
// read kept for a channel the generation no longer has is forgotten, so one
// removed and declared again reads its origin again (N8). A cfg no load staged,
// or a refused load's, changes nothing.
func (f *firstReads) applied(cfg *config.Config) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.staged == nil || f.staged.cfg != cfg {
		return
	}
	f.sources, f.wanted, f.staged = f.staged.sources, f.staged.wanted, nil
	for id := range f.facts {
		if _, declared := cfg.Channels[id]; !declared {
			delete(f.facts, id)
		}
	}
	f.kick()
}

// held is the running generation's chain as its load read it.
func (f *firstReads) held() []config.Source {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sources)
}

// waiting is whether the running generation still holds id out for a read
// under key.
func (f *firstReads) waiting(id api.ChannelID, key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wanted[id].key == key
}

// kick begins a read for every channel the running generation holds out that
// has none in flight under its key. Called with mu held.
func (f *firstReads) kick() {
	if f.ctx == nil {
		return
	}
	for id, waiting := range f.wanted {
		if f.running[id] != waiting.key {
			f.running[id] = waiting.key
			go f.run(id, waiting.key, waiting.ch)
		}
	}
}

// pulledKey is the half of a channel a first read depends on, as the document
// declares it: its anchor, its written d, its window (which bounds a
// playlist's segments) and its hls-pull inputs whole.
func pulledKey(c config.ChannelConfig) string {
	pulled := map[string]config.Input{}
	for name, input := range c.Inputs {
		if input.Address.Transport == ingest.TransportHLSPull {
			pulled[name] = input
		}
	}
	key, _ := json.Marshal(struct {
		Anchor  string
		D       config.Duration
		Window  config.Duration
		Inputs  map[string]config.Input
		Unknown bool
	}{c.AnchorSource, c.SegmentDuration, c.Window, pulled, c.SegmentDurationUnresolved()})
	return string(key)
}

// layer is the d a read writes, for the channels whose document left it to
// the source.
func layer(writes map[api.ChannelID]time.Duration) config.Source {
	channels := map[string]any{}
	for id, d := range writes {
		channels[string(id)] = map[string]any{"segmentDuration": d.String()}
	}
	return config.FromFields("first read", map[string]any{"channels": channels})
}

// load is config.Load with every kept read applied. What the generation still
// waits for is staged, for applied to commit once the node runs it.
func (f *firstReads) load(sources ...config.Source) (*config.Config, error) {
	return f.resolve(true, sources...)
}

// check is load for the dry run (#1635): the kept reads applied, and nothing
// staged, since the dry run's candidate is never applied, and a stage of its own
// would replace a transaction's between its load and its commit.
func (f *firstReads) check(sources ...config.Source) (*config.Config, error) {
	return f.resolve(false, sources...)
}

// resolve is load, staging what it found only when stage says so.
func (f *firstReads) resolve(stage bool, sources ...config.Source) (*config.Config, error) {
	held := make([]config.Source, len(sources))
	for i, source := range sources {
		held[i] = source.Held()
	}
	sources = held
	cfg, err := config.Load(sources...)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	apply := map[api.ChannelID]firstRead{}
	writes := map[api.ChannelID]time.Duration{}
	waiting := map[api.ChannelID]config.ChannelConfig{}
	for id, ch := range cfg.Channels {
		if !ch.AwaitingFirstRead() {
			continue
		}
		key := pulledKey(ch)
		if fact, kept := f.facts[id]; kept && fact.key == key {
			apply[id] = fact
			if ch.SegmentDurationUnresolved() {
				writes[id] = fact.read.SegmentDuration
			}
			continue
		}
		waiting[id] = ch
	}
	if len(writes) > 0 {
		if cfg, err = config.Load(append(slices.Clone(sources), layer(writes))...); err != nil {
			return nil, err
		}
	}
	for id, fact := range apply {
		cfg.Channels[id] = selected(cfg.Channels[id], fact.read)
	}

	if !stage {
		return cfg, nil
	}
	wanted := map[api.ChannelID]pending{}
	for id, ch := range waiting {
		wanted[id] = pending{key: pulledKey(ch), ch: ch}
	}
	f.staged = &staged{cfg: cfg, sources: sources, wanted: wanted}
	return cfg, nil
}

// selected is a channel with its first read applied: each hls-pull input keeps
// the declared tracks the read selected, in declared order, and the channel
// carries the longest source segment the read found, which its silence
// threshold is sized by (#1285), whether or not d was the source's to give.
func selected(ch config.ChannelConfig, read ingest.FirstRead) config.ChannelConfig {
	inputs := make(map[string]config.Input, len(ch.Inputs))
	for name, input := range ch.Inputs {
		if picked, pulled := read.Selected[name]; pulled {
			input.Tracks = slices.DeleteFunc(slices.Clone(input.Tracks), func(track config.Track) bool {
				return !slices.Contains(picked, api.TrackID(track.Name))
			})
		}
		inputs[name] = input
	}
	ch.Inputs, ch.FirstRead = inputs, true
	ch.SourceSegmentDuration = config.Duration(read.LongestSegment)
	return ch
}

// run reads one channel's origin until a read applies or the channel is no
// longer waiting for one under this key.
func (f *firstReads) run(id api.ChannelID, key string, ch config.ChannelConfig) {
	f.mu.Lock()
	ctx, logger, refusals, reapply := f.ctx, f.logger, f.refusals, f.reapply
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		if f.running[id] == key {
			delete(f.running, id)
		}
		if f.failed[id].key == key {
			delete(f.failed, id)
		}
		f.mu.Unlock()
	}()

	said, saidAt := "", time.Time{}
	for f.waiting(id, key) && ctx.Err() == nil {
		read, err := ingest.ReadFirst(ctx, channel.InputSpecs(ch), ch.SegmentDuration.Duration(), timing.SystemClock{})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = f.keep(id, key, ch, read)
		}
		if err == nil {
			logger.Info("the first read of an hls-pull channel resolved it; reloading to start it",
				"channel", id, "segmentDuration", read.SegmentDuration, "selected", read.Selected)
			// Applied, the channel is no longer waiting. Refused, it still
			// is: the read is kept, and made and re-applied again below.
			reapply()
			if !f.waiting(id, key) {
				return
			}
		} else {
			if reason, refused := ingest.RefusedReason(err); refused && refusals != nil {
				refusals.DoorRefused(ingest.TransportHLSPull, reason)
			}
			// A read of a key the generation no longer holds the channel out
			// for leaves the current key's failure as it is.
			f.mu.Lock()
			if f.wanted[id].key == key {
				f.failed[id] = failure{key: key,
					sentence: strings.TrimPrefix(err.Error(), "ingest: "+ingest.TransportHLSPull+" refused ")}
			}
			f.mu.Unlock()
			// Once per cause, and a minute apart while it lasts: a dead origin
			// is read again every second.
			if now := time.Now(); err.Error() != said || now.Sub(saidAt) >= time.Minute {
				said, saidAt = err.Error(), now
				logger.Warn("the first read of an hls-pull channel failed; the channel waits as "+
					"awaiting_first_read and the read is retried", "channel", id, "error", err)
			}
		}
		wait := ingest.RetryFirstRead(read, err)
		if read.SegmentDuration > 0 && read.Target > 0 {
			// A whole read that keep or the re-apply refused is paced as the
			// read's own refusals are, at T/2 (N9).
			wait = read.Target / 2
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// keep checks a read against the running generation's chain, and keeps it: a
// d the loader would refuse for this channel (its frame rate, its window) is
// refused here, so a kept read can never make a later load fail, and so is a
// selection that leaves a standby part of its actives' video set (B2).
func (f *firstReads) keep(id api.ChannelID, key string, ch config.ChannelConfig, read ingest.FirstRead) error {
	if err := selected(ch, read).CheckSelection(string(id)); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ch.SegmentDurationUnresolved() {
		if _, err := config.Load(append(slices.Clone(f.sources),
			layer(map[api.ChannelID]time.Duration{id: read.SegmentDuration}))...); err != nil {
			return err
		}
	}
	f.facts[id] = firstRead{key: key, read: read}
	if f.failed[id].key == key {
		delete(f.failed, id)
	}
	return nil
}
