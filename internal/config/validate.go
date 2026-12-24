package config

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/novr/utsusemi/internal/provider"
	"github.com/novr/utsusemi/internal/target"
)

// envKeyPattern is a POSIX-ish name safe as tart exec `env KEY=value` argv
// (rejects leading '-', '=', whitespace, and other getopt/shell hazards).
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateRegistration(reg Registration) error {
	switch reg.Mode {
	case ModeGitHubPAT:
		return nil
	case ModeHostedApp:
		if strings.TrimSpace(reg.BrokerURL) == "" {
			return fmt.Errorf("registration.broker_url is required for %s", reg.Mode)
		}
		return ValidateBrokerURL(reg.BrokerURL)
	default:
		return fmt.Errorf("unsupported registration.mode %q", reg.Mode)
	}
}

func Validate(cfg *Config, p provider.VMProvider) (target.Target, error) {
	if cfg == nil {
		return target.Target{}, fmt.Errorf("config is nil")
	}
	if p == nil {
		return target.Target{}, fmt.Errorf("provider is nil")
	}
	applyDefaults(cfg)
	if strings.TrimSpace(cfg.Provider) == "" {
		cfg.Provider = "tart"
	}
	maxConcurrent := p.Capabilities().MaxConcurrent
	if strings.TrimSpace(cfg.BaseImage) == "" {
		return target.Target{}, fmt.Errorf("base_image is required")
	}
	if strings.TrimSpace(cfg.RunnerVersion) == "" {
		return target.Target{}, fmt.Errorf("runner_version is required")
	}
	if strings.EqualFold(strings.TrimSpace(cfg.RunnerVersion), "latest") {
		return target.Target{}, fmt.Errorf("runner_version must be a concrete version (configure --runner-version latest resolves and pins)")
	}
	if cfg.PoolSize <= 0 {
		return target.Target{}, fmt.Errorf("pool_size must be positive")
	}
	if cfg.PoolSize > maxConcurrent {
		return target.Target{}, fmt.Errorf("pool_size %d exceeds %s provider max concurrent %d", cfg.PoolSize, cfg.Provider, maxConcurrent)
	}
	if !slices.Contains(cfg.Labels, "self-hosted") {
		return target.Target{}, fmt.Errorf("labels must include self-hosted")
	}
	if err := validateRegistration(cfg.Registration); err != nil {
		return target.Target{}, err
	}
	if err := validatePoolMode(cfg); err != nil {
		return target.Target{}, err
	}
	if cfg.SpawnTimeout.Duration() > cfg.JobTimeout.Duration() {
		return target.Target{}, fmt.Errorf("spawn_timeout must not exceed job_timeout")
	}
	if cfg.PoolCheckInterval.Duration() <= 0 {
		return target.Target{}, fmt.Errorf("pool_check_interval must be positive")
	}
	if cfg.ReconciliationInterval.Duration() <= 0 {
		return target.Target{}, fmt.Errorf("reconciliation_interval must be positive")
	}
	switch cfg.ReclaimPolicy {
	case ReclaimSoft, ReclaimGrace, ReclaimHard:
	default:
		return target.Target{}, fmt.Errorf("unsupported reclaim_policy %q", cfg.ReclaimPolicy)
	}
	if cfg.ReclaimGrace.Duration() <= 0 {
		return target.Target{}, fmt.Errorf("reclaim_grace must be positive")
	}
	tgt, err := target.FromConfig(cfg.Target)
	if err != nil {
		return target.Target{}, err
	}
	if err := tgt.Validate(); err != nil {
		return target.Target{}, err
	}
	if cfg.Registration.Mode == ModeHostedApp && tgt.Type != target.TypeOrg {
		return target.Target{}, fmt.Errorf("hosted_app requires an organization target")
	}
	if cfg.PoolMode == PoolModeOnDemand && tgt.Type != target.TypeOrg {
		return target.Target{}, fmt.Errorf("pool_mode %q requires an organization target", PoolModeOnDemand)
	}
	if err := validateEnv(cfg.Env); err != nil {
		return target.Target{}, err
	}
	if err := validateSystemProxy(cfg.SystemProxy); err != nil {
		return target.Target{}, err
	}
	if err := validateResolveProxyOnHost(cfg); err != nil {
		return target.Target{}, err
	}
	if err := validateProxyForward(cfg); err != nil {
		return target.Target{}, err
	}
	return tgt, nil
}

const actionCacheEnvPrefix = "UTSUSEMI_ACTION_CACHE"

// validateEnv checks literal guest env keys/values for tart exec `env KEY=value`.
// Values are not expanded; RUNNER_, UTSUSEMI_SYSTEM_PROXY_, and UTSUSEMI_ACTION_CACHE*
// keys are reserved for bootstrap.
func validateEnv(env map[string]string) error {
	for key, value := range env {
		if key == "" {
			return fmt.Errorf("env key must not be empty")
		}
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("env key %q must match [A-Za-z_][A-Za-z0-9_]*", key)
		}
		if strings.HasPrefix(key, "RUNNER_") {
			return fmt.Errorf("env key %q is reserved (RUNNER_ prefix)", key)
		}
		if strings.HasPrefix(key, systemProxyEnvPrefix) {
			return fmt.Errorf("env key %q is reserved (%s prefix)", key, systemProxyEnvPrefix)
		}
		if key == actionCacheEnvPrefix || strings.HasPrefix(key, actionCacheEnvPrefix+"_") {
			return fmt.Errorf("env key %q is reserved (%s prefix)", key, actionCacheEnvPrefix)
		}
		if strings.ContainsAny(value, "\x00\n\r") {
			return fmt.Errorf("env %q value must not contain NUL or newline", key)
		}
	}
	return nil
}

// ValidateBrokerURL checks hosted app broker URLs (https, or loopback http).
func validatePoolMode(cfg *Config) error {
	switch cfg.PoolMode {
	case PoolModeWarm:
		return nil
	case PoolModeOnDemand:
		switch cfg.Registration.Mode {
		case ModeGitHubPAT, ModeHostedApp:
			return nil
		default:
			return fmt.Errorf("pool_mode %q requires registration.mode %q or %q", PoolModeOnDemand, ModeGitHubPAT, ModeHostedApp)
		}
	default:
		return fmt.Errorf("unsupported pool_mode %q (use %q or %q)", cfg.PoolMode, PoolModeWarm, PoolModeOnDemand)
	}
}

func ValidateBrokerURL(brokerURL string) error {
	u, err := url.Parse(strings.TrimSpace(brokerURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("registration.broker_url must use https")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "127.0.0.1" {
			return nil
		}
		if strings.EqualFold(host, "localhost") {
			return fmt.Errorf("registration.broker_url must use http://127.0.0.1 for a local broker (not localhost)")
		}
		return fmt.Errorf("registration.broker_url must use https")
	default:
		return fmt.Errorf("registration.broker_url must use https")
	}
}
