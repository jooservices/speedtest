// Package runloop composes measurement, scheduling, control and durable delivery.
package runloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	agentconfig "github.com/jooservices/speedtest/internal/agent/config"
	"github.com/jooservices/speedtest/internal/agent/control"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
	"github.com/jooservices/speedtest/internal/agent/report"
	"github.com/jooservices/speedtest/internal/agent/sched"
	"github.com/jooservices/speedtest/internal/agent/update"
	"github.com/jooservices/speedtest/internal/shared/agentid"
	"github.com/jooservices/speedtest/internal/shared/enginecap"
	"github.com/jooservices/speedtest/internal/shared/failureclass"
	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

// restartDelay lets the acknowledgement of an update command reach the center before the process exits.
var restartDelay = 3 * time.Second

// watchdogInterval is how often a freshly updated agent checks whether its confirmation window has passed.
var watchdogInterval = 5 * time.Second

type measurementConfig struct {
	engine          engine.Engine
	binding         netpath.Binding
	server          int64
	threads         int
	name            string
	serverSnapshots bool
}

// commandState is the journaled record of one accepted command. ConfigPending
// marks restored work that already used its one redelivery waiting for a
// trusted configuration.
type commandState struct {
	Ack           control.CommandAck `json:"ack"`
	Result        string             `json:"result"`
	ConfigPending bool               `json:"configPending,omitempty"`
}

// Loop owns one spool and the three workers. Close only after Run returns.
type Loop struct {
	Scheduler  *sched.Scheduler
	Controller *control.Controller
	// Updater decides on self-updates; its paths come from the environment.
	Updater       *update.Agent
	stop          atomic.Pointer[context.CancelFunc]
	spool         *report.Spool
	reporter      *report.Reporter
	rateLimits    *report.RateLimitGate
	logger        *slog.Logger
	center        string
	credential    string
	mu            sync.Mutex
	measurementMu sync.Mutex
	cfg           measurementConfig
	engineConfigs map[string]measurementConfig
	engineHeld    bool
	revision      string
	commands      map[string]commandState
	notify        chan struct{}
	fatal         chan error
}

// New validates bootstrap configuration before opening durable storage.
func New(cfg agentconfig.Config, center *url.URL, credential, version string, logger *slog.Logger, schedulerOptions ...sched.Option) (*Loop, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if !enginecap.Fleet(cfg.Engine) {
		err := errors.New("managed agents require ookla or librespeed; speedtestcli is local only")
		logger.Error(err.Error())
		return nil, err
	}
	runner, err := cfg.NewEngine()
	if err != nil {
		return nil, err
	}
	if center == nil {
		return nil, errors.New("center URL is required")
	}
	binding := netpath.Binding{Interface: cfg.NetworkInterface, SourceIP: cfg.SourceIP}
	if _, err = netpath.Resolve(binding); err != nil {
		return nil, err
	}
	if _, err = netpath.NewRunner(runner, center.String(), credential, binding); err != nil {
		return nil, err
	}
	spool, rateLimits, err := openRateLimitSpool(logger)
	if err != nil {
		return nil, err
	}
	threads := cfg.ParallelConnections
	if threads == 0 {
		threads = report.DefaultThreads
		if cfg.Engine == "librespeed" {
			ec, _ := engine.LibreSpeedConfigFromEnv()
			threads = ec.Concurrent
		}
	}
	l := &Loop{spool: spool, rateLimits: rateLimits, logger: logger, center: center.String(), credential: credential,
		cfg:      measurementConfig{engine: runner, binding: binding, server: cfg.ServerID, threads: threads, name: cfg.Engine},
		commands: make(map[string]commandState), notify: make(chan struct{}, 1), fatal: make(chan error, 1)}
	if err := l.restoreCommands(); err != nil {
		return nil, err
	}
	l.reporter = report.NewReporter(spool, &report.Client{BaseURL: center, Credential: credential}, report.WithLogger(logger), report.WithDeliveryObserver(l.delivered))
	l.Scheduler = sched.New(l, logger, schedulerOptions...)
	// Bootstrap values are not authority to run a provider. Wait for a
	// validated center schedule, including after a restart.
	l.Scheduler.SetSchedule(sched.Schedule{Interval: cfg.Interval})
	l.Controller = control.New(control.Client{BaseURL: center, Credential: credential, Agent: agentid.Current(version)}, l.Scheduler, control.WithLogger(logger))
	l.Controller.Engines = installedEngines
	l.Controller.ApplyConfig = l.applyConfig
	l.Controller.RunCommand = l.command
	l.Controller.CommandState = l.journaledCommand
	l.Controller.ListServers = l.listServers
	l.Controller.SlotEvidence = l.slotEvidence
	l.Updater = &update.Agent{Paths: update.DefaultPaths(), Version: version, Logger: logger, Restart: l.restartSoon}
	l.Controller.UpdateResult = l.Updater.Result
	l.Controller.HeartbeatOK = l.Updater.Confirm
	l.Controller.OfferUpdate = func(c control.AgentConfig) { l.Updater.Offer(c.AutoUpdate, c.Release) }
	l.Controller.UpdateAgent = l.updateAgent
	return l, nil
}

