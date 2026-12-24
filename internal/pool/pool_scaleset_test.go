package pool

import (
	"context"
	"testing"
	"time"

	ss "github.com/actions/scaleset"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/lease"
	"github.com/novr/utsusemi/internal/provider"
	"github.com/novr/utsusemi/internal/registrar"
	scalesetpkg "github.com/novr/utsusemi/internal/scaleset"
	"github.com/novr/utsusemi/internal/spawn"
	"github.com/novr/utsusemi/internal/target"
)

func TestScaleSetShouldPauseIgnoresBackoff(t *testing.T) {
	p := &Pool{
		cfg:          &config.Config{PoolMode: config.PoolModeOnDemand},
		backoffUntil: time.Now().Add(time.Hour),
	}
	if p.scaleSetShouldPause() {
		t.Fatal("backoff must not pause scale set listener")
	}
}

func TestSetScaleSetDisconnectedPreservesNeed(t *testing.T) {
	p := &Pool{
		cfg:          &config.Config{PoolMode: config.PoolModeOnDemand, PoolSize: 2},
		assignedJobs: 2,
	}
	dir := t.TempDir()
	p.cfg.StateDir = dir
	p.SetScaleSetConnected(false, 0, 0, nil)
	st, ok := scalesetpkg.LoadStatus(dir)
	if !ok {
		t.Fatal("missing status file")
	}
	if !st.Connected && st.Need != 2 {
		t.Fatalf("need=%d want 2 when disconnected", st.Need)
	}
}

func TestSpawnLimitOnDemand(t *testing.T) {
	p := &Pool{
		cfg: &config.Config{PoolMode: config.PoolModeOnDemand, PoolSize: 2},
		exitedUnconfirmed: map[string]time.Time{
			"vm-a": {},
		},
	}
	p.assignedJobs = 3
	p.mu.Lock()
	limit := p.spawnLimitLocked()
	p.mu.Unlock()
	if limit != 2 {
		t.Fatalf("limit=%d want 2 (capped)", limit)
	}
	p.assignedJobs = 1
	p.exitedUnconfirmed = map[string]time.Time{}
	p.mu.Lock()
	limit = p.spawnLimitLocked()
	p.mu.Unlock()
	if limit != 1 {
		t.Fatalf("limit=%d want 1", limit)
	}
}

type trimRegistrar struct {
	noopRegistrar
	busyCalls int
	calls     []int64
}

func (r *trimRegistrar) DeleteRunner(_ context.Context, _ target.Target, runnerID int64) error {
	r.calls = append(r.calls, runnerID)
	if len(r.calls) <= r.busyCalls {
		return ss.JobStillRunningError
	}
	return nil
}

func newTrimPool(t *testing.T, reg registrar.RunnerRegistrar) *Pool {
	t.Helper()
	cfg := testPoolConfig(t)
	p := newTestPool(t, cfg, provider.NewStub(2), reg)
	cfg.PoolMode = config.PoolModeOnDemand
	cfg.PoolSize = 2
	p.active = 2
	p.assignedJobs = 1
	for i, name := range []string{"vm-1", "vm-2"} {
		if err := p.leases.WriteLease(p.session, lease.Lease{VMName: name, RunnerID: int64(101 + i)}); err != nil {
			t.Fatal(err)
		}
		p.slotControls[name] = spawn.NewSlotControl()
	}
	return p
}

func TestTrimSurplusCountsSlotsStillTearingDown(t *testing.T) {
	reg := &trimRegistrar{}
	p := newTrimPool(t, reg)
	p.trimSurplus()
	p.trimSurplus()
	if len(reg.calls) != 1 {
		t.Fatalf("delete calls=%v want exactly 1 across repeated messages", reg.calls)
	}
}

func TestTrimSurplusSkipsBusyRunner(t *testing.T) {
	reg := &trimRegistrar{busyCalls: 1}
	p := newTrimPool(t, reg)
	p.trimSurplus()
	if len(reg.calls) != 2 || reg.calls[0] == reg.calls[1] {
		t.Fatalf("delete calls=%v want the busy runner, then the other one", reg.calls)
	}
}

type spawnDuringListRegistrar struct {
	trackingRegistrar
	onList func()
}

func (r *spawnDuringListRegistrar) ListRunners(ctx context.Context, tgt target.Target, prefix string) ([]registrar.Runner, error) {
	r.onList()
	return r.trackingRegistrar.ListRunners(ctx, tgt, prefix)
}

func TestReclaimKeepsSpawnStartedDuringListing(t *testing.T) {
	const name = "utsusemi-new"
	exec := provider.NewFakeExecutor()
	reg := &spawnDuringListRegistrar{}
	reg.runners = []registrar.Runner{{ID: 7, Name: name}}
	p := newTestPool(t, testPoolConfig(t), provider.NewTartProvider(exec, false, nil), reg)
	reg.onList = func() {
		p.mu.Lock()
		p.inFlightVMs[name] = struct{}{}
		p.mu.Unlock()
		exec.VMs[name] = false
	}
	if err := p.reclaim(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, ok := exec.VMs[name]; !ok {
		t.Error("reclaim deleted a VM that was being spawned")
	}
	if len(reg.deleted) != 0 {
		t.Errorf("reclaim deleted in-flight runners: %v", reg.deleted)
	}
}

type unauthListRegistrar struct {
	noopRegistrar
}

func (unauthListRegistrar) ListRunners(context.Context, target.Target, string) ([]registrar.Runner, error) {
	return nil, registrar.Unauthorized(context.DeadlineExceeded)
}

func TestReclaimPropagatesUnauthorized(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StateDir: dir, MinFreeDiskGB: 1, ReclaimPolicy: config.ReclaimGrace, ReclaimGrace: config.Duration(time.Minute)}
	p := New(cfg, target.Target{Type: target.TypeOrg, Org: "acme", RunnerGroupID: 1}, provider.NewStub(2), unauthListRegistrar{}, nil)
	err := p.reclaim(context.Background(), false)
	if !registrar.IsUnauthorized(err) {
		t.Fatalf("err=%v want unauthorized", err)
	}
}
