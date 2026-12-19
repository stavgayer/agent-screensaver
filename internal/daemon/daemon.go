// Package daemon is the always-running service. It drains the spool, keeps
// the state, writes state.json for the screen saver, polls usage limits and
// asks for the attention sound.
package daemon

import (
	"context"
	"log"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"agent-screensaver/internal/agents"
	"agent-screensaver/internal/config"
	"agent-screensaver/internal/event"
	"agent-screensaver/internal/extensions"
	"agent-screensaver/internal/limits"
	"agent-screensaver/internal/nowplaying"
	"agent-screensaver/internal/paths"
	"agent-screensaver/internal/platform"
	"agent-screensaver/internal/power"
	"agent-screensaver/internal/spool"
	"agent-screensaver/internal/state"
	"agent-screensaver/internal/statefile"
	"agent-screensaver/internal/view"
)

const (
	// rewriteEveryMs refreshes generated_at_ms, so the saver can tell a live
	// daemon from a dead one even when nothing changed.
	rewriteEveryMs = 30_000
)

// tickInterval is how often Run calls Step. Polling the spool twice a second
// costs nothing measurable; switch to FSEvents only if profiling says so.
// It is a variable so tests can shorten it.
var tickInterval = 500 * time.Millisecond

// ShouldPlaySound is true on a rising edge: the condition was off before and
// is on now, while the saver is showing and the user wants the sound. The
// daemon uses it for a card that starts waiting for approval and for the
// battery warning.
func ShouldPlaySound(prevAttention, nowAttention, saverActive, soundEnabled bool) bool {
	return !prevAttention && nowAttention && saverActive && soundEnabled
}

// StepResult tells Run what to do after one step.
type StepResult struct {
	StateWritten bool
	PlaySound    bool
	PollSources  []string // sources whose limits are due now
	WriteErr     error    // the state file could not be written; Step retries
}

// fileStamp identifies a version of a file or folder by its modification time.
type fileStamp struct {
	modNs  int64
	exists bool
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modNs: info.ModTime().UnixNano(), exists: true}
}

// Daemon holds the state between steps. Step and SetLimits must be called
// from one goroutine, which is how Run uses them.
type Daemon struct {
	// Logf reports problems. It defaults to the standard logger (stderr).
	Logf func(format string, args ...any)
	// Cloner makes the aerial clones. Without one, no new clone is made.
	Cloner platform.FileCloner
	// Details reads card details from the sessions' files. Without one,
	// cards show only what the events carry.
	Details DetailsReader
	// DetailsRunner runs one details read away from the step. It defaults
	// to a new goroutine; tests pass one that runs it at once.
	DetailsRunner func(read func())
	// ContextSizes learns context window sizes from the status line.
	ContextSizes ContextLearner
	// Estimator keeps one source's limits live between exact readings.
	// Without one, limits change only when a reading arrives.
	Estimator LimitEstimator
	// LimitsProviders builds the limit providers of the installed agents.
	// When set, Run builds them again each time the agents or their
	// limits change, so a new agent is polled without a restart and a
	// removed one stops. Without it, Run keeps the providers it was given.
	LimitsProviders func(installed []agents.Agent) []limits.Provider
	// Music reads the song the music apps play, while the user has now
	// playing on. Without one, the file never shows a song.
	Music MusicReader
	// MusicRunner runs one music read away from the step. It defaults to a
	// new goroutine; tests pass one that runs it at once.
	MusicRunner func(read func())
	// Battery reads the battery. Without one, the file never shows it.
	Battery BatteryReader

	paths     paths.Paths
	state     state.State
	cfg       config.Config
	installed []extensions.Installed
	agents    []agents.Agent
	view      view.View

	configStamp, extensionsStamp, marksStamp fileStamp
	viewLoaded                               bool
	aerialClones                             []string
	aerialsSyncedMs                          int64

	attention    bool
	warned       bool // the last step had a battery warning
	saverActive  bool // written to the file for the saver (see StateFile.SaverActive)
	demo         demoRun
	demoShown    bool // the last step showed the scripted demo
	written      bool
	dirty        bool // a write failed or limits arrived; write on the next step
	lastWriteMs  int64
	pendingLimit []event.Event

	sources  []string
	lastPoll map[string]int64
	failed   map[string]bool // the last read of the source failed
	finished map[string]bool // source finished a task since its last poll

	detailsDue    map[cardKey]bool  // cards to read after this drain
	detailsReadMs map[cardKey]int64 // when each card was last read
	// detailsInFlight are the cards whose read runs now; detailsResults
	// brings each read back to the loop. It holds maxDetailReads, so a read
	// never waits to deliver.
	detailsInFlight map[cardKey]bool
	detailsResults  chan detailsResult

	track         *nowplaying.Track // the song the file shows, nil for none
	musicInFlight bool
	musicReadMs   int64
	musicReadOnce bool   // a read was started, so musicReadMs counts
	musicErr      string // the last read error, to log only changes
	musicResults  chan musicResult

	batteryReading  power.Reading // the last good read, zero when none
	batteryReadMs   int64
	batteryReadOnce bool          // a read was made, so batteryReadMs counts
	batteryErr      string        // the last read error, to log only changes
	power           *power.Status // what the file shows, nil when there is no battery

	restored       bool // the limits of the last run were read back
	estimatedOnce  bool
	estimateDue    bool // an exact reading arrived or the estimator catches up
	lastEstimateMs int64
	estimateErr    string // the last estimate problem, to log only changes
}

