package spawn

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/novr/utsusemi/internal/actioncache"
	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/hostdns"
	"github.com/novr/utsusemi/internal/instancelock"
	"github.com/novr/utsusemi/internal/lease"
	"github.com/novr/utsusemi/internal/provider"
	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/target"
)

//go:embed bootstrap.sh
var bootstrapScript string

// ErrBootNotRunningBudget is returned when the VM stays ErrNotRunning for notRunningBudget.
var ErrBootNotRunningBudget = errors.New("boot_not_running_budget")

// ErrWaitReady marks any waitUntilReady failure for errors.Is from the pool.
var ErrWaitReady = errors.New("wait for vm ready")

// ErrListenerNotConnected is returned when runner output shows connect errors
// without ever reaching Listening/claim within connectErrorGrace.
var ErrListenerNotConnected = errors.New("runner listener not connected")

// Tunables (package vars so tests can shrink timeouts).
var (
	readyTimeout       = 3 * time.Minute
	readyPollInterval  = 2 * time.Second
	readyAttemptBudget = 15 * time.Second
	readyWarnEvery     = 30 * time.Second
	notRunningBudget   = 45 * time.Second
	teardownAttempts   = 3
	teardownRetryWait  = 500 * time.Millisecond
	teardownAttemptBud = 30 * time.Second
	deleteRunnerTries  = 2
	// listeningGrace is how long after job ExecStdin starts before idle-ready
	// is forced without seeing "Listening for Jobs" (marker drift fallback).
	listeningGrace = 5 * time.Minute
	// connectErrorGrace is how long a pre-Listening connect error may persist
	// before the spawn fails and tears down the JIT registration.
	connectErrorGrace = 2 * time.Minute
	// connectErrorPoll is how often to re-check ConnectErrorSince while waiting.
	connectErrorPoll = 250 * time.Millisecond
)

// SetListeningGraceForTest sets listeningGrace and returns the previous value.
func SetListeningGraceForTest(d time.Duration) time.Duration {
	prev := listeningGrace
	listeningGrace = d
	return prev
}

// ProxyForwarder starts a per-VM guest loopback → host upstream TCP tunnel.
type ProxyForwarder interface {
	Start(readyCtx context.Context, p provider.VMProvider, vmName string) (io.Closer, error)
}

type Options struct {
	Config    *config.Config
	Target    target.Target
	Provider  provider.VMProvider
	Registrar registrar.RunnerRegistrar
	Leases    *lease.Registry
	Logger    *slog.Logger
	// Resolver resolves proxy hostnames when config.ResolveProxyOnHost is set.
	// Nil uses hostdns.Default().
	Resolver hostdns.Resolver
	// Forwarder is an optional guest-to-host TCP tunnel (proxy_forward). Start
	// runs after waitUntilReady and before CreateJIT; the returned closer stops
	// the tunnel before VM teardown.
	Forwarder ProxyForwarder
}

type Spawner struct {
	opts    Options
	session *lease.AgentSession
}

func New(opts Options) *Spawner {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Spawner{opts: opts}
}

func (s *Spawner) SetSession(session *lease.AgentSession) {
	s.session = session
}

func (s *Spawner) SetRegistrar(reg registrar.RunnerRegistrar) {
	if reg != nil {
		s.opts.Registrar = reg
	}
}

