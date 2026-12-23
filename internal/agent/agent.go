package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/novr/utsusemi/internal/actioncache"
	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/instancelock"
	"github.com/novr/utsusemi/internal/logging"
	"github.com/novr/utsusemi/internal/notify"
	"github.com/novr/utsusemi/internal/pool"
	"github.com/novr/utsusemi/internal/provider"
	"github.com/novr/utsusemi/internal/proxyfwd"
	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/runnercache"
	"github.com/novr/utsusemi/internal/spawn"
	"github.com/novr/utsusemi/internal/target"
)

type Options struct {
	Config      *config.Config
	Target      target.Target
	Provider    provider.VMProvider
	Registrar   registrar.RunnerRegistrar
	Logger      *slog.Logger
	LogFilePath string
	Notifier    notify.Notifier
	StuckAfter  time.Duration
}

type Agent struct {
	cfg         *config.Config
	tgt         target.Target
	provider    provider.VMProvider
	pool        *pool.Pool
	forwarder   *proxyfwd.Forwarder
	logger      *slog.Logger
	logFilePath string
}

func New(opts Options) (*Agent, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("config is required")
	}
	if opts.Provider == nil {
		return nil, fmt.Errorf("provider is required")
	}
	logger := opts.Logger
	if logger == nil {
		var err error
		logger, err = logging.New(logging.Options{})
		if err != nil {
			return nil, err
		}
	}
	// Freeze Load-time config for this process; respawns must not follow later
	// mutations of the caller's *Config (or a future reload).
	cfg := config.Clone(opts.Config)
	fwd, forwarder := proxyForwarder(cfg, logger)
	return &Agent{
		cfg:      cfg,
		tgt:      opts.Target,
		provider: opts.Provider,
		pool: pool.NewWithOptions(pool.Options{
			Config:     cfg,
			Target:     opts.Target,
			Provider:   opts.Provider,
			Registrar:  opts.Registrar,
			Logger:     logger,
			Notifier:   opts.Notifier,
			StuckAfter: opts.StuckAfter,
			Forwarder:  forwarder,
		}),
		forwarder:   fwd,
		logger:      logger,
		logFilePath: opts.LogFilePath,
	}, nil
}

// proxyForwarder returns a nil interface when proxy_forward is unset.
// A typed nil *proxyfwd.Forwarder must not be stored in spawn.ProxyForwarder:
// the interface would be non-nil and Start would panic.
func proxyForwarder(cfg *config.Config, logger *slog.Logger) (*proxyfwd.Forwarder, spawn.ProxyForwarder) {
	if cfg == nil || cfg.ProxyForward == nil {
		return nil, nil
	}
	fwd := proxyfwd.New(cfg.ProxyForward.EffectiveListen(), cfg.ProxyForward.Upstream, nil, logger)
	return fwd, fwd
}

// Config returns the agent-owned frozen config (read-only by convention).
func (a *Agent) Config() *config.Config {
	return a.cfg
}