// New returns a daemon that keeps its files under p.
func New(p paths.Paths) *Daemon {
	return &Daemon{
		Logf:     log.Printf,
		paths:    p,
		lastPoll: map[string]int64{},
		failed:   map[string]bool{},
		finished: map[string]bool{},

		detailsDue:    map[cardKey]bool{},
		detailsReadMs: map[cardKey]int64{},

		DetailsRunner:   func(read func()) { go read() },
		detailsInFlight: map[cardKey]bool{},
		detailsResults:  make(chan detailsResult, maxDetailReads),

		MusicRunner:  func(read func()) { go read() },
		musicResults: make(chan musicResult, 1),
	}
}

// SetSources names the tools whose limits are polled.
func (d *Daemon) SetSources(sources ...string) {
	d.sources = slices.Clone(sources)
}

// SoundFile is the sound to play when Step asks for it.
func (d *Daemon) SoundFile() string { return d.cfg.SoundFile }

// SetLimits queues a provider reading; the next Step folds it into the state.
func (d *Daemon) SetLimits(source string, readings []event.LimitReading, nowMs int64) {
	d.failed[source] = false
	d.pendingLimit = append(d.pendingLimit, event.Event{
		V: event.Version, Source: source, Kind: event.KindLimits, AtMs: nowMs, Limits: readings,
	})
}

// SetReadFailed records that a read of source failed at nowMs. The next
// read is tried sooner than after a success, counted from the failure.
func (d *Daemon) SetReadFailed(source string, nowMs int64) {
	d.failed[source] = true
	d.lastPoll[source] = nowMs
}

// Step does one round of work: no goroutines, no sleeping, only file IO.
func (d *Daemon) Step(nowMs int64, saverActive bool) StepResult {
	if !d.restored {
		d.restoreLimits()
		d.restoreSources()
		d.restoreSessionNames()
		d.restored = true
	}
	// The config is read first: draining the spool needs its ignore list.
	changed := d.refreshView(nowMs)
	changed = d.applyPendingLimits() || changed
	changed = d.drainSpool(nowMs) || changed
	changed = d.estimateLimits(nowMs) || changed
	changed = d.readDueDetails(nowMs) || changed
	changed = d.readMusic(nowMs) || changed
	changed = d.tick(nowMs) || changed
	changed = saverActive != d.saverActive || changed
	d.saverActive = saverActive
	d.readBattery(nowMs)
	status := power.Evaluate(d.batteryReading, d.state.Cards)
	changed = !power.Same(status, d.power) || changed
	d.power = status

	realAttention := d.state.NeedsAttention()
	frame := d.demo.next(d.cfg, realAttention, saverActive, nowMs)
	playing := frame != nil
	// The sound follows the file the saver shows. Attention carries over
	// only within the demo or within the real state, so a real approval
	// that ends the demo plays the sound like any new approval.
	attention := realAttention
	if playing {
		attention = frame.needsAttention()
	}
	// The battery warning has its own edge, so an approval that arrives
	// during a warning still sounds. The warning sounds when it starts,
	// unless an approval is already calling the user: then it adds none.
	// It never sounds over the demo and never ends or blocks it.
	warns := d.batteryWarns()
	warnSound := !playing && ShouldPlaySound(d.warned || attention, warns, saverActive, d.cfg.Sound)
	result := StepResult{
		PlaySound:   ShouldPlaySound(d.attention && d.demoShown == playing, attention, saverActive, d.cfg.Sound) || warnSound,
		PollSources: d.duePolls(nowMs, saverActive),
	}
	d.warned = warns
	d.attention = attention

	// The demo scene moves with time, so it is written on every step.
	if playing || playing != d.demoShown || changed || d.dirty || !d.written || nowMs-d.lastWriteMs >= rewriteEveryMs {
		d.writeState(nowMs, frame, &result)
	}
	d.demoShown = playing
	return result
}