// Run runs one VM lifecycle. onIdleReady is invoked at most once when the
// runner is idle-ready: Listening marker, claim marker, or listeningGrace
// after job ExecStdin starts. Early failures do not call it — the pool
// releases its fill gate when Run returns. SlotControl remains pool→spawn
// stop signals only.
func (s *Spawner) Run(ctx context.Context, vmName string, ctrl *SlotControl, onIdleReady func()) (Result, error) {
	cfg := s.opts.Config
	log := s.opts.Logger.With("vm", vmName)
	idleReady := sync.OnceFunc(func() {
		if onIdleReady != nil {
			onIdleReady()
		}
	})
	spawnStart := time.Now()
	metrics := LastSpawn{
		At:            spawnStart.UTC(),
		VMName:        vmName,
		RunnerVersion: cfg.RunnerVersion,
	}
	defer func() {
		if err := SaveLastSpawn(cfg.StateDir, metrics); err != nil {
			log.Warn("save spawn metrics failed", "error", err)
		}
	}()

	if cfg.ActionCache {
		if err := actioncache.EvictForMinFree(cfg.StateDir, cfg.MinFreeDiskGB, func() (float64, error) {
			return s.opts.Provider.FreeDiskGB(ctx)
		}); err != nil {
			log.Warn("action cache eviction failed", "error", err)
		}
	}
	freeGB, err := s.opts.Provider.FreeDiskGB(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("disk check: %w", err)
	}
	if freeGB < float64(cfg.MinFreeDiskGB) {
		return Result{}, fmt.Errorf("insufficient disk: %.1fGB free, need %dGB", freeGB, cfg.MinFreeDiskGB)
	}

	spawnCtx, spawnCancel := context.WithTimeout(ctx, cfg.SpawnTimeout.Duration())
	defer spawnCancel()

	// pre-job: force or abandonIdle cancels clone/start/register without waiting for claim.
	preJobCtx, preJobCancel := context.WithCancel(spawnCtx)
	defer preJobCancel()
	preJobDone := make(chan struct{})
	defer close(preJobDone)
	go func() {
		select {
		case <-ctrl.force():
			preJobCancel()
		case <-ctrl.abandon():
			preJobCancel()
		case <-preJobDone:
		case <-preJobCtx.Done():
		}
	}()

	var proxyHosts []config.HostsMapEntry
	if cfg.ResolveProxyOnHost {
		entries, err := config.ResolveProxyHosts(preJobCtx, cfg, s.opts.Resolver)
		if err != nil {
			return Result{}, err
		}
		proxyHosts = entries
	}

	phase := time.Now()
	log.Info("cloning base image", "image", cfg.BaseImage)
	if err := cloneBaseImage(preJobCtx, s.opts.Provider, cfg.StateDir, cfg.BaseImage, vmName); err != nil {
		return Result{}, err
	}
	metrics.CloneMs = time.Since(phase).Milliseconds()
	log.Info("spawn phase complete", "phase", "clone", "duration_ms", metrics.CloneMs)
	defer func() {
		stopAndDeleteBestEffort(log, s.opts.Provider, vmName)
	}()

	// Record clone metadata immediately so `utsusemi list` can show base_image
	// during boot/register; RunnerID is filled in after CreateJIT.
	if s.opts.Leases != nil && s.session != nil {
		defer func() {
			_ = s.opts.Leases.RemoveLease(vmName)
		}()
		if err := s.opts.Leases.WriteLease(s.session, lease.Lease{
			VMName:        vmName,
			BaseImage:     cfg.BaseImage,
			RunnerVersion: cfg.RunnerVersion,
		}); err != nil {
			log.Warn("write lease failed", "error", err)
		}
	}

	phase = time.Now()
	log.Info("starting vm")
	if err := s.opts.Provider.Start(preJobCtx, vmName); err != nil {
		return Result{}, fmt.Errorf("start: %w", err)
	}
	if err := waitUntilReady(preJobCtx, log, s.opts.Provider, vmName); err != nil {
		if errors.Is(err, ErrBootNotRunningBudget) {
			log.Warn("boot failed", "reason", "boot_not_running_budget", "error", err)
			if recErr := RecordBootNotRunning(cfg.StateDir, vmName); recErr != nil {
				log.Debug("record boot_not_running failed", "error", recErr)
			}
		}
		return Result{}, fmt.Errorf("%w: %w", ErrWaitReady, err)
	}
	metrics.BootMs = time.Since(phase).Milliseconds()
	log.Info("spawn phase complete", "phase", "boot", "duration_ms", metrics.BootMs)
	reachedReady := true

	if len(proxyHosts) > 0 {
		if err := applyProxyHosts(preJobCtx, log, s.opts.Provider, vmName, proxyHosts); err != nil {
			return Result{ReachedReady: reachedReady}, err
		}
	}

	if s.opts.Forwarder != nil {
		tunnel, err := s.opts.Forwarder.Start(preJobCtx, s.opts.Provider, vmName)
		if err != nil {
			return Result{ReachedReady: reachedReady}, fmt.Errorf("proxy forward start: %w", err)
		}
		defer func() {
			if closeErr := tunnel.Close(); closeErr != nil {
				log.Warn("proxy forward tunnel close failed", "error", closeErr)
			}
		}()
	}

	phase = time.Now()
	log.Info("registering runner with GitHub")
	jit, err := s.opts.Registrar.CreateJIT(preJobCtx, s.opts.Target, cfg.Labels, vmName)
	if err != nil {
		return Result{ReachedReady: reachedReady}, fmt.Errorf("create jit: %w", err)
	}
	metrics.RegisterMs = time.Since(phase).Milliseconds()
	log.Info("spawn phase complete", "phase", "register", "duration_ms", metrics.RegisterMs)
	runnerID := jit.Runner.ID
	runnerRegistered := true
	defer func() {
		if runnerRegistered {
			deleteRunnerBestEffort(log, s.opts.Registrar, s.opts.Target, runnerID)
		}
	}()

	if s.opts.Leases != nil && s.session != nil {
		if err := s.opts.Leases.WriteLease(s.session, lease.Lease{
			VMName:        vmName,
			RunnerID:      runnerID,
			BaseImage:     cfg.BaseImage,
			RunnerVersion: cfg.RunnerVersion,
		}); err != nil {
			log.Warn("write lease failed", "error", err)
		}
	}

	// Parent ctx cancel (SIGINT/TERM) still kills claimed jobs. poolDrain uses
	// SlotControl: abandonIdle only if unclaimed; Force always.
	jobCtx, jobCancel := context.WithTimeout(ctx, cfg.JobTimeout.Duration())
	defer jobCancel()

	var claim claimScanner
	claim.onIdleReady = idleReady
	jobCtx = provider.WithStdoutTap(jobCtx, &claim)

	log.Info("waiting for job", "runner_id", runnerID, "runner_version", cfg.RunnerVersion,
		"cold_start_ms", metrics.CloneMs+metrics.BootMs+metrics.RegisterMs)
	env := GuestEnv(cfg, s.opts.Provider)
	execDone := make(chan error, 1)
	jobPhase := time.Now()
	go func() {
		execDone <- s.opts.Provider.ExecStdin(jobCtx, vmName, "bash", []string{"-c", bootstrapScript}, []byte(jit.Encoded), env)
	}()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	connectWatch := time.NewTicker(connectErrorPoll)
	defer connectWatch.Stop()

	// Marker-drift fallback: if bootstrap is still running without Listening /
	// claim markers after listeningGrace, release the pool fill gate. Slow
	// installs can hit this; prefer Listening/claim markers when present.
	graceTimer := time.NewTimer(listeningGrace)
	defer graceTimer.Stop()
	graceCh := graceTimer.C

	finishJob := func() Result {
		_ = claim.Flush()
		return resultFromMetrics(metrics, claim.Claimed())
	}

	abandonCh := ctrl.abandon()
	forceCh := ctrl.force()
	cancelReason := ""

	for {
		select {
		case <-jobCtx.Done():
			if cancelReason == "listener_connect" {
				log.Warn("runner listener connect error persisted; tearing down")
				return Result{ReachedReady: reachedReady}, ErrListenerNotConnected
			}
			if errors.Is(jobCtx.Err(), context.Canceled) {
				switch cancelReason {
				case "force":
					log.Info("force-stopped runner")
				case "pool_drain":
					log.Info("abandoning idle runner on pool drain")
				default:
					log.Info("abandoning idle runner on shutdown")
				}
			} else {
				log.Warn("job timeout reached")
			}
			return Result{ReachedReady: reachedReady}, jobCtx.Err()
		case <-forceCh:
			forceCh = nil
			cancelReason = "force"
			log.Info("force-stopping runner")
			jobCancel()
		case <-abandonCh:
			abandonCh = nil
			_ = claim.Flush()
			if !claim.Claimed() {
				cancelReason = "pool_drain"
				jobCancel()
			}
		case <-graceCh:
			graceCh = nil
			if !claim.Listening() && !claim.Claimed() {
				log.Warn("idle-ready grace elapsed without Listening or claim marker; releasing fill gate")
				idleReady()
			}
		case err := <-execDone:
			metrics.JobMs = time.Since(jobPhase).Milliseconds()
			log.Info("spawn phase complete", "phase", "job", "duration_ms", metrics.JobMs,
				"total_ms", time.Since(spawnStart).Milliseconds())
			// jobCancel for listener_connect races with this case; prefer the
			// typed error over a wrapped context.Canceled from ExecStdin.
			if cancelReason == "listener_connect" {
				log.Warn("runner listener connect error persisted; tearing down")
				return Result{ReachedReady: reachedReady}, ErrListenerNotConnected
			}
			if err != nil {
				return Result{ReachedReady: reachedReady}, fmt.Errorf("runner exec: %w", err)
			}
			runnerRegistered = false
			metrics.Success = true
			return finishJob(), nil
		case <-connectWatch.C:
			if cancelReason != "" {
				continue
			}
			if since := claim.ConnectErrorSince(); !since.IsZero() && time.Since(since) >= connectErrorGrace {
				cancelReason = "listener_connect"
				jobCancel()
			}
		case <-ticker.C:
			running, err := s.opts.Provider.IsRunning(jobCtx, vmName)
			if err != nil {
				log.Warn("vm state check failed", "error", err)
				continue
			}
			if !running {
				select {
				case err := <-execDone:
					metrics.JobMs = time.Since(jobPhase).Milliseconds()
					if cancelReason == "listener_connect" {
						return Result{ReachedReady: reachedReady}, ErrListenerNotConnected
					}
					if err != nil && !errors.Is(err, context.Canceled) {
						return Result{ReachedReady: reachedReady}, fmt.Errorf("runner exec: %w", err)
					}
					runnerRegistered = false
					metrics.Success = true
					return finishJob(), nil
				case <-time.After(30 * time.Second):
					return Result{ReachedReady: reachedReady}, fmt.Errorf("vm stopped before runner exec finished")
				case <-jobCtx.Done():
					if cancelReason == "listener_connect" {
						return Result{ReachedReady: reachedReady}, ErrListenerNotConnected
					}
					return Result{ReachedReady: reachedReady}, jobCtx.Err()
				}
			}
		}
	}
}

