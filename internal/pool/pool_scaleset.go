package pool

import (
	"context"
	"errors"
	"time"

	ss "github.com/actions/scaleset"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/notify"
	scalesetpkg "github.com/novr/utsusemi/internal/scaleset"
	"github.com/novr/utsusemi/internal/spawn"
)

const unconfirmedExitTTL = 15 * time.Minute

func (p *Pool) onDemand() bool {
	return p.cfg.PoolMode == config.PoolModeOnDemand
}

func (p *Pool) scaleSetShouldPause() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == phaseShutdown || p.phase == phasePoolDrain || p.phase == phaseHeld {
		return true
	}
	return p.lowDisk
}

func (p *Pool) spawnLimitLocked() int {
	if !p.onDemand() {
		return p.cfg.PoolSize
	}
	need := p.assignedJobs - len(p.exitedUnconfirmed)
	if need < 0 {
		need = 0
	}
	if need > p.cfg.PoolSize {
		need = p.cfg.PoolSize
	}
	p.scaleSetNeed = need
	return need
}

func (p *Pool) pruneUnconfirmedLocked(now time.Time) {
	for name, at := range p.exitedUnconfirmed {
		if now.Sub(at) >= unconfirmedExitTTL {
			delete(p.exitedUnconfirmed, name)
		}
	}
}

// ScaleSetMessage implements scaleset.Scaler.
func (p *Pool) ScaleSetMessage(ctx context.Context, msg *ss.RunnerScaleSetMessage) error {
	_ = ctx
	if msg == nil {
		return nil
	}
	for _, completed := range msg.JobCompletedMessages {
		if completed == nil {
			continue
		}
		p.mu.Lock()
		name := completed.RunnerName
		p.jobCompleted[name] = struct{}{}
		delete(p.exitedUnconfirmed, name)
		if _, flying := p.inFlightVMs[name]; !flying {
			delete(p.jobCompleted, name)
		}
		p.mu.Unlock()
	}
	if msg.Statistics != nil {
		p.mu.Lock()
		p.assignedJobs = msg.Statistics.TotalAssignedJobs
		p.pruneUnconfirmedLocked(time.Now())
		assigned := p.assignedJobs
		need := p.spawnLimitLocked()
		p.mu.Unlock()
		if assigned == 0 {
			p.monitor.Clear(notify.CodePoolStuck)
		}
		p.persistScaleSetStatus(assigned, need, nil)
		p.wakeTick()
		p.trimSurplus()
	}
	return nil
}

func (p *Pool) SetScaleSetConnected(connected bool, assigned, need int, lastErr error) {
	p.mu.Lock()
	p.scaleSetConnected = connected
	if !connected {
		assigned = p.assignedJobs
		need = p.spawnLimitLocked()
	}
	p.mu.Unlock()
	var err error
	if lastErr != nil {
		err = lastErr
	}
	p.persistScaleSetStatus(assigned, need, err)
}

func (p *Pool) persistScaleSetStatus(assigned, need int, lastErr error) {
	errMsg := ""
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	p.mu.Lock()
	connected := p.scaleSetConnected
	scaleSetID := 0
	if p.scaleSet != nil {
		scaleSetID = p.scaleSet.ScaleSetID()
	}
	p.mu.Unlock()
	st := scalesetpkg.Status{
		Connected:  connected,
		Assigned:   assigned,
		Need:       need,
		LastError:  errMsg,
		ScaleSetID: scaleSetID,
	}
	_ = scalesetpkg.SaveStatus(p.cfg.StateDir, st)
}

func (p *Pool) noteRunnerExited(vmName string, claimed bool) {
	if !p.onDemand() || !claimed {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, done := p.jobCompleted[vmName]; done {
		return
	}
	p.exitedUnconfirmed[vmName] = time.Now()
}

func (p *Pool) wakeTick() {
	if ctx := p.runCtx; ctx != nil {
		go p.tick(ctx)
	}
}

func (p *Pool) trimSurplus() {
	if !p.onDemand() {
		return
	}
	ctx := p.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	tried := make(map[string]struct{})
	for i := 0; i < p.cfg.PoolSize; i++ {
		vmName, runnerID, ctrl, ok := p.pickSurplusSlot(tried)
		if !ok {
			return
		}
		tried[vmName] = struct{}{}
		err := p.registrar.DeleteRunner(ctx, p.tgt, runnerID)
		if err != nil {
			if isJobStillRunning(err) {
				continue
			}
			p.logger.Warn("surplus runner delete failed", "vm", vmName, "error", err)
			return
		}
		ctrl.AbandonIdle()
	}
}

func isJobStillRunning(err error) bool {
	return errors.Is(err, ss.JobStillRunningError)
}

// pickSurplusSlot excludes abandoned slots from the surplus because they are
// already tearing down. Slots in skip still count: a busy runner keeps its slot.
func (p *Pool) pickSurplusSlot(skip map[string]struct{}) (vmName string, runnerID int64, ctrl *spawn.SlotControl, ok bool) {
	p.mu.Lock()
	limit := p.spawnLimitLocked()
	remaining := 0
	names := make([]string, 0, len(p.slotControls))
	for name, c := range p.slotControls {
		if c.Abandoned() {
			continue
		}
		remaining++
		if _, seen := skip[name]; !seen {
			names = append(names, name)
		}
	}
	p.mu.Unlock()
	if remaining <= limit {
		return "", 0, nil, false
	}

	leaseMap, err := p.leases.LeaseMap()
	if err != nil {
		return "", 0, nil, false
	}
	for _, name := range names {
		l, has := leaseMap[name]
		if !has || l.RunnerID == 0 {
			continue
		}
		p.mu.Lock()
		c, okCtrl := p.slotControls[name]
		p.mu.Unlock()
		if !okCtrl {
			continue
		}
		return name, l.RunnerID, c, true
	}
	return "", 0, nil, false
}
