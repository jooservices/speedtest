// Package control runs the agent's control loop: a heartbeat every interval,
// conditional configuration sync (ETag) applied to the scheduler without
// restart, and polling/acknowledging control commands. When the center is
// unreachable the loop keeps the last known schedule and only logs.
package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/sched"
	"github.com/jooservices/speedtest/internal/shared/enginecap"
	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

// ErrEngineUnavailable holds measurements until the requested CLI is installed
// or the owner explicitly selects an installed engine.
var ErrEngineUnavailable = errors.New("engine unavailable")

// HeartbeatInterval is how often the agent heartbeats, syncs its configuration
// and polls commands.
const HeartbeatInterval = 30 * time.Second

// CommandPollInterval is how often the agent asks for configuration changes and commands. It is shorter than the
// heartbeat so that a manual "Run test" starts within seconds instead of up to half a minute; the requests are a
// conditional GET (304 when nothing changed) and one small list, so the cost is negligible.
const CommandPollInterval = 5 * time.Second

// Scheduler is the control loop's view of the local scheduler. It applies new
// schedules without restart and exposes the last test time for heartbeats.
type Scheduler interface {
	SetSchedule(sched.Schedule)
	Pause()
	Resume()
	ClearPause()
	RunNow()
	LastRun() time.Time
}

// Controller drives the client and scheduler on a fixed cadence.
type Controller struct {
	Client    Client
	Scheduler Scheduler
	Logger    *slog.Logger

	// SlotEvidence supplies heartbeat evidence and an ack to run only after the heartbeat succeeds.
	SlotEvidence func() (*slotevidence.Heartbeat, func())

	// ApplyConfig atomically applies measurement settings and schedule when composed.
	ApplyConfig func(AgentConfig, sched.Schedule) error
	// RunCommand returns current asynchronous run_now progress on redelivery.
	RunCommand func(context.Context, Command) CommandAck
	// CommandState reports the durable state of an accepted run_now without starting work.
	CommandState func(string) (CommandAck, bool)
	// UpdateResult supplies the latest self-update outcome for the heartbeat.
	UpdateResult func() *UpdateResult
	// HeartbeatOK is called after each successful heartbeat; a freshly updated agent uses it to confirm itself.
	HeartbeatOK func()
	Engines     func() []string
	// OfferUpdate is called with the latest configuration so the agent can start a self-update.
	OfferUpdate func(AgentConfig)
	// UpdateAgent handles an owner's update_agent command against the freshly fetched configuration.
	UpdateAgent func(Command, AgentConfig) CommandAck
	// ListServers discovers one engine's selectable servers when the owner asks.
	ListServers func(context.Context, string) ([]engine.ServerOption, error)
	interval    time.Duration
	poll        time.Duration
	now         func() time.Time
	startedAt   time.Time

	etag          string
	lastConfig    AgentConfig
	haveConfig    bool
	engineBlocked bool
	installed     []string
	commands      *commandStore
}

// Option customizes a Controller created by New.
type Option func(*Controller)

// WithPollInterval replaces the configuration and command poll cadence, for tests.
func WithPollInterval(d time.Duration) Option { return func(c *Controller) { c.poll = d } }

// pollEvery is the poll cadence: the short production default when the heartbeat runs at its default, otherwise
// the heartbeat interval itself (tests that shorten the heartbeat keep one pass per interval).
func (c *Controller) pollEvery() time.Duration {
	if c.poll > 0 {
		return c.poll
	}
	if c.interval == HeartbeatInterval {
		return CommandPollInterval
	}
	return c.interval
}

// WithInterval replaces the heartbeat/poll cadence, for tests.
func WithInterval(d time.Duration) Option { return func(c *Controller) { c.interval = d } }

// WithNow replaces the uptime clock, for tests.
func WithNow(fn func() time.Time) Option { return func(c *Controller) { c.now = fn } }

// WithLogger replaces the default logger.
func WithLogger(l *slog.Logger) Option { return func(c *Controller) { c.Logger = l } }

// New builds a Controller. The client carries the center address, credential
// and agent identity; the scheduler receives configuration and commands.
func New(client Client, scheduler Scheduler, opts ...Option) *Controller {
	c := &Controller{
		Client:    client,
		Scheduler: scheduler,
		interval:  HeartbeatInterval,
		now:       time.Now,
		commands:  newCommandStore(),
	}
	for _, o := range opts {
		o(c)
	}
	c.startedAt = c.now()
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	return c
}