// waitUntilReady polls HealthCheck until the guest agent accepts exec, or readyTimeout elapses.
// Transient tart list/exec failures are retried so CreateJIT is not issued against an unreachable VM.
func waitUntilReady(parent context.Context, log *slog.Logger, vmProvider provider.VMProvider, name string) error {
	ctx, cancel := context.WithTimeout(parent, readyTimeout)
	defer cancel()

	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	started := time.Now()
	var lastGuestErr error
	var lastWarn time.Time
	var notRunningSince time.Time
	for {
		attemptCtx, attemptCancel := context.WithTimeout(ctx, readyAttemptBudget)
		err := vmProvider.HealthCheck(attemptCtx, name)
		attemptCancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			err = fmt.Errorf("health check timed out after %s", readyAttemptBudget)
			notRunningSince = time.Time{}
		} else if isNotRunningErr(err) {
			if notRunningSince.IsZero() {
				notRunningSince = time.Now()
			}
			if time.Since(notRunningSince) >= notRunningBudget {
				return fmt.Errorf("vm not running after %s: %w: %w", notRunningBudget, ErrBootNotRunningBudget, err)
			}
		} else {
			notRunningSince = time.Time{}
		}
		lastGuestErr = err
		now := time.Now()
		if lastWarn.IsZero() || now.Sub(lastWarn) >= readyWarnEvery {
			log.Warn("vm not ready yet", "error", err, "elapsed", now.Sub(started).Round(time.Second))
			lastWarn = now
		} else {
			log.Debug("vm not ready yet", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
			continue
		}
		break
	}
	if ctx.Err() != nil {
		if lastGuestErr != nil {
			return fmt.Errorf("%w: %v", ctx.Err(), lastGuestErr)
		}
		return ctx.Err()
	}
	if lastGuestErr != nil {
		return lastGuestErr
	}
	return errors.New("waitUntilReady: unexpected exit")
}