func (a *Agent) Run(ctx context.Context) error {
	lock, err := instancelock.Acquire(filepath.Join(a.cfg.StateDir, "utsusemi.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()

	a.logger.Info("syncing base image", "image", a.cfg.BaseImage, "note", "first download can take several minutes")
	imgLock, err := instancelock.AcquireImage(ctx, a.cfg.StateDir, a.cfg.BaseImage)
	if err != nil {
		err = fmt.Errorf("sync base image: %w", err)
		if shouldAlertFatal(ctx, err) {
			a.pool.AlertFatal(ctx, err)
		}
		return err
	}
	err = a.provider.SyncImage(ctx, a.cfg.BaseImage)
	_ = imgLock.Release()
	if err != nil {
		err = fmt.Errorf("sync base image: %w", err)
		if shouldAlertFatal(ctx, err) {
			a.pool.AlertFatal(ctx, err)
		}
		return err
	}
	a.logger.Info("base image ready", "image", a.cfg.BaseImage)

	if err := runnercache.PrepareDir(a.cfg.StateDir); err != nil {
		a.logger.Warn("prepare runner cache dir failed", "error", err)
	} else {
		arch := a.provider.Capabilities().RunnerArch
		if arch == "" {
			arch = "osx-arm64"
		}
		if err := runnercache.Ensure(ctx, a.cfg.StateDir, a.cfg.RunnerVersion, arch, runnercache.Options{Logger: a.logger}); err != nil {
			a.logger.Warn("ensure runner cache failed; bootstrap may download inside the VM", "error", err)
		}
	}
	if a.cfg.ActionCache {
		if err := actioncache.PrepareDir(a.cfg.StateDir); err != nil {
			err = fmt.Errorf("prepare action cache dir: %w", err)
			if shouldAlertFatal(ctx, err) {
				a.pool.AlertFatal(ctx, err)
			}
			return err
		}
		if err := actioncache.StageBin(a.cfg.StateDir); err != nil {
			err = fmt.Errorf("stage action cache binary: %w", err)
			if shouldAlertFatal(ctx, err) {
				a.pool.AlertFatal(ctx, err)
			}
			return err
		}
		a.logger.Info("action cache enabled", "data", actioncache.Dir(a.cfg.StateDir))
	}
	if a.forwarder != nil {
		if err := proxyfwd.StageBin(a.cfg.StateDir); err != nil {
			err = fmt.Errorf("stage proxy forward binary: %w", err)
			if shouldAlertFatal(ctx, err) {
				a.pool.AlertFatal(ctx, err)
			}
			return err
		}
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		a.logger.Info("shutdown signal received, draining in-flight jobs")
		a.pool.BeginShutdown()
	}()

	startAttrs := []any{
		"target", a.tgt.String(),
		"base_image", a.cfg.BaseImage,
		"runner_version", a.cfg.RunnerVersion,
		"pool_mode", a.cfg.PoolMode,
		"pool_size", a.cfg.PoolSize,
		"labels", a.cfg.Labels,
		"state_dir", a.cfg.StateDir,
		"pool_check_interval", a.cfg.PoolCheckInterval.Duration().String(),
	}
	if a.logFilePath != "" {
		startAttrs = append(startAttrs, "log_file", a.logFilePath)
	}
	if a.forwarder != nil {
		startAttrs = append(startAttrs,
			"proxy_forward_listen", a.cfg.ProxyForward.EffectiveListen(),
			"proxy_forward_upstream", a.cfg.ProxyForward.Upstream,
		)
	}
	a.logger.Info("agent started", startAttrs...)
	err = a.pool.Run(ctx)
	if cause := runAlertCause(ctx, err, a.pool.FatalErr()); cause != nil {
		a.pool.AlertFatal(ctx, cause)
	}
	return err
}

// shouldAlertFatal reports whether err is an operator-actionable failure before the
// pool loop (e.g. SyncImage). Canceled contexts are excluded.
func shouldAlertFatal(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	return hasAlertableError(err)
}

// runAlertCause picks the webhook detail after pool.Run.
// reportFatal always alerts (even if a signal arrives during drain).
// Unauthorized / other non-cancel returns alert only when the context is still live,
// so intentional SIGTERM + purge noise does not page.
func runAlertCause(ctx context.Context, runErr, fatalErr error) error {
	if fatalErr != nil {
		return fatalErr
	}
	if runErr == nil || ctx.Err() != nil {
		return nil
	}
	if hasAlertableError(runErr) {
		return runErr
	}
	return nil
}

func hasAlertableError(err error) bool {
	if err == nil {
		return false
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, e := range multi.Unwrap() {
			if hasAlertableError(e) {
				found = true
			}
		}
		return found
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func (a *Agent) PurgeAll(ctx context.Context, dryRun bool) ([]provider.VM, []int64, error) {
	return a.pool.PurgeAll(ctx, dryRun)
}