// Run executes one control pass immediately, then repeats it every interval
// until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) error {
	// Slow config requests or acknowledgement retries must not hold up liveness.
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(c.pollEvery())
		defer t.Stop()
		for {
			c.syncConfig(ctx)
			c.pollCommands(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		c.heartbeat(ctx)
		select {
		case <-ctx.Done():
			<-done
			return nil
		case <-t.C:
		}
	}
}

// Once performs a single control pass: heartbeat, configuration sync and
// command polling. Individual failures are logged, never fatal, so the loop
// keeps the last known schedule when the center is unreachable.
func (c *Controller) Once(ctx context.Context) {
	c.heartbeat(ctx)
	c.syncConfig(ctx)
	c.pollCommands(ctx)
}

func (c *Controller) heartbeat(ctx context.Context) {
	uptime := int64(c.now().Sub(c.startedAt).Seconds())
	var lastTest *string
	if t := c.Scheduler.LastRun(); !t.IsZero() {
		s := t.UTC().Format(time.RFC3339)
		lastTest = &s
	}
	hb := Heartbeat{Agent: c.Client.Agent, Uptime: uptime, LastTest: lastTest}
	if c.Engines != nil {
		engines := c.Engines()
		hb.Engines = &engines
	}
	if c.UpdateResult != nil {
		hb.UpdateResult = c.UpdateResult()
	}
	var ackSkips func()
	if c.SlotEvidence != nil {
		hb.SlotEvidence, ackSkips = c.SlotEvidence()
	}
	err := c.Client.Heartbeat(ctx, hb)
	if err != nil {
		if ctx.Err() == nil {
			c.Logger.Warn("heartbeat failed", "error", err.Error())
		}
		return
	}
	if ackSkips != nil {
		ackSkips()
	}
	if c.HeartbeatOK != nil {
		c.HeartbeatOK()
	}
}

func (c *Controller) syncConfig(ctx context.Context) {
	cfg, etag, notModified, err := c.Client.Config(ctx, c.etag)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		message := "config sync failed; keeping last known schedule"
		if !c.haveConfig {
			message = "config sync failed; waiting for the first valid center schedule. Check center connectivity and agent enrollment."
		}
		c.Logger.Warn(message, "error", err.Error())
		return
	}
	// A repaired or removed CLI can change local availability while the
	// center schedule and its ETag stay identical.
	if notModified && c.haveConfig && c.Engines != nil && !slices.Equal(c.installed, c.Engines()) {
		cfg, etag, notModified = c.lastConfig, c.etag, false
	}
	if notModified {
		if c.OfferUpdate != nil && c.haveConfig {
			c.OfferUpdate(c.lastConfig)
		}
		return
	}
	sch, err := cfg.schedule()
	if err != nil {
		c.Logger.Error("invalid schedule from center; keeping last known schedule", "error", err.Error())
		return
	}
	if err := c.acceptConfig(cfg, sch, etag); err != nil {
		if !errors.Is(err, ErrEngineUnavailable) {
			c.Logger.Error("invalid effective configuration; retaining previous configuration")
		}
		return
	}
	if c.OfferUpdate != nil {
		c.OfferUpdate(cfg)
	}
}

func (c *Controller) pollCommands(ctx context.Context) {
	cmds, err := c.Client.PollCommands(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		c.Logger.Warn("command poll failed", "error", err.Error())
		return
	}
	for i := range cmds {
		c.handleCommand(ctx, cmds[i])
	}
}

// handleCommand executes a command exactly once and acknowledges it terminally.
// Redelivered commands whose id is already known are not re-executed, only
// re-acknowledged.
func (c *Controller) handleCommand(ctx context.Context, cmd Command) {
	if c.reack(ctx, cmd.ID) || c.runAsync(ctx, cmd) {
		return
	}
	if !c.commands.makeRoom() {
		c.Logger.Warn("command history full of unacknowledged commands; deferring command", "id", cmd.ID)
		return
	}
	ack := c.execute(ctx, cmd)
	c.commands.put(cmd.ID, ack)
	c.Logger.Info("command executed", "id", cmd.ID, "type", cmd.Type, "status", ack.Status)
	if err := c.Client.Ack(ctx, cmd.ID, ack); err != nil {
		c.Logger.Warn("command ack failed", "id", cmd.ID, "error", err.Error())
		return
	}
	c.commands.markAcked(cmd.ID)
}

func (c *Controller) canMeasure() bool { return c.ApplyConfig == nil || c.haveConfig }