func openRateLimitSpool(logger *slog.Logger) (*report.Spool, *report.RateLimitGate, error) {
	sc, err := report.SpoolConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	backoff, err := report.RateLimitBackoffConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	spool, err := report.Open(sc, logger)
	if err != nil {
		return nil, nil, err
	}
	states, err := spool.RateLimitStates()
	if err != nil {
		_ = spool.Close()
		return nil, nil, err
	}
	gate := report.NewRateLimitGate(backoff, nil)
	gate.Restore(states)
	return spool, gate, nil
}

// Close releases the spool after all workers have joined.
func (l *Loop) Close() error { return l.spool.Close() }

type probeCloser interface{ CloseProbes() }

// closeEngineProbes runs after all workers join, or while applyConfig holds
// the loop mutex before replacing the old engine instances.
func (l *Loop) closeEngineProbes() {
	if c, ok := l.cfg.engine.(probeCloser); ok {
		c.CloseProbes()
	}
	for _, cfg := range l.engineConfigs {
		if c, ok := cfg.engine.(probeCloser); ok {
			c.CloseProbes()
		}
	}
}

// Serve runs the workers, cancels siblings on fatal storage/protocol errors,
// and joins every worker before returning. Transient delivery retries are owned
// by Reporter; cancellation leaves committed results for the next startup.
func (l *Loop) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l.stop.Store(&cancel)
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); l.watchUpdate(ctx) }()
	go func() { defer wg.Done(); _ = l.Scheduler.Run(ctx) }()
	go func() { defer wg.Done(); _ = l.Controller.Run(ctx) }()
	go func() { defer wg.Done(); l.deliver(ctx) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-l.fatal:
		cancel()
	}
	wg.Wait()
	// Worker shutdown is not complete until optional engine metadata probes
	// have been canceled and reaped.
	l.closeEngineProbes()
	if err == nil {
		select {
		case err = <-l.fatal:
		default:
		}
	}
	return err
}

// restartSoon stops the loop shortly, so the service manager starts the freshly installed version.
func (l *Loop) restartSoon() {
	time.AfterFunc(restartDelay, func() {
		if stop := l.stop.Load(); stop != nil {
			(*stop)()
		}
	})
}

// updateAgent serves the owner's update_agent command.
func (l *Loop) updateAgent(cmd control.Command, cfg control.AgentConfig) control.CommandAck {
	version := ""
	if cmd.Version != nil {
		version = *cmd.Version
	}
	if version != "" && version == l.Updater.Version {
		return control.CommandAck{Status: "succeeded", Phase: "already installed", Pct: 100}
	}
	if err := l.Updater.Command(version, cfg.Release); err != nil {
		msg := err.Error()
		return control.CommandAck{Status: "failed", Error: &msg}
	}
	return control.CommandAck{Status: "succeeded", Phase: "restarting to install", Pct: 100}
}

