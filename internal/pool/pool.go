package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/hostid"
	"github.com/novr/utsusemi/internal/lease"
	"github.com/novr/utsusemi/internal/notify"
	"github.com/novr/utsusemi/internal/provider"
	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/runtimeconfig"
	scalesetpkg "github.com/novr/utsusemi/internal/scaleset"
	"github.com/novr/utsusemi/internal/spawn"
	"github.com/novr/utsusemi/internal/target"
)

type Options struct {
	Config     *config.Config
	Target     target.Target
	Provider   provider.VMProvider
	Registrar  registrar.RunnerRegistrar
	Logger     *slog.Logger
	Notifier   notify.Notifier
	StuckAfter time.Duration
	Now        func() time.Time
	Forwarder spawn.ProxyForwarder
}

type Pool struct {
	cfg             *config.Config
	tgt             target.Target
	provider        provider.VMProvider
	registrar       registrar.RunnerRegistrar
	spawner         *spawn.Spawner
	leases          *lease.Registry
	session         *lease.AgentSession
	logger          *slog.Logger
	monitor         *notify.Monitor
	effectivePrefix string          // VMNamePrefix + hostID + "-"; scopes reclaim to this host
	runCtx          context.Context // set for the duration of Run; used by async tick

	// drainStatusMu serializes read-modify-write of drain.status after a drain
	// finishes. Lock order: drainStatusMu before mu; never take it under mu.
	drainStatusMu sync.Mutex

	mu                    sync.Mutex
	active                int
	warming               int // spawns in [clone … idle-ready); at most one
	failures              int
	shortExits            int
	consecutiveReadyFails int
	backoffUntil          time.Time
	phase                 phase
	poolDrainState        *poolDrainState // set only while phasePoolDrain
	lowDisk               bool
	lastSpawnErr          string
	fatalErr              error
	fatalCh               chan error
	inFlight              sync.WaitGroup
	inFlightVMs           map[string]struct{}
	slotControls          map[string]*spawn.SlotControl
	scaleSet              *scalesetpkg.Service

	assignedJobs       int
	scaleSetNeed       int
	scaleSetConnected  bool
	exitedUnconfirmed  map[string]time.Time
	jobCompleted       map[string]struct{}
}

func New(cfg *config.Config, tgt target.Target, vmProvider provider.VMProvider, reg registrar.RunnerRegistrar, logger *slog.Logger) *Pool {
	return NewWithOptions(Options{
		Config:    cfg,
		Target:    tgt,
		Provider:  vmProvider,
		Registrar: reg,
		Logger:    logger,
	})
}

func NewWithOptions(opts Options) *Pool {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cfg := opts.Config
	leases := lease.NewRegistry(cfg.StateDir)
	hostID := hostid.Load(cfg.StateDir)
	effectivePrefix := cfg.VMNamePrefix + hostID + "-"
	p := &Pool{
		cfg:       cfg,
		tgt:       opts.Target,
		provider:  opts.Provider,
		registrar: opts.Registrar,
		leases:    leases,
		spawner: spawn.New(spawn.Options{
			Config:    cfg,
			Target:    opts.Target,
			Provider:  opts.Provider,
			Registrar: opts.Registrar,
			Leases:    leases,
			Logger:    logger,
			Forwarder: opts.Forwarder,
		}),
		logger: logger,
		monitor: notify.NewMonitor(notify.MonitorOptions{
			Notifier:   opts.Notifier,
			StuckAfter: opts.StuckAfter,
			HostID:     hostID,
			Target:     opts.Target.String(),
			Logger:     logger,
			Now:        opts.Now,
		}),
		effectivePrefix: effectivePrefix,
		fatalCh:         make(chan error, 1),
		inFlightVMs:       make(map[string]struct{}),
		slotControls:      make(map[string]*spawn.SlotControl),
		exitedUnconfirmed: make(map[string]time.Time),
		jobCompleted:      make(map[string]struct{}),
	}
	if cfg.PoolMode == config.PoolModeOnDemand {
		svc, err := scalesetpkg.NewService(scalesetpkg.Options{
			Config: cfg,
			Target: opts.Target,
			Logger: logger,
		})
		if err != nil {
			logger.Error("scale set service init failed", "error", err)
		} else {
			svc.BindScaler(p)
			p.scaleSet = svc
		}
	}
	return p
}