// reack re-acknowledges a command this controller already executed.
func (c *Controller) reack(ctx context.Context, id string) bool {
	rec, ok := c.commands.get(id)
	if !ok {
		return false
	}
	if !rec.acked {
		if err := c.Client.Ack(ctx, id, rec.ack); err != nil {
			c.Logger.Warn("command ack failed", "id", id, "error", err.Error())
			return true
		}
		c.commands.markAcked(id)
	}
	return true
}

// runAsync acknowledges run_now from the agent journal first, so a redelivery
// after a restart or a lost CLI reports durable progress or the terminal
// outcome without regression. New work starts only under a trusted configuration.
func (c *Controller) runAsync(ctx context.Context, cmd Command) bool {
	if cmd.Type != "run_now" || c.RunCommand == nil {
		return false
	}
	ack, known := c.journaled(cmd.ID)
	if !known {
		if !c.canMeasure() {
			return false
		}
		ack = c.RunCommand(ctx, cmd)
	}
	if err := c.Client.Ack(ctx, cmd.ID, ack); err != nil {
		c.Logger.Warn("command ack failed", "id", cmd.ID)
	}
	return true
}

func (c *Controller) journaled(id string) (CommandAck, bool) {
	if c.CommandState == nil {
		return CommandAck{}, false
	}
	return c.CommandState(id)
}

// holdCommand refuses measurement commands without a trusted configuration.
// A resume still clears the local pause latch so the center's persisted state
// applies once the engine is repaired; the held schedule is empty, so nothing
// runs until a valid configuration is accepted.
func (c *Controller) holdCommand(cmd Command) (CommandAck, bool) {
	if c.canMeasure() {
		return CommandAck{}, false
	}
	switch cmd.Type {
	case "resume":
		c.Scheduler.ClearPause()
	case "run_now":
	default:
		return CommandAck{}, false
	}
	return invalidScheduleAck(), true
}

func invalidScheduleAck() CommandAck {
	return CommandAck{Status: "failed", Error: strPtr("No valid engine schedule. Check the installed CLI and save the node schedule.")}
}

// execute applies a command and returns its terminal acknowledgement.
func (c *Controller) execute(ctx context.Context, cmd Command) CommandAck {
	if ack, held := c.holdCommand(cmd); held {
		return ack
	}
	switch cmd.Type {
	case "run_now":
		c.Scheduler.RunNow()
		return CommandAck{Status: "succeeded", Phase: "done", Pct: 100}
	case "pause":
		c.Scheduler.Pause()
		return CommandAck{Status: "succeeded", Phase: "done", Pct: 100}
	case "resume":
		c.Scheduler.Resume()
		return CommandAck{Status: "succeeded", Phase: "done", Pct: 100}
	case "update_config":
		return c.updateConfig(ctx)
	case "update_agent":
		return c.selfUpdate(ctx, cmd)
	case "list_servers":
		return c.listServers(ctx, cmd.Engine)
	default:
		return CommandAck{Status: "failed", Error: strPtr("unsupported command: " + cmd.Type)}
	}
}

func (c *Controller) listServers(ctx context.Context, name string) CommandAck {
	if !enginecap.Fleet(name) || c.ListServers == nil {
		return CommandAck{Status: "failed", Error: strPtr("server discovery is unavailable for this engine")}
	}
	servers, err := c.ListServers(ctx, name)
	if err != nil {
		return CommandAck{Status: "failed", Error: strPtr("could not retrieve the engine server list")}
	}
	return CommandAck{Status: "succeeded", Phase: "done", Pct: 100, Servers: &servers}
}

// updateConfig forces a fresh configuration fetch and applies it.
func (c *Controller) selfUpdate(ctx context.Context, cmd Command) CommandAck {
	if c.UpdateAgent == nil {
		return CommandAck{Status: "failed", Error: strPtr("self-update is not available on this agent")}
	}
	cfg, _, _, err := c.Client.Config(ctx, "")
	if err != nil {
		return CommandAck{Status: "failed", Error: strPtr("could not read the advertised release")}
	}
	return c.UpdateAgent(cmd, cfg)
}

func (c *Controller) updateConfig(ctx context.Context) CommandAck {
	cfg, etag, _, err := c.Client.Config(ctx, "")
	if err != nil {
		return CommandAck{Status: "failed", Error: strPtr(err.Error())}
	}
	sch, err := cfg.schedule()
	if err != nil {
		return CommandAck{Status: "failed", Error: strPtr(err.Error())}
	}
	if err := c.acceptConfig(cfg, sch, etag); err != nil {
		if errors.Is(err, ErrEngineUnavailable) {
			return invalidScheduleAck()
		}
		return CommandAck{Status: "failed", Error: strPtr("invalid effective configuration")}
	}
	return CommandAck{Status: "succeeded", Phase: "done", Pct: 100}
}