func isNotRunningErr(err error) bool {
	return errors.Is(err, provider.ErrNotRunning)
}

func withTeardownBudget(fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), teardownAttemptBud)
	defer cancel()
	return fn(ctx)
}

func cloneBaseImage(ctx context.Context, vmProvider provider.VMProvider, stateDir, baseImage, vmName string) error {
	if stateDir != "" {
		imgLock, err := instancelock.AcquireImage(ctx, stateDir, baseImage)
		if err != nil {
			return fmt.Errorf("image lock: %w", err)
		}
		defer imgLock.Release()
	}
	if err := vmProvider.Clone(ctx, baseImage, vmName); err != nil {
		return fmt.Errorf("clone: %w", err)
	}
	return nil
}

func stopAndDeleteBestEffort(log *slog.Logger, vmProvider provider.VMProvider, name string) {
	var lastErr error
	for attempt := 1; attempt <= teardownAttempts; attempt++ {
		stopErr := withTeardownBudget(func(ctx context.Context) error {
			return vmProvider.Stop(ctx, name)
		})
		if stopErr != nil && !provider.IsBenignMissing(stopErr) {
			log.Debug("stop vm attempt failed", "error", stopErr, "attempt", attempt)
		}

		lastErr = withTeardownBudget(func(ctx context.Context) error {
			return vmProvider.Delete(ctx, name)
		})
		if lastErr == nil || provider.IsBenignMissing(lastErr) {
			return
		}
		if attempt < teardownAttempts {
			time.Sleep(teardownRetryWait)
		}
	}
	log.Warn("delete vm failed after retries", "error", lastErr, "attempts", teardownAttempts)
}

func deleteRunnerBestEffort(log *slog.Logger, reg registrar.RunnerRegistrar, tgt target.Target, runnerID int64) {
	ctx := context.Background()
	var lastErr error
	for attempt := 1; attempt <= deleteRunnerTries; attempt++ {
		lastErr = reg.DeleteRunner(ctx, tgt, runnerID)
		if lastErr == nil || registrar.IsNotFound(lastErr) {
			return
		}
		if attempt < deleteRunnerTries {
			time.Sleep(teardownRetryWait)
		}
	}
	log.Warn("delete runner failed after retries", "runner_id", runnerID, "error", lastErr, "attempts", deleteRunnerTries)
}