func (p *Pool) Run(ctx context.Context) error {
	p.runCtx = ctx
	// Write freeze before publishing agent.json so a new session never pairs with
	// an old snapshot (status would be pending and must not apply those knobs).
	session := p.leases.NewAgentSession()
	if err := runtimeconfig.Save(p.cfg.StateDir, runtimeconfig.FromConfig(p.cfg, session.ID)); err != nil {
		p.logger.Warn("save runtime config snapshot failed", "error", err)
	}
	if err := p.leases.WriteAgentSession(session); err != nil {
		return fmt.Errorf("begin agent session: %w", err)
	}
	p.session = session
	p.spawner.SetSession(session)

	scalesetpkg.DeleteStaleOnWarm(ctx, p.cfg, nil, p.logger)

	if p.onDemand() && p.scaleSet == nil {
		return fmt.Errorf("on_demand requires scale set service")
	}
	if p.scaleSet != nil {
		p.scaleSet.SetPausedCheck(p.scaleSetShouldPause)
		reg, err := p.scaleSet.EnsureRegistered(ctx)
		if err != nil {
			return err
		}
		p.registrar = reg
		p.spawner.SetRegistrar(reg)
		go func() {
			if err := p.scaleSet.Run(ctx); err != nil && ctx.Err() == nil {
				if registrar.IsUnauthorized(err) {
					p.reportFatal(err)
					return
				}
				p.logger.Warn("scale set listener stopped", "error", err)
			}
		}()
	}

	if err := p.startupReclaim(ctx); err != nil {
		if registrar.IsUnauthorized(err) {
			return err
		}
		p.logger.Warn("startup reclaim failed", "error", err)
	}

	p.scrubDrainControl()

	p.logger.Info("pool loop started",
		"pool_mode", p.cfg.PoolMode,
		"pool_size", p.cfg.PoolSize,
		"check_interval", p.cfg.PoolCheckInterval.Duration().String(),
		"reconciliation_interval", p.cfg.ReconciliationInterval.Duration().String(),
		"effective_prefix", p.effectivePrefix,
	)
	if !p.onDemand() {
		p.tick(ctx)
	}

	ticker := time.NewTicker(p.cfg.PoolCheckInterval.Duration())
	defer ticker.Stop()

	reconcileEvery := p.cfg.ReconciliationInterval.Duration()
	if reconcileEvery <= 0 {
		reconcileEvery = config.DefaultReconciliationInterval
	}
	reconcileTicker := time.NewTicker(reconcileEvery)
	defer reconcileTicker.Stop()

	controlEvery := poolDrainControlInterval
	if controlEvery <= 0 {
		controlEvery = time.Second
	}
	controlTicker := time.NewTicker(controlEvery)
	defer controlTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return p.drainAndWait(ctx)
		case err := <-p.fatalCh:
			return errors.Join(err, p.drainAndWait(ctx))
		case <-ticker.C:
			p.tick(ctx)
		case <-controlTicker.C:
			p.controlTick()
		case <-reconcileTicker.C:
			if err := p.reclaim(ctx, false); err != nil {
				if registrar.IsUnauthorized(err) {
					return errors.Join(err, p.drainAndWait(ctx))
				}
				p.logger.Warn("reconciliation failed", "error", err)
			}
		}
	}
}

func (p *Pool) BeginShutdown() {
	p.mu.Lock()
	p.setPhase(phaseShutdown)
	p.mu.Unlock()
}

const shutdownPurgeTimeout = 2 * time.Minute

func (p *Pool) drainAndWait(ctx context.Context) error {
	p.mu.Lock()
	p.setPhase(phaseShutdown)
	p.mu.Unlock()
	p.inFlight.Wait()
	// Clean up any VMs that outlived the drain (e.g. grace-window VMs from a
	// previous session that reclaim never reached before shutdown).
	purgeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownPurgeTimeout)
	defer cancel()
	vms, _, err := p.purgeAllManaged(purgeCtx, false)
	switch {
	case err != nil:
		p.logger.Warn("shutdown cleanup failed", "vms_deleted", len(vms), "error", err)
	case len(vms) > 0:
		p.logger.Info("shutdown cleanup", "vms_deleted", len(vms))
	}
	return err
}