func (d *Daemon) applyPendingLimits() bool {
	for _, pending := range d.pendingLimit {
		if d.agentOff(pending.Source) {
			continue // a read that was running when the agent was turned off
		}
		d.state.Apply(pending)
	}
	changed := len(d.pendingLimit) > 0
	d.pendingLimit = nil
	return changed
}

func (d *Daemon) drainSpool(nowMs int64) bool {
	events := spool.Drain(d.paths.SpoolDir)
	for _, incoming := range events {
		// Every valid event proves the source's hooks work, even one that
		// is dropped below.
		d.state.NoteEvent(incoming.Source, incoming.AtMs)
		// An ignored project never makes or changes a card, so it can never
		// ask for approval or play the sound either. Nor can an agent that
		// the user turned off.
		if d.cfg.IgnoresProject(incoming.Project) || d.agentOff(incoming.Source) {
			continue
		}
		d.state.Apply(incoming)
		d.observeLimits(incoming)
		d.learnContextWindow(incoming)
		d.noteDetailsDue(incoming)
		if incoming.Kind == event.KindFinished && slices.Contains(d.sources, incoming.Source) {
			d.finished[incoming.Source] = true
		}
	}
	return len(events) > 0
}

// agentOff reports whether the agent writing this source is turned off.
func (d *Daemon) agentOff(source string) bool {
	agent, ok := agents.BySource(d.agents, source)
	return ok && d.cfg.AgentOff(agent.ID)
}

// refreshView resolves the view again when the config file or the
// extensions folder changed, or when the aerial clones changed. A folder's
// modification time changes when an extension is added or removed. The
// clones are synced on every re-read and every aerialSyncEveryMs, not on
// every tick.
func (d *Daemon) refreshView(nowMs int64) bool {
	configStamp, extensionsStamp, marksStamp := stampOf(d.paths.ConfigFile), stampOf(d.paths.ExtensionsDir), stampOf(d.paths.MarksDir)
	reread := !d.viewLoaded || configStamp != d.configStamp || extensionsStamp != d.extensionsStamp || marksStamp != d.marksStamp
	if reread {
		d.configStamp, d.extensionsStamp, d.marksStamp, d.viewLoaded = configStamp, extensionsStamp, marksStamp, true
		d.cfg = config.Load(d.paths.ConfigFile)
		d.installed = extensions.Scan(d.paths.ExtensionsDir)
		d.loadAgents()
	} else if nowMs-d.aerialsSyncedMs < aerialSyncEveryMs {
		return false
	}
	d.aerialsSyncedMs = nowMs
	wanted := wantedAerials(view.Background(d.cfg, d.installed), d.paths.Aerials)
	clones := syncAerialClones(wanted, d.paths.AerialClonesDir, d.Cloner, d.Logf)
	if !reread && slices.Equal(clones, d.aerialClones) {
		return false
	}
	d.aerialClones = clones
	d.view = view.Resolve(d.cfg, d.installed, clones)
	d.view.Agents = view.AgentViews(d.agents, d.paths.MarksDir)
	d.view.AgentOrder = view.AgentOrder(d.agents)
	return true
}

