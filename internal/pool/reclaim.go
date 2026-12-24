package pool

import (
	"context"
	"time"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/lease"
	"github.com/novr/utsusemi/internal/notify"
	"github.com/novr/utsusemi/internal/registrar"
)

func (p *Pool) startupReclaim(ctx context.Context) error {
	switch p.cfg.ReclaimPolicy {
	case config.ReclaimHard:
		return p.reclaim(ctx, true)
	case config.ReclaimGrace:
		return p.reclaim(ctx, false)
	default:
		return p.reclaim(ctx, false)
	}
}

func (p *Pool) reclaim(ctx context.Context, startupHard bool) error {
	freeGB, err := p.provider.FreeDiskGB(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	wasLow := p.lowDisk
	clearDiskAlert := false
	if freeGB < float64(p.cfg.MinFreeDiskGB) {
		p.lowDisk = true
		if !wasLow {
			p.logger.Warn("low disk space, pausing spawn", "free_gb", freeGB)
		}
	} else {
		if wasLow {
			clearDiskAlert = true
		}
		p.lowDisk = false
	}
	shutdown := p.phase == phaseShutdown
	inFlight := make(map[string]struct{}, len(p.inFlightVMs))
	for name := range p.inFlightVMs {
		inFlight[name] = struct{}{}
	}
	p.mu.Unlock()

	if clearDiskAlert {
		p.monitor.Clear(notify.CodeDiskBlocked)
	}
	if !shutdown {
		p.evaluateAlerts(ctx)
	}

	if shutdown {
		return nil
	}

	runners, err := p.registrar.ListRunners(ctx, p.tgt, p.effectivePrefix)
	if err != nil {
		if registrar.IsUnauthorized(err) {
			return err
		}
		p.logger.Warn("list runners failed", "error", err)
		return nil
	}

	vms, err := p.provider.ListManaged(ctx, p.effectivePrefix)
	if err != nil {
		return err
	}

	// Spawns register before cloning, so this covers every listed VM or runner
	// whose spawn started after the first snapshot.
	p.mu.Lock()
	for name := range p.inFlightVMs {
		inFlight[name] = struct{}{}
	}
	p.mu.Unlock()

	leaseMap, err := p.leases.LeaseMap()
	if err != nil {
		p.logger.Warn("list leases failed", "error", err)
		leaseMap = map[string]lease.Lease{}
	}

	runningVMs := make(map[string]struct{})
	for _, vm := range vms {
		if vm.Running {
			runningVMs[vm.Name] = struct{}{}
		}
	}

	now := time.Now()
	policy := p.cfg.ReclaimPolicy
	grace := p.cfg.ReclaimGrace.Duration()

	maxConcurrent := p.provider.Capabilities().MaxConcurrent
	atCap := maxConcurrent > 0 && len(runningVMs) >= maxConcurrent

	for _, vm := range vms {
		if _, ok := inFlight[vm.Name]; ok {
			continue
		}

		l, hasLease := leaseMap[vm.Name]
		var leasePtr *lease.Lease
		if hasLease {
			leasePtr = &l
		}

		if vm.Running {
			aggressive := startupHard && policy == config.ReclaimHard
			// When the provider is at capacity, eagerly reclaim stale-session VMs
			// so they don't block new jobs even while still within the grace window.
			cappedOut := atCap && hasLease && lease.IsStale(leasePtr, p.session)
			if !aggressive && !cappedOut && !lease.ShouldReclaimRunning(leasePtr, p.session, policy, grace, now) {
				continue
			}
		}

		if err := p.stopAndDeleteManagedVM(ctx, vm); err != nil {
			continue
		}
		_ = p.leases.RemoveLease(vm.Name)
		delete(runningVMs, vm.Name)
	}

	for _, runner := range runners {
		if _, active := inFlight[runner.Name]; active {
			continue
		}
		if _, running := runningVMs[runner.Name]; running {
			continue
		}

		l, hasLease := leaseMap[runner.Name]
		if hasLease && !lease.IsStale(&l, p.session) && p.cfg.ReclaimPolicy == config.ReclaimSoft {
			continue
		}

		if err := p.registrar.DeleteRunner(ctx, p.tgt, runner.ID); err != nil {
			p.logger.Warn("delete orphan runner failed", "runner", runner.Name, "error", err)
		}
	}
	return nil
}