func (p *Pool) tick(ctx context.Context) {
	p.evaluateAlerts(ctx)

	p.mu.Lock()
	if p.phase != phaseRun || p.lowDisk {
		p.mu.Unlock()
		return
	}
	if time.Now().Before(p.backoffUntil) {
		p.mu.Unlock()
		return
	}
	if !p.onDemand() && p.warming > 0 {
		p.mu.Unlock()
		return
	}
	limit := p.spawnLimitLocked()
	if p.active >= limit {
		p.mu.Unlock()
		return
	}
	p.active++
	p.warming++
	// Add under mu with the phase check so drainAndWait's Wait (after it sets
	// phaseShutdown under mu) never races a new Add.
	p.inFlight.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.inFlight.Done()

		releaseWarming := sync.OnceFunc(func() {
			p.mu.Lock()
			p.warming--
			p.mu.Unlock()
		})
		// Async tick: onIdleReady can run on the tart stdout tee path; must not
		// block runner I/O on evaluateAlerts / webhook HTTP.
		onIdleReady := func() {
			releaseWarming()
			go p.tick(ctx)
		}
		defer func() {
			p.mu.Lock()
			p.active--
			p.mu.Unlock()
			releaseWarming()
			// Finish poolDrain before refill tick so drain completion can spawn.
			p.maybeFinishPoolDrain()
			p.syncHeldStatusActive()
			go p.tick(ctx)
		}()

		vmName, err := p.newVMName()
		if err != nil {
			p.recordFailure(err)
			return
		}

		p.logger.Info("spawning runner", "vm", vmName)

		ctrl := spawn.NewSlotControl()
		p.mu.Lock()
		p.inFlightVMs[vmName] = struct{}{}
		p.slotControls[vmName] = ctrl
		draining := p.phase == phasePoolDrain
		forced := p.poolDrainState != nil && p.poolDrainState.forced
		p.mu.Unlock()
		if draining {
			ctrl.AbandonIdle()
			if forced {
				ctrl.Force()
			}
		}
		defer func() {
			p.mu.Lock()
			delete(p.inFlightVMs, vmName)
			delete(p.slotControls, vmName)
			p.mu.Unlock()
		}()

		result, err := p.spawner.Run(ctx, vmName, ctrl, onIdleReady)
		if result.ReachedReady {
			p.noteReadyOK()
		}
		if result.ClaimedJob {
			p.noteRunnerExited(vmName, true)
		}
		if err != nil {
			if registrar.IsUnauthorized(err) {
				p.reportFatal(err)
				return
			}
			// Cancel is always intentional (shutdown, poolDrain, or SlotControl).
			// Do not backoff: force-grace may leave phasePoolDrain before we observe it.
			if errors.Is(err, context.Canceled) {
				return
			}
			p.recordFailure(err)
			p.logger.Warn("spawn failed", "vm", vmName, "error", err)
			return
		}
		p.handleSpawnSuccess(vmName, result)
	}()
}

func (p *Pool) reportFatal(err error) {
	p.mu.Lock()
	already := p.fatalErr != nil
	if !already {
		p.fatalErr = err
		p.setPhase(phaseShutdown)
	}
	p.mu.Unlock()
	if already {
		return
	}
	p.logger.Error("stopping agent", "error", err)
	select {
	case p.fatalCh <- err:
	default:
	}
}

// JIT idle timeout is ~28 s. Unclaimed exits (no job assignment in runner
// output) cluster just above that in the job phase. Short claimed jobs must
// not use this band alone — see Result.ClaimedJob.
const (
	minUnclaimedJobMs   int64 = 22_000
	maxUnclaimedJobMs   int64 = 38_000
	clearShortExitJobMs int64 = 60_000
)

// maxConsecutiveShortExits stops the agent after repeated unclaimed exits.
const maxConsecutiveShortExits = 5