func (l *Loop) listServers(ctx context.Context, name string) ([]engine.ServerOption, error) {
	if !enginecap.Fleet(name) {
		return nil, errors.New("unsupported engine")
	}
	l.mu.Lock()
	cfg, configured := l.engineConfigs[name]
	if !configured {
		cfg = l.cfg
	}
	l.mu.Unlock()
	if !configured {
		cfg.name = name
		var err error
		cfg.engine, err = engine.NewConfigured(name, cfg.threads)
		if err != nil {
			return nil, err
		}
	}
	lister, ok := cfg.engine.(engine.ServerLister)
	if !ok {
		return nil, errors.New("engine does not support server discovery")
	}
	path, err := netpath.Resolve(cfg.binding)
	if err != nil {
		return nil, err
	}
	options := engine.Options{InterfaceName: path.Interface}
	if path.SourceIP != nil {
		options.SourceIP = path.SourceIP.String()
	}
	return lister.ListServers(ctx, options)
}

// serverFallbackRunner is the measurement path used by the pinned-server
// fallback. *netpath.Runner satisfies it; tests inject path resolution failures.
type serverFallbackRunner interface {
	Run(context.Context, engine.Options) (netpath.RunResult, error)
	ListServers(context.Context) ([]engine.ServerOption, error)
}

func runWithServerFallbackForEngine(ctx context.Context, runner serverFallbackRunner, serverID int64, timeout time.Duration, resolveServerID bool) (netpath.RunResult, error) {
	out, err := runner.Run(ctx, engine.Options{ServerID: serverID})
	if !retryAutomaticServer(ctx, err, serverID) {
		return out, err
	}
	var servers []engine.ServerOption
	if resolveServerID {
		servers, _ = runner.ListServers(ctx)
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	firstClass := firstAttemptClass(err)
	out, err = runner.Run(fallbackCtx, engine.Options{})
	// A fallback that failed network path resolution never started a second
	// engine measurement, so it carries no retry annotation and no
	// automatic-selection warning.
	if isNetworkPathError(err) {
		return out, err
	}
	out.RetryFrom = firstClass
	identifyFallbackServer(&out, servers)
	out.Warnings = append(out.Warnings, "Pinned server was unreachable; the engine selected a server automatically.")
	return out, err
}

func identifyFallbackServer(result *netpath.RunResult, servers []engine.ServerOption) {
	if result.Measurement.Server == nil || result.Measurement.Server.ID > 0 || result.Measurement.Server.Endpoint == "" {
		return
	}
	var match int64
	for _, server := range servers {
		if server.Endpoint != result.Measurement.Server.Endpoint {
			continue
		}
		if match != 0 {
			return
		}
		match = server.ID
	}
	result.Measurement.Server.ID = match
}

func retryAutomaticServer(ctx context.Context, err error, serverID int64) bool {
	if serverID < 1 || ctx.Err() != nil {
		return false
	}
	var runErr *engine.RunError
	if !errors.As(err, &runErr) {
		return false
	}
	return runErr.Class == engine.ServerUnavailable || runErr.Class == engine.NoRoute || runErr.Class == engine.Timeout
}

// watchUpdate makes a freshly installed version that cannot confirm itself exit with an error, which lets the
// privileged start step restore the previous binary.
func (l *Loop) watchUpdate(ctx context.Context) {
	t := time.NewTicker(watchdogInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if l.Updater.Expired() {
				l.fail(errors.New("the new version did not complete a heartbeat in time; exiting so the previous version is restored"))
				return
			}
		}
	}
}

