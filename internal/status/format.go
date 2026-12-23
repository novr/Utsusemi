package status

import (
	"fmt"
	"strings"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/credentialview"
)

func systemProxyLine(rt *RuntimeInfo) string {
	if rt == nil {
		return ""
	}
	var parts []string
	if rt.SystemProxyHTTP != "" {
		parts = append(parts, "http="+rt.SystemProxyHTTP)
	}
	if rt.SystemProxyHTTPS != "" {
		parts = append(parts, "https="+rt.SystemProxyHTTPS)
	}
	if len(rt.SystemProxyBypass) > 0 {
		parts = append(parts, "bypass="+strings.Join(rt.SystemProxyBypass, ","))
	}
	return strings.Join(parts, " ")
}

func FormatText(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", r.Target)
	fmt.Fprintf(&b, "host: %s (prefix %s)\n", r.Host.ID, r.Host.EffectivePrefix)
	for _, w := range r.Host.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if r.Runtime != nil {
		fmt.Fprintf(&b, "runtime: %s\n", r.Runtime.State)
		// pending = agent_id mismatch; do not print knobs from the wrong freeze.
		if r.Runtime.State != "pending" {
			if r.Runtime.BaseImage != "" {
				fmt.Fprintf(&b, "  base_image: %s\n", r.Runtime.BaseImage)
			}
			if r.Runtime.RunnerVersion != "" {
				fmt.Fprintf(&b, "  runner_version: %s\n", r.Runtime.RunnerVersion)
			}
			if r.Runtime.PoolMode != "" && r.Runtime.PoolMode != config.DefaultPoolMode {
				fmt.Fprintf(&b, "  pool_mode: %s\n", r.Runtime.PoolMode)
			}
			if r.Runtime.PoolSize > 0 {
				fmt.Fprintf(&b, "  pool_size: %d\n", r.Runtime.PoolSize)
			}
			if len(r.Runtime.Labels) > 0 {
				fmt.Fprintf(&b, "  labels: %s\n", strings.Join(r.Runtime.Labels, ", "))
			}
			if r.Runtime.Target != "" {
				fmt.Fprintf(&b, "  target: %s\n", r.Runtime.Target)
			}
			if line := systemProxyLine(r.Runtime); r.Runtime.State == "active" && line != "" {
				fmt.Fprintf(&b, "  system_proxy: %s\n", line)
			}
			if r.Runtime.State == "active" && r.Runtime.ResolveProxyOnHost {
				fmt.Fprintf(&b, "  resolve_proxy_on_host: true\n")
			}
			if r.Runtime.State == "active" && (r.Runtime.ProxyForwardListen != "" || r.Runtime.ProxyForwardUpstream != "") {
				fmt.Fprintf(&b, "  proxy_forward: listen=%s upstream=%s\n", r.Runtime.ProxyForwardListen, r.Runtime.ProxyForwardUpstream)
			}
			if r.Runtime.State == "active" && r.Runtime.ActionCache {
				fmt.Fprintf(&b, "  action_cache: on\n")
			}
		}
	}
	// Prefer active freeze; otherwise show config.yaml (next start).
	effectiveRunner := r.RunnerVersion.Configured
	if r.RunnerVersion.Runtime != "" {
		effectiveRunner = r.RunnerVersion.Runtime
	}
	fmt.Fprintf(&b, "runner_version: %s", effectiveRunner)
	if r.RunnerVersion.Runtime != "" && r.RunnerVersion.Configured != "" && r.RunnerVersion.Runtime != r.RunnerVersion.Configured {
		fmt.Fprintf(&b, " (config.yaml %s)", r.RunnerVersion.Configured)
	}
	if r.RunnerVersion.LastSpawn != "" {
		fmt.Fprintf(&b, " (last spawn %s)", r.RunnerVersion.LastSpawn)
	}
	if r.RunnerVersion.Status != "ok" {
		fmt.Fprintf(&b, " — %s", r.RunnerVersion.Status)
	}
	b.WriteByte('\n')
	if r.RunnerCache.Present {
		fmt.Fprintf(&b, "runner_cache: hit %s\n", r.RunnerCache.Path)
	} else if r.RunnerCache.Path != "" {
		fmt.Fprintf(&b, "runner_cache: miss (image install or curl)\n")
	}
	if r.Spawn != nil {
		fmt.Fprintf(&b, "spawn: clone %s, boot %s, register %s, cold_start %s, job %s, total %s (%s)\n",
			r.Spawn.Clone, r.Spawn.Boot, r.Spawn.Register, r.Spawn.ColdStart, r.Spawn.Job, r.Spawn.Total, r.Spawn.At)
	}
	if r.BootNotRunningBudget != nil {
		fmt.Fprintf(&b, "boot_not_running_budget: count=%d last=%s", r.BootNotRunningBudget.Count, r.BootNotRunningBudget.LastAt)
		if r.BootNotRunningBudget.LastVM != "" {
			fmt.Fprintf(&b, " vm=%s", r.BootNotRunningBudget.LastVM)
		}
		b.WriteByte('\n')
	}
	if len(r.Mounts) > 0 {
		fmt.Fprintf(&b, "mounts: %s\n", strings.Join(r.Mounts, ", "))
	}
	fmt.Fprintf(&b, "agent: %s", r.Agent.State)
	if r.Agent.PID > 0 {
		fmt.Fprintf(&b, " (pid %d", r.Agent.PID)
		if r.Agent.State == AgentStale {
			b.WriteString(" dead")
		} else if r.Agent.Uptime != "" {
			fmt.Fprintf(&b, ", uptime %s", r.Agent.Uptime)
		}
		b.WriteString(")")
	}
	b.WriteByte('\n')
	if r.Agent.Warning != "" {
		fmt.Fprintf(&b, "warning: %s\n", r.Agent.Warning)
	}

	staleCount := 0
	for _, job := range r.Jobs {
		if job.Stale {
			staleCount++
		}
	}
	switch {
	case len(r.Jobs) == 0:
		b.WriteString("jobs: 0\n")
	case staleCount > 0:
		fmt.Fprintf(&b, "jobs: %d (%d stale)\n", len(r.Jobs), staleCount)
	default:
		fmt.Fprintf(&b, "jobs: %d\n", len(r.Jobs))
	}
	for _, job := range r.Jobs {
		line := fmt.Sprintf("  %s runner=%d (%s)", job.VMName, job.RunnerID, job.Age)
		if job.Stale {
			if job.AgentID != "" {
				line += fmt.Sprintf(", agent=%s", job.AgentID)
			}
			line += " (stale)"
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}

	if r.VMs.MaxConcurrent > 0 {
		fmt.Fprintf(&b, "vms: %d running, %d total (pool_size %d, max %d)\n", r.VMs.Running, r.VMs.Total, r.VMs.PoolSize, r.VMs.MaxConcurrent)
	} else {
		fmt.Fprintf(&b, "vms: %d running, %d total (pool_size %d)\n", r.VMs.Running, r.VMs.Total, r.VMs.PoolSize)
	}
	fmt.Fprintf(&b, "draining: %d", len(r.Draining))
	if len(r.Draining) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(r.Draining, ", "))
	}
	b.WriteByte('\n')
	if r.PoolDrain != nil {
		fmt.Fprintf(&b, "pool_drain: %s active=%d", r.PoolDrain.State, r.PoolDrain.Active)
		if r.PoolDrain.Forced {
			b.WriteString(" forced")
		}
		if r.PoolDrain.Deadline != "" {
			fmt.Fprintf(&b, " deadline=%s", r.PoolDrain.Deadline)
		}
		if r.PoolDrain.Error != "" {
			fmt.Fprintf(&b, " error=%s", r.PoolDrain.Error)
		}
		b.WriteByte('\n')
	}
	if r.PoolStop != nil {
		fmt.Fprintf(&b, "pool_stop: %s active=%d", r.PoolStop.State, r.PoolStop.Active)
		if r.PoolStop.Forced {
			b.WriteString(" forced")
		}
		if r.PoolStop.Deadline != "" {
			fmt.Fprintf(&b, " deadline=%s", r.PoolStop.Deadline)
		}
		if r.PoolStop.Error != "" {
			fmt.Fprintf(&b, " error=%s", r.PoolStop.Error)
		}
		b.WriteByte('\n')
	}

	if r.ScaleSet != nil {
		conn := "disconnected"
		if r.ScaleSet.Connected {
			conn = "connected"
		}
		fmt.Fprintf(&b, "scale_set: %s assigned=%d need=%d", conn, r.ScaleSet.Assigned, r.ScaleSet.Need)
		if r.ScaleSet.ScaleSetID > 0 {
			fmt.Fprintf(&b, " id=%d", r.ScaleSet.ScaleSetID)
		}
		if r.ScaleSet.LastError != "" {
			fmt.Fprintf(&b, " error=%s", r.ScaleSet.LastError)
		}
		b.WriteByte('\n')
	}

	fmt.Fprintf(&b, "disk: %.1f GB free — %s\n", r.Health.FreeDiskGB, r.Health.Status)
	b.WriteString(credentialview.StatusLine(r.Credential))
	return b.String()
}
