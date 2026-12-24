package pool

import (
	"context"
	"testing"
	"time"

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

type deleteCountRegistrar struct {
	noopRegistrar
	deleted []int64
}

func (r *deleteCountRegistrar) DeleteRunner(_ context.Context, _ target.Target, runnerID int64) error {
	r.deleted = append(r.deleted, runnerID)
	return nil
}

func TestTrimSurplusDoesNotDeleteSameSlotTwice(t *testing.T) {
	dir := t.TempDir()
	leases := lease.NewRegistry(dir)
	sess, err := leases.BeginAgentSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := leases.WriteLease(sess, lease.Lease{VMName: "vm-1", RunnerID: 101}); err != nil {
		t.Fatal(err)
	}
	if err := leases.WriteLease(sess, lease.Lease{VMName: "vm-2", RunnerID: 102}); err != nil {
		t.Fatal(err)
	}

	reg := &deleteCountRegistrar{}
	p := &Pool{
		cfg:          &config.Config{PoolMode: config.PoolModeOnDemand, PoolSize: 2, StateDir: dir},
		registrar:    reg,
		leases:       leases,
		active:       2,
		assignedJobs: 1,
		slotControls: map[string]*spawn.SlotControl{
			"vm-1": spawn.NewSlotControl(),
			"vm-2": spawn.NewSlotControl(),
		},
	}

	p.trimSurplus()
	if len(reg.deleted) != 1 {
		t.Fatalf("deleted=%v want exactly 1 delete", reg.deleted)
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