func (l *Loop) fail(err error) {
	select {
	case l.fatal <- err:
	default:
	}
}
func (l *Loop) wake() {
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

func (l *Loop) deliver(ctx context.Context) {
	for {
		if err := l.reporter.Flush(ctx); err != nil {
			if ctx.Err() == nil {
				l.fail(errors.New("result delivery stopped; pending results retained"))
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-l.notify:
		}
	}
}

// Run executes one scheduled measurement.
func (l *Loop) Run(ctx context.Context) error { return l.measure(ctx, "") }

// RunCommand executes the scheduler's distinct manual request.
func (l *Loop) RunCommand(ctx context.Context, id string) error { return l.measure(ctx, id) }

func (l *Loop) measure(ctx context.Context, id string) error { return l.measureEngine(ctx, id, "") }

// RunEngine executes a scheduled engine on the scheduler single worker.
func (l *Loop) RunEngine(ctx context.Context, name string) error {
	return l.measureEngine(ctx, "", name)
}

func (l *Loop) measureEngine(ctx context.Context, id, name string) error {
	l.measurementMu.Lock()
	defer l.measurementMu.Unlock()
	cfg, engineName, start, err := l.admit(id, name)
	if !start {
		return err
	}
	return l.measureEngineLocked(ctx, id, cfg, engineName, nil)
}

func (l *Loop) measureEngineLocked(ctx context.Context, id string, cfg measurementConfig, engineName string, slot *slotevidence.Slot) error {
	runner, err := netpath.NewRunner(cfg.engine, l.center, l.credential, cfg.binding)
	if err != nil {
		l.fail(errors.New("invalid measurement coordinator"))
		return err
	}
	out, runErr := runWithServerFallbackForEngine(ctx, runner, cfg.server, engine.DefaultTimeout, engineName == "librespeed")
	diag, runErr := finishMeasurementRun(ctx, &out, runErr)
	res, err := report.FromEngine(out.Measurement, report.Options{IP: out.PublicIP, Threads: cfg.threads, Manual: id != ""})
	if err != nil {
		l.fail(errors.New("measurement could not be represented by reporting contract"))
		return err
	}
	applyMeasurementMetadata(&res, out, cfg)
	spooled, err := l.spoolSlotResult(engineName, id, res, slot)
	if err != nil {
		return err
	}
	l.logMeasurementDiagnostic(spooled, engineName, res.ID, out.RetryFrom, diag)
	return runErr
}

func (l *Loop) spoolMeasurementResult(engineName, id string, res report.Result) (bool, error) {
	var update *report.RateLimitStateUpdate
	var next *report.RateLimitState
	if res.Status == report.StatusFailed && l.rateLimits != nil {
		record, state := l.rateLimits.PlanFailure(engineName, res.FailureClass)
		if !record {
			l.logger.Info("rate-limited failure already recorded in backoff window", "engine", engineName, "class", failureclass.RateLimited)
			if id != "" {
				l.mu.Lock()
				l.deferRateLimited(id, engineName)
				l.mu.Unlock()
			}
			return false, nil
		}
		if state != nil {
			next = state
			update = &report.RateLimitStateUpdate{Engine: engineName, State: state}
		}
	} else if res.Status != report.StatusFailed && l.rateLimits != nil {
		update = &report.RateLimitStateUpdate{Engine: engineName}
	}
	if err := l.spoolResult(id, res, update); err != nil {
		return false, err
	}
	if next != nil {
		l.rateLimits.CommitFailure(engineName, *next)
	} else if res.Status != report.StatusFailed && l.rateLimits != nil {
		l.rateLimits.ObserveSuccess(engineName)
	}
	return true, nil
}

func (l *Loop) spoolResult(id string, res report.Result, update *report.RateLimitStateUpdate) error {
	// Enqueue is independent of cancellation: an interrupted test is still durable.
	l.mu.Lock()
	var state commandState
	if id != "" {
		state = l.commands[id]
		state.Result = res.ID
		state.Ack = control.CommandAck{Status: "running", Phase: "reporting", Pct: 80}
	}
	data, _ := json.Marshal(state)
	err := l.spool.AppendWithMetadata(res, id, data, update)
	if err != nil {
		l.mu.Unlock()
		l.fail(errors.New("result spool write failed"))
		return errors.New("result spool write failed")
	}
	if id != "" {
		l.commands[id] = state
	}
	l.mu.Unlock()
	l.logger.Info("result spooled", "id", res.ID, "status", res.Status, "failureClass", res.FailureClass)
	l.wake()
	return nil
}

// admit decides under l.mu whether a measurement may start. A held primary
// never falls back to the previous provider; a measurement already past this
// point completes and reports normally.
func (l *Loop) admit(id, name string) (measurementConfig, string, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.admitLocked(id, name)
}

func (l *Loop) admitLocked(id, name string) (measurementConfig, string, bool, error) {
	if l.engineHeld {
		l.holdMeasurement(id)
		return measurementConfig{}, "", false, nil
	}
	cfg, err := l.selectConfig(name)
	if err != nil {
		return cfg, "", false, err
	}
	engineName := cfg.name
	if engineName == "" {
		engineName = name
	}
	if l.rateLimits != nil && l.rateLimits.Blocked(engineName) {
		l.deferRateLimited(id, engineName)
		return cfg, engineName, false, nil
	}
	l.progress(id, "testing", 20)
	return cfg, engineName, true, nil
}

func (l *Loop) selectConfig(name string) (measurementConfig, error) {
	if name == "" {
		return l.cfg, nil
	}
	cfg, ok := l.engineConfigs[name]
	if !ok {
		return cfg, errors.New("engine schedule was removed")
	}
	return cfg, nil
}

func (l *Loop) holdMeasurement(id string) {
	if id == "" {
		l.logger.Warn("skipping scheduled test until the primary engine is available")
		return
	}
	detail := "Engine unavailable. Install its CLI or enable an installed engine under Node settings and save engine schedules."
	l.failCommandLocked(id, &detail, "engine unavailable")
}

func (l *Loop) deferRateLimited(id, engineName string) {
	if id == "" {
		l.logger.Info("skipping scheduled test during rate-limit backoff", "engine", engineName)
		return
	}
	deadline, _ := l.rateLimits.Deadline(engineName)
	message := fmt.Sprintf("Test deferred: %s provider rate-limit backoff is active until %s UTC", engineName, deadline.UTC().Format(time.RFC3339))
	l.failCommandLocked(id, &message, "rate limited")
}

// failCommandLocked journals a terminal failure once; l.mu must be held.
func (l *Loop) failCommandLocked(id string, detail *string, phase string) {
	state := l.commands[id]
	if terminal(state.Ack) {
		return
	}
	state.Ack = control.CommandAck{Status: "failed", Error: detail, Phase: phase, Pct: 100}
	data, _ := json.Marshal(state)
	if err := l.spool.SaveCommand(id, data); err != nil {
		l.fail(errors.New("command journal write failed"))
		return
	}
	l.commands[id] = state
}

func applyMeasurementMetadata(result *report.Result, out netpath.RunResult, cfg measurementConfig) {
	result.Engine = cfg.name
	result.Warnings = out.Warnings
	if !cfg.serverSnapshots {
		return
	}
	result.ServerSelectionKnown = true
	if cfg.server > 0 {
		pinnedServerID := cfg.server
		result.PinnedServerID = &pinnedServerID
	}
}

// progress is called with mu held. Engine CLIs expose final output only, so
// percentages describe lifecycle milestones rather than invented byte progress.
// progress journals forward-only progress so a redelivery after a restart never
// reports a lower percentage or reopens a terminal command; l.mu must be held.
func (l *Loop) progress(id, phase string, pct float64) {
	state := l.commands[id]
	if id == "" || terminal(state.Ack) || state.Ack.Pct > pct {
		return
	}
	state.Ack = control.CommandAck{Status: "running", Phase: phase, Pct: pct}
	data, _ := json.Marshal(state)
	if err := l.spool.SaveCommand(id, data); err != nil {
		l.fail(errors.New("command journal write failed"))
		return
	}
	l.commands[id] = state
}

func terminal(ack control.CommandAck) bool {
	return ack.Status == "succeeded" || ack.Status == "failed"
}

// journaledCommand reports an accepted command's durable state without
// scheduling work. Uncommitted work from before a restart is reported at its
// journaled progress until a trusted configuration lets a redelivery retry it.
// Such unowned work gets one untrusted redelivery to wait for a configuration
// and is failed durably on the next one, or at once while the primary engine
// is held, so it cannot occupy the manual slot forever.
func (l *Loop) journaledCommand(id string) (control.CommandAck, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if state, ok := l.commands[id]; ok {
		return state.Ack, true
	}
	if l.engineConfigs != nil {
		return control.CommandAck{}, false
	}
	state, restored, err := l.restoredCommand(id)
	if err != nil {
		return waitingCommandAck(0), true
	}
	if !restored {
		return state.Ack, false
	}
	if l.engineHeld || state.ConfigPending {
		return l.failRestoredLocked(id, state), true
	}
	return l.awaitConfigLocked(id, state), true
}

// awaitConfigLocked durably records that restored work used its one
// redelivery waiting for a trusted configuration and reports its journaled
// progress; a failed write changes nothing. l.mu must be held.
func (l *Loop) awaitConfigLocked(id string, state commandState) control.CommandAck {
	state.ConfigPending = true
	data, _ := json.Marshal(state)
	if err := l.spool.SaveCommand(id, data); err != nil {
		l.fail(errors.New("command journal write failed"))
	}
	return state.Ack
}

// failRestoredLocked journals a terminal failure for uncommitted work no
// worker in this process owns: engine unavailable while the primary engine is
// held, otherwise configuration unavailable. The failure is reported at 100%,
// so progress never regresses; if the journal write fails the journaled
// progress is reported unchanged. l.mu must be held.
func (l *Loop) failRestoredLocked(id string, state commandState) control.CommandAck {
	if l.engineHeld {
		l.holdMeasurement(id)
	} else {
		detail := "Configuration unavailable. No trusted configuration was received from the center; request a new test once the node configuration is valid."
		l.failCommandLocked(id, &detail, "configuration unavailable")
	}
	if owned, ok := l.commands[id]; ok {
		return owned.Ack
	}
	return state.Ack
}

// uncommitted reports journaled work that never stored a result.
func uncommitted(state commandState) bool {
	return state.Result == "" && state.Ack.Status == "running"
}

// restoredCommand returns uncommitted work journaled before a restart. Such
// commands are not claimed in l.commands, so this process never runs them
// twice; l.mu must be held.
func (l *Loop) restoredCommand(id string) (commandState, bool, error) {
	saved, err := l.spool.Commands()
	if err != nil {
		l.fail(errors.New("command journal read failed"))
		return commandState{}, false, err
	}
	var state commandState
	data, ok := saved[id]
	if !ok || json.Unmarshal(data, &state) != nil || !uncommitted(state) {
		return commandState{}, false, nil
	}
	return state, true, nil
}

// firstRunAck returns the first acknowledgement for a run. Restored work
// resumes at its journaled progress so a retry never reports a lower
// percentage; l.mu must be held.
func (l *Loop) firstRunAck(id string) (control.CommandAck, bool, error) {
	prior, restored, err := l.restoredCommand(id)
	if err != nil || !restored {
		return control.CommandAck{Status: "running", Phase: "queued", Pct: 0}, false, err
	}
	return prior.Ack, true, nil
}

func waitingCommandAck(pct float64) control.CommandAck {
	return control.CommandAck{Status: "running", Phase: "waiting", Pct: pct}
}

// evictTerminalLocked frees one terminal history entry when the history is
// full and reports whether the new command must wait; l.mu must be held.
func (l *Loop) evictTerminalLocked() (control.CommandAck, bool) {
	if len(l.commands) < 10000 {
		return control.CommandAck{}, false
	}
	for id, state := range l.commands {
		if state.Ack.Status == "running" {
			continue
		}
		if err := l.spool.DeleteCommand(id); err != nil {
			l.fail(err)
			return state.Ack, true
		}
		delete(l.commands, id)
		return control.CommandAck{}, false
	}
	return waitingCommandAck(0), true
}

func (l *Loop) command(_ context.Context, cmd control.Command) control.CommandAck {
	l.mu.Lock()
	defer l.mu.Unlock()
	if state, ok := l.commands[cmd.ID]; ok {
		return state.Ack
	}
	if ack, blocked := l.evictTerminalLocked(); blocked {
		return ack
	}
	ack, restored, err := l.firstRunAck(cmd.ID)
	if err != nil {
		return waitingCommandAck(0)
	}
	// The worker cannot read the record until the lock is released.
	state := commandState{Ack: ack}
	data, _ := json.Marshal(state)
	if err := l.spool.SaveCommand(cmd.ID, data); err != nil {
		l.fail(errors.New("command journal write failed"))
		return waitingCommandAck(ack.Pct)
	}
	if l.Scheduler.RequestRun(cmd.ID) {
		l.commands[cmd.ID] = state
	} else if !restored {
		if err := l.spool.DeleteCommand(cmd.ID); err != nil {
			l.fail(errors.New("command journal write failed"))
		}
	}
	return ack
}

func (l *Loop) delivered(res report.Result, accepted bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, state := range l.commands {
		if state.Result != res.ID {
			continue
		}
		ack := control.CommandAck{Status: "succeeded", Phase: "done", Pct: 100, ResultID: &res.ID}
		if !accepted {
			detail := "result rejected by center"
			ack.Status = "failed"
			ack.Error = &detail
			ack.ResultID = nil
		} else if res.Status == report.StatusFailed {
			ack.Status = "failed"
			ack.Error = res.Error
		}
		state.Ack = ack
		data, _ := json.Marshal(state)
		if err := l.spool.SaveCommand(id, data); err != nil {
			return errors.New("command journal write failed")
		}
		l.commands[id] = state
	}
	return nil
}

func (l *Loop) applyConfig(remote control.AgentConfig, schedule sched.Schedule) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg := l.cfg
	if remote.Engine != "" {
		cfg.name = remote.Engine
	}
	if remote.Threads != 0 {
		if remote.Threads < 1 || remote.Threads > 64 {
			return errors.New("invalid thread count")
		}
		cfg.threads = remote.Threads
	}
	if len(remote.Server) > 0 {
		if string(remote.Server) == "null" {
			return errors.New("invalid server pin")
		}
		if string(remote.Server) == `"auto"` {
			cfg.server = 0
		} else if json.Unmarshal(remote.Server, &cfg.server) != nil || cfg.server <= 0 {
			return errors.New("invalid server pin")
		}
	}
	if remote.Binding != nil {
		cfg.binding = netpath.Binding{Interface: remote.Binding.Interface}
		if remote.Binding.SourceIP != nil {
			cfg.binding.SourceIP = *remote.Binding.SourceIP
		}
	}
	cfg.serverSnapshots = remote.ServerSelectionSnapshots
	if _, err := netpath.Resolve(cfg.binding); err != nil {
		return fmt.Errorf("invalid binding: %w", err)
	}
	inputs, err := l.runnableSchedules(cfg.name, remote.Schedules, remote.InstalledEngines())
	if err != nil {
		return err
	}
	runner, err := engine.NewConfigured(cfg.name, cfg.threads)
	if err != nil {
		return err
	}
	cfg.engine = runner
	schedule.Revision = slotRevision(remote, inputs)
	configs, engineSchedules, err := configuredEngines(inputs, cfg, schedule)
	if err != nil {
		return err
	}
	l.closeEngineProbes()
	l.cfg = cfg
	l.revision = schedule.Revision
	l.engineConfigs = configs
	l.engineHeld = false
	l.Scheduler.SetSchedule(schedule)
	l.Scheduler.SetEngines(engineSchedules)
	return nil
}

func (l *Loop) restoreCommands() error {
	saved, err := l.spool.Commands()
	if err != nil {
		_ = l.spool.Close()
		return err
	}
	for id, data := range saved {
		var state commandState
		if json.Unmarshal(data, &state) != nil {
			_ = l.spool.Close()
			return errors.New("invalid command journal")
		}
		if uncommitted(state) {
			// The worker that accepted this command is gone. Keep the journal
			// entry unclaimed so a redelivery reports its progress and retries
			// it once a trusted configuration is accepted, or fails it durably
			// while the primary engine is held or after one untrusted redelivery.
			continue
		}
		l.commands[id] = state
	}
	return nil
}

func installedEngines() []string {
	names := []string{}
	for _, name := range enginecap.FleetNames() {
		if engine.Installed(name) {
			names = append(names, name)
		}
	}
	return names
}

// engineSnapshot prefers the controller's captured snapshot so filtering and the
// 304 cache agree; direct callers without one probe once here.
func engineSnapshot(captured []string) []string {
	if captured != nil {
		return captured
	}
	return installedEngines()
}

// The primary also handles manual tests, even when its timer is disabled.
func (l *Loop) runnableSchedules(primary string, inputs []control.ScheduleInput, captured []string) ([]control.ScheduleInput, error) {
	if !enginecap.Fleet(primary) {
		return nil, errors.New("unsupported fleet engine")
	}
	installed := engineSnapshot(captured)
	if !slices.Contains(installed, primary) {
		// Never substitute the previous provider for a missing primary.
		l.closeEngineProbes()
		l.engineConfigs = nil
		l.engineHeld = true
		l.revision = ""
		l.Scheduler.SetSchedule(sched.Schedule{})
		l.Scheduler.SetEngines(nil)
		return nil, control.ErrEngineUnavailable
	}
	available := make([]control.ScheduleInput, 0, len(inputs))
	for _, input := range inputs {
		if !enginecap.Fleet(input.Engine) {
			return nil, errors.New("invalid engine schedule")
		}
		if slices.Contains(installed, input.Engine) {
			available = append(available, input)
		} else if input.Enabled {
			l.logger.Warn("Secondary engine unavailable. Repair its CLI to resume this schedule.", "engine", input.Engine)
		}
	}
	return available, nil
}

func configuredEngines(inputs []control.ScheduleInput, cfg measurementConfig, schedule sched.Schedule) (map[string]measurementConfig, []sched.Schedule, error) {
	configs := map[string]measurementConfig{}
	var engineSchedules []sched.Schedule
	seen := map[string]bool{}
	for _, input := range inputs {
		if seen[input.Engine] || !enginecap.Fleet(input.Engine) {
			return nil, nil, errors.New("invalid engine schedule")
		}
		seen[input.Engine] = true
		next := cfg
		next.name = input.Engine
		if len(input.ServerID) > 0 {
			var err error
			next.server, err = configuredServer(input.ServerID)
			if err != nil {
				return nil, nil, err
			}
		} else if input.Engine != cfg.name {
			next.server = 0
		}
		var err error
		next.engine, err = engine.NewConfigured(next.name, next.threads)
		if err != nil {
			return nil, nil, err
		}
		sch := schedule
		sch.Engine, sch.Interval, sch.Offset, sch.Enabled = input.Engine, time.Duration(input.Interval)*time.Minute, time.Duration(input.Offset)*time.Minute, input.Enabled
		if err := sch.Validate(); err != nil {
			return nil, nil, err
		}
		configs[next.name] = next
		engineSchedules = append(engineSchedules, sch)
	}
	return configs, engineSchedules, nil
}

func configuredServer(raw json.RawMessage) (int64, error) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		if name == "auto" {
			return 0, nil
		}
		return 0, errors.New("invalid engine server selection")
	}
	var id int64
	if json.Unmarshal(raw, &id) != nil || id < 1 {
		return 0, errors.New("invalid engine server selection")
	}
	return id, nil
}
