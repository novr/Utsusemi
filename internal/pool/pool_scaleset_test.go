package pool

import (
	"testing"
	"time"

	"github.com/novr/utsusemi/internal/config"
	scalesetpkg "github.com/novr/utsusemi/internal/scaleset"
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