// loadAgents picks the agent extensions out of the installed ones.
func (d *Daemon) loadAgents() {
	loaded, err := agents.FromInstalled(d.installed, nil)
	if err != nil {
		d.Logf("agent extensions: %v", err)
	}
	d.agents = loaded
}

// tick ages the cards and reports whether that changed anything.
func (d *Daemon) tick(nowMs int64) bool {
	before := slices.Clone(d.state.Cards)
	d.state.Tick(nowMs)
	return !reflect.DeepEqual(before, d.state.Cards)
}

func (d *Daemon) duePolls(nowMs int64, saverActive bool) []string {
	var due []string
	for _, source := range d.sources {
		// Off means no activity at all for that agent: no provider read
		// (for Codex that is a process that asks OpenAI).
		if d.agentOff(source) {
			continue
		}
		var last *int64
		if polledAt, ok := d.lastPoll[source]; ok {
			last = &polledAt
		}
		if !limits.PollDue(last, d.failed[source], saverActive, d.finished[source], nowMs) {
			continue
		}
		// Marked now, so a slow read is not started again on every tick;
		// a failed read moves the mark to its end (SetReadFailed).
		d.lastPoll[source] = nowMs
		delete(d.finished, source)
		due = append(due, source)
	}
	return due
}

// writeState writes the state file. A demo frame replaces the cards, the
// limits, the song and the battery after Build, so privacy mode never masks
// the made-up text, and marks the file so a restart never restores them. The
// demo song shows only while now playing is on, like a real one. The battery
// is not private, so privacy mode keeps it.
func (d *Daemon) writeState(nowMs int64, frame *demoFrame, result *StepResult) {
	file := statefile.Build(d.state, d.view, d.track, nowMs)
	file.Power = d.power
	file.SaverActive = d.saverActive
	if frame != nil {
		file.Cards, file.Limits, file.Demo = frame.cards, frame.limits, true
		file.Power = frame.power
		file.NowPlaying = nil
		if d.cfg.NowPlaying {
			file.NowPlaying = &frame.track
		}
	}
	if err := statefile.WriteAtomic(d.paths.StateFile, file); err != nil {
		d.dirty = true
		result.WriteErr = err
		return
	}
	d.dirty, d.written, d.lastWriteMs = false, true, nowMs
	result.StateWritten = true
}

// Run steps the daemon until ctx is cancelled. Provider reads run in their
// own goroutines, one per provider at a time, and come back through a channel
// so only this goroutine touches the daemon.
func Run(ctx context.Context, d *Daemon, w platform.SaverWatcher, s platform.SoundPlayer, providers []limits.Provider) error {
	loop := newLoop(ctx, d, w, s, providers)
	if d.LimitsProviders == nil {
		d.Logf("limit providers: %v", d.sources)
	}
	loop.step()
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if d.Estimator != nil {
				if err := d.Estimator.Flush(); err != nil {
					d.Logf("save %s limits calibration: %v", d.Estimator.Source(), err)
				}
			}
			return nil
		case read := <-loop.results:
			loop.finishRead(read)
		case <-ticker.C:
			loop.step()
		}
	}
}

type readResult struct {
	source   string
	readings []event.LimitReading
	err      error
}

type loop struct {
	ctx       context.Context
	daemon    *Daemon
	watcher   platform.SaverWatcher
	sound     platform.SoundPlayer
	providers map[string]limits.Provider
	inFlight  map[string]bool
	results   chan readResult // buffered, so a read rarely waits for the loop
	// providersKey names the agents the providers were built for, when
	// the daemon builds them (LimitsProviders); "" before the first build.
	providersKey string
	saver        bool
	writeErr     string
	lastKind     map[string]readKind // per source, to log only changes
}

// readKind is the outcome of a provider read, for the change-only log.
type readKind string

const (
	readOK    readKind = "ok"
	readEmpty readKind = "empty"
	readError readKind = "error"
)

func kindOf(read readResult) readKind {
	switch {
	case read.err != nil:
		return readError
	case len(read.readings) == 0:
		return readEmpty
	default:
		return readOK
	}
}