func (c *Controller) acceptConfig(cfg AgentConfig, sch sched.Schedule, etag string) error {
	// Snapshot before applying so a CLI change during apply differs on the next 304,
	// and filter with that same snapshot so the cached set matches what was applied.
	installed := c.engineSnapshot()
	if c.ApplyConfig != nil {
		applied := cfg
		applied.installed = installed
		if err := c.ApplyConfig(applied, sch); err != nil {
			if errors.Is(err, ErrEngineUnavailable) {
				if !c.engineBlocked {
					c.Logger.Error("Engine unavailable. Install its CLI or enable an installed engine under Node settings and save engine schedules.")
				}
				c.engineBlocked, c.haveConfig, c.etag = true, false, ""
			}
			return err
		}
	} else {
		c.Scheduler.SetSchedule(sch)
	}
	c.installed = installed
	c.lastConfig, c.haveConfig, c.etag, c.engineBlocked = cfg, true, etag, false
	return nil
}

// engineSnapshot probes installed engines once. Nil means no probe is wired;
// a wired probe that finds nothing yields an empty, non-nil snapshot.
func (c *Controller) engineSnapshot() []string {
	if c.Engines == nil {
		return nil
	}
	if installed := c.Engines(); installed != nil {
		return installed
	}
	return []string{}
}

// schedule converts the center configuration into the local schedule, honoring
// the interval, offset, enabled flag and quiet hours.
func (c AgentConfig) schedule() (sched.Schedule, error) {
	if c.Schedule.Interval < 5 || c.Schedule.Interval > 1440 {
		return sched.Schedule{}, fmt.Errorf("interval must be between 5 and 1440 minutes")
	}
	if c.Schedule.Offset < 0 || c.Schedule.Offset >= c.Schedule.Interval {
		return sched.Schedule{}, fmt.Errorf("offset must be >= 0 and < interval")
	}
	interval := time.Duration(c.Schedule.Interval) * time.Minute
	offset := time.Duration(c.Schedule.Offset) * time.Minute

	loc := time.UTC
	if c.Quiet.Timezone != "" {
		loaded, err := time.LoadLocation(c.Quiet.Timezone)
		if err != nil {
			return sched.Schedule{}, fmt.Errorf("invalid timezone %q: %w", c.Quiet.Timezone, err)
		}
		loc = loaded
	}

	sch := sched.Schedule{
		Interval: interval,
		Offset:   offset,
		Enabled:  c.Schedule.Enabled,
		Quiet: sched.QuietHours{
			Start: c.Quiet.QuietStart,
			End:   c.Quiet.QuietEnd,
			Loc:   loc,
		},
	}
	if err := sch.Validate(); err != nil {
		return sched.Schedule{}, err
	}
	return sch, nil
}

func strPtr(s string) *string { return &s }

// commandRecord is the acknowledgement to (re)send for a processed command.
type commandRecord struct {
	ack   CommandAck
	acked bool
}

// commandStore bounds processed IDs. Only terminally acknowledged entries may
// be evicted: an acknowledgement failure must never allow run_now to execute
// again. When all entries are unacknowledged, new commands remain at the center.
type commandStore struct {
	mu    sync.Mutex
	order []string
	store map[string]*commandRecord
	max   int
}

func newCommandStore() *commandStore {
	return &commandStore{store: make(map[string]*commandRecord), max: 10000}
}

func (s *commandStore) get(id string) (*commandRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.store[id]
	return r, ok
}

// put records a command only once; a later put for the same id is a no-op, so a
// command is never executed twice even if its acknowledgement failed.
func (s *commandStore) put(id string, ack CommandAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.store[id]; ok {
		return
	}
	s.store[id] = &commandRecord{ack: ack}
	s.order = append(s.order, id)

}

func (s *commandStore) markAcked(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.store[id]; ok {
		r.acked = true
	}
}

// makeRoom evicts an acknowledged record if the bounded history is full.
func (s *commandStore) makeRoom() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) < s.max {
		return true
	}
	for i, id := range s.order {
		if s.store[id].acked {
			delete(s.store, id)
			s.order = append(s.order[:i], s.order[i+1:]...)
			return true
		}
	}
	return false
}
