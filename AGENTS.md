# AGENTS.md

Maintainer and agent reference. User-facing docs live in [README.md](README.md) only.

## Architecture boundaries

- **Ephemeral VMs**: each `spawn.Run` clones a VM, runs one Actions job, and tears down both VM and GitHub runner. Do not retain long-lived runner VMs.
- **Pool modes**: `pool_mode: warm` keeps idle-ready runners up to `pool_size` (staggered cold starts). `pool_mode: on_demand` uses GitHub runner scale sets (long-poll) and spawns only when jobs are assigned, capped by `pool_size`. `on_demand` allows `registration.mode: github_pat` or org `hosted_app`. Scale set registration, listener, and JIT wrapping live in `internal/scaleset`; do not branch on `registration.mode` inside pool spawn loops. `hosted_app` + `on_demand` mints registration tokens via broker (`/v1/scaleset/registration-token`); hosts sharing an org are one trust boundary (org-scoped Actions admin on the host).
- **Layering**:
  - `cmd/utsusemi`: CLI wiring only (no pool logic, Tart commands, or OAuth/device-flow logic).
  - `internal/app`: runtime assembly (provider construction, config validation, registrar setup).
  - `internal/provider`: all Tart CLI / executor calls stay behind this boundary.
- **Config freeze & defaults**:
  - `agent.New` deep-copies `config.Config` for the running session (no mid-run YAML reload); disk edits apply on next start.
  - `configure edit` must not write `applyDefaults` back to `config.yaml`, and `ApplyProxyForwardDefaults` must never be written back to YAML.
- **Shell completion**: when adding, removing, or renaming commands, subcommands, or positional args, update `cmd/utsusemi/completion.go` and `completion_test.go`.

## Process and locks

| Lock | Path | Rule |
|------|------|------|
| Agent | `{StateDir}/utsusemi.lock` | Non-blocking exclusive flock held for `agent.Run`. `clean` must acquire it (agent stopped). `drain`, `stop`, `broker`, and `pull runner` must **not** take it; `pull image` probes it briefly and hands off to a per-ref image lock (`AcquireImage`) before `SyncImage`. |
| Credential refresh | `{StateDir}/credential.refresh.lock` | Blocking flock inside `hostcredential.Manager.EnsureFresh` so `validate` and `run` can refresh safely in parallel. |

- `utsusemi clean` removes registered runner scale sets when `{StateDir}/scaleset.json` exists (after VM/runner purge).

## Credentials and registration modes

- **No secrets in `config.yaml`**: tokens, PATs, bundles, broker keys, and alert webhooks live in Keychain (or explicit env / secret files on Linux brokers).
- **Keep modes separate**: `hosted_app` (org + broker) and `github_pat` (org/repo + GitHub API) use separate registrars. Implement `RunnerRegistrar` for new backends; do not branch on `registration.mode` in `pool` or `spawn`.
- **Hosted app refresh invariants**:
  - `hostcredential.Manager` owns refresh → exchange → Keychain write; do not duplicate this in `BrokerRegistrar`.
  - Refresh tokens are single-use: persist the new refresh token to Keychain **before** calling exchange.
  - If the exchange is unreachable (transport error or 502/503/504), a non-forced refresh returns the unexpired, same-target host JWT and waits 5 minutes before retrying. Rejections and `force=true` still return the error.
  - Only HTTP **401** from the broker triggers `EnsureFresh(..., force=true)` and one retry.
- **Legacy paths removed**: do not reintroduce `register`, bare JWT, `api_key`, or `own_app`.

## Multi-host safety

- `Pool` scopes `reclaim` and `purgeAllManaged` to `effectivePrefix = cfg.VMNamePrefix + hostID + "-"` (`{StateDir}/host_id`) so hosts sharing a prefix do not delete each other's VMs/runners.
- `utsusemi list` intentionally uses `cfg.VMNamePrefix` for cross-host visibility.

## Cross-repo and deployment contracts

- **Broker HTTP paths** must stay aligned across:
  - `internal/hostcredential` (`CredentialExchangePath`)
  - `internal/registrar/paths.go`
  - `internal/brokerhttp`
  - `worker/src/routes.ts`
- **Broker deployments**: `worker/`, local `utsusemi broker`, and `deploy/oracle/` are deployed separately from the CLI. Reuse the Workers host-JWT signing key for Oracle (do not rotate independently).
- **Release & Homebrew (`novr/homebrew-taps`)**:
  - Tag `v*` triggers `.github/workflows/release.yml` and embeds version via `-ldflags -X github.com/novr/utsusemi/internal/version.Version=...`.
  - Formula dispatch must pass `desc`, `test_match`, and `service_run_args: run,--log`.
  - `Formula/utsusemi.rb` installs shell completions via `generate_completions_from_executable(bin/"utsusemi", shell_parameter_format: :cobra)`.

## Verification

- **Go 1.27** (`go.mod`), with `github.com/actions/scaleset` for `pool_mode: on_demand`.
- Manual E2E procedures: [`e2e/README.md`](e2e/README.md) (`action_cache` and `on_demand`).

```bash
make test && make build && make worker-test
(cd worker && npm run typecheck)
```