// minResultsBuffer is the smallest results buffer; providers can be added
// while the loop runs.
const minResultsBuffer = 8

func newLoop(ctx context.Context, d *Daemon, w platform.SaverWatcher, s platform.SoundPlayer, providers []limits.Provider) *loop {
	l := &loop{
		ctx: ctx, daemon: d, watcher: w, sound: s,
		inFlight: map[string]bool{},
		lastKind: map[string]readKind{},
		results:  make(chan readResult, max(len(providers), minResultsBuffer)),
	}
	l.setProviders(providers)
	return l
}

// setProviders replaces the providers. A read still running for a removed
// one finishes, and its answer is used once.
func (l *loop) setProviders(providers []limits.Provider) {
	l.providers = make(map[string]limits.Provider, len(providers))
	sources := make([]string, 0, len(providers))
	for _, provider := range providers {
		l.providers[provider.Source()] = provider
		sources = append(sources, provider.Source())
	}
	l.daemon.SetSources(sources...)
}

// refreshProviders builds the providers again when the agents with a
// limits provider changed since the last build.
func (l *loop) refreshProviders() {
	if l.daemon.LimitsProviders == nil {
		return
	}
	key := limitsKey(l.daemon.agents)
	if key == l.providersKey {
		return
	}
	l.providersKey = key
	l.setProviders(l.daemon.LimitsProviders(slices.Clone(l.daemon.agents)))
	l.daemon.Logf("limit providers: %v", l.daemon.sources)
}

// limitsKey names each agent that declares limits, by id, source and
// provider. It is never "", so the first refresh always builds.
func limitsKey(installed []agents.Agent) string {
	var parts []string
	for _, agent := range installed {
		if agent.Limits != "" {
			parts = append(parts, agent.ID+"|"+agent.Source+"|"+string(agent.Limits))
		}
	}
	slices.Sort(parts)
	return "limits:" + strings.Join(parts, ",")
}

func (l *loop) step() {
	nowMs := time.Now().UnixMilli()
	active := l.watcher.Active()
	if active != l.saver {
		l.saver = active
		l.daemon.Logf("saver active: %t", active)
	}
	result := l.daemon.Step(nowMs, active)
	l.refreshProviders()
	l.reportWriteError(result.WriteErr)
	if result.PlaySound {
		if err := l.sound.Play(l.daemon.SoundFile()); err != nil {
			l.daemon.Logf("play sound: %v", err)
		}
	}
	for _, source := range result.PollSources {
		l.startRead(source)
	}
}

// reportWriteError logs a failure once, not on every retry.
func (l *loop) reportWriteError(err error) {
	message := ""
	if err != nil {
		message = err.Error()
	}
	if message != l.writeErr && message != "" {
		l.daemon.Logf("write state file: %s", message)
	}
	l.writeErr = message
}

func (l *loop) startRead(source string) {
	if l.inFlight[source] {
		return
	}
	provider, ok := l.providers[source]
	if !ok {
		return
	}
	l.inFlight[source] = true
	go func() {
		ctx, cancel := context.WithTimeout(l.ctx, limits.ReadTimeout)
		defer cancel()
		readings, err := provider.Read(ctx)
		l.results <- readResult{source: source, readings: readings, err: err}
	}()
}

// finishRead logs a failed or empty answer only when the outcome differs
// from the previous one of that source, so a tool that stays broken does not
// fill the log on every poll.
func (l *loop) finishRead(read readResult) {
	l.inFlight[read.source] = false
	kind := kindOf(read)
	changed := kind != l.lastKind[read.source]
	l.lastKind[read.source] = kind
	switch kind {
	case readError:
		// The previous limits stay on screen.
		if changed {
			l.daemon.Logf("read %s limits: %v", read.source, read.err)
		}
		l.daemon.SetReadFailed(read.source, time.Now().UnixMilli())
		return
	case readEmpty:
		if changed {
			l.daemon.Logf("read %s limits: no windows in the answer", read.source)
		}
	}
	l.daemon.SetLimits(read.source, read.readings, time.Now().UnixMilli())
}