func isUnclaimedJobExit(result spawn.Result) bool {
	if result.ClaimedJob {
		return false
	}
	return result.JobMs >= minUnclaimedJobMs && result.JobMs < maxUnclaimedJobMs
}

func (p *Pool) handleSpawnSuccess(vmName string, result spawn.Result) {
	p.logger.Info("runner finished",
		"vm", vmName,
		"duration_ms", result.TotalMs,
		"job_ms", result.JobMs,
		"claimed_job", result.ClaimedJob,
	)
	if result.JobMs <= 0 {
		p.logger.Warn("runner finished with no job phase timing; leaving backoff counters unchanged",
			"vm", vmName,
		)
		return
	}
	if result.ClaimedJob {
		p.resetSpawnBackoff()
		return
	}
	if isUnclaimedJobExit(result) {
		if err := p.recordShortExit(vmName, result); err != nil {
			p.reportFatal(err)
		}
		return
	}
	if result.JobMs >= clearShortExitJobMs {
		p.resetSpawnBackoff()
	}
}

func (p *Pool) resetSpawnBackoff() {
	p.mu.Lock()
	p.failures = 0
	p.shortExits = 0
	p.backoffUntil = time.Time{}
	p.lastSpawnErr = ""
	p.mu.Unlock()
	p.monitor.Clear(notify.CodePoolStuck)
}

func (p *Pool) noteReadyOK() {
	p.mu.Lock()
	p.consecutiveReadyFails = 0
	p.mu.Unlock()
	p.monitor.Clear(notify.CodeReadyFailing)
}

func (p *Pool) evaluateAlerts(ctx context.Context) {
	p.mu.Lock()
	if p.phase == phaseShutdown {
		p.mu.Unlock()
		return
	}
	if p.onDemand() {
		_ = p.spawnLimitLocked()
	}
	state := notify.Snapshot{
		Active:                p.active,
		PoolSize:              p.cfg.PoolSize,
		LowDisk:               p.lowDisk,
		Held:                  p.phase == phaseHeld || p.phase == phasePoolDrain,
		LastSpawnErr:          p.lastSpawnErr,
		ConsecutiveReadyFails: p.consecutiveReadyFails,
		OnDemand:              p.onDemand(),
		Demand:                p.scaleSetNeed,
		ScaleSetConnected:     p.scaleSetConnected,
	}
	p.mu.Unlock()
	p.monitor.Evaluate(ctx, state)
}

func (p *Pool) AlertFatal(ctx context.Context, err error) {
	p.monitor.AlertFatal(ctx, err)
}

func (p *Pool) FatalErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fatalErr
}

func (p *Pool) recordShortExit(vmName string, result spawn.Result) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.shortExits++
	backoff := time.Duration(p.shortExits) * 30 * time.Second
	if backoff > 5*time.Minute {
		backoff = 5 * time.Minute
	}
	p.backoffUntil = time.Now().Add(backoff)
	p.logger.Warn("runner finished quickly without claiming a job; check that runner_version is current",
		"vm", vmName,
		"job_ms", result.JobMs,
		"duration_ms", result.TotalMs,
		"consecutive_short_exits", p.shortExits,
		"backoff", backoff,
	)
	if p.shortExits >= maxConsecutiveShortExits {
		return fmt.Errorf("runner exited without claiming a job %d times in a row; check runner_version in config.yaml and the base image", p.shortExits)
	}
	return nil
}

func (p *Pool) recordFailure(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures++
	if err != nil {
		p.lastSpawnErr = err.Error()
		if errors.Is(err, spawn.ErrWaitReady) {
			p.consecutiveReadyFails++
		}
	}
	backoff := time.Duration(p.failures) * 10 * time.Second
	if backoff > 5*time.Minute {
		backoff = 5 * time.Minute
	}
	p.backoffUntil = time.Now().Add(backoff)
	p.logger.Warn("spawn backoff", "failures", p.failures, "backoff", backoff, "error", err)
}

func (p *Pool) newVMName() (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%s", p.effectivePrefix, hex.EncodeToString(buf)), nil
}

func (p *Pool) PurgeAll(ctx context.Context, dryRun bool) ([]provider.VM, []int64, error) {
	return p.purgeAllManaged(ctx, dryRun)